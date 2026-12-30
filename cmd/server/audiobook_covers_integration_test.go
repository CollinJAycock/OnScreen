//go:build integration

// Somebody puts a new cover into the folder of an audiobook, or into its files, against a real
// Postgres, through the production adapters, media service and scanner: the book takes it over, and
// so does its author, who has the same one. What an admin has chosen stays.
//
// Run with: go test -tags "dev integration" ./cmd/server/ -run Integration_AudiobookCovers
package main

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
)

// bookFixture is a library with a book, "Emma", whose files are in one or more folders. The one
// beside them has a picture from the start: a scan would look for one online otherwise.
type bookFixture struct {
	*missingFixture
	files        []string
	book, author uuid.UUID
	seen         [2]time.Time // when the two last changed
}

func newBookFixture(t *testing.T, colour string, files ...string) *bookFixture {
	f := &bookFixture{missingFixture: newMissingFixture(t, "audiobook")}
	f.sc = f.newScanner(nil, oneByOne{})
	for _, name := range files {
		f.besides(filepath.ToSlash(filepath.Dir(name))+"/cover.jpg", colour)
		f.files = append(f.files, f.putPictured(name, ""))
	}
	f.scan()
	above := f.above(f.row(f.files[0]).MediaItemID)
	f.book, f.author = above[0], above[len(above)-1]
	f.changed()
	return f
}

// changed tells whether the book and its author have changed since it was last asked: clients load
// their covers again then.
func (f *bookFixture) changed() (changed [2]bool) {
	f.t.Helper()
	for i, item := range []uuid.UUID{f.book, f.author} {
		var at time.Time
		f.one(&at, `SELECT updated_at FROM media_items WHERE id = $1`, item)
		changed[i], f.seen[i] = at.After(f.seen[i]), at
	}
	return changed
}

// want checks the covers of the book and its author, and whether both have just changed.
func (f *bookFixture) want(when, cover string, changed bool) {
	f.t.Helper()
	if book, author := f.shown(f.book), f.shown(f.author); book != cover || author != cover {
		f.t.Errorf("%s, the book has %s and the author %s, want %s", when, book, author, cover)
	}
	if got := f.changed(); got != [2]bool{changed, changed} {
		f.t.Errorf("%s, the book and the author have changed: %v, want %v for both", when, got, changed)
	}
}

func TestIntegration_AudiobookCovers(t *testing.T) {
	for _, series := range []string{"", "Novels/"} {
		t.Run(series, func(t *testing.T) {
			dir := "Jane Austen/" + series + "Emma"
			f := newBookFixture(t, "red", dir+"/01 Volume One", dir+"/02 Volume Two")
			f.want("at first", "red", false)
			f.scan()
			f.want("scanned again", "red", false)

			f.besides(dir+"/cover.jpg", "blue")
			f.scan()
			f.want("with another one beside the files", "blue", true)
			for _, name := range []string{"/01 Volume One", "/02 Volume Two"} {
				f.putPictured(dir+name, "red")
			}
			f.scan()
			f.want("with one in the files", "blue", false)
			if err := os.Remove(filepath.Join(f.root, filepath.FromSlash(dir), "cover.jpg")); err != nil {
				t.Fatal(err)
			}
			f.scanFolder(f.files[0])
			f.want("without the one beside them", "red", true)
			f.putPictured(dir+"/01 Volume One", "green")
			f.scan()
			f.want("with another one in the first file", "red", false)
			f.putPictured(dir+"/02 Volume Two", "green")
			f.scan()
			f.want("with another one in all files", "green", true)

			writeOld(t, f.posterFile(f.book), plate(t, "green", 90)) // as an older version has stored it
			f.reprobe()
			f.want("from an older version", "green", false)
			f.besides(dir+"/cover.jpg", "red")
			f.scan()
			f.want("from an older version, with another one beside the files", "red", true)

			f.choose(f.book)
			f.changed()
			f.besides(dir+"/cover.jpg", "blue")
			f.scan()
			f.reprobe()
			f.want("chosen", "chosen", false)
		})
	}
}

// "Emma vol 1" and "Emma vol 2" are one book. Its cover lies in one of the folders, and goes along
// when its files are moved to another one.
func TestIntegration_AudiobookCovers_Folders(t *testing.T) {
	for _, chosen := range []bool{false, true} {
		t.Run(fmt.Sprintf("chosen=%v", chosen), func(t *testing.T) {
			f := newBookFixture(t, "red", "Jane Austen/Emma vol 1/01 Volume One", "Jane Austen/Emma vol 2/02 Volume Two")
			cover := "red"
			if chosen {
				cover = "chosen"
				f.choose(f.book)
				f.changed()
			}
			at := f.posterFile(f.book)
			f.besides("Jane Austen/Emma vol 2/cover.jpg", "blue")
			f.scan()
			f.reprobe()
			f.want("with another one in the second folder", cover, false)
			for i, file := range f.files {
				to := filepath.Join(f.root, "Jane Austen", "Emma", filepath.Base(file))
				f.move(file, to)
				f.files[i] = to
			}
			f.scan()
			f.want("moved", cover, true)
			if now := f.posterFile(f.book); now == at || filepath.Dir(now) != filepath.Dir(f.files[0]) {
				t.Errorf("the cover lies in %s, and was in %s", now, at)
			}
			if _, err := os.Stat(at); err == nil {
				t.Error("the old one is still there")
			}
			if got := f.above(f.row(f.files[1]).MediaItemID)[0]; got != f.book {
				t.Errorf("the second file is on another book")
			}
		})
	}
}
