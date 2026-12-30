package scanner

import (
	"cmp"
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/domain/media"
	"github.com/onscreen/onscreen/internal/mediastore"
)

// Somebody gives the folder of an audiobook another name, or that of its author or series, or puts the
// book below another one of these. The scan knows the files again by their content
// (media.MoveMissingFile), and a chapter, or a book of one file, goes along with its file. What it lies in
// goes by the new names. The first file doesn't say whether the others have moved as well, so the scan makes
// what isn't there yet. When all files are read, that is known: a book, a series or an author without a file
// has got another name, and takes the place of the new one (keepRenamedBooks). So it keeps its favourites,
// its cover, and what an admin has edited.

// bookPlace is what the folders say about a file in a library of audiobooks.
type bookPlace struct {
	author, series, title string // "" if there is none
	inFolder              bool   // the book has a folder, and the file is one of its chapters
}

// bookLevels are the types of what a chapter lies in, from the top.
var bookLevels = []string{"book_author", "book_series", "audiobook"}

func bookPlaceOf(path string, roots []string) bookPlace {
	title, author, series := parseAudiobookPath(path, roots)
	if title == "" {
		title = fileStem(path)
	}
	return bookPlace{
		// Strip release-group encoding from folder-derived names so the UI
		// doesn't show "A.Court.of.Silver.Flames.1-2.by.Sarah.J.Maas" as
		// the author tile. No-op for already-clean folder names like
		// "Brandon Sanderson" / "Mistborn".
		author: cleanReleaseGroupAuthor(author), series: series, title: cleanReleaseGroupBookTitle(title),
		inFolder: isMultiFileBookPath(path, roots) || isSeriesBookPath(path, roots),
	}
}

// placeOf is bookPlaceOf, with the author whom the tags name if the file lies in no folder of one.
func placeOf(path string, roots []string) bookPlace {
	place := bookPlaceOf(path, roots)
	if place.author == "" {
		place.author = readAudiobookTags(path).author
	}
	return place
}

// at is the name of the folder for an author, a series or a book, or "" if there is none.
func (p bookPlace) at(level string) string {
	switch {
	case level == "book_author":
		return p.author
	case level == "book_series":
		return p.series
	case p.inFolder:
		return p.title
	}
	return ""
}

// shelf is what the book lies in: a series, or else its author.
func (p bookPlace) shelf() string {
	if p.series != "" {
		return "book_series"
	}
	return "book_author"
}

// isIn reports whether two places have the folder for an author, a series or a book in common.
func (p bookPlace) isIn(level string, other bookPlace) bool {
	for _, l := range bookLevels {
		if !media.SameTitle(p.at(l), other.at(l)) {
			return false
		}
		if l == level {
			break
		}
	}
	return p.at(level) != ""
}

// isBeside reports whether two files can be of one book by their folders. Books of one file can lie beside others,
// and at the top of a library, only the tags say who one is by.
func (p bookPlace) isBeside(other bookPlace) bool {
	if p.inFolder || other.inFolder {
		return p.isIn("audiobook", other)
	}
	return p.author == "" || media.SameTitle(p.author, other.author)
}

// knownBook is what a file of an audiobook was filed under: a chapter, or a book of one file, and what
// that lies in, by type.
type knownBook struct {
	item  *media.Item
	above map[string]*media.Item
}

// knownBookOf returns what the file at path was filed under, by the item that it is on. nil if that is none of
// an audiobook, or if there are files on it from the folder of another book than the ones that the file was in,
// and is in now: an older version has mixed them up. Of two authors, a full scan knows whether that is so
// (takeBooksApart).
func (s *Scanner) knownBookOf(ctx context.Context, libraryID uuid.UUID, id *uuid.UUID, path string, roots []string, before, now bookPlace) *knownBook {
	if id == nil {
		return nil
	}
	item, err := s.media.GetItem(ctx, *id)
	if err != nil || item.LibraryID != libraryID || item.Type != "audiobook" && item.Type != "audiobook_chapter" {
		return nil
	}
	files, err := s.media.GetFiles(ctx, *id)
	if err != nil {
		return nil
	}
	st := scanStateFrom(ctx)
	for _, file := range files {
		other := bookPlaceOf(file.FilePath, roots)
		if file.FilePath == path || other.isBeside(before) || other.isBeside(now) || s.fileGone(ctx, file.FilePath, roots) {
			continue
		}
		if st == nil || st.takenBooks == nil || other.isIn(now.shelf(), now) {
			return nil
		}
	}
	above, err := s.withAbove(ctx, *id)
	if err != nil {
		return nil
	}
	delete(above, item.Type)
	return &knownBook{item: item, above: above}
}

// withAbove reads an item and what it lies in, by type.
func (s *Scanner) withAbove(ctx context.Context, id uuid.UUID) (map[string]*media.Item, error) {
	items := map[string]*media.Item{}
	for next := &id; next != nil; {
		item, err := s.media.GetItem(ctx, *next)
		if err != nil {
			return nil, err
		}
		items[item.Type], next = item, item.ParentID
	}
	return items, nil
}

// at returns the author, the series or the book, or nil. A book of one file is one, too.
func (was *knownBook) at(level string) *media.Item {
	if was.item.Type == level {
		return was.item
	}
	return was.above[level]
}

// stillIn returns what the file lies in as before, by type, with the author first: the folders have the
// names that they had, and these are the titles as well, or somebody has edited them. all is false if it
// lies in something else now. An old dedupe has put books of one author together (RepairMergedAudiobooks).
func (was *knownBook) stillIn(before, now bookPlace) (in map[string]*media.Item, all bool) {
	in = map[string]*media.Item{}
	if was == nil {
		return in, false
	}
	for _, level := range bookLevels {
		item, title := was.above[level], now.at(level)
		if item == nil && title == "" {
			continue
		}
		if item == nil || !now.isIn(level, before) || !goesBy(item, title) {
			return in, false
		}
		in[level] = item
	}
	return in, true
}

// movedBook is a file of an audiobook that is on something else than before, or lies in something else.
type movedBook struct {
	path        string
	size        int64
	before, now bookPlace
	was, is     map[string]uuid.UUID // the author, the series, the book and the chapter, by type
}

// noteMovedBook notes for keepRenamedBooks that a file is on another chapter than before, or lies in something
// else: is are its author, its series, its book and its chapter, or nil. false if it is all the same.
func (s *Scanner) noteMovedBook(ctx context.Context, path string, before, now bookPlace, was *knownBook, is ...*media.Item) bool {
	st := scanStateFrom(ctx)
	if st == nil || was == nil {
		return false
	}
	file, moved := movedBook{path: path, before: before, now: now, was: map[string]uuid.UUID{}, is: map[string]uuid.UUID{}}, false
	for i, level := range append(bookLevels[:3:3], "audiobook_chapter") {
		if before := was.at(level); before != nil {
			file.was[level] = before.ID
		}
		if is[i] != nil {
			file.is[level] = is[i].ID
		}
		moved = moved || file.was[level] != file.is[level]
	}
	if !moved {
		return false
	}
	if info, err := mediastore.StatFile(ctx, s.mediaStore(), path); err == nil {
		file.size = info.Size
	}
	st.movedBooksMu.Lock()
	defer st.movedBooksMu.Unlock()
	st.movedBooks = append(st.movedBooks, file)
	return true
}

// allBelow reports whether all files of an item, and of those below it, are such ones. One that is gone says
// nothing.
func (s *Scanner) allBelow(ctx context.Context, id uuid.UUID, roots []string, are func(path string) bool) bool {
	paths, err := s.media.ListFilePathsBelow(ctx, id)
	if err != nil {
		s.logger.WarnContext(ctx, "list the files of an audiobook failed", "item_id", id, "err", err)
		return false
	}
	return !slices.ContainsFunc(paths, func(path string) bool { return !are(path) && !s.fileGone(ctx, path, roots) })
}

// moveListening has what the users have heard of a file go along when it is on another item now: a book of one
// file has got a folder, and is a chapter there, or the other way round. Else the item itself has gone along.
func (s *Scanner) moveListening(ctx context.Context, was *knownBook, now *media.Item, path string, roots []string) {
	if was == nil || was.item.Type == now.Type {
		return
	}
	for _, item := range []*media.Item{was.item, now} {
		files, err := s.media.GetFiles(ctx, item.ID)
		if err != nil || slices.ContainsFunc(files, func(file media.File) bool { return file.FilePath != path && !s.fileGone(ctx, file.FilePath, roots) }) {
			return // it has another file, and that can be the one that they have heard
		}
	}
	if err := s.media.MoveListening(ctx, was.item.ID, now.ID); err != nil {
		s.logger.WarnContext(ctx, "move the progress of an audiobook failed", "path", path, "item_id", now.ID, "err", err)
	}
}

// bookRename is an author, a series, a book or a chapter that can have another name now: files of it are on a
// newer one.
type bookRename struct {
	older, newer uuid.UUID
	place        bookPlace
	size         int64 // of these files
}

// renamesOf lists what can have another name now, the one with the most to hear first: its folder has, or one
// above that. The files are in their order. Their size counts, and not their number: many books begin with the
// same short file, and that of one can have been taken for that of another one.
func renamesOf(files []movedBook, level string) (renames []*bookRename) {
	known := map[[2]uuid.UUID]*bookRename{}
	for _, file := range files {
		ids := [2]uuid.UUID{file.was[level], file.is[level]}
		if ids[0] == uuid.Nil || ids[1] == uuid.Nil || ids[0] == ids[1] || file.now.isIn(level, file.before) {
			continue
		}
		if known[ids] == nil {
			known[ids] = &bookRename{older: ids[0], newer: ids[1], place: file.now}
			renames = append(renames, known[ids])
		}
		known[ids].size += file.size
	}
	slices.SortStableFunc(renames, func(a, b *bookRename) int { return cmp.Compare(b.size, a.size) })
	return renames
}

// keepRenamedBooks is for when all files are read: an audiobook, a series or an author that has none left where
// it was takes the place of the one with the new name. A chapter does so if its files came there one after the
// other, and it didn't go along with the first one. And it gives the books that have been moved their covers. The
// old ones are still there then.
func (s *Scanner) keepRenamedBooks(ctx context.Context, st *scanState, roots []string) {
	files := st.movedBooks
	slices.SortFunc(files, func(a, b movedBook) int { return strings.Compare(a.path, b.path) })
	taken := map[uuid.UUID]uuid.UUID{} // the older ones, by those whose place they are in now
	for _, level := range append([]string{"audiobook_chapter"}, bookLevels...) {
		for _, r := range renamesOf(files, level) {
			inPlace := func(path string) bool { return r.place.isIn(level, bookPlaceOf(path, roots)) }
			if s.allBelow(ctx, r.older, roots, inPlace) && s.keepRenamedBook(ctx, r, roots) {
				taken[r.newer] = r.older
			}
		}
	}

	type bookFolder struct {
		book uuid.UUID
		dir  string
	}
	drawn := map[bookFolder]bool{}
	left := map[uuid.UUID][]string{} // authors without these books now, and their covers
	above := map[uuid.UUID]bool{}    // the authors and the series, before and now
	for _, file := range files {
		for _, level := range bookLevels[:2] {
			above[file.was[level]], above[cmp.Or(taken[file.is[level]], file.is[level])] = true, true
		}
		id := cmp.Or(taken[file.is["audiobook"]], file.is["audiobook"])
		folder := bookFolder{id, filepath.Dir(file.path)}
		if drawn[folder] {
			continue
		}
		book, author := s.drawMovedBook(ctx, id, file.path, roots)
		if drawn[folder] = book != nil && hasPoster(book); drawn[folder] {
			if was := file.was["book_author"]; was != uuid.Nil && (author == nil || author.ID != was) {
				left[was] = append(left[was], *book.PosterPath)
			}
		}
	}
	for author, covers := range left {
		s.shareAnotherCover(ctx, author, covers, roots)
	}
	delete(above, uuid.Nil)
	for id := range above {
		s.keepPortrait(ctx, id, roots)
	}
}

// keepRenamedBook puts an audiobook, a series or an author in the place of the one with the new name. false if
// that is an entry of its own.
func (s *Scanner) keepRenamedBook(ctx context.Context, r *bookRename, roots []string) bool {
	older, err := s.media.GetItem(ctx, r.older)
	if err != nil {
		return false
	}
	newer, err := s.media.GetItem(ctx, r.newer)
	if err != nil {
		return false
	}
	kept, err := s.media.TakePlace(ctx, older.ID, newer.ID)
	if err != nil {
		s.logger.WarnContext(ctx, "keep a renamed audiobook, author or series failed", "item_id", older.ID, "title", newer.Title, "err", err)
	}
	if err != nil || !kept {
		return false
	}
	s.logger.InfoContext(ctx, "an audiobook, author or series was renamed; it keeps its entry",
		"library_id", older.LibraryID, "item_id", older.ID, "type", older.Type, "from", older.Title, "to", newer.Title)
	if picture := s.resolveArtworkPath(ctx, newer.PosterPath, roots); isPictureOf(newer, picture) && !s.isChosen(ctx, picture) {
		s.deletePicture(ctx, picture)
	}
	if older.Type == "book_author" && !slices.Contains(older.LockedFields, media.FieldTitle) {
		s.dropPortrait(ctx, older, newer.Title, roots)
	}
	return true
}

// isPictureOf reports whether a picture was stored for this item, and not beside it, or for another one.
func isPictureOf(item *media.Item, path string) bool {
	return strings.HasPrefix(filepath.Base(path), item.ID.String())
}

// dropPortrait deletes the portrait of an author that was looked up by another name than the new one.
func (s *Scanner) dropPortrait(ctx context.Context, author *media.Item, name string, roots []string) {
	portrait := s.resolveArtworkPath(ctx, author.PosterPath, roots)
	if made, _ := s.madeFrom(ctx, portrait, author.ID); !made.LookedUp || !isPictureOf(author, portrait) || isSameName(author.Title, name) {
		return
	}
	if err := s.media.ClearItemArtPaths(ctx, author.ID, true, false); err != nil {
		s.logger.WarnContext(ctx, "clear the path of a portrait failed", "author_id", author.ID, "err", err)
		return
	}
	s.deletePicture(ctx, portrait)
}

// isSameName reports whether two names are one author's: "Austen, Jane" is Jane Austen.
func isSameName(a, b string) bool {
	one, other := authorKeys(a), authorKeys(b)
	return one[0] == other[0] || one[1] == other[1]
}

// keepPortrait moves the picture that was stored for an author, or a series, to the folder of a book that they
// have. Somebody can have chosen it, and it lies in the folder of one that is another one's now, or that is gone.
func (s *Scanner) keepPortrait(ctx context.Context, id uuid.UUID, roots []string) {
	item, err := s.media.GetItem(ctx, id)
	if err != nil {
		return // there is none, or it has no book left
	}
	defer s.lockPicture(id)()
	portrait := s.resolveArtworkPath(ctx, item.PosterPath, roots)
	files, err := s.media.ListFilePathsBelow(ctx, id)
	if err != nil || !isPictureOf(item, portrait) {
		return
	}
	files = slices.DeleteFunc(files, func(path string) bool { return s.fileGone(ctx, path, roots) })
	if len(files) == 0 || slices.ContainsFunc(files, func(path string) bool { return isBelow(path, filepath.Dir(portrait)) }) {
		return
	}
	s.coverFile(ctx, item, filepath.Join(filepath.Dir(files[0]), filepath.Base(portrait)), &albumCover{book: true, folders: map[string]bool{}}, roots)
}

// isBelow reports whether a file lies in a folder, or in one below that.
func isBelow(path, dir string) bool {
	rest, ok := strings.CutPrefix(path, dir)
	return ok && rest != "" && os.IsPathSeparator(rest[0])
}

// drawMovedBook gives a book a cover, and its author, that lies in something else now. path is one of its files.
// It returns nil for a book that isn't there any more.
func (s *Scanner) drawMovedBook(ctx context.Context, id uuid.UUID, path string, roots []string) (book, author *media.Item) {
	defer func() {
		if r := recover(); r != nil { // a broken file, as in the file pass
			s.logger.ErrorContext(ctx, "cover of a moved audiobook panic", "path", path, "panic", r)
		}
	}()
	found, err := s.media.GetItem(ctx, id)
	if err != nil {
		return nil, nil
	}
	moved := *found
	book, author = &moved, s.authorOf(ctx, &moved)
	s.extractAudiobookArt(ctx, book, author, path, roots)
	s.fetchExternalAudiobookArt(ctx, book, author, path, roots, "")
	return book, author
}

// shareAnotherCover gives an author the cover of a book that they have, if theirs is gone, or one of covers:
// these are of books that are another one's now.
func (s *Scanner) shareAnotherCover(ctx context.Context, id uuid.UUID, covers, roots []string) {
	author, err := s.media.GetItem(ctx, id)
	if err != nil || s.resolveArtworkPath(ctx, author.PosterPath, roots) != "" && !slices.Contains(covers, *author.PosterPath) {
		return
	}
	for parents := []uuid.UUID{id}; len(parents) > 0; parents = parents[1:] {
		below, err := s.media.ListChildren(ctx, parents[0])
		if err != nil {
			s.logger.WarnContext(ctx, "list the books of an author failed", "author_id", id, "err", err)
			return
		}
		for _, item := range below {
			if item.Type == "book_series" {
				parents = append(parents, item.ID)
			} else if hasPoster(&item) {
				if err := s.media.UpdateItemPosterPath(ctx, id, *item.PosterPath); err != nil {
					s.logger.WarnContext(ctx, "failed to update author poster_path", "author_id", id, "err", err)
				}
				return
			}
		}
	}
	if hasPoster(author) {
		if err := s.media.ClearItemArtPaths(ctx, id, true, false); err != nil {
			s.logger.WarnContext(ctx, "clear the cover of an author failed", "author_id", id, "err", err)
		}
	}
}
