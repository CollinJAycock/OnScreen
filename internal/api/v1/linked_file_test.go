package v1

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/domain/media"
)

// linkedFileHandler serves file (at a symlink to a regular file holding
// "SECRET_KEY=...") as an item of itemType.
func linkedFileHandler(t *testing.T, itemType string, file media.File, itemPages *int64) (*ItemHandler, string) {
	t.Helper()
	dir := t.TempDir()
	target := filepath.Join(t.TempDir(), ".env")
	if err := os.WriteFile(target, []byte("SECRET_KEY=hunter2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "X (2024).mkv")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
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
		h, _ := linkedFileHandler(t, "movie", media.File{}, nil)
		rec := serveLinked(h, download)
		if rec.Code != http.StatusNotFound {
			t.Errorf("download=%v: status %d body %q, want 404", download, rec.Code, rec.Body.String())
		}
	}
}

func TestStreamFile_ServesLinkWithProbedMedia(t *testing.T) {
	codec := "h264"
	pages := int64(12)
	for name, tc := range map[string]struct {
		itemType string
		file     media.File
		pages    *int64
	}{
		"probed video (debrid / rclone link)": {"movie", media.File{VideoCodec: &codec}, nil},
		"probed audio":                        {"track", media.File{AudioCodec: &codec}, nil},
		"book with a page count":              {"book", media.File{}, &pages},
	} {
		h, _ := linkedFileHandler(t, tc.itemType, tc.file, tc.pages)
		if rec := serveLinked(h, false); rec.Code != http.StatusOK {
			t.Errorf("%s: status %d, want 200", name, rec.Code)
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
