//go:build integration

// Somebody gives the folder of an audiobook another name, or that of its author or series, or moves
// it, against a real Postgres, through the production adapters, media service and scanner. The book
// keeps its entry, with the progress in its chapters, its favourites and what an admin has edited.
//
// Run with: go test -tags "dev integration" ./cmd/server/ -run Integration_RenamedAudiobooks
package main

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/artwork"
	"github.com/onscreen/onscreen/internal/db/gen"
	"github.com/onscreen/onscreen/internal/domain/media"
	"github.com/onscreen/onscreen/internal/scanner"
)

// shelfFixture is a library of audiobooks. Each folder with files has a cover, or a scan would look
// for one online.
type shelfFixture struct {
	*missingFixture
	was map[uuid.UUID]string // what the entries were called at first
}

// others is an author whose files stay where they are. A full scan that doesn't find half of the files
// takes none for missing.
const others = "Zadie Others"

// newShelf is a new library in the database of another one.
func (f *missingFixture) newShelf(t *testing.T, files ...string) *shelfFixture {
	size := *f.sizeFixture
	size.t, size.root = t, t.TempDir()
	size.lib = f.library("Shelf "+uuid.NewString()[:8], size.root)
	shelf := &shelfFixture{missingFixture: &missingFixture{sizeFixture: &size, user: f.user, away: t.TempDir()}, was: map[uuid.UUID]string{}}
	shelf.sc = shelf.newScanner(nil, manyReaders{})
	for i := range 12 {
		shelf.add(fmt.Sprintf("%s/A Book/%02d.flac: Chapter %d", others, i, i))
	}
	shelf.add(files...)
	shelf.scan()
	shelf.sc = shelf.newScanner(nil, oneByOne{})
	shelf.know()
	return shelf
}

// know notes what the entries are called, for books. Somebody has listened to all of them, and likes them.
func (f *shelfFixture) know() {
	f.t.Helper()
	rows, err := f.pool.Query(context.Background(), `SELECT id, title FROM media_items WHERE library_id = $1 AND deleted_at IS NULL`, f.lib.ID)
	if err != nil {
		f.t.Fatal(err)
	}
	defer rows.Close()
	known := map[uuid.UUID]bool{}
	for rows.Next() {
		var id uuid.UUID
		var title string
		if err := rows.Scan(&id, &title); err != nil {
			f.t.Fatal(err)
		}
		_, known[id] = f.was[id]
		f.was[id] = title
	}
	for id := range f.was {
		if known[id] {
			continue
		}
		var files int
		if f.one(&files, `SELECT count(*) FROM media_files WHERE media_item_id = $1`, id); files > 0 {
			f.use(id)
		}
		f.favourite(id)
	}
}

func (f *shelfFixture) at(name string) string { return filepath.Join(f.root, filepath.FromSlash(name)) }

// add writes files. "Jane Austen/Emma/01.flac: Volume One" has a title in its tags, and "Emma.flac: Emma
// by Jane Austen" an author as well. Those with the same title and a "!" behind it have the same content.
func (f *shelfFixture) add(files ...string) {
	f.t.Helper()
	for _, file := range files {
		name, title, _ := strings.Cut(file, ": ")
		title, author, _ := strings.Cut(title, " by ")
		if same, ok := strings.CutSuffix(title, "!"); ok {
			writeVorbisFLAC(f.t, f.at(name), "TITLE="+same)
		} else if title != "" {
			f.put(name, "ARTIST="+cmp.Or(author, "Somebody"), "TITLE="+title)
		} else {
			f.put(name, "ARTIST=Somebody")
		}
		f.besides(path.Dir(name)+"/cover.jpg", "red")
	}
}

// move gives a file or a folder another name. Without the old one, it adds a file, and without the new
// one, it deletes it.
func (f *shelfFixture) move(from, to string) {
	f.t.Helper()
	switch {
	case from == "":
		f.add(to)
		return
	case to == "":
		if err := os.Remove(f.at(from)); err != nil {
			f.t.Fatal(err)
		}
		return
	}
	if err := os.MkdirAll(filepath.Dir(f.at(to)), 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.Rename(f.at(from), f.at(to)); err != nil {
		f.t.Fatal(err)
	}
	if ext := path.Ext(to); ext == ".flac" || ext == ".m4b" {
		f.besides(path.Dir(to)+"/cover.jpg", "red")
	}
}

// moveSlowly gives the files of a folder another name one after the other, as some tagging programs
// do, and the folder of each is scanned before the next one. The pictures come last.
func (f *shelfFixture) moveSlowly(from, to string) {
	f.t.Helper()
	if from == "" || to == "" || path.Ext(from) != "" {
		if f.move(from, to); to != "" {
			f.scanFolders(to)
		}
		return
	}
	var files []string
	if err := filepath.WalkDir(f.at(from), func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			rel, _ := filepath.Rel(f.at(from), p)
			files = append(files, filepath.ToSlash(rel))
		}
		return err
	}); err != nil {
		f.t.Fatal(err)
	}
	isPicture := func(file string) bool { return path.Ext(file) == ".jpg" }
	pictures := slices.Clone(files)
	files = slices.DeleteFunc(files, isPicture)
	files = append(files, slices.DeleteFunc(pictures, func(file string) bool { return !isPicture(file) })...)
	for _, file := range files {
		if _, err := os.Stat(f.at(path.Join(from, file))); err != nil {
			continue // the scan has moved a cover itself
		}
		if f.move(path.Join(from, file), path.Join(to, file)); !isPicture(file) {
			f.scanFolders(path.Join(to, file))
		}
	}
	if err := os.RemoveAll(f.at(from)); err != nil {
		f.t.Fatal(err)
	}
}

// scanFolders scans the folders of these files, as the watcher has it done.
func (f *shelfFixture) scanFolders(files ...string) {
	f.t.Helper()
	var folders []string
	for _, file := range files {
		file, _, _ = strings.Cut(file, ": ")
		if path.Ext(file) != "" {
			file = path.Dir(file)
		}
		if file != "" {
			folders = append(folders, f.at(file))
		}
	}
	if _, err := f.sc.ScanDirectories(context.Background(), f.lib.ID, f.lib.Type, folders, []string{f.root}); err != nil {
		f.t.Fatal(err)
	}
}

// books lists the files with the entries that they are on: "Jane Austen / Emma / 1 Volume One". An
// entry that had another title at first has that behind it, "Emma (1815) <Emma>", and one that wasn't
// there "<new>". Progress that is lost is noted, too.
func (f *shelfFixture) books() (out []string) {
	f.t.Helper()
	rows, err := f.pool.Query(context.Background(), `
		SELECT mf.media_item_id, mf.file_path FROM media_files mf JOIN media_items mi ON mi.id = mf.media_item_id
		WHERE mi.library_id = $1 AND mf.status = 'active' AND mf.file_path NOT LIKE '%' || $2 || '%'`, f.lib.ID, others)
	if err != nil {
		f.t.Fatal(err)
	}
	defer rows.Close()
	var items []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		var file string
		if err := rows.Scan(&id, &file); err != nil {
			f.t.Fatal(err)
		}
		if _, err := os.Stat(file); err == nil { // only a full scan notices that one is gone
			items = append(items, id)
		}
	}
	for _, leaf := range items {
		line := []string{}
		for _, id := range append([]uuid.UUID{leaf}, f.above(leaf)...) {
			var number, title string
			f.one(&number, `SELECT COALESCE(index || ' ', '') FROM media_items WHERE id = $1`, id)
			f.one(&title, `SELECT title || CASE WHEN deleted_at IS NULL THEN '' ELSE ' (deleted)' END FROM media_items WHERE id = $1`, id)
			switch was, known := f.was[id]; {
			case !known:
				title += " <new>"
			case title != was:
				title += " <" + was + ">"
			}
			line = append([]string{number + title}, line...)
		}
		out = append(out, strings.Join(line, " / "))
		var progress int
		if f.one(&progress, `SELECT count(*) FROM user_watch_state WHERE user_id = $1 AND media_id = $2 AND position_ms > 0`, f.user, leaf); progress == 0 {
			out[len(out)-1] += ", without the progress"
		}
	}
	slices.Sort(out)
	return out
}

// left lists the entries that are still there without a file below them. A folder scan doesn't look
// whether other files are gone.
func (f *shelfFixture) left() (out string) {
	f.t.Helper()
	f.one(&out, `
		WITH RECURSIVE full_ones AS (
			SELECT mi.id, mi.parent_id FROM media_items mi JOIN media_files mf ON mf.media_item_id = mi.id AND mf.status = 'active'
			UNION SELECT mi.id, mi.parent_id FROM media_items mi JOIN full_ones ON mi.id = full_ones.parent_id
		)
		SELECT COALESCE(string_agg(type || ' ' || title, ', ' ORDER BY type, title), '') FROM media_items
		WHERE library_id = $1 AND deleted_at IS NULL AND id NOT IN (SELECT id FROM full_ones)`, f.lib.ID)
	return out
}

func TestIntegration_RenamedAudiobooks(t *testing.T) {
	library := newMissingFixture(t, "audiobook")
	const one, two, three = "/01.flac: Volume One", "/02.flac: Volume Two", "/03.flac: Volume Three"
	emma := []string{"Jane Austen/Emma" + one, "Jane Austen/Emma" + two, "Jane Austen/Emma" + three}
	edit := func(title, to string) func(f *shelfFixture) {
		return func(f *shelfFixture) {
			f.exec(`UPDATE media_items SET title = $2, sort_title = $2, locked_fields = locked_fields || '{title}' WHERE title = $1`, title, to)
		}
	}
	for _, tc := range []struct {
		name  string
		files []string
		as    func(f *shelfFixture) // what an admin has done with it
		moves [][2]string           // folders and files that get another name
		want  []string
	}{
		{"the book's folder", emma, nil, [][2]string{{"Jane Austen/Emma", "Jane Austen/Emma (1815)"}}, []string{
			"Jane Austen / Emma (1815) <Emma> / 1 Volume One", "Jane Austen / Emma (1815) <Emma> / 2 Volume Two", "Jane Austen / Emma (1815) <Emma> / 3 Volume Three"}},
		{"the book's folder, to something else altogether", emma, nil, [][2]string{{"Jane Austen/Emma", "Jane Austen/Das Buch"}}, []string{
			"Jane Austen / Das Buch <Emma> / 1 Volume One", "Jane Austen / Das Buch <Emma> / 2 Volume Two", "Jane Austen / Das Buch <Emma> / 3 Volume Three"}},
		{"the author's folder", append([]string{"Jane Austen/Persuasion/01.flac: Chapter 1", "Jane Austen/Letters.flac", "Jane Austen/Early Works/Lady Susan/01.flac: Letter 1"}, emma...), nil,
			[][2]string{{"Jane Austen", "Austen, Jane"}}, []string{
				"Austen, Jane <Jane Austen> / Early Works / Lady Susan / 1 Letter 1",
				"Austen, Jane <Jane Austen> / Emma / 1 Volume One", "Austen, Jane <Jane Austen> / Emma / 2 Volume Two", "Austen, Jane <Jane Austen> / Emma / 3 Volume Three",
				"Austen, Jane <Jane Austen> / Letters", "Austen, Jane <Jane Austen> / Persuasion / 1 Chapter 1"}},
		{"the series' folder", []string{"Isaac Asimov/Foundation/Foundation/01.flac: The Psychohistorians", "Isaac Asimov/Foundation/Second Foundation/01.flac: The Mule", "Isaac Asimov/Nemesis/01.flac: Marlene"}, nil,
			[][2]string{{"Isaac Asimov/Foundation", "Isaac Asimov/The Foundation Series"}}, []string{
				"Isaac Asimov / Nemesis / 1 Marlene",
				"Isaac Asimov / The Foundation Series <Foundation> / Foundation / 1 The Psychohistorians", "Isaac Asimov / The Foundation Series <Foundation> / Second Foundation / 1 The Mule"}},
		{"into a series", []string{"Isaac Asimov/Foundation/01.flac: The Psychohistorians", "Isaac Asimov/Foundation/02.flac: The Mule"}, nil,
			[][2]string{{"Isaac Asimov/Foundation", "Isaac Asimov/Foundation Series/Foundation"}}, []string{
				"Isaac Asimov / Foundation Series <new> / Foundation / 1 The Psychohistorians", "Isaac Asimov / Foundation Series <new> / Foundation / 2 The Mule"}},
		{"out of a series", []string{"Isaac Asimov/Series/Nemesis/01.flac: Marlene", "Isaac Asimov/Series/Nemesis/02.flac: Eugenia"}, nil,
			[][2]string{{"Isaac Asimov/Series/Nemesis", "Isaac Asimov/Nemesis"}}, []string{
				"Isaac Asimov / Nemesis / 1 Marlene", "Isaac Asimov / Nemesis / 2 Eugenia"}},
		{"to another author", append([]string{"Anne Bronte/Agnes Grey/01.flac: The Parsonage", "Jane Austen/Persuasion/01.flac: Chapter 1"}, emma...), nil,
			[][2]string{{"Jane Austen/Emma", "Anne Bronte/Emma"}}, []string{
				"Anne Bronte / Agnes Grey / 1 The Parsonage",
				"Anne Bronte / Emma / 1 Volume One", "Anne Bronte / Emma / 2 Volume Two", "Anne Bronte / Emma / 3 Volume Three",
				"Jane Austen / Persuasion / 1 Chapter 1"}},
		{"to another author, with another title", append([]string{"Anne Bronte/Agnes Grey/01.flac: The Parsonage"}, emma...), nil,
			[][2]string{{"Jane Austen/Emma", "Anne Bronte/Emma (1815)"}}, []string{
				"Anne Bronte / Agnes Grey / 1 The Parsonage",
				"Anne Bronte / Emma (1815) <Emma> / 1 Volume One", "Anne Bronte / Emma (1815) <Emma> / 2 Volume Two", "Anne Bronte / Emma (1815) <Emma> / 3 Volume Three"}},
		{"to an author who isn't there yet, from one who has more", append([]string{"Unknown/The Letters/01.flac: Letter 1"}, "Unknown/Emma"+one, "Unknown/Emma"+two), nil,
			[][2]string{{"Unknown/Emma", "Jane Austen/Emma"}}, []string{
				"Jane Austen <new> / Emma / 1 Volume One", "Jane Austen <new> / Emma / 2 Volume Two", "Unknown / The Letters / 1 Letter 1"}},

		{"the files get other names, too", emma, nil, [][2]string{{"Jane Austen/Emma", "Jane Austen/Emma (1815)"},
			{"Jane Austen/Emma (1815)/01.flac", "Jane Austen/Emma (1815)/Emma - 1.flac"}, {"Jane Austen/Emma (1815)/02.flac", "Jane Austen/Emma (1815)/Emma - 2.flac"}, {"Jane Austen/Emma (1815)/03.flac", "Jane Austen/Emma (1815)/Emma - 3.flac"}}, []string{
			"Jane Austen / Emma (1815) <Emma> / 1 Volume One", "Jane Austen / Emma (1815) <Emma> / 2 Volume Two", "Jane Austen / Emma (1815) <Emma> / 3 Volume Three"}},
		{"only the files, and they have no titles", []string{"Jane Austen/Emma/01 One.flac", "Jane Austen/Emma/02 Two.flac"}, nil,
			[][2]string{{"Jane Austen/Emma/02 Two.flac", "Jane Austen/Emma/03 Two.flac"}, {"Jane Austen/Emma/01 One.flac", "Jane Austen/Emma/02 One.flac"}}, []string{
				"Jane Austen / Emma / 2 02 One <01 One>", "Jane Austen / Emma / 3 03 Two <02 Two>"}},

		{"the author's and the series' folder", []string{"Isaac Asimov/Foundation/Foundation/01.flac: The Psychohistorians", "Isaac Asimov/Foundation/Second Foundation/01.flac: The Mule", "Isaac Asimov/Nemesis/01.flac: Marlene"}, nil,
			[][2]string{{"Isaac Asimov", "Asimov, Isaac"}, {"Asimov, Isaac/Foundation", "Asimov, Isaac/The Foundation Series"}}, []string{
				"Asimov, Isaac <Isaac Asimov> / Nemesis / 1 Marlene",
				"Asimov, Isaac <Isaac Asimov> / The Foundation Series <Foundation> / Foundation / 1 The Psychohistorians", "Asimov, Isaac <Isaac Asimov> / The Foundation Series <Foundation> / Second Foundation / 1 The Mule"}},
		{"to something else, and back", emma, nil, [][2]string{{"Jane Austen/Emma", "Jane Austen/Emma (1815)"}, {"Jane Austen/Emma (1815)", "Jane Austen/Emma"}}, []string{
			"Jane Austen / Emma / 1 Volume One", "Jane Austen / Emma / 2 Volume Two", "Jane Austen / Emma / 3 Volume Three"}},
		{"with a new file", emma, nil, [][2]string{{"Jane Austen/Emma", "Jane Austen/Emma (1815)"}, {"", "Jane Austen/Emma (1815)/04.flac: Volume Four"}}, []string{
			"Jane Austen / Emma (1815) <Emma> / 1 Volume One", "Jane Austen / Emma (1815) <Emma> / 2 Volume Two", "Jane Austen / Emma (1815) <Emma> / 3 Volume Three",
			"Jane Austen / Emma (1815) <Emma> / 4 Volume Four <new>, without the progress"}},
		{"without the first file, and the others move up", emma, nil, [][2]string{{"Jane Austen/Emma/01.flac", ""}, {"Jane Austen/Emma/02.flac", "Jane Austen/Emma (1815)/01.flac"}, {"Jane Austen/Emma/03.flac", "Jane Austen/Emma (1815)/02.flac"}}, []string{
			"Jane Austen / Emma (1815) <Emma> / 1 Volume Two", "Jane Austen / Emma (1815) <Emma> / 2 Volume Three"}},
		{"two books, and both begin with the same file", []string{"Jane Austen/Emma/00.flac: Opening Credits!", "Jane Austen/Emma" + one, "Jane Austen/Persuasion/00.flac: Opening Credits!", "Jane Austen/Persuasion/01.flac: Chapter 1"},
			nil, [][2]string{{"Jane Austen/Persuasion", "Jane Austen/Persuasion (1817)"}, {"Jane Austen/Emma", "Jane Austen/Emma (1815)"}}, []string{
				"Jane Austen / Emma (1815) <Emma> / 0 Opening Credits", "Jane Austen / Emma (1815) <Emma> / 1 Volume One",
				"Jane Austen / Persuasion (1817) <Persuasion> / 0 Opening Credits", "Jane Austen / Persuasion (1817) <Persuasion> / 1 Chapter 1"}},

		{"only some of the files", emma, nil, [][2]string{{"Jane Austen/Emma/03.flac", "Jane Austen/Emma, the End/03.flac"}}, []string{
			"Jane Austen / Emma / 1 Volume One", "Jane Austen / Emma / 2 Volume Two", "Jane Austen / Emma, the End <new> / 3 Volume Three"}},
		{"to a folder for each half, and the second one is longer", []string{"Jane Austen/Emma" + one, "Jane Austen/Emma" + two, "Jane Austen/Emma" + three, "Jane Austen/Emma/04.flac: Volume Four"}, nil,
			[][2]string{{"Jane Austen/Emma/01.flac", "Jane Austen/Emma A/01.flac"}, {"Jane Austen/Emma/02.flac", "Jane Austen/Emma A/02.flac"},
				{"Jane Austen/Emma/03.flac", "Jane Austen/Emma B/03.flac"}, {"Jane Austen/Emma/04.flac", "Jane Austen/Emma B/04.flac"}}, []string{
				"Jane Austen / Emma A <new> / 1 Volume One", "Jane Austen / Emma A <new> / 2 Volume Two", "Jane Austen / Emma B <Emma> / 3 Volume Three", "Jane Austen / Emma B <Emma> / 4 Volume Four"}},
		{"to a book that is there", append([]string{"Jane Austen/Emma (1815)/04.flac: The End"}, emma...), nil,
			[][2]string{{"Jane Austen/Emma/01.flac", "Jane Austen/Emma (1815)/01.flac"}, {"Jane Austen/Emma/02.flac", "Jane Austen/Emma (1815)/02.flac"}, {"Jane Austen/Emma/03.flac", "Jane Austen/Emma (1815)/03.flac"}}, []string{
				"Jane Austen / Emma (1815) / 1 Volume One", "Jane Austen / Emma (1815) / 2 Volume Two", "Jane Austen / Emma (1815) / 3 Volume Three", "Jane Austen / Emma (1815) / 4 The End"}},

		{"a book with an edited title", emma, edit("Emma", "Our Emma"), [][2]string{{"Jane Austen/Emma", "Jane Austen/Emma (1815)"}}, []string{
			"Jane Austen / Our Emma <Emma> / 1 Volume One", "Jane Austen / Our Emma <Emma> / 2 Volume Two", "Jane Austen / Our Emma <Emma> / 3 Volume Three"}},
		{"a book of an author with an edited name", append([]string{"Jane Austen/Persuasion/01.flac: Chapter 1"}, emma...), edit("Jane Austen", "J. A."), [][2]string{{"Jane Austen/Emma", "Jane Austen/Emma (1815)"}}, []string{
			"J. A. <Jane Austen> / Emma (1815) <Emma> / 1 Volume One", "J. A. <Jane Austen> / Emma (1815) <Emma> / 2 Volume Two", "J. A. <Jane Austen> / Emma (1815) <Emma> / 3 Volume Three",
			"J. A. <Jane Austen> / Persuasion / 1 Chapter 1"}},
		{"an author with an edited name", emma, edit("Jane Austen", "J. A."), [][2]string{{"Jane Austen", "Austen, Jane"}}, []string{
			"J. A. <Jane Austen> / Emma / 1 Volume One", "J. A. <Jane Austen> / Emma / 2 Volume Two", "J. A. <Jane Austen> / Emma / 3 Volume Three"}},
		{"a chapter with an edited title", emma, edit("Volume Two", "The Ball"), [][2]string{{"Jane Austen/Emma", "Jane Austen/Emma (1815)"}}, []string{
			"Jane Austen / Emma (1815) <Emma> / 1 Volume One", "Jane Austen / Emma (1815) <Emma> / 2 The Ball <Volume Two>", "Jane Austen / Emma (1815) <Emma> / 3 Volume Three"}},

		{"chapters in two formats, by an author with an edited name", []string{"Jane Austen/Emma" + one, "Jane Austen/Emma/01.m4b: Volume One", "Jane Austen/Emma" + two, "Jane Austen/Emma/02.m4b: Volume Two"},
			edit("Jane Austen", "J. A."), [][2]string{{"Jane Austen/Emma", "Jane Austen/Emma (1815)"}}, []string{
				"J. A. <Jane Austen> / Emma (1815) <Emma> / 1 Volume One", "J. A. <Jane Austen> / Emma (1815) <Emma> / 1 Volume One",
				"J. A. <Jane Austen> / Emma (1815) <Emma> / 2 Volume Two", "J. A. <Jane Austen> / Emma (1815) <Emma> / 2 Volume Two"}},
		{"a book in one file", []string{"Jane Austen/Emma.flac", "Jane Austen/Persuasion.flac"}, nil, [][2]string{{"Jane Austen/Emma.flac", "Jane Austen/Emma (1815).flac"}}, []string{
			"Jane Austen / Emma (1815) <Emma>", "Jane Austen / Persuasion"}},
		{"a book in one file, with its title in the tags", []string{"Jane Austen/x.flac: Emma", "Jane Austen/Persuasion.flac"}, nil, [][2]string{{"Jane Austen/x.flac", "Jane Austen/y.flac"}}, []string{
			"Jane Austen / Emma", "Jane Austen / Persuasion"}},
		{"a book in one file, to another author", []string{"Jane Austen/Emma.flac", "Anne Bronte/Agnes Grey.flac"}, nil, [][2]string{{"Jane Austen/Emma.flac", "Anne Bronte/Emma, a Novel.flac"}}, []string{
			"Anne Bronte / Agnes Grey", "Anne Bronte / Emma, a Novel <Emma>"}},
		{"a book in one file, at the top of the library", []string{"Emma.flac", "Persuasion.flac"}, nil, [][2]string{{"Emma.flac", "Emma (1815).flac"}}, []string{
			"Somebody / Emma (1815) <Emma>", "Somebody / Persuasion"}},
		{"a book in one file, from the top of the library to its author", []string{"Emma.flac"}, nil, [][2]string{{"Emma.flac", "Jane Austen/Emma (1815).flac"}}, []string{
			"Jane Austen <Somebody> / Emma (1815) <Emma>"}},
		{"a book in one file, to a folder of its own", []string{"Jane Austen/Emma.flac", "Jane Austen/Persuasion.flac"}, nil, [][2]string{{"Jane Austen/Emma.flac", "Jane Austen/Emma/Emma.flac"}}, []string{
			"Jane Austen / Emma / Emma <new>", "Jane Austen / Persuasion"}},
		{"a book in one file, to a folder with another name", []string{"Jane Austen/Emma.flac"}, nil, [][2]string{{"Jane Austen/Emma.flac", "Jane Austen/Emma (1815)/01 Emma.flac"}}, []string{
			"Jane Austen / Emma (1815) <Emma> / 1 01 Emma <new>"}},
		{"a book in one file, out of its folder", []string{"Jane Austen/Emma/Emma.flac"}, nil, [][2]string{{"Jane Austen/Emma/Emma.flac", "Jane Austen/Emma.flac"}}, []string{
			"Jane Austen / Emma"}},
		{"a book in one file, out of its folder, with another name", []string{"Jane Austen/Emma/Emma.flac"}, nil, [][2]string{{"Jane Austen/Emma/Emma.flac", "Jane Austen/Emma (1815).flac"}}, []string{
			"Jane Austen / Emma (1815) <Emma>"}},
		{"a book in one file, with an edited title", []string{"Jane Austen/Emma.flac", "Jane Austen/Persuasion.flac"}, edit("Emma", "Our Emma"), [][2]string{{"Jane Austen/Emma.flac", "Jane Austen/Emma (1815).flac"}}, []string{
			"Jane Austen / Our Emma <Emma>", "Jane Austen / Persuasion"}},

		{"the author's folder, and all books begin with the same file", []string{"Jane Austen/Emma/00.flac: Opening Credits!", "Jane Austen/Emma" + one, "Jane Austen/Persuasion/00.flac: Opening Credits!", "Jane Austen/Persuasion/01.flac: Chapter 1"},
			nil, [][2]string{{"Jane Austen", "Austen, Jane"}}, []string{
				"Austen, Jane <Jane Austen> / Emma / 0 Opening Credits", "Austen, Jane <Jane Austen> / Emma / 1 Volume One",
				"Austen, Jane <Jane Austen> / Persuasion / 0 Opening Credits", "Austen, Jane <Jane Austen> / Persuasion / 1 Chapter 1"}},
	} {
		for _, way := range []string{"full scan", "full scan by many readers", "scan of the folders", "seen missing before", "file by file"} {
			t.Run(tc.name+"/"+way, func(t *testing.T) {
				f := library.newShelf(t, tc.files...)
				if tc.as != nil {
					tc.as(f)
				}
				if way == "full scan by many readers" {
					f.sc = f.newScanner(nil, manyReaders{})
				}
				if way == "seen missing before" {
					from, away := f.at(tc.moves[0][0]), filepath.Join(f.away, "for a while")
					if err := os.Rename(from, away); err != nil {
						t.Fatal(err)
					}
					f.scan()
					if err := os.Rename(away, from); err != nil {
						t.Fatal(err)
					}
				}
				var to []string
				for _, m := range tc.moves {
					if to = append(to, m[1]); way == "file by file" {
						f.moveSlowly(m[0], m[1])
					} else {
						f.move(m[0], m[1])
					}
				}
				if way == "scan of the folders" || way == "file by file" {
					f.scanFolders(to...)
				} else {
					f.scan()
				}
				check := func(when string) {
					t.Helper()
					if got := f.books(); !slices.Equal(got, tc.want) {
						t.Errorf("%s, the library has\n  %s, want\n  %s", when, strings.Join(got, "\n  "), strings.Join(tc.want, "\n  "))
					}
					if got := f.left(); got != "" {
						t.Errorf("%s, these have no files: %s", when, got)
					}
				}
				slices.Sort(tc.want)
				check("after the scan")
				f.scan()
				f.sc = f.newScanner(nil, manyReaders{})
				f.reprobe()
				check("after two more")
			})
		}
	}
}

// The cover of a book goes along, also one that somebody has chosen, and so does the picture of the
// author. What the scan has made for the new name is gone again.
func TestIntegration_RenamedAudiobooks_Covers(t *testing.T) {
	library := newMissingFixture(t, "audiobook")
	for _, tc := range []struct {
		name, from, to string
		want           string // the covers, after "Emma" has got a blue one by hand, and its author that, or a red one
		slowly         string // if that is something else when the files come one by one
	}{
		{"the book", "Jane Austen/Emma", "Jane Austen/Emma (1815)", "Agnes Grey green, Anne Bronte green, Emma (1815) blue, Jane Austen blue, Persuasion green", ""},
		{"the author", "Jane Austen", "Austen, Jane", "Agnes Grey green, Anne Bronte green, Austen, Jane blue, Emma blue, Persuasion green",
			"Agnes Grey green, Anne Bronte green, Austen, Jane green, Emma blue, Persuasion green"}, // "Emma" was another one's in between
		{"to another author", "Jane Austen/Emma", "Anne Bronte/Emma", "Agnes Grey green, Anne Bronte green, Emma blue, Jane Austen green, Persuasion green", ""},
		{"to a new author", "Jane Austen/Emma", "Austen, Jane/Emma", "Agnes Grey green, Anne Bronte green, Austen, Jane blue, Emma blue, Jane Austen green, Persuasion green", ""},

		{"the book, and the author has their own", "Jane Austen/Emma", "Jane Austen/Emma (1815)", "Agnes Grey green, Anne Bronte green, Emma (1815) blue, Jane Austen red, Persuasion green", ""},
		{"the author, who has their own", "Jane Austen", "Austen, Jane", "Agnes Grey green, Anne Bronte green, Austen, Jane red, Emma blue, Persuasion green", ""},
		{"to another author, from one who has their own", "Jane Austen/Emma", "Anne Bronte/Emma", "Agnes Grey green, Anne Bronte green, Emma blue, Jane Austen red, Persuasion green", ""},
	} {
		for _, slowly := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/one by one %v", tc.name, slowly), func(t *testing.T) {
				f := library.newShelf(t, "Jane Austen/Emma/01.flac: Volume One", "Jane Austen/Emma/02.flac: Volume Two", "Jane Austen/Persuasion/01.flac: Chapter 1", "Anne Bronte/Agnes Grey/01.flac: The Parsonage")
				f.besides("Jane Austen/Persuasion/cover.jpg", "green")
				f.besides("Anne Bronte/Agnes Grey/cover.jpg", "green")
				f.sc = f.newScanner(nil, manyReaders{})
				f.reprobe()
				logger := slog.New(slog.NewTextHandler(io.Discard, nil))
				a := &mediaAdapter{q: f.q}
				enricher := scanner.NewEnricher(nil, artwork.New(t.TempDir()), media.NewService(a, a, logger), func() []string { return []string{f.root} }, logger)
				var emma, author uuid.UUID
				for id, title := range f.was {
					switch title {
					case "Emma":
						emma = id
					case "Jane Austen":
						author = id
					}
				}
				if err := enricher.ChooseItemPoster(context.Background(), emma, plate(t, "blue", 80)); err != nil {
					t.Fatal(err)
				}
				f.exec(`UPDATE media_items SET poster_path = (SELECT poster_path FROM media_items WHERE id = $2) WHERE id = $1`, author, emma)
				if strings.HasSuffix(tc.name, "their own") {
					if err := enricher.ChooseItemPoster(context.Background(), author, plate(t, "red", 80)); err != nil {
						t.Fatal(err)
					}
				}
				want := tc.want
				if slowly && tc.slowly != "" {
					want = tc.slowly
				}

				if f.sc = f.newScanner(nil, oneByOne{}); slowly {
					f.moveSlowly(tc.from, tc.to)
				} else {
					f.move(tc.from, tc.to)
				}
				f.scan()
				for _, when := range []string{"after the scan", "after two more"} {
					if got := f.covers(); got != want {
						t.Errorf("%s, the covers are %s, want %s", when, got, want)
					}
					if got := f.uselessCovers(); len(got) > 0 {
						t.Errorf("%s, no entry has these pictures: %s", when, got)
					}
					f.scan()
					f.sc = f.newScanner(nil, manyReaders{})
					f.reprobe()
				}
			})
		}
	}
}

// covers lists the books and authors with the colours of their pictures.
func (f *shelfFixture) covers() string {
	f.t.Helper()
	rows, err := f.pool.Query(context.Background(), `SELECT id, title FROM media_items WHERE library_id = $1 AND deleted_at IS NULL AND type IN ('audiobook', 'book_author') AND title NOT IN ($2, 'A Book')`, f.lib.ID, others)
	if err != nil {
		f.t.Fatal(err)
	}
	defer rows.Close()
	titles := map[uuid.UUID]string{}
	for rows.Next() {
		var id uuid.UUID
		var title string
		if err := rows.Scan(&id, &title); err != nil {
			f.t.Fatal(err)
		}
		titles[id] = title
	}
	var out []string
	for id, title := range titles {
		out = append(out, title+" "+f.shown(id))
	}
	slices.Sort(out)
	return strings.Join(out, ", ")
}

// uselessCovers lists the pictures that the server has stored for an entry that isn't there any more, or
// that has another one.
func (f *shelfFixture) uselessCovers() (paths []string) {
	f.t.Helper()
	for _, picture := range f.jpgs() {
		if name, ok := strings.CutSuffix(filepath.Base(picture), "-poster.jpg"); ok && f.posterFile(uuid.MustParse(name)) != picture {
			paths = append(paths, picture)
		}
	}
	return paths
}

// Bookmarks lie in the chapters. They stay in the book when its folder gets another name, and go to another
// book with their chapter. The speed that somebody listens to a book at stays with it, too.
func TestIntegration_RenamedAudiobooks_Bookmarks(t *testing.T) {
	f := newMissingFixture(t, "audiobook").newShelf(t, "Jane Austen/Emma/01.flac: Volume One", "Jane Austen/Emma/02.flac: Volume Two", "Jane Austen/Emma/03.flac: Volume Three")
	book := f.above(f.row(f.at("Jane Austen/Emma/01.flac")).MediaItemID)[0]
	for i, file := range []string{"01", "03"} {
		if _, err := f.q.CreateAudiobookBookmark(context.Background(), gen.CreateAudiobookBookmarkParams{UserID: f.user, BookID: book, ItemID: f.row(f.at("Jane Austen/Emma/" + file + ".flac")).MediaItemID, PositionMs: 1000, Note: "note " + file, MaxPerBook: int64(i + 1)}); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.q.SetAudiobookRate(context.Background(), gen.SetAudiobookRateParams{UserID: f.user, BookID: book, PlaybackRate: 1.5}); err != nil {
		t.Fatal(err)
	}
	want := func(when string, book uuid.UUID, want ...string) {
		t.Helper()
		bookmarks, err := f.q.ListAudiobookBookmarks(context.Background(), gen.ListAudiobookBookmarksParams{UserID: f.user, BookID: book})
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, b := range bookmarks {
			got = append(got, b.ItemTitle+": "+b.Note)
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s, the bookmarks are %q, want %q", when, got, want)
		}
	}

	f.move("Jane Austen/Emma", "Jane Austen/Emma (1815)")
	f.scan()
	want("with another name", book, "Volume One: note 01", "Volume Three: note 03")
	if rate, err := f.q.GetAudiobookRate(context.Background(), gen.GetAudiobookRateParams{UserID: f.user, BookID: book}); err != nil || rate != 1.5 {
		t.Errorf("the speed is %v, %v", rate, err)
	}

	f.move("Jane Austen/Emma (1815)/03.flac", "Jane Austen/Emma, the End/03.flac")
	f.scan()
	other := f.above(f.row(f.at("Jane Austen/Emma, the End/03.flac")).MediaItemID)[0]
	if other == book {
		t.Fatal("it is on the same book")
	}
	want("without the last chapter", book, "Volume One: note 01")
	want("in another book", other, "Volume Three: note 03")
}
