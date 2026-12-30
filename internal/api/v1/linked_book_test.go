package v1

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/domain/media"
	"github.com/onscreen/onscreen/internal/scanner"
)

// archive is a ZIP file with these files: "name", or "name=content".
func archive(t *testing.T, files ...string) []byte {
	t.Helper()
	var buf bytes.Buffer
	z := zip.NewWriter(&buf)
	for _, file := range files {
		name, content, _ := strings.Cut(file, "=")
		w, err := z.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(w, content); err != nil {
			t.Fatal(err)
		}
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// rarComic is a RAR archive with one file: 001.jpg, which has "a page" in it.
func rarComic(t *testing.T) []byte {
	t.Helper()
	b, err := base64.StdEncoding.DecodeString("UmFyIRoHAM+QcwAADQAAAAAAAADx0XQAgCcABgAAAAYAAAAAZDvlhgAAIVoUMAcAIAAAADAwMS5qcGdhIHBhZ2UEsHsAAAcA")
	if err != nil {
		t.Fatal(err)
	}
	return b
}

const (
	epubContainer = `META-INF/container.xml=<container><rootfiles><rootfile full-path="book.opf"/></rootfiles></container>`
	epubChapters  = `book.opf=<package><spine><itemref idref="one"/></spine></package>`
	epubEmpty     = `book.opf=<package><spine></spine></package>`
)

type linkedBook struct {
	name    string
	content []byte
	served  bool
}

// linkedBooks are files that a link in a book library can lead to.
func linkedBooks(t *testing.T) []linkedBook {
	return []linkedBook{
		{"the server's .env", []byte(secretBody), false},
		{"an empty file", nil, false},
		{"an archive without a page", archive(t, "backup/config.yaml=secret"), false},
		{"an EPUB without a chapter", archive(t, epubContainer, epubEmpty), false},
		{"half of a comic", archive(t, "001.jpg=page", "002.jpg=page")[:60], false},
		{"a comic", archive(t, "ComicInfo.xml", "001.jpg=page"), true},
		{"a comic in a RAR archive", rarComic(t), true},
		{"an EPUB", archive(t, epubContainer, epubChapters), true},
	}
}

// Somebody who can write to a library folder puts a link beside a comic, with its name:
// Comic.cbr, which leads to the server's .env. The scan files it as another version of the
// comic. The entry has a page count, that of the real one, and up to v3.2.1 that was
// enough: every account with that library could read the file.
//
// Now the file itself has to be a comic or an EPUB. A linked one is served as before, also if
// the entry has no page count.
func TestStreamFile_LinkedBook(t *testing.T) {
	pages := int64(12)
	for _, tc := range linkedBooks(t) {
		for _, itemPages := range []*int64{&pages, nil} {
			h, _ := linkTo(t, tc.content, "book", media.File{}, itemPages, true)
			for _, download := range []bool{false, true, false} { // the last answer is remembered
				rec := serveLinked(h, download)
				if want := map[bool]int{true: http.StatusOK, false: http.StatusNotFound}[tc.served]; rec.Code != want {
					t.Errorf("%s, download=%v: status %d, want %d", tc.name, download, rec.Code, want)
				}
				if tc.served != bytes.Equal(rec.Body.Bytes(), tc.content) {
					t.Errorf("%s, download=%v: the answer is %q", tc.name, download, rec.Body.String())
				}
			}
		}
	}
}

// The same for the check alone, where no links can be made.
func TestLinkedFileCheck_Book(t *testing.T) {
	pages := int64(12)
	for _, tc := range linkedBooks(t) {
		path := filepath.Join(t.TempDir(), "Comic.cbr")
		if err := os.WriteFile(path, tc.content, 0o600); err != nil {
			t.Fatal(err)
		}
		file := media.File{ID: uuid.New(), FilePath: path}
		scannedAs(t, &file, path)
		check := linkedFileCheck(slog.New(slog.DiscardHandler), &file, &media.Item{Type: "book", DurationMS: &pages})
		for range 2 {
			f, err := os.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			info, err := f.Stat()
			if err != nil {
				t.Fatal(err)
			}
			if err := check(context.Background(), f, info); (err == nil) != tc.served {
				t.Errorf("%s: %v, want it served: %v", tc.name, err, tc.served)
			}
			_ = f.Close()
		}
	}

	// It is for books. Anything else needs a probe, whatever is in the file.
	content := archive(t, "001.jpg=page")
	path := filepath.Join(t.TempDir(), "Film (2020).mkv")
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatal(err)
	}
	file := media.File{ID: uuid.New(), FilePath: path}
	scannedAs(t, &file, path)
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range []*media.Item{nil, {Type: "movie", DurationMS: &pages}} {
		if err := linkedFileCheck(slog.New(slog.DiscardHandler), &file, item)(context.Background(), bytes.NewReader(content), info); err == nil {
			t.Errorf("a file without a probe is served for %+v", item)
		}
	}
}

// A linked comic that the scan has found with another content isn't served either: the check
// for a comic comes on top.
func TestStreamFile_LinkedBookSwapped(t *testing.T) {
	h, link := linkTo(t, archive(t, "001.jpg=page"), "book", media.File{}, nil, true)
	other := filepath.Join(t.TempDir(), "other.cbz")
	if err := os.WriteFile(other, archive(t, "001.jpg=egap"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(other, link); err != nil {
		t.Fatal(err)
	}
	if rec := serveLinked(h, true); rec.Code != http.StatusNotFound {
		t.Errorf("status %d, want 404", rec.Code)
	}
}

// badDisk is a file whose second part can't be read.
type badDisk struct {
	*bytes.Reader
	broken *bool
}

func (b badDisk) ReadAt(p []byte, off int64) (int, error) {
	if *b.broken {
		return 0, errors.New("input/output error")
	}
	return b.Reader.ReadAt(p, off)
}

// A drive that fails for a moment says nothing about the file. It isn't remembered.
func TestLinkedFileCheck_ReadError(t *testing.T) {
	content := archive(t, "001.jpg=page")
	path := filepath.Join(t.TempDir(), "Comic.cbz")
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatal(err)
	}
	file := media.File{ID: uuid.New(), FilePath: path}
	scannedAs(t, &file, path)
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	broken := true
	check := linkedFileCheck(slog.New(slog.DiscardHandler), &file, &media.Item{Type: "book"})
	ask := func() error { return check(context.Background(), badDisk{bytes.NewReader(content), &broken}, info) }
	if err := ask(); err == nil {
		t.Error("a file that can't be read passes for a comic")
	}
	broken = false
	if err := ask(); err != nil {
		t.Errorf("once it can be read: %v", err)
	}
	broken = true
	if err := ask(); err != nil {
		t.Errorf("the answer isn't remembered: %v", err)
	}
	if ok, err := hasPages(io.NewSectionReader(bytes.NewReader(content), 0, int64(len(content))), int64(len(content))); !ok || err != nil {
		t.Errorf("a comic: %v, %v", ok, err)
	}
	if _, err := scanner.HashReader(context.Background(), badDisk{bytes.NewReader(content), &broken}, int64(len(content))); err != nil {
		t.Errorf("the test wants the hash to work: %v", err)
	}
}

// The reader shows the comic of an entry, whatever else is filed there.
func TestBookPage(t *testing.T) {
	dir := t.TempDir()
	put := func(name string, content []byte) media.File {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, content, 0o600); err != nil {
			t.Fatal(err)
		}
		return media.File{ID: uuid.New(), FilePath: path, Status: "active"}
	}
	comic := put("comic.cbz", archive(t, "ComicInfo.xml", "002.jpg=second", "001.jpg=first"))
	rar := put("comic.cbr", rarComic(t))
	secret, notRAR := put("secret.cbz", []byte(secretBody)), put("secret.cbr", []byte(secretBody))
	epub := put("book.epub", archive(t, epubContainer, epubChapters, "cover.jpg=cover"))
	empty := put("empty.cbz", archive(t, "config.yaml=secret"))
	longer := put("longer.cbz", archive(t, "001.jpg=1", "002.jpg=2", "003.jpg=3"))
	gone := media.File{ID: uuid.New(), FilePath: filepath.Join(dir, "gone.cbz")}
	for _, tc := range []struct {
		name  string
		files []media.File
		page  string
		want  string // "" for a 404
	}{
		{"a comic", []media.File{comic}, "1", "first"},
		{"a comic in a RAR archive", []media.File{rar}, "1", "a page"},
		{"a planted link comes first", []media.File{secret, notRAR, comic}, "2", "second"},
		{"an EPUB comes first", []media.File{epub, comic}, "1", "first"},
		{"an archive without a page comes first", []media.File{empty, rar}, "1", "a page"},
		{"a file that is gone comes first", []media.File{gone, comic}, "1", "first"},
		{"only a planted link", []media.File{secret}, "1", ""},
		{"only an EPUB", []media.File{epub}, "1", ""},
		{"no file", nil, "1", ""},
		{"a page that only another edition has", []media.File{comic, longer}, "3", ""},
	} {
		h := NewBookHandler(&mockItemMedia{item: &media.Item{ID: uuid.New(), Type: "book"}, files: tc.files}, slog.New(slog.DiscardHandler)).
			WithLibraryAccess(allowAllLibraries{})
		rec := httptest.NewRecorder()
		h.Page(rec, withViewer(withChiParams(httptest.NewRequest(http.MethodGet, "/", nil), "id", uuid.NewString(), "n", tc.page)))
		if tc.want == "" {
			if rec.Code != http.StatusNotFound || strings.Contains(rec.Body.String(), "SECRET") {
				t.Errorf("%s: %d %q, want 404", tc.name, rec.Code, rec.Body.String())
			}
		} else if rec.Code != http.StatusOK || rec.Body.String() != tc.want {
			t.Errorf("%s: %d %q, want %q", tc.name, rec.Code, rec.Body.String(), tc.want)
		}
	}
}
