package scanner

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"image/jpeg"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"unicode"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/domain/media"
	"github.com/onscreen/onscreen/internal/mediastore"
)

// maxBookEntryBytes caps per-archive-entry decompression so a
// zip-bomb-style book file (small compressed size, huge decompressed)
// can't balloon scanner memory. 100 MB is well above any legitimate
// page or asset (most scanned pages are <5 MB; high-res art rarely
// crosses 20 MB) while still blocking pathological expansion. Applies
// to CBZ / CBR / EPUB readers in this package; the matching cap in
// internal/api/v1/books.go uses the same value with the same comment.
const maxBookEntryBytes = 100 << 20

// processBook creates a 'book' media_item for a CBZ / CBR / EPUB
// file. CBZ + CBR share the comic-archive shape (sequence of image
// pages); EPUB is reflowable HTML rendered client-side via epub.js
// where each spine entry is one "page" in the server-side count.
//
// One file = one row. Title is derived from the filename with leading
// volume / issue prefixes stripped (the scanner doesn't try to infer
// series-and-issue hierarchy in v2.1; that's a v2.x story matching
// the audiobook author/series follow-up). Page count is stashed on
// media_items.duration_ms (re-purposed: "duration" for a book = total
// pages or, for EPUB, total spine sections). 0 means the file was
// unreadable or empty — surfaced in the API as duration_ms=0 and
// rendered as "empty" in the reader.
//
// own is the item that a known file is on (ownItem).
func (s *Scanner) processBook(ctx context.Context, libraryID uuid.UUID, path string, roots []string, own *uuid.UUID) (*media.Item, error) {
	title := parseBookTitle(path)
	if !isEPUB(path) {
		title = bookTitle(path, roots)
	}
	if title == "" {
		title = filepath.Base(path)
	}

	pages := countBookPages(path)
	pagesMS := int64(pages)

	p := media.CreateItemParams{
		LibraryID:  libraryID,
		Type:       "book",
		Title:      title,
		SortTitle:  sortTitle(title),
		DurationMS: &pagesMS,
		FilePath:   path,
	}
	// An EPUB names itself: its OPF's title wins over the filename, and
	// its author and description fill the row (author in original_title,
	// as audiobooks keep it; OPDS and the clients read it from there).
	if isEPUB(path) {
		if m, ok := readEpubMetadata(path); ok {
			if m.Title != "" {
				p.Title = m.Title
				p.SortTitle = sortTitle(m.Title)
			}
			if m.Author != "" {
				p.OriginalTitle = &m.Author
			}
			if m.Description != "" {
				p.Summary = &m.Description
			}
		}
	}
	item := s.ownItem(ctx, libraryID, own, "book")
	if item == nil || isEPUB(path) && !s.takesTitle(ctx, item, p.Title) || !goesBy(item, p.Title) {
		var err error
		if item, err = s.media.FindOrCreateItem(ctx, p); err != nil {
			return nil, err
		}
	}
	s.setPageCount(ctx, item, path, pagesMS)
	s.extractBookCover(ctx, item, path, roots)
	return item, nil
}

// setPageCount gives a book the page count of its file as that is now: it can have
// been replaced, or was half copied when it was first read. The readers show no page
// past the count. A book with other files too keeps the count that it has, if any:
// theirs can differ, and only one is stored.
func (s *Scanner) setPageCount(ctx context.Context, book *media.Item, path string, pages int64) {
	if book.DurationMS != nil && *book.DurationMS == pages {
		return
	}
	files, err := s.media.GetFiles(ctx, book.ID)
	if err != nil {
		s.logger.WarnContext(ctx, "files of a book failed", "book_id", book.ID, "err", err)
		return
	}
	others := slices.ContainsFunc(files, func(f media.File) bool { return f.FilePath != path })
	if others && (pages == 0 || book.DurationMS != nil && *book.DurationMS > 0) {
		return
	}
	if err := s.media.UpdateItemDuration(ctx, book.ID, pages); err != nil {
		s.logger.WarnContext(ctx, "update page count failed", "book_id", book.ID, "pages", pages, "err", err)
		return
	}
	book.DurationMS = &pages
}

// countBookPages dispatches on extension to the right counter. CBZ +
// CBR walk the archive's image entries; EPUB counts spine itemrefs.
// Anything else returns 0 (caller stores 0 as "unreadable / empty").
func countBookPages(path string) int {
	switch {
	case isEPUB(path):
		return countEpubPages(path)
	case isCBR(path):
		return countCBRPages(path)
	default:
		return countCBZPages(path)
	}
}

// HasBookPages reports whether an open file is a comic or an EPUB with a page in it. It
// goes by what is in the file: many a .cbr is a ZIP archive.
func HasBookPages(f interface {
	io.ReadSeeker
	io.ReaderAt
}, size int64) bool {
	if r, err := zip.NewReader(f, size); err == nil {
		if pkg, _, ok := readEpubPackage(r); ok && len(pkg.Spine.ItemRefs) > 0 {
			return true
		}
		return slices.ContainsFunc(r.File, func(entry *zip.File) bool { return isCBZPageEntry(entry.Name) })
	}
	_, err := f.Seek(0, io.SeekStart)
	return err == nil && rarHasPage(f)
}

// readFirstBookCover dispatches cover extraction by extension. EPUB
// pulls from the OPF manifest's cover-image item; CBR + CBZ take the
// first alphabetically-sorted image entry. Returns ok=false when the
// file is unreadable or has no candidate cover image.
func readFirstBookCover(path string) ([]byte, bool) {
	switch {
	case isEPUB(path):
		return readFirstEpubCover(path)
	case isCBR(path):
		return readFirstCBRPage(path)
	default:
		return readFirstCBZPage(path)
	}
}

// extractBookCover writes the CBZ's first page (alphabetically; this is
// the de-facto cover for comic archives — Picard / Komga / Kavita all
// agree on this convention) as {book.id}-poster.jpg next to the CBZ
// file and sets book.poster_path. Re-encodes through stdlib JPEG when
// possible so even PNG-page covers land as JPEG. Idempotent on re-scan
// via os.Stat-then-skip; only the DB pointer is synced when the
// ID-qualified file already exists.
//
// Skipped silently when:
//   - the CBZ contains no recognisable image entries (empty book)
//   - the image's bytes are unreadable (corrupted entry)
//   - filesystem write fails (logged at warn, scan continues)
func (s *Scanner) extractBookCover(ctx context.Context, book *media.Item, cbzPath string, roots []string) {
	if book == nil {
		return
	}
	bookDir := filepath.Dir(cbzPath)
	posterFile := filepath.Join(bookDir, book.ID.String()+"-poster.jpg")

	relPath := ""
	for _, root := range roots {
		if rel, err := filepath.Rel(root, posterFile); err == nil && !strings.HasPrefix(rel, "..") {
			relPath = filepath.ToSlash(rel)
			break
		}
	}
	if relPath == "" {
		relPath = filepath.ToSlash(filepath.Join(filepath.Base(bookDir), book.ID.String()+"-poster.jpg"))
	}

	// Idempotent: if the cover is already on disk, just sync the DB
	// pointer — unless it's an SVG an older scan saved under the .jpg
	// name (an advanced EPUB's cover), which no client can show; that one
	// is extracted again and overwritten.
	if s.posterExists(ctx, posterFile) && s.posterIsRaster(ctx, posterFile) {
		s.syncBookCoverPath(ctx, book, relPath)
		return
	}

	imgBytes, ok := s.readBookCover(ctx, cbzPath)
	if !ok {
		return
	}

	var outData []byte
	if img, imgErr := decodeImageBytes(imgBytes); imgErr == nil {
		var buf bytes.Buffer
		if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 90}); err == nil {
			outData = buf.Bytes()
		}
	}
	if outData == nil {
		// Not decodable here (an AVIF, say): keep the original bytes, but
		// only if a browser can show them as an image.
		if !isRasterImage(imgBytes) {
			s.logger.DebugContext(ctx, "book cover is not a raster image; skipped", "book_id", book.ID)
			return
		}
		outData = imgBytes
	}

	if err := s.writePoster(ctx, posterFile, outData); err != nil {
		s.logger.WarnContext(ctx, "failed to write book cover",
			"book_id", book.ID, "err", err)
		return
	}
	s.syncBookCoverPath(ctx, book, relPath)
}

// readBookCover extracts the first cover image from a comic/ebook archive. For a
// local backend it parses in place (the existing random-access readers). For a
// remote backend it stages the archive to a local temp file first — the zip/rar
// parsers need random access — then extracts and deletes the temp copy.
func (s *Scanner) readBookCover(ctx context.Context, path string) ([]byte, bool) {
	if mediastore.IsLocal(s.mediaStore()) {
		return readFirstBookCover(path)
	}
	f, err := s.mediaStore().Open(ctx, path)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	tmp, err := os.CreateTemp("", "onscreen-book-*"+filepath.Ext(path))
	if err != nil {
		return nil, false
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := io.Copy(tmp, f); err != nil {
		tmp.Close()
		return nil, false
	}
	if err := tmp.Close(); err != nil {
		return nil, false
	}
	return readFirstBookCover(tmpName)
}

// syncBookCoverPath sets book.poster_path to relPath when it's missing
// or stale. Mirrors the audiobook variant; kept separate because we
// don't cascade book covers up a parent — books are flat in v2.1.
func (s *Scanner) syncBookCoverPath(ctx context.Context, book *media.Item, relPath string) {
	if book.PosterPath != nil && *book.PosterPath == relPath {
		return
	}
	// Only the poster: UpdateItemMetadata would also blank the book's
	// author, summary and genres.
	if err := s.media.UpdateItemPosterPath(ctx, book.ID, relPath); err != nil {
		s.logger.WarnContext(ctx, "failed to update book poster_path",
			"book_id", book.ID, "err", err)
		return
	}
	book.PosterPath = &relPath
}

// readFirstCBZPage opens the CBZ, sorts the image entries alphabetically
// (matching the convention every comic reader uses for page order),
// and returns the bytes of the first page. Returns ok=false when the
// archive is unreadable or contains no image entries.
func readFirstCBZPage(cbzPath string) ([]byte, bool) {
	r, err := zip.OpenReader(cbzPath)
	if err != nil {
		return nil, false
	}
	defer r.Close()

	pages := make([]*zip.File, 0, len(r.File))
	for _, f := range r.File {
		if isCBZPageEntry(f.Name) {
			pages = append(pages, f)
		}
	}
	if len(pages) == 0 {
		return nil, false
	}
	sort.Slice(pages, func(i, j int) bool {
		return pages[i].Name < pages[j].Name
	})

	rc, err := pages[0].Open()
	if err != nil {
		return nil, false
	}
	defer rc.Close()
	// Cap per-entry decompression — see maxBookEntryBytes.
	data, err := io.ReadAll(io.LimitReader(rc, maxBookEntryBytes))
	if err != nil || len(data) == 0 {
		return nil, false
	}
	return data, true
}

// countCBZPages opens the CBZ as a zip and counts entries whose name
// looks like an image. Returns 0 on any error — the caller treats 0
// as "empty book" and the reader UI surfaces it as such, instead of
// failing the entire scan because one CBZ was unreadable.
func countCBZPages(path string) int {
	r, err := zip.OpenReader(path)
	if err != nil {
		return 0
	}
	defer r.Close()
	n := 0
	for _, f := range r.File {
		if isCBZPageEntry(f.Name) {
			n++
		}
	}
	return n
}

// isCBZPageEntry returns true when a zip entry name looks like a
// page image — extension match against the image set, with directory
// entries (trailing slash) and macOS metadata files (__MACOSX,
// .DS_Store) filtered out so they don't inflate the page count.
func isCBZPageEntry(name string) bool {
	if name == "" || strings.HasSuffix(name, "/") {
		return false
	}
	base := filepath.Base(name)
	if base == ".DS_Store" || strings.HasPrefix(base, "._") {
		return false
	}
	if strings.Contains(name, "__MACOSX/") {
		return false
	}
	ext := strings.ToLower(filepath.Ext(name))
	return imageExtensions[ext]
}

// posterIsRaster reports whether the poster file starts like an image a
// client can show. A read failure counts as fine: only a poster known to
// be wrong is rewritten.
func (s *Scanner) posterIsRaster(ctx context.Context, key string) bool {
	rc, err := s.mediaStore().Open(ctx, key)
	if err != nil {
		return true
	}
	defer rc.Close()
	head := make([]byte, 16)
	n, _ := io.ReadFull(rc, head)
	return isRasterImage(head[:n])
}

// healBookPoster rewrites, on an unchanged file, a book poster an older
// scan saved from an SVG cover (raw SVG under {id}-poster.jpg, which
// shows as a broken image): the EPUB is read again for the raster its
// cover embeds. Same key, so the item's poster_path is unchanged.
func (s *Scanner) healBookPoster(ctx context.Context, libraryType string, item *media.Item, path string) {
	if (libraryType != "book" && libraryType != "manga") || item == nil || item.Type != "book" || !isEPUB(path) {
		return
	}
	posterFile := filepath.Join(filepath.Dir(path), item.ID.String()+"-poster.jpg")
	if !s.posterExists(ctx, posterFile) || s.posterIsRaster(ctx, posterFile) {
		return
	}
	imgBytes, ok := s.readBookCover(ctx, path)
	if !ok {
		return
	}
	img, err := decodeImageBytes(imgBytes)
	if err != nil {
		return
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 90}); err != nil {
		return
	}
	if err := s.writePoster(ctx, posterFile, buf.Bytes()); err != nil {
		s.logger.WarnContext(ctx, "failed to rewrite book cover", "book_id", item.ID, "err", err)
		return
	}
	s.logger.InfoContext(ctx, "book cover rewritten from the EPUB's embedded image", "book_id", item.ID)
}

// healPageCount counts the pages of a book that has none, for a file that the scan is
// otherwise skipping. Up to v3.2.1, one that was half copied when it was first read
// never got its page count, nor its cover. A file that can't be read is tried once per
// process.
func (s *Scanner) healPageCount(ctx context.Context, book *media.Item, file *media.File, path string, roots []string) {
	if book.Type != "book" || !isBookFile(path) || book.DurationMS != nil && *book.DurationMS > 0 {
		return
	}
	if _, seen := s.pagesCounted.LoadOrStore(file.ID, struct{}{}); seen {
		return
	}
	if pages := countBookPages(path); pages > 0 {
		s.setPageCount(ctx, book, path, int64(pages))
		s.extractBookCover(ctx, book, path, roots)
	}
}

// healBookStreams drops what ffprobe has said about a book. Up to v3.2.1 a scan asked it
// about books too. An uncompressed comic was a video then ("mjpeg", with the size of a
// page), and counted as one in the statistics.
func (s *Scanner) healBookStreams(ctx context.Context, file *media.File, path string) {
	if !isBookFile(path) {
		return
	}
	probed, known := snapshotProbed(ctx, path, file.ID)
	if !known {
		probed = file.VideoCodec != nil || file.AudioCodec != nil || file.ResolutionW != nil
	}
	if !probed {
		return
	}
	if err := s.media.ClearFileStreams(ctx, file); err != nil {
		s.logger.WarnContext(ctx, "clear the streams of a book failed", "path", path, "file_id", file.ID, "err", err)
	}
}

// healUnchangedBook gives an EPUB scanned before the scanner read OPF
// metadata its title, author and description, in place, on an unchanged
// file: the item keeps its id, so reading progress and history stay.
// Only a row still carrying the filename title is touched (anything
// else was named by enrichment or an admin), and locked fields stay
// locked (UpdateMediaItemMetadata's guards). Once healed the title no
// longer matches the filename, so the file is read once.
func (s *Scanner) healUnchangedBook(ctx context.Context, libraryType string, item *media.Item, path string) {
	if (libraryType != "book" && libraryType != "manga") || item == nil || item.Type != "book" || !isEPUB(path) {
		return
	}
	if item.Title != parseBookTitle(path) {
		return
	}
	m, ok := readEpubMetadata(path)
	if !ok || (m.Title == "" || m.Title == item.Title) && m.Author == "" {
		return
	}
	p := media.UpdateItemMetadataParams{
		ID:                    item.ID,
		Title:                 item.Title,
		SortTitle:             item.SortTitle,
		OriginalTitle:         item.OriginalTitle,
		Year:                  item.Year,
		Summary:               item.Summary,
		Tagline:               item.Tagline,
		Rating:                item.Rating,
		AudienceRating:        item.AudienceRating,
		ContentRating:         item.ContentRating,
		DurationMS:            item.DurationMS,
		Genres:                item.Genres,
		Tags:                  item.Tags,
		OriginallyAvailableAt: item.OriginallyAvailableAt,
	}
	if m.Title != "" {
		p.Title = m.Title
		p.SortTitle = sortTitle(m.Title)
	}
	if m.Author != "" && (item.OriginalTitle == nil || *item.OriginalTitle == "") {
		p.OriginalTitle = &m.Author
	}
	if m.Description != "" && (item.Summary == nil || *item.Summary == "") {
		p.Summary = &m.Description
	}
	updated, err := s.media.UpdateItemMetadata(ctx, p)
	if err != nil {
		s.logger.WarnContext(ctx, "book metadata from the EPUB failed", "item_id", item.ID, "err", err)
		return
	}
	*item = *updated
	s.logger.InfoContext(ctx, "book named from its EPUB metadata", "item_id", item.ID, "title", item.Title)
}

// bookTitle is the title of a comic by its file. If that has nothing but a number
// for a name, the folder says what it is the number of: "Batman/01.cbz" is
// "Batman 01", and "One Piece/Volume 2/Chapter 12.cbz" "One Piece Volume 2
// Chapter 12".
func bookTitle(path string, roots []string) string {
	title := parseBookTitle(path)
	name := title
	for dir := filepath.Dir(path); isNumberOnly(name) && !isLibraryRoot(dir, roots) && dir != filepath.Dir(dir); dir = filepath.Dir(dir) {
		name = strings.Join(strings.Fields(strings.ReplaceAll(filepath.Base(dir), "_", " ")), " ")
		title = name + " " + title
	}
	return title
}

// isNumberOnly reports whether a comic's name only says which one of a series it
// is: "01", "Vol. 3", "v01c005", "Annual 2011", "第12話".
func isNumberOnly(name string) bool {
	words := strings.FieldsFunc(strings.ToLower(name), func(r rune) bool { return !unicode.IsLetter(r) })
	for _, word := range words {
		switch word {
		case "v", "vol", "volume", "c", "ch", "chap", "chapter", "issue", "no", "nr", "of", "book", "bk", "part", "pt",
			"annual", "special", "extra", "omake", "prologue", "epilogue",
			"第", "巻", "話", "回", "卷", "话", "集", "제", "권", "화":
		default:
			return false
		}
	}
	return len(words) > 0 || strings.ContainsFunc(name, unicode.IsDigit)
}

// nameNumberedBook gives a comic that an older scanner has called "01", like its
// file, its folder's name too (bookTitle). It reports whether the file has to be
// read again: another item has that name already, and the file belongs there.
func (s *Scanner) nameNumberedBook(ctx context.Context, item *media.Item, path string, roots []string) (again bool) {
	if item.Type != "book" || isEPUB(path) || item.Title != parseBookTitle(path) || slices.Contains(item.LockedFields, "title") {
		return false
	}
	title := bookTitle(path, roots)
	if title == item.Title || !s.canName(ctx, item.ID, path, func(path string) string { return bookTitle(path, roots) }) {
		return false
	}
	err := s.media.UpdateItemTitle(ctx, item.ID, title, sortTitle(title))
	if errors.Is(err, media.ErrConflict) {
		return true
	}
	if err != nil {
		s.logger.WarnContext(ctx, "name comic failed", "item_id", item.ID, "title", title, "err", err)
		return false
	}
	item.Title = title
	return false
}

// parseBookTitle returns a clean title from a book file path. Strips
// the extension and normalises common separators. Doesn't try to
// extract series/issue numbers — that hierarchy work is a follow-up
// alongside the audiobook author/series story.
func parseBookTitle(path string) string {
	stem := strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	stem = strings.ReplaceAll(stem, "_", " ")
	stem = strings.ReplaceAll(stem, ".", " ")
	return strings.TrimSpace(stem)
}
