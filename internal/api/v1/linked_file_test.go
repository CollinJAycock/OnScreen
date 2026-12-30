package v1

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/domain/media"
	"github.com/onscreen/onscreen/internal/scanner"
)

const secretBody = "SECRET_KEY=hunter2\n"

// scannedAs fills in the size and content hash the scan records for the file
// at path (media_files.file_size and file_hash), as if it had just probed it.
func scannedAs(t *testing.T, file *media.File, path string) {
	t.Helper()
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	sum, err := scanner.HashReader(context.Background(), f, fi.Size())
	if err != nil {
		t.Fatal(err)
	}
	file.FileSize, file.FileHash = fi.Size(), &sum
}

// linkedFileHandler serves file (at a symlink to a regular file holding
// secretBody) as an item of itemType. With vouched, the row records the
// target's size and hash, as a scan that probed it would have.
func linkedFileHandler(t *testing.T, itemType string, file media.File, vouched bool) (*ItemHandler, string) {
	t.Helper()
	return linkTo(t, []byte(secretBody), itemType, file, nil, vouched)
}

// linkTo is linkedFileHandler for a link that leads to a file with this content.
// itemPages is the page count of the library entry.
func linkTo(t *testing.T, content []byte, itemType string, file media.File, itemPages *int64, vouched bool) (*ItemHandler, string) {
	t.Helper()
	dir := t.TempDir()
	target := filepath.Join(t.TempDir(), ".env")
	if err := os.WriteFile(target, content, 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "X (2024).mkv")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if vouched {
		scannedAs(t, &file, target)
	}
	file.ID, file.Status, file.FilePath, file.MediaItemID = uuid.New(), "active", link, uuid.New()
	ms := &mockItemMedia{
		file: &file,
		item: &media.Item{ID: file.MediaItemID, LibraryID: uuid.New(), Type: itemType, Title: "X", DurationMS: itemPages},
	}
	return newItemHandler(ms), link
}

func serveLinked(h *ItemHandler, download bool) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	req := withItemParam(httptest.NewRequest(http.MethodGet, "/", nil), "id", uuid.New().String())
	if download {
		h.DownloadFile(rec, req)
	} else {
		h.StreamFile(rec, req)
	}
	return rec
}

// B2: anyone who can create a link in a library folder could point
// Movies/X (2024)/X (2024).mkv at the server's .env or TLS key. ffprobe fails
// on it, the scanner still indexes it with minimal metadata, and
// /media/stream and /media/download then served the raw file to every account
// with that library. A file reached through a link is now served only when
// the scan found media in it.
func TestStreamFile_RefusesLinkWithNoProbedMedia(t *testing.T) {
	for _, download := range []bool{false, true} {
		h, _ := linkedFileHandler(t, "movie", media.File{}, true)
		rec := serveLinked(h, download)
		if rec.Code != http.StatusNotFound {
			t.Errorf("download=%v: status %d body %q, want 404", download, rec.Code, rec.Body.String())
		}
	}
}

func TestStreamFile_ServesLinkWithProbedMedia(t *testing.T) {
	codec := "h264"
	for name, tc := range map[string]struct {
		itemType string
		file     media.File
	}{
		"probed video (debrid / rclone link)": {"movie", media.File{VideoCodec: &codec}},
		"probed audio":                        {"track", media.File{AudioCodec: &codec}},
	} {
		h, _ := linkedFileHandler(t, tc.itemType, tc.file, true)
		for _, download := range []bool{false, true} {
			rec := serveLinked(h, download)
			if rec.Code != http.StatusOK || rec.Body.String() != secretBody {
				t.Errorf("%s, download=%v: status %d body %q, want 200 and the file", name, download, rec.Code, rec.Body.String())
			}
		}
	}
}

// PR3 review: the probe data vouches for the file it was read from, not for
// the path. Scan a real film at X.mkv, then replace X.mkv with a link to the
// server's .env: the row still records h264, so the probe check alone served
// the .env until a rescan re-probed the path (never, on a network mount with
// no change events and a same-size, older target). The file behind a link
// must have the size and content hash the scan recorded with the probe.
func TestStreamFile_RefusesLinkSwappedInAfterScan(t *testing.T) {
	for _, sameSize := range []bool{false, true} {
		dir := t.TempDir()
		path := filepath.Join(dir, "X (2024).mkv")
		film := "\x1aE\xdf\xa3 a real matroska film, probed by the scan"
		secret := secretBody
		if sameSize {
			secret += strings.Repeat("#", len(film)-len(secret))
		}
		if err := os.WriteFile(path, []byte(film), 0o644); err != nil {
			t.Fatal(err)
		}
		codec := "h264"
		file := media.File{ID: uuid.New(), Status: "active", FilePath: path, MediaItemID: uuid.New(), VideoCodec: &codec}
		scannedAs(t, &file, path)

		// The scanned film is replaced by a link to the server's secret.
		target := filepath.Join(t.TempDir(), ".env")
		if err := os.WriteFile(target, []byte(secret), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, path); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}

		h := newItemHandler(&mockItemMedia{
			file: &file,
			item: &media.Item{ID: file.MediaItemID, LibraryID: uuid.New(), Type: "movie", Title: "X"},
		})
		for _, download := range []bool{false, true} {
			rec := serveLinked(h, download)
			if rec.Code != http.StatusNotFound || strings.Contains(rec.Body.String(), "SECRET_KEY") {
				t.Errorf("same size=%v, download=%v: status %d body %q, want 404", sameSize, download, rec.Code, rec.Body.String())
			}
		}
	}
}

// A link the stream route has already checked and served is checked again
// when the file behind it changes: re-pointed at another file of the same
// size, it is refused, and pointed back, served again.
func TestStreamFile_RefusesLinkRepointedAfterVerification(t *testing.T) {
	codec := "h264"
	h, link := linkedFileHandler(t, "movie", media.File{VideoCodec: &codec}, true)
	if rec := serveLinked(h, false); rec.Code != http.StatusOK {
		t.Fatalf("vouched link: status %d, want 200", rec.Code)
	}
	original, err := os.Readlink(link)
	if err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(t.TempDir(), "tls.key")
	if err := os.WriteFile(other, []byte(strings.Repeat("K", len(secretBody))), 0o600); err != nil {
		t.Fatal(err)
	}
	// Same mtime too: only the file's identity tells them apart.
	if fi, err := os.Stat(original); err == nil {
		_ = os.Chtimes(other, fi.ModTime(), fi.ModTime())
	}
	repoint := func(to string) {
		t.Helper()
		if err := os.Remove(link); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(to, link); err != nil {
			t.Fatal(err)
		}
	}
	repoint(other)
	for _, download := range []bool{false, true} {
		if rec := serveLinked(h, download); rec.Code != http.StatusNotFound {
			t.Errorf("re-pointed link, download=%v: status %d body %q, want 404", download, rec.Code, rec.Body.String())
		}
	}
	repoint(original)
	if rec := serveLinked(h, false); rec.Code != http.StatusOK {
		t.Errorf("link pointed back: status %d, want 200", rec.Code)
	}
}

// A probed linked file whose row has no content hash (the scan's hash read
// failed) can't be vouched for and is refused until a rescan records one.
func TestStreamFile_RefusesLinkWithNoRecordedHash(t *testing.T) {
	codec := "h264"
	h, _ := linkedFileHandler(t, "movie", media.File{VideoCodec: &codec}, false)
	if rec := serveLinked(h, false); rec.Code != http.StatusNotFound {
		t.Errorf("status %d, want 404", rec.Code)
	}
}

// rescanMedia is the scanner's media service for a library of one film it
// already knows: ms's file, which the stream route serves.
type rescanMedia struct {
	scanner.MediaService // nil: whatever a rescan of a known film shouldn't need
	ms                   *mockItemMedia
}

func (m rescanMedia) ListFileScanSnapshots(context.Context, uuid.UUID) ([]media.FileScanSnapshot, error) {
	f := m.ms.file
	return []media.FileScanSnapshot{{ID: f.ID, MediaItemID: f.MediaItemID, FilePath: f.FilePath, FileSize: f.FileSize,
		FileHash: f.FileHash, Status: f.Status, ScannedAt: f.ScannedAt, DurationMS: f.DurationMS, Probed: true}}, nil
}
func (m rescanMedia) ListActiveFileRefs(context.Context, uuid.UUID) ([]media.FileRef, error) {
	return []media.FileRef{{ID: m.ms.file.ID, MediaItemID: m.ms.file.MediaItemID, FilePath: m.ms.file.FilePath}}, nil
}
func (m rescanMedia) GetItem(ctx context.Context, id uuid.UUID) (*media.Item, error) {
	return m.ms.GetItem(ctx, id)
}
func (m rescanMedia) SetFileSize(_ context.Context, _ uuid.UUID, size int64) error {
	m.ms.file.FileSize = size
	return nil
}
func (rescanMedia) LoadRemembered(context.Context, uuid.UUID) error { return nil }
func (rescanMedia) ListItemsWithSeveralFiles(context.Context, uuid.UUID) ([]media.ItemFiles, error) {
	return nil, nil
}
func (rescanMedia) MarkFileActive(context.Context, uuid.UUID) error { return nil }
func (rescanMedia) RecheckFile(context.Context, uuid.UUID) error    { return nil }
func (rescanMedia) GetEnrichAttemptedAt(context.Context, uuid.UUID) (*time.Time, error) {
	now := time.Now()
	return &now, nil
}
func (rescanMedia) PromoteExpiredMissing(context.Context, uuid.UUID, time.Duration) (int, error) {
	return 0, nil
}
func (rescanMedia) CleanupEmptyItems(context.Context, uuid.UUID) error { return nil }
func (rescanMedia) PicturesReplaced(context.Context, uuid.UUID, []media.ReplacedPicture) (int64, error) {
	return 0, nil
}
func (rescanMedia) DedupeTopLevelItems(context.Context, string, *uuid.UUID) (media.DedupeResult, error) {
	return media.DedupeResult{}, nil
}
func (rescanMedia) ScanFileConcurrency() int    { return 1 }
func (rescanMedia) ScanLibraryConcurrency() int { return 1 }

// Up to v3.2.1 a rescan stored the hash and streams of a file replaced behind
// its link, but not its size, so the link was refused for good. The next scan
// puts such a row right, and the film plays again.
func TestStreamFile_LinkWithStaleSizePlaysAfterRescan(t *testing.T) {
	codec, durationMS := "h264", int64(90*60*1000)
	h, link := linkedFileHandler(t, "movie", media.File{VideoCodec: &codec, DurationMS: &durationMS}, true)
	ms := h.media.(*mockItemMedia)
	ms.file.FileSize += 1000 // the size of the file it replaced
	ms.file.ScannedAt = time.Now().Add(time.Second)
	for _, download := range []bool{false, true} {
		if rec := serveLinked(h, download); rec.Code != http.StatusNotFound {
			t.Errorf("before the rescan, download=%v: status %d, want 404", download, rec.Code)
		}
	}

	sc := rescanMedia{ms: ms}
	if _, err := scanner.New(sc, nil, sc, slog.Default()).
		ScanLibrary(context.Background(), ms.item.LibraryID, "movie", []string{filepath.Dir(link)}); err != nil {
		t.Fatal(err)
	}
	for _, download := range []bool{false, true} {
		if rec := serveLinked(h, download); rec.Code != http.StatusOK || rec.Body.String() != secretBody {
			t.Errorf("after the rescan, download=%v: status %d body %q, want 200 and the file", download, rec.Code, rec.Body.String())
		}
	}
}

// A regular (non-link) file is served exactly as before, probed or not: a
// transient probe failure must not stop direct play of real library files.
func TestStreamFile_RegularUnprobedFileStillServed(t *testing.T) {
	p := filepath.Join(t.TempDir(), "movie.mkv")
	if err := os.WriteFile(p, []byte("bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	ms := &mockItemMedia{
		file: &media.File{ID: uuid.New(), Status: "active", FilePath: p, MediaItemID: uuid.New()},
		item: &media.Item{ID: uuid.New(), LibraryID: uuid.New(), Type: "movie", Title: "T"},
	}
	if rec := serveLinked(newItemHandler(ms), false); rec.Code != http.StatusOK {
		t.Errorf("status %d, want 200", rec.Code)
	}
}

// A link to a directory (or device, FIFO) is refused by the store itself.
func TestStreamFile_RefusesLinkToNonRegularFile(t *testing.T) {
	codec := "h264"
	link := filepath.Join(t.TempDir(), "X (2024).mkv")
	if err := os.Symlink(t.TempDir(), link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	ms := &mockItemMedia{
		file: &media.File{ID: uuid.New(), Status: "active", FilePath: link, MediaItemID: uuid.New(), VideoCodec: &codec},
		item: &media.Item{ID: uuid.New(), LibraryID: uuid.New(), Type: "movie", Title: "T"},
	}
	if rec := serveLinked(newItemHandler(ms), false); rec.Code != http.StatusNotFound {
		t.Errorf("status %d, want 404", rec.Code)
	}
}

// The verdict cache keys on the file's identity: a different file, or the
// same one with a new size or mtime, is not answered from it.
func TestLinkVerdictCache(t *testing.T) {
	dir := t.TempDir()
	a := filepath.Join(dir, "a")
	b := filepath.Join(dir, "b")
	for _, p := range []string{a, b} {
		if err := os.WriteFile(p, []byte("same"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	stat := func(p string) os.FileInfo {
		fi, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		return fi
	}
	c := &linkVerdictCache{m: map[uuid.UUID]linkVerdict{}}
	id := uuid.New()
	c.store(id, "h1", stat(a), "a reason")
	if reason, known := c.lookup(id, "h1", stat(a)); !known || reason != "a reason" {
		t.Fatalf("same file: reason=%q known=%v", reason, known)
	}
	if _, known := c.lookup(id, "h2", stat(a)); known {
		t.Error("a new file_hash was answered from the cache")
	}
	if _, known := c.lookup(id, "h1", stat(b)); known {
		t.Error("another file was answered from the cache")
	}
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(a, later, later); err != nil {
		t.Fatal(err)
	}
	if _, known := c.lookup(id, "h1", stat(a)); known {
		t.Error("a file with a new mtime was answered from the cache")
	}
}
