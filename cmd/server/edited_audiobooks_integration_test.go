//go:build integration

// An admin has given an audiobook, its author or its series another title, against a real Postgres, through the
// production adapters, media service and scanner. New files in their folders go there. Up to v3.2.1, they got a
// second entry with the folder's name, and a full scan puts the two together.
//
// Run with: go test -tags "dev integration" ./cmd/server/ -run Integration_EditedAudiobooks
package main

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/scanner"
)

func TestIntegration_EditedAudiobooks(t *testing.T) {
	library := newMissingFixture(t, "audiobook")
	emma := []string{"Jane Austen/Emma/01.flac: Volume One", "Jane Austen/Emma/02.flac: Volume Two"}
	saga := []string{"Isaac Asimov/Foundation Saga/Prelude/01.flac: Hari Seldon"}
	edit := func(titles ...string) func(f *shelfFixture) {
		return func(f *shelfFixture) {
			for i := 0; i < len(titles); i += 2 {
				f.edit(titles[i], titles[i+1])
			}
		}
	}
	for _, tc := range []struct {
		name  string
		files []string
		as    func(f *shelfFixture)
		later []string // files that are added then, or "from -> to"
		want  []string
	}{
		{"a chapter of an edited book", emma, edit("Emma", "Our Emma"), []string{"Jane Austen/Emma/03.flac: Volume Three"}, []string{
			"Jane Austen / Our Emma <Emma> / 1 Volume One", "Jane Austen / Our Emma <Emma> / 2 Volume Two", "Jane Austen / Our Emma <Emma> / 3 Volume Three <new>, without the progress"}},
		{"a chapter of a book by an edited author", emma, edit("Jane Austen", "J. A."), []string{"Jane Austen/Emma/03.flac: Volume Three"}, []string{
			"J. A. <Jane Austen> / Emma / 1 Volume One", "J. A. <Jane Austen> / Emma / 2 Volume Two", "J. A. <Jane Austen> / Emma / 3 Volume Three <new>, without the progress"}},
		{"a chapter, and all are edited", emma, edit("Jane Austen", "J. A.", "Emma", "Our Emma"), []string{"Jane Austen/Emma/03.flac: Volume Three"}, []string{
			"J. A. <Jane Austen> / Our Emma <Emma> / 1 Volume One", "J. A. <Jane Austen> / Our Emma <Emma> / 2 Volume Two", "J. A. <Jane Austen> / Our Emma <Emma> / 3 Volume Three <new>, without the progress"}},
		{"a book by an edited author", emma, edit("Jane Austen", "J. A."), []string{"Jane Austen/Persuasion/01.flac: Chapter 1", "Jane Austen/Persuasion/02.flac: Chapter 2"}, []string{
			"J. A. <Jane Austen> / Emma / 1 Volume One", "J. A. <Jane Austen> / Emma / 2 Volume Two",
			"J. A. <Jane Austen> / Persuasion <new> / 1 Chapter 1 <new>, without the progress", "J. A. <Jane Austen> / Persuasion <new> / 2 Chapter 2 <new>, without the progress"}},
		{"a book beside an edited one", emma, edit("Emma", "Our Emma"), []string{"Jane Austen/Persuasion/01.flac: Chapter 1"}, []string{
			"Jane Austen / Our Emma <Emma> / 1 Volume One", "Jane Austen / Our Emma <Emma> / 2 Volume Two", "Jane Austen / Persuasion <new> / 1 Chapter 1 <new>, without the progress"}},
		{"a book with the title of an edited one, by another author", emma, edit("Emma", "Our Emma", "Jane Austen", "J. A."), []string{"Anne Bronte/Emma/01.flac: Eins"}, []string{
			"Anne Bronte <new> / Emma <new> / 1 Eins <new>, without the progress", "J. A. <Jane Austen> / Our Emma <Emma> / 1 Volume One", "J. A. <Jane Austen> / Our Emma <Emma> / 2 Volume Two"}},
		{"a book in an edited series", saga, edit("Foundation Saga", "Foundation (1951)"), []string{"Isaac Asimov/Foundation Saga/Second Foundation/01.flac: The Mule"}, []string{
			"Isaac Asimov / Foundation (1951) <Foundation Saga> / Prelude / 1 Hari Seldon", "Isaac Asimov / Foundation (1951) <Foundation Saga> / Second Foundation <new> / 1 The Mule <new>, without the progress"}},
		{"a chapter in an edited series, by an edited author", saga, edit("Foundation Saga", "Foundation (1951)", "Isaac Asimov", "I. A."), []string{"Isaac Asimov/Foundation Saga/Prelude/02.flac: The Library"}, []string{
			"I. A. <Isaac Asimov> / Foundation (1951) <Foundation Saga> / Prelude / 1 Hari Seldon", "I. A. <Isaac Asimov> / Foundation (1951) <Foundation Saga> / Prelude / 2 The Library <new>, without the progress"}},
		{"a series by an edited author", saga, edit("Isaac Asimov", "I. A."), []string{"Isaac Asimov/Robots/The Naked Sun/01.flac: A Question"}, []string{
			"I. A. <Isaac Asimov> / Foundation Saga / Prelude / 1 Hari Seldon", "I. A. <Isaac Asimov> / Robots <new> / The Naked Sun <new> / 1 A Question <new>, without the progress"}},
		{"a book in one file", []string{"Jane Austen/Emma.flac"}, edit("Jane Austen", "J. A."), []string{"Jane Austen/Persuasion.flac"}, []string{
			"J. A. <Jane Austen> / Emma", "J. A. <Jane Austen> / Persuasion <new>, without the progress"}},
		{"a book in one file, beside an edited one", []string{"Jane Austen/Emma.flac"}, edit("Emma", "Our Emma"), []string{"Jane Austen/Persuasion.flac"}, []string{
			"Jane Austen / Our Emma <Emma>", "Jane Austen / Persuasion <new>, without the progress"}},
		{"at the top of the library", []string{"a.flac: Emma by Jane Austen"}, edit("Jane Austen", "J. A."), []string{"b.flac: Persuasion by Jane Austen", "c.flac: Poems by Anne Bronte"}, []string{
			"Anne Bronte <new> / Poems <new>, without the progress", "J. A. <Jane Austen> / Emma", "J. A. <Jane Austen> / Persuasion <new>, without the progress"}},
		{"at the top of the library, by an author with a folder", emma[:1], edit("Jane Austen", "J. A."), []string{"b.flac: Persuasion by Jane Austen"}, []string{
			"J. A. <Jane Austen> / Emma / 1 Volume One", "J. A. <Jane Austen> / Persuasion <new>, without the progress"}},
		{"a chapter of another book is moved there", append([]string{"Jane Austen/Persuasion/01.flac: Chapter 1", "Jane Austen/Persuasion/03.flac: Chapter 3"}, emma...), edit("Emma", "Our Emma"),
			[]string{"Jane Austen/Persuasion/03.flac -> Jane Austen/Emma/03.flac"}, []string{
				"Jane Austen / Our Emma <Emma> / 1 Volume One", "Jane Austen / Our Emma <Emma> / 2 Volume Two", "Jane Austen / Our Emma <Emma> / 3 Chapter 3", "Jane Austen / Persuasion / 1 Chapter 1"}},
		{"only some chapters of an edited book are moved", emma, edit("Emma", "Our Emma"), []string{"Jane Austen/Emma/02.flac -> Jane Austen/Emma, the End/02.flac"}, []string{
			"Jane Austen / Emma, the End <new> / 2 Volume Two", "Jane Austen / Our Emma <Emma> / 1 Volume One"}},
		{"all files are other ones now", emma, edit("Emma", "Our Emma"), []string{"Jane Austen/Emma/01.flac -> ", "Jane Austen/Emma/02.flac -> ", "Jane Austen/Emma/Emma 1.flac: Volume One", "Jane Austen/Emma/Emma 2.flac: Volume Two"}, []string{
			"Jane Austen / Our Emma <Emma> / 1 Volume One", "Jane Austen / Our Emma <Emma> / 2 Volume Two"}},
		{"by another author than the edited one", emma, edit("Jane Austen", "J. A."), []string{"Austen/Emma/03.flac: Volume Three", "Jane/Persuasion.flac"}, []string{
			"Austen <new> / Emma <new> / 3 Volume Three <new>, without the progress", "J. A. <Jane Austen> / Emma / 1 Volume One", "J. A. <Jane Austen> / Emma / 2 Volume Two",
			"Jane <new> / Persuasion <new>, without the progress"}},
	} {
		for _, way := range []string{"full scan", "full scan by many readers", "scan of the folders", "file by file"} {
			t.Run(tc.name+"/"+way, func(t *testing.T) {
				f := library.newShelf(t, tc.files...)
				tc.as(f)
				if way == "full scan by many readers" {
					f.sc = f.newScanner(nil, manyReaders{})
				}
				var folders []string
				for _, file := range tc.later {
					from, to, moved := strings.Cut(file, " -> ")
					if !moved {
						from, to = "", file
					}
					f.move(from, to)
					if folders = append(folders, to); way == "file by file" {
						f.scanFolders(to)
					}
				}
				if way == "scan of the folders" {
					f.scanFolders(folders...)
				} else if way != "file by file" {
					f.scan()
				}
				if got := f.titles(); way == "file by file" && !slices.Equal(got, bare(tc.want)) {
					t.Errorf("after the scans, the library has\n  %s", strings.Join(got, "\n  "))
				}
				f.scan()
				f.wantBooks("after a full scan", tc.want)
				f.sc = f.newScanner(nil, manyReaders{})
				f.reprobe()
				f.wantBooks("after another one", tc.want)
			})
		}
	}
}

// Up to v3.2.1, new files got second entries. A full scan puts them to the edited ones, with what somebody has heard
// of them. An author who has files of their own beside that stays.
func TestIntegration_EditedAudiobooks_SecondEntries(t *testing.T) {
	library := newMissingFixture(t, "audiobook")
	files := []string{"Jane Austen/Emma/01.flac: Volume One", "Jane Austen/Emma/02.flac: Volume Two", "Jane Austen/Emma/03.flac: Volume Three", "Jane Austen/Persuasion/01.flac: Chapter 1",
		"Jane Austen/Novels/Sanditon/01.flac: The Hill", "Jane Austen/Novels/The Watsons/01.flac: The Ball", "Jane Austen/Letters.flac"}
	for _, tc := range []struct {
		name string
		as   func(f *shelfFixture, second func(kind, title string, parent uuid.UUID, files ...string) uuid.UUID)
		want []string
	}{
		{"a book", func(f *shelfFixture, second func(kind, title string, parent uuid.UUID, files ...string) uuid.UUID) {
			f.edit("Emma", "Our Emma")
			second("audiobook", "Emma", f.idOf("book_author", "Jane Austen"), "Jane Austen/Emma/03.flac")
		}, []string{"Jane Austen / Letters", "Jane Austen / Novels / Sanditon / 1 The Hill", "Jane Austen / Novels / The Watsons / 1 The Ball",
			"Jane Austen / Our Emma <Emma> / 1 Volume One", "Jane Austen / Our Emma <Emma> / 2 Volume Two", "Jane Austen / Our Emma <Emma> / 3 Volume Three", "Jane Austen / Persuasion / 1 Chapter 1"}},
		{"an author", func(f *shelfFixture, second func(kind, title string, parent uuid.UUID, files ...string) uuid.UUID) {
			f.edit("Jane Austen", "J. A.")
			jane := second("book_author", "Jane Austen", uuid.Nil)
			second("audiobook", "Emma", jane, "Jane Austen/Emma/03.flac")
			second("audiobook", "Persuasion", jane, "Jane Austen/Persuasion/01.flac")
			second("audiobook", "The Watsons", second("book_series", "Novels", jane), "Jane Austen/Novels/The Watsons/01.flac")
			f.exec(`UPDATE media_items SET parent_id = $1 WHERE id = $2`, jane, f.idOf("audiobook", "Letters"))
		}, []string{"J. A. <Jane Austen> / Emma / 1 Volume One", "J. A. <Jane Austen> / Emma / 2 Volume Two", "J. A. <Jane Austen> / Emma / 3 Volume Three", "J. A. <Jane Austen> / Letters",
			"J. A. <Jane Austen> / Novels / Sanditon / 1 The Hill", "J. A. <Jane Austen> / Novels / The Watsons <new> / 1 The Ball", "J. A. <Jane Austen> / Persuasion <new> / 1 Chapter 1"}},
		{"a series", func(f *shelfFixture, second func(kind, title string, parent uuid.UUID, files ...string) uuid.UUID) {
			f.edit("Novels", "All Novels")
			second("audiobook", "The Watsons", second("book_series", "Novels", f.idOf("book_author", "Jane Austen")), "Jane Austen/Novels/The Watsons/01.flac")
		}, []string{"Jane Austen / All Novels <Novels> / Sanditon / 1 The Hill", "Jane Austen / All Novels <Novels> / The Watsons <new> / 1 The Ball", "Jane Austen / Emma / 1 Volume One",
			"Jane Austen / Emma / 2 Volume Two", "Jane Austen / Emma / 3 Volume Three", "Jane Austen / Letters", "Jane Austen / Persuasion / 1 Chapter 1"}},
		{"an author, and the second one is edited, too", func(f *shelfFixture, second func(kind, title string, parent uuid.UUID, files ...string) uuid.UUID) {
			f.edit("Jane Austen", "J. A.")
			jane := second("book_author", "Jane Austen", uuid.Nil)
			second("audiobook", "Persuasion", jane, "Jane Austen/Persuasion/01.flac")
			f.exec(`UPDATE media_items SET summary = 'mine', locked_fields = '{summary}' WHERE id = $1`, jane)
		}, []string{"J. A. <Jane Austen> / Emma / 1 Volume One", "J. A. <Jane Austen> / Emma / 2 Volume Two", "J. A. <Jane Austen> / Emma / 3 Volume Three", "J. A. <Jane Austen> / Letters",
			"J. A. <Jane Austen> / Novels / Sanditon / 1 The Hill", "J. A. <Jane Austen> / Novels / The Watsons / 1 The Ball", "Jane Austen <new> / Persuasion <new> / 1 Chapter 1"}},
	} {
		for _, conc := range []scanner.ConcurrencyProvider{oneByOne{}, manyReaders{}} {
			t.Run(tc.name, func(t *testing.T) {
				f := library.newShelf(t, files...)
				tc.as(f, func(kind, title string, parent uuid.UUID, files ...string) (id uuid.UUID) {
					f.one(&id, `INSERT INTO media_items (library_id, type, title, sort_title, parent_id, original_title, poster_path) VALUES ($1, $2, $3, $3, $4, $5, $6) RETURNING id`,
						f.lib.ID, kind, title, uuid.NullUUID{UUID: parent, Valid: parent != uuid.Nil}, map[bool]any{true: "Jane Austen"}[kind == "audiobook"],
						map[bool]any{true: "Jane Austen/cover.jpg"}[kind != "book_series"])
					for _, file := range files {
						f.exec(`UPDATE media_items SET parent_id = $1 WHERE id = $2`, id, f.row(f.at(file)).MediaItemID)
					}
					return id
				})
				f.exec(`UPDATE media_items mi SET deleted_at = NOW() WHERE library_id = $1 AND type = 'audiobook'
					AND NOT EXISTS (SELECT 1 FROM media_items c WHERE c.parent_id = mi.id) AND NOT EXISTS (SELECT 1 FROM media_files mf WHERE mf.media_item_id = mi.id)`, f.lib.ID)
				f.sc = f.newScanner(nil, conc)
				f.scan()
				f.wantBooks("after the scan", tc.want)
				f.scan()
				f.reprobe()
				f.wantBooks("after two more", tc.want)
			})
		}
	}
}

// An admin has given the author of one folder the name of another one, and the two are one entry. New files of both
// folders go there, also those of a book that they both have.
func TestIntegration_EditedAudiobooks_OneAuthorOfTwo(t *testing.T) {
	library := newMissingFixture(t, "audiobook")
	for _, first := range []string{"Frank Herbert", "Graphic Audio"} {
		for _, full := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s was there first, full=%v", first, full), func(t *testing.T) {
				f := library.newShelf(t)
				files := []string{"Frank Herbert/Dune/01.flac: Book One", "Graphic Audio/Dune/02.flac: Book Two"}
				if !strings.HasPrefix(files[0], first) {
					slices.Reverse(files)
				}
				for _, file := range files {
					f.add(file)
					f.scanFolders(file)
				}
				f.know()
				f.edit("Graphic Audio", "frank herbert")
				f.scan()
				later := []string{"Graphic Audio/Dune/03.flac: Book Three", "Graphic Audio/Sandworms/01.flac: Part 1", "Frank Herbert/Heretics/01.flac: Chapter 1"}
				if f.add(later...); full {
					f.scan()
				} else {
					f.scanFolders(later...)
				}
				want := []string{"frank herbert / Dune / 1 Book One", "frank herbert / Dune / 2 Book Two", "frank herbert / Dune / 3 Book Three", "frank herbert / Heretics / 1 Chapter 1", "frank herbert / Sandworms / 1 Part 1"}
				if got := f.titles(); !slices.Equal(got, want) {
					t.Errorf("after the scan, the library has\n  %s", strings.Join(got, "\n  "))
				}
				f.sc = f.newScanner(nil, manyReaders{})
				f.scan()
				f.reprobe()
				if got := f.titles(); !slices.Equal(got, want) {
					t.Errorf("after two more, the library has\n  %s", strings.Join(got, "\n  "))
				}
			})
		}
	}
}

func (f *shelfFixture) idOf(kind, title string) (id uuid.UUID) {
	f.t.Helper()
	f.one(&id, `SELECT id FROM media_items WHERE library_id = $1 AND type = $2 AND title = $3 AND deleted_at IS NULL`, f.lib.ID, kind, title)
	return id
}
