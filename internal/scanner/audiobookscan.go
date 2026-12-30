package scanner

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/artwork"
	"github.com/onscreen/onscreen/internal/domain/media"
	"github.com/onscreen/onscreen/internal/metadata/openlibrary"
	"github.com/onscreen/onscreen/internal/metadata/wikipedia"
	"github.com/onscreen/onscreen/internal/safehttp"
)

// trailingVolumeRangeRE strips trailing volume / part / book-range markers
// from a book folder name: " 1-2", " 1 of 2", " vol 1", " volume 1",
// " book 1". Case-insensitive. Used by cleanReleaseGroupBookTitle so
// "A Court of Silver Flames 1-2" trims to "A Court of Silver Flames".
var trailingVolumeRangeRE = regexp.MustCompile(`(?i)\s+(?:vol(?:ume)?|book|pt|part)\.?\s*\d+(?:\s*-\s*\d+|\s+of\s+\d+)?\s*$|\s+\d+\s*-\s*\d+\s*$`)

// audiobookArtFilenames lists on-disk cover candidates checked in the
// audiobook's directory. Same shape as albumArtFilenames; "cover.jpg"
// is the standard for Audible/Plex/Jellyfin libraries, "folder.jpg" is
// the Windows convention.
var audiobookArtFilenames = []string{
	"cover.jpg", "cover.jpeg", "cover.png",
	"folder.jpg", "folder.jpeg", "folder.png",
	"poster.jpg", "poster.jpeg", "poster.png",
}

// processAudiobook ingests one audio file from an audiobook library.
//
// Hierarchy (matches parseAudiobookPath):
//
//	<root>/<Author>/<Series>/<Book>/<file>  → book_author → book_series
//	                                          → audiobook → audiobook_chapter
//	<root>/<Author>/<Book>/<file>           → book_author → audiobook
//	                                          → audiobook_chapter
//	<root>/<Author>/<file>                  → book_author → audiobook
//	<root>/<Book>.m4b                       → audiobook (no parent)
//
// Single-file books at the root keep `parent_id = NULL` and stash
// the author on OriginalTitle (when tags supply one). Everything
// else slots into a proper hierarchy so the library grid can drill
// from author → series → book → chapter the same way music does
// artist → album → track.
//
// processAudiobook returns the row that owns this *file* — for single-
// file layouts that's the book itself, for multi-file layouts that's
// the chapter. The scanner pipeline attaches the file to whichever row
// is returned, so book / author / series rows never carry files
// directly.
//
// item is the one that a known file is on, or nil, and from is where the file was, if it has another path
// now ("" if it hasn't).
func (s *Scanner) processAudiobook(ctx context.Context, libraryID uuid.UUID, path string, roots []string, item *uuid.UUID, from string) (*media.Item, error) {
	place, tags := bookPlaceOf(path, roots), readAudiobookTags(path)
	// Tag-author override is restricted to layouts with NO folder author
	// (loose .m4b at the root). For author-organized layouts —
	// <root>/<Author>/<file>, <root>/<Author>/<Book>/<file>, and
	// <root>/<Author>/<Series>/<Book>/<file> — the folder is
	// authoritative. Why: m4b/mp3 AlbumArtist tags are wildly
	// inconsistent across files in the same book (Graphic Audio
	// productions use "Graphic Audio LLC." for some chapters and
	// "<Real Author>" for others), and accepting the per-file tag
	// would split a single logical author into N separate book_author
	// rows, breaking the author hub tile and creating audiobook dupes
	// — exactly the QA bug that prompted this carve-out.
	if place.author == "" {
		place.author = tags.author
	}

	// What the file lies in, as far as that is the same as before. Its item is, if it is the only file
	// there, and has the name that it was filed there by.
	before := place
	if from != "" {
		if before = bookPlaceOf(from, roots); before.author == "" {
			before.author = tags.author
		}
	}
	was, former := s.knownBookOf(ctx, libraryID, item, path, roots, before, place), s.onlyFileOf(ctx, item)
	itemType := "audiobook"
	if place.inFolder {
		itemType = "audiobook_chapter"
	}
	in, same := was.stillIn(before, place)
	taken := scanStateFrom(ctx).takenBookAt(path)
	if taken != nil {
		in, same = s.entryOf(ctx, taken, roots), false
	}
	var own *media.Item
	if same && from == "" && former != nil && was.item.Type == itemType {
		own = was.item
	}
	// Else it goes along with the file, unless there is one with that name already. takeBooksApart has made
	// sure that it can.
	goesAlong := func() *media.Item {
		if was == nil || was.item.Type != itemType ||
			taken == nil && !s.allBelow(ctx, was.item.ID, roots, func(file string) bool { return file == path }) {
			return nil
		}
		return was.item
	}

	// Resolve the parent chain. authorRow is nil for "loose at root"
	// books — those keep the historical parent_id=NULL shape so an
	// untagged drop at the library root doesn't gain a phantom author.
	var err error
	authorRow, seriesRow, book := in["book_author"], in["book_series"], in["audiobook"]
	if place.author != "" && authorRow == nil {
		if authorRow = s.retitledBookAt(ctx, libraryID, "book_author", place, nil); authorRow == nil {
			authorRow, err = s.findOrCreateAuthor(ctx, libraryID, place.author)
		}
	}
	if err == nil && place.series != "" && authorRow != nil && seriesRow == nil {
		if seriesRow = s.retitledBookAt(ctx, libraryID, "book_series", place, authorRow); seriesRow == nil {
			seriesRow, err = s.findOrCreateSeries(ctx, libraryID, place.series, authorRow.ID)
		}
	}
	if err != nil {
		return nil, err
	}

	bookParent := (*uuid.UUID)(nil)
	switch {
	case seriesRow != nil:
		bookParent = &seriesRow.ID
	case authorRow != nil:
		bookParent = &authorRow.ID
	}
	// The covers of a book that has been moved have to wait: it can get back the one that it had.
	draw := func(book, chapter *media.Item) {
		if !s.noteMovedBook(ctx, path, before, place, was, authorRow, seriesRow, book, chapter) {
			s.extractAudiobookArt(ctx, book, authorRow, path, roots)
			s.fetchExternalAudiobookArt(ctx, book, authorRow, path, roots, place.author)
		}
	}

	if !place.inFolder {
		// Single-file: tag title (if present) wins over folder guess.
		title := cmp.Or(tags.title, place.title)
		if book == nil {
			book = own
		}
		if book == nil || taken == nil && !s.takesTitle(ctx, book, title) {
			if book, err = s.findOrCreateAudiobookRow(ctx, libraryID, path, title, place.author, bookParent, goesAlong); err != nil {
				return nil, err
			}
		}
		draw(book, nil)
		s.moveListening(ctx, was, book, path, roots)
		return book, nil
	}

	// Multi-file: ensure the book row exists (one per <Book>
	// directory), then create a chapter row pointing at it.
	if book == nil {
		book = s.retitledBookAt(ctx, libraryID, "audiobook", place, cmp.Or(seriesRow, authorRow))
	}
	if book == nil {
		if book, err = s.findOrCreateAudiobookRow(ctx, libraryID, "", place.title, place.author, bookParent, nil); err != nil {
			return nil, err
		}
	}

	chapterTitle := tags.title
	likeTheBook := slices.ContainsFunc([]string{place.title, before.title, book.Title, tags.album}, func(title string) bool {
		return title != "" && media.SameTitle(chapterTitle, title)
	})
	if chapterTitle == "" || likeTheBook && s.isOneOfSeveral(ctx, path) && !s.hasTitle(ctx, former, chapterTitle) {
		chapterTitle = fileStem(path)
	}
	var number *int
	if n, ok := chapterNumber(path, tags.track); ok {
		number = &n
	}

	// Matched by title, as before; the number goes in afterwards as
	// ordering data only. Matching on it would let a bad number (every file
	// tagged track 1) fold one chapter's file into another's row. It only tells
	// two chapters of one title apart.
	chapter := own
	if chapter == nil || !s.takesTitle(ctx, chapter, chapterTitle) {
		if chapter, err = s.media.FindOrCreateHierarchyItem(ctx, media.CreateItemParams{
			LibraryID:  libraryID,
			Type:       "audiobook_chapter",
			Title:      chapterTitle,
			SortTitle:  sortTitle(chapterTitle),
			ParentID:   &book.ID,
			FilePath:   path,
			Number:     number,
			FormerItem: former,
			Corrected:  goesAlong,
		}); err != nil {
			return nil, err
		}
	}
	switch st := scanStateFrom(ctx); {
	case number == nil:
	case chapter.Index == nil:
		s.numberChapter(ctx, chapter, *number, path)
	case st != nil && *chapter.Index != *number && former != nil && *former == chapter.ID:
		// The file has another number now. That goes in when all files are read: two can have changed
		// theirs.
		st.numbers.Store(chapter.ID, numberOn{book.ID, media.TrackNumber{ID: chapter.ID, Number: *number, Disc: chapter.DiscNumber}})
	}
	draw(book, chapter)
	s.moveListening(ctx, was, chapter, path, roots)
	return chapter, nil
}

// audiobookTags are the tags of a file that a chapter and its book go by: the chapter carries a useful
// title (taggers commonly write "Chapter 3: …"), and a loose .m4b at the library root has no folder that
// says who the author is. "" or 0 for what it doesn't have.
type audiobookTags struct {
	title, album, author string
	track                int
}

func readAudiobookTags(path string) (tags audiobookTags) {
	f, err := os.Open(path)
	if err != nil {
		return tags
	}
	defer f.Close()
	m, err := readTagFrom(f)
	if err != nil {
		return tags
	}
	tags.title, tags.album = strings.TrimSpace(m.Title()), strings.TrimSpace(m.Album())
	tags.author = cmp.Or(strings.TrimSpace(m.AlbumArtist()), strings.TrimSpace(m.Artist()))
	if tags.track, _ = m.Track(); tags.track == 0 { // Vorbis "N/M" (see ReadMusicTags)
		tags.track, _ = xOfN(stringifyRaw(rawLookup(m.Raw(), "tracknumber")), 0)
	}
	return tags
}

// isOneOfSeveral reports whether a book has other files than the one at path. In
// many rips each of them has the book's title in its tags. That is no title for a
// chapter then, and all would be one chapter.
func (s *Scanner) isOneOfSeveral(ctx context.Context, path string) bool {
	return slices.ContainsFunc(folderFileNames(ctx, s.mediaStore(), path), func(name string) bool {
		return isAudiobookFile(name) && name != filepath.Base(path)
	})
}

// hasTitle reports whether the item that a file is on is called so.
func (s *Scanner) hasTitle(ctx context.Context, id *uuid.UUID, title string) bool {
	if id == nil {
		return false
	}
	item, err := s.media.GetItem(ctx, *id)
	return err == nil && media.SameTitle(item.Title, title)
}

// chapterLeadingNumberRE matches the number a chapter file's name starts
// with: "01 Title", "001 - Title", "7.Title". Three digits at most, so a
// name that starts with a year ("1984 - Part 1") isn't read as chapter 1984.
var chapterLeadingNumberRE = regexp.MustCompile(`^\s*(\d{1,3})(?:[\s._-]|$)`)

// chapterNumber is a multi-file audiobook chapter's place in its book: the
// file name's leading number, else the file's track tag. ok is false when
// neither gives one. The name comes first because audiobook track tags are
// unreliable (a rip tagging every file track 1 is common), while chapter
// files are nearly always numbered by name so they sort.
//
// A leading zero in the name is a place too: "00 - Prologue" and
// "000 Opening Credits" are how a book says "before chapter 1". Left
// unnumbered, such a file sorted after every numbered chapter, so the
// prologue played last. A track tag of 0 is no number (tags use 0 for
// "not set").
func chapterNumber(path string, tagTrack int) (int, bool) {
	base := strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	if m := chapterLeadingNumberRE.FindStringSubmatch(base); m != nil {
		if n, err := strconv.Atoi(m[1]); err == nil {
			return n, true
		}
	}
	if tagTrack > 0 {
		return tagTrack, true
	}
	return 0, false
}

// numberChapter fills a chapter's missing number: its listening order in
// the book. A number another chapter of the book already holds (two files
// named or tagged alike) is refused by the one-per-position index; the
// chapter then stays unnumbered and sorts after the numbered ones, by
// title. Reports whether the number was stored.
func (s *Scanner) numberChapter(ctx context.Context, chapter *media.Item, n int, path string) bool {
	idx := n
	if _, err := s.media.FillTrackPosition(ctx, chapter.ID, &idx, nil); err != nil {
		s.logger.InfoContext(ctx, "audiobook chapter left unnumbered; another chapter holds its number",
			"path", path, "chapter_id", chapter.ID, "number", n, "err", err)
		return false
	}
	chapter.Index = &idx
	return true
}

// healUnchangedChapter numbers a chapter imported before chapters were
// numbered, without leaving the fast skip: from the name when it starts
// with a number, else from the file's tags, read once. A file with no
// number anywhere (or one another chapter holds) is remembered so it isn't
// re-read on every scan.
func (s *Scanner) healUnchangedChapter(ctx context.Context, item *media.Item, file *media.File, path string) {
	if item == nil || item.Type != "audiobook_chapter" || item.Index != nil {
		return
	}
	if _, seen := s.unnumberedTracks.Load(file.ID); seen {
		return
	}
	n, ok := chapterNumber(path, 0)
	if !ok {
		if tags, err := ReadMusicTagsStore(ctx, s.mediaStore(), path); err == nil && tags.Track > 0 {
			n, ok = tags.Track, true
		}
	}
	if !ok || !s.numberChapter(ctx, item, n, path) {
		s.unnumberedTracks.Store(file.ID, struct{}{})
	}
}

// nameUnchangedChapter names a chapter like its file if it is called like the
// book, and is one of several. It came before the others, or an older scanner had
// all of them there.
func (s *Scanner) nameUnchangedChapter(ctx context.Context, item *media.Item, path string) {
	title := fileStem(path)
	if item.Type != "audiobook_chapter" || item.ParentID == nil || item.Title == title || slices.Contains(item.LockedFields, "title") {
		return
	}
	book, err := s.parentItem(ctx, *item.ParentID)
	if err != nil || book == nil || !media.SameTitle(item.Title, book.Title) || !s.isOneOfSeveral(ctx, path) || !s.canName(ctx, item.ID, path, fileStem) {
		return
	}
	if err := s.media.UpdateItemTitle(ctx, item.ID, title, sortTitle(title)); err != nil {
		s.logger.WarnContext(ctx, "name chapter failed", "chapter_id", item.ID, "title", title, "err", err)
		return
	}
	item.Title = title
}

// extractAudiobookArt gives a book the picture beside its file at path, or else the one in the file,
// if it has no cover yet, or if its cover was made from another one that isn't in its files any more.
// It works like extractAlbumArt, but the picture beside the files goes first, and a cover that was
// looked up makes way for one from the files: only a book whose files have none is looked up. What
// somebody has chosen stays.
//
// An author without a picture has the cover of a book: the first one that has got one.
func (s *Scanner) extractAudiobookArt(ctx context.Context, book, author *media.Item, path string, roots []string) {
	if book == nil {
		return
	}
	defer s.lockPicture(book.ID)()
	had := book.PosterPath
	if now, err := s.media.GetItem(ctx, book.ID); err == nil {
		had = now.PosterPath // another chapter can have given it a cover
	}
	cover, changed := s.takeBookCover(ctx, &media.Item{ID: book.ID, LibraryID: book.LibraryID, Type: book.Type, Title: book.Title, PosterPath: had}, path, roots)
	if cover == "" {
		return
	}
	now := artworkPathOf(cover, roots)
	book.PosterPath = &now
	if author != nil && (changed || had == nil || *had != now || !hasPoster(author)) {
		s.shareCover(ctx, author, had, now, changed)
	}
}

func (s *Scanner) takeBookCover(ctx context.Context, book *media.Item, path string, roots []string) (cover string, changed bool) {
	known, file, folder := scanStateFrom(ctx).coverOf(book.ID), picturePlace{path: path, book: true}, picturePlace{path: filepath.Dir(path), beside: true, book: true}
	known.book, known.folders[folder.path] = true, true
	s.sawArt(ctx, book.ID, artFolder{dir: folder.path})

	own := filepath.Join(folder.path, book.ID.String()+"-poster.jpg")
	cover = s.coverFile(ctx, book, own, known, roots)
	marked, isMade := s.madeFrom(ctx, cover, book.ID)
	if known.skip || cover != "" && !isMade {
		return cover, false
	}
	at := folder
	picture, _ := s.pictureAt(ctx, folder, roots)
	if len(picture) == 0 {
		at = file
		picture, _ = s.pictureAt(ctx, file, roots)
	}
	if len(picture) == 0 {
		return cover, false
	}
	made := marked
	if cover != "" && made.Picture == "" {
		var err error
		if made, err = s.sourceOf(ctx, book.ID, known, cover, at, picture, roots); err != nil {
			s.artSeen.Store(artFor{book.ID, artFolder{dir: folder.path}}, uint64(0)) // the next scan tries it again
			known.skip = true
			return cover, false
		}
	}
	if at.beside && cover != "" && !made.Beside && s.isAmongBooks(ctx, path, roots) {
		at = file
		if picture, _ = s.pictureAt(ctx, file, roots); len(picture) == 0 {
			return cover, false
		}
	}

	// The one beside the files takes the place of one that was in them, too.
	want := artwork.Made{Of: book.ID, Beside: at.beside, Picture: artwork.PictureHash(picture)}
	stays := want.Picture == made.Picture ||
		!made.LookedUp && (made.Beside || !at.beside) && s.isStillThere(ctx, book.ID, known, made, at, roots)
	switch {
	case cover == "":
		if known.skip = !s.makePoster(ctx, book, own, nil, want, picture, roots); known.skip {
			return "", false
		}
		cover = own
	case stays:
		if made != marked {
			known.skip = !s.markPoster(ctx, cover, made, roots)
		}
		return cover, false
	default:
		if !s.makePoster(ctx, book, cover, &marked, want, picture, roots) {
			return cover, false
		}
	}
	return cover, true
}

// isAmongBooks reports whether a book of one file lies in a folder with others, such as
// "Jane Austen/Emma.m4b" and "Jane Austen/Persuasion.m4b". A picture there is only for a book that has
// no cover: it can be for another one, or a portrait of the author.
func (s *Scanner) isAmongBooks(ctx context.Context, path string, roots []string) bool {
	return !isMultiFileBookPath(path, roots) && !isSeriesBookPath(path, roots) && s.isOneOfSeveral(ctx, path)
}

func hasPoster(item *media.Item) bool {
	return item.PosterPath != nil && *item.PosterPath != ""
}

// shareCover gives an author the cover of a book at path, if they have no picture, or if they have that
// cover from before: had is where it was. If it is another one now, but in the same file, its path is
// stored, too, so that clients load it again.
func (s *Scanner) shareCover(ctx context.Context, author *media.Item, had *string, path string, changed bool) {
	if now, err := s.media.GetItem(ctx, author.ID); err == nil {
		author.PosterPath = now.PosterPath // somebody can have chosen a portrait
	}
	if hasPoster(author) && (had == nil || *author.PosterPath != *had || *had == path && !changed) {
		return
	}
	if err := s.media.UpdateItemPosterPath(ctx, author.ID, path); err != nil {
		s.logger.WarnContext(ctx, "failed to update author poster_path", "author_id", author.ID, "err", err)
		return
	}
	author.PosterPath = &path
}

// noticeBookArt gives a book the picture beside its files if that is another one than when the last
// scan came by, or if there is none any more. It is noticeArt for audiobooks.
func (s *Scanner) noticeBookArt(ctx context.Context, item *media.Item, path string, roots []string) {
	st, folder := scanStateFrom(ctx), artFolder{dir: filepath.Dir(path)}
	if st == nil || st.art == nil {
		return
	}
	id := item.ID
	if item.Type == "audiobook_chapter" && item.ParentID != nil {
		id = *item.ParentID
	}
	s.oncePerScan(ctx, fmt.Sprint("art\x00", id, folder.dir), func() bool {
		found, err := s.parentItem(ctx, id)
		if err != nil || found == nil || found.Type != "audiobook" || !s.isNewArt(ctx, found, folder, roots) {
			return false
		}
		book := *found
		s.extractAudiobookArt(ctx, &book, s.authorOf(ctx, &book), path, roots)
		return true
	})
}

// authorOf returns the author of a book, whether that is in a series or not, or nil.
func (s *Scanner) authorOf(ctx context.Context, book *media.Item) *media.Item {
	for above := book; above != nil && above.ParentID != nil; {
		next, err := s.media.GetItem(ctx, *above.ParentID)
		if err != nil || next == nil {
			return nil
		}
		if next.Type == "book_author" {
			return next
		}
		above = next
	}
	return nil
}

// externalArtHTTPClient is shared across openlibrary/wikipedia metadata
// lookups + cover image downloads. 15s is generous enough for slow
// upload.wikimedia.org responses on first-fetch (their CDN warmup),
// short enough that a stuck scan doesn't hang the library scan loop.
//
// Routed through safehttp so a compromised or hostile upstream
// (poisoned OpenLibrary mirror, MITM'd Wikipedia thumbnail CDN)
// can't redirect us at internal services — 169.254.169.254 (cloud
// metadata), 127.0.0.1, RFC1918 ranges, etc. are rejected at the
// dialer's Control hook (post-resolution, pre-connect, immune to
// DNS rebinding). Mirrors the policy on artwork.Manager and
// internal/subtitles/opensubtitles.
var externalArtHTTPClient = safehttp.NewClient(safehttp.DialPolicy{}, 15*time.Second)

// fetchExternalAudiobookArt fills in book + author posters from
// OpenLibrary (book covers) and Wikipedia (author portraits) when
// extractAudiobookArt didn't find anything local. Skipped silently
// for any field that already has poster_path set — both upstream
// services are best-effort fallbacks, never authoritative over
// hand-curated cover.jpg / m4b embedded art: a cover says that it was
// looked up, and one that the files get later takes its place.
//
// Each lookup is idempotent: the saved file is named with the row's
// UUID so re-scans see the cover already on disk and reuse it. The
// actual HTTP fetches only happen on the first scan that lands an empty
// poster_path; once a row has art, we never re-query.
//
// Within a scan each book and each author is looked up at most once
// (claimExternalArtLookup): a multi-file book calls this for every chapter
// file, and a miss stores nothing, so without the claim every chapter of a
// coverless book searched OpenLibrary and Wikipedia again. A lookup that
// fails (timeout, 5xx, rate limit) gives the claim back for the next
// chapter file: only a clean miss or a hit holds it.
func (s *Scanner) fetchExternalAudiobookArt(ctx context.Context, book, author *media.Item, filePath string, roots []string, parsedAuthor string) {
	bookDir := filepath.Dir(filePath)

	if book != nil && (book.PosterPath == nil || *book.PosterPath == "") && claimExternalArtLookup(ctx, book.ID) {
		olAuthor := parsedAuthor
		if olAuthor == "" && book.OriginalTitle != nil {
			olAuthor = *book.OriginalTitle
		}
		if olAuthor == "" && author != nil {
			olAuthor = author.Title
		}

		olClient := openlibrary.NewWithClient(externalArtHTTPClient)
		coverURL, err := olClient.SearchBookCoverURL(ctx, book.Title, olAuthor)
		if err != nil {
			s.logger.WarnContext(ctx, "OpenLibrary lookup failed",
				"book_id", book.ID, "title", book.Title, "err", err)
			releaseExternalArtLookup(ctx, book.ID)
		} else if coverURL != "" {
			if relPath, ok := s.downloadAndStorePoster(ctx, book.ID, coverURL, bookDir, roots); ok {
				if err := s.media.UpdateItemPosterPath(ctx, book.ID, relPath); err != nil {
					s.logger.WarnContext(ctx, "failed to update audiobook poster_path",
						"book_id", book.ID, "err", err)
				} else {
					book.PosterPath = &relPath
					if author != nil && !hasPoster(author) {
						s.shareCover(ctx, author, nil, relPath, true)
					}
					s.logger.InfoContext(ctx, "OpenLibrary cover applied",
						"book_id", book.ID, "title", book.Title, "url", coverURL)
				}
			}
		}
	}

	// Author portrait. Skip if author already has art (either the cover of
	// a book via shareCover, or from an earlier scan, or from Fix Match).
	if author != nil && (author.PosterPath == nil || *author.PosterPath == "") && claimExternalArtLookup(ctx, author.ID) {
		// Authors live in their own directory at <root>/<Author>/...; we
		// store the portrait there so the /artwork/* route can resolve
		// {author.id}-poster.jpg the same way book covers resolve
		// {book.id}-poster.jpg next to the book.
		// bookDir's parent is the author dir for the standard layouts. For
		// the series-layout (and deeper-than-supported folder layouts) it's
		// a near-miss — worst case we write a portrait that's adjacent to
		// the wrong folder; the relPath is still valid for /artwork/*
		// serving. Either way, no separate "too deep" branch is needed:
		// the fallback path matches the default path.
		authorDir := filepath.Dir(bookDir)
		wikiClient := wikipedia.NewWithClient(externalArtHTTPClient)
		portraitURL, err := wikiClient.GetThumbnailURL(ctx, author.Title)
		if err != nil {
			s.logger.WarnContext(ctx, "Wikipedia lookup failed",
				"author_id", author.ID, "name", author.Title, "err", err)
			releaseExternalArtLookup(ctx, author.ID)
		} else if portraitURL != "" {
			if relPath, ok := s.downloadAndStorePoster(ctx, author.ID, portraitURL, authorDir, roots); ok {
				if err := s.media.UpdateItemPosterPath(ctx, author.ID, relPath); err != nil {
					s.logger.WarnContext(ctx, "failed to update author poster_path",
						"author_id", author.ID, "err", err)
				} else {
					author.PosterPath = &relPath
					s.logger.InfoContext(ctx, "Wikipedia portrait applied",
						"author_id", author.ID, "name", author.Title, "url", portraitURL)
				}
			}
		}
	}
}

// downloadAndStorePoster fetches an image URL, re-encodes through
// stdlib JPEG when possible (consistent quality + size across PNG /
// WEBP / weird formats some sources serve), writes it to
// {targetDir}/{itemID}-poster.jpg, and returns the relative path the
// /artwork/* route resolves against. Returns ok=false when the
// fetch fails, the response is non-2xx, the bytes can't be written,
// or the image is suspiciously small (< 1KB suggests an error page
// or sentinel pixel).
//
// Idempotent: when {itemID}-poster.jpg already exists on disk, just
// returns its path without re-fetching. Re-scans of an unchanged
// library don't re-spam upstream services.
func (s *Scanner) downloadAndStorePoster(ctx context.Context, itemID uuid.UUID, imageURL, targetDir string, roots []string) (string, bool) {
	posterFile := filepath.Join(targetDir, itemID.String()+"-poster.jpg")
	relPath := artworkPathOf(posterFile, roots)

	// Idempotent: if we already wrote this poster, skip the network hop.
	if s.posterExists(ctx, posterFile) {
		return relPath, true
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, imageURL, nil)
	if err != nil {
		return "", false
	}
	req.Header.Set("User-Agent", "OnScreen/2.1 (https://github.com/onscreen/onscreen)")
	resp, err := externalArtHTTPClient.Do(req)
	if err != nil {
		s.logger.WarnContext(ctx, "external art GET failed", "url", imageURL, "err", err)
		return "", false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		s.logger.WarnContext(ctx, "external art bad status", "url", imageURL, "status", resp.StatusCode)
		return "", false
	}

	// Cap the read at 10 MB. Wikipedia originals are typically 200KB-3MB;
	// OpenLibrary L-size covers are under 200KB. A 10 MB ceiling is
	// generous for either source while still preventing a misconfigured
	// upstream from filling our disk.
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 10<<20))
	if err != nil {
		s.logger.WarnContext(ctx, "external art read failed", "url", imageURL, "err", err)
		return "", false
	}
	if len(raw) < 1024 {
		// Smaller than 1KB — most likely an error page or transparent
		// sentinel pixel. Reject so we don't leave bogus art on disk.
		return "", false
	}

	// Re-encode through stdlib JPEG when possible (uniform quality 90,
	// drops alpha channels, normalises to JPEG); fall through to raw
	// bytes when the source isn't a stdlib-decodable image.
	outData, err := coverFrom(raw)
	if err != nil {
		outData = raw
	}
	outData = artwork.Made{Of: itemID, LookedUp: true, Picture: artwork.PictureHash(raw)}.Mark(outData)
	if err := s.writePoster(ctx, posterFile, outData); err != nil {
		s.logger.WarnContext(ctx, "external art write failed", "path", posterFile, "err", err)
		return "", false
	}
	return relPath, true
}

// findOrCreateAuthor looks up (or creates) the book_author row for an
// author name within the audiobook library. Top-level (parent_id=null);
// dedupe is library-scoped via FindOrCreateItem so two `<Author>` dirs
// at the same root collapse into one row.
func (s *Scanner) findOrCreateAuthor(ctx context.Context, libraryID uuid.UUID, name string) (*media.Item, error) {
	return s.media.FindOrCreateItem(ctx, media.CreateItemParams{
		LibraryID: libraryID,
		Type:      "book_author",
		Title:     name,
		SortTitle: sortTitle(name),
	})
}

// findOrCreateSeries looks up (or creates) the book_series row under
// a given author. Hierarchy variant so dedupe is scoped to the
// author's children — two authors with a "Mistborn" series each
// don't collide.
func (s *Scanner) findOrCreateSeries(
	ctx context.Context,
	libraryID uuid.UUID,
	name string,
	authorID uuid.UUID,
) (*media.Item, error) {
	return s.media.FindOrCreateHierarchyItem(ctx, media.CreateItemParams{
		LibraryID: libraryID,
		Type:      "book_series",
		Title:     name,
		SortTitle: sortTitle(name),
		ParentID:  &authorID,
	})
}

// findOrCreateAudiobookRow centralises the "stash author on
// OriginalTitle" detail so both the single-file and multi-file paths
// emit the same DB shape. path is the book's file if it is in one, else "",
// and moved the book that this can be under another name (Corrected).
func (s *Scanner) findOrCreateAudiobookRow(
	ctx context.Context,
	libraryID uuid.UUID,
	path, title, author string,
	parentID *uuid.UUID,
	moved func() *media.Item,
) (*media.Item, error) {
	p := media.CreateItemParams{
		LibraryID: libraryID,
		Type:      "audiobook",
		FilePath:  path,
		Title:     title,
		SortTitle: sortTitle(title),
		ParentID:  parentID,
		Corrected: moved,
	}
	if author != "" {
		p.OriginalTitle = &author
	}
	return s.media.FindOrCreateHierarchyItem(ctx, p)
}

// isMultiFileBookPath returns true when the path matches the
// <root>/<Author>/<Book>/<file> layout — i.e., the file's
// great-grandparent directory is a library root.
func isMultiFileBookPath(path string, roots []string) bool {
	dir := filepath.Dir(path)         // <Book>
	grand := filepath.Dir(dir)        // <Author>
	greatGrand := filepath.Dir(grand) // <library root>?
	return isLibraryRoot(greatGrand, roots)
}

// isSeriesBookPath returns true when the path matches the
// <root>/<Author>/<Series>/<Book>/<file> layout — i.e., the file's
// great-great-grandparent directory is a library root. The series
// branch is one level deeper than the multi-file branch and is
// disjoint from it (different ancestor depth, never both true).
func isSeriesBookPath(path string, roots []string) bool {
	dir := filepath.Dir(path)                   // <Book>
	grand := filepath.Dir(dir)                  // <Series>
	greatGrand := filepath.Dir(grand)           // <Author>
	greatGreatGrand := filepath.Dir(greatGrand) // <library root>?
	return isLibraryRoot(greatGreatGrand, roots)
}

// parseAudiobookPath returns (bookTitle, author, series) derived from
// the directory layout. Used as the fallback when ID3 tags are missing
// or when we need a stable "this file belongs to which book" key
// independent of tag quality.
//
//	<root>/<Author>/<Series>/<Book>/<file>  → bookTitle = parent dir,
//	                                          series    = grand,
//	                                          author    = greatGrand
//	<root>/<Author>/<Book>/<file>           → bookTitle = parent dir,
//	                                          author    = grandparent dir,
//	                                          series    = ""
//	<root>/<Author>/<file>                  → bookTitle = filename stem,
//	                                          author    = parent dir,
//	                                          series    = ""
//	<root>/<file>                           → bookTitle = filename stem,
//	                                          author    = "",
//	                                          series    = ""
func parseAudiobookPath(path string, roots []string) (bookTitle, author, series string) {
	bookTitle = strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))

	dir := filepath.Dir(path)
	parent := filepath.Base(dir)
	grand := filepath.Dir(dir)
	greatGrand := filepath.Dir(grand)
	greatGreatGrand := filepath.Dir(greatGrand)

	// Loose file at the library root — no author, title from filename.
	if isLibraryRoot(dir, roots) {
		return
	}

	// Series: <root>/<Author>/<Series>/<Book>/<file>. Book is parent,
	// series is grandparent, author is great-grandparent.
	if isLibraryRoot(greatGreatGrand, roots) {
		bookTitle = parent
		series = filepath.Base(grand)
		author = filepath.Base(greatGrand)
		return
	}

	// Multi-file: <root>/<Author>/<Book>/<file>. Book is parent,
	// author is grandparent.
	if isLibraryRoot(greatGrand, roots) {
		bookTitle = parent
		author = filepath.Base(grand)
		return
	}

	// Single-file with author: <root>/<Author>/<file>.
	if isLibraryRoot(grand, roots) {
		author = parent
		return
	}

	// Deeper than the supported layouts — fall back to "nearest
	// non-root ancestor is the author." Title stays as the filename
	// stem; no series guess.
	author = parent
	return
}

// cleanReleaseGroupAuthor extracts a human-readable author name from a
// folder that may be release-group encoded. The two real-world sources
// of bad author names are:
//
//  1. Dot-separated tokens with the actual author embedded as
//     "by.First.Last" — e.g.
//     "A.Court.of.Silver.Flames.1-2.by.Sarah.J.Maas". This is the
//     scene/torrent convention; the author folder ends up as the whole
//     release identifier instead of just "Sarah J. Maas".
//  2. Hand-typed folders that include the author after the title:
//     "A Court of Silver Flames by Sarah J Maas".
//
// Strategy: replace dots with spaces (so token boundaries become
// whitespace), then look for " by " followed by a multi-word name. If
// found, return the part after "by" as the author. Otherwise return
// the de-dotted folder unchanged. The multi-word check guards against
// false positives like a literal name "Bob By Smith" — we only strip
// when what follows looks like a person's name.
//
// Idempotent: cleanReleaseGroupAuthor("Brandon Sanderson") returns
// "Brandon Sanderson". Folders that are already well-formed pass
// through untouched.
func cleanReleaseGroupAuthor(folder string) string {
	if folder == "" {
		return ""
	}
	cleaned := strings.ReplaceAll(folder, ".", " ")
	cleaned = strings.Join(strings.Fields(cleaned), " ")
	lc := strings.ToLower(cleaned)
	if idx := strings.LastIndex(lc, " by "); idx > 0 {
		candidate := strings.TrimSpace(cleaned[idx+len(" by "):])
		if isMultiWordName(candidate) {
			return candidate
		}
	}
	return cleaned
}

// cleanReleaseGroupBookTitle is the dual of cleanReleaseGroupAuthor:
// strips the trailing "by AUTHOR" tail and any trailing volume / part
// markers so a book folder like "A Court of Silver Flames 1-2 by Sarah
// J Maas" becomes "A Court of Silver Flames". Same multi-word guard so
// "Up By Up" titles aren't truncated.
func cleanReleaseGroupBookTitle(folder string) string {
	if folder == "" {
		return ""
	}
	cleaned := strings.ReplaceAll(folder, ".", " ")
	cleaned = strings.Join(strings.Fields(cleaned), " ")
	lc := strings.ToLower(cleaned)
	if idx := strings.LastIndex(lc, " by "); idx > 0 {
		candidate := strings.TrimSpace(cleaned[idx+len(" by "):])
		if isMultiWordName(candidate) {
			cleaned = strings.TrimSpace(cleaned[:idx])
		}
	}
	cleaned = trailingVolumeRangeRE.ReplaceAllString(cleaned, "")
	return strings.TrimSpace(cleaned)
}

func isMultiWordName(s string) bool {
	return len(strings.Fields(s)) >= 2
}
