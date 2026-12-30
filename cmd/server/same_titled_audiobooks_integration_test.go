//go:build integration

// Two audiobooks with one title by different authors are two entries, against a real Postgres, through
// the production adapters, media service and scanner. Up to v3.2.1, every scan made one of them, with the
// chapters of one as versions of the other's. The next full scan takes those apart, and each has the entry
// again that it had.
//
// Run with: go test -tags "dev integration" ./cmd/server/ -run Integration_SameTitledAudiobooks
package main

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/domain/media"
	"github.com/onscreen/onscreen/internal/scanner"
)

var sameTitled = []struct {
	name  string
	files []string
	want  []string
}{
	{"two authors", []string{"Jane Austen/Poems/01.flac: One", "Jane Austen/Poems/02.flac: Two", "Anne Bronte/Poems/01.flac: Eins", "Anne Bronte/Poems/02.flac: Zwei"}, []string{
		"Anne Bronte / Poems / 1 Eins", "Anne Bronte / Poems / 2 Zwei", "Jane Austen / Poems / 1 One", "Jane Austen / Poems / 2 Two"}},
	{"two authors, and one of the books is longer", []string{"Jane Austen/Poems/01.flac: One", "Anne Bronte/Poems/01.flac: Eins", "Anne Bronte/Poems/02.flac: Zwei", "Anne Bronte/Poems/03.flac: Drei"}, []string{
		"Anne Bronte / Poems / 1 Eins", "Anne Bronte / Poems / 2 Zwei", "Anne Bronte / Poems / 3 Drei", "Jane Austen / Poems / 1 One"}},
	{"two authors, and the chapters have the same titles", []string{"Jane Austen/Poems/01 Spring.flac", "Jane Austen/Poems/02 Summer.flac", "Anne Bronte/Poems/01 Spring.flac", "Anne Bronte/Poems/02 Summer.flac"}, []string{
		"Anne Bronte / Poems / 1 01 Spring", "Anne Bronte / Poems / 2 02 Summer", "Jane Austen / Poems / 1 01 Spring", "Jane Austen / Poems / 2 02 Summer"}},
	{"two authors, and the chapters have no numbers", []string{"Jane Austen/Poems/Spring.flac", "Anne Bronte/Poems/Spring.flac", "Anne Bronte/Poems/Summer.flac"}, []string{
		"Anne Bronte / Poems / Spring", "Anne Bronte / Poems / Summer", "Jane Austen / Poems / Spring"}},
	{"two authors, and the chapters are there in two formats", []string{"Jane Austen/Poems/01.flac: One", "Anne Bronte/Poems/01.flac: Eins", "Anne Bronte/Poems/01.m4b: Eins", "Anne Bronte/Poems/02.flac: Zwei", "Anne Bronte/Poems/02.m4b: Zwei"}, []string{
		"Anne Bronte / Poems / 1 Eins", "Anne Bronte / Poems / 1 Eins", "Anne Bronte / Poems / 2 Zwei", "Anne Bronte / Poems / 2 Zwei", "Jane Austen / Poems / 1 One"}},
	{"three authors", []string{"Jane Austen/Poems/01.flac: One", "Anne Bronte/Poems/01.flac: Eins", "Anne Bronte/Poems/02.flac: Zwei", "Emily Dickinson/Poems/01.flac: Uno", "Emily Dickinson/Poems/02.flac: Due", "Emily Dickinson/Poems/03.flac: Tre"}, []string{
		"Anne Bronte / Poems / 1 Eins", "Anne Bronte / Poems / 2 Zwei", "Emily Dickinson / Poems / 1 Uno", "Emily Dickinson / Poems / 2 Due", "Emily Dickinson / Poems / 3 Tre", "Jane Austen / Poems / 1 One"}},
	{"two authors, who have other books", []string{"Jane Austen/Poems/01.flac: One", "Jane Austen/Emma/01.flac: Volume One", "Anne Bronte/Poems/01.flac: Eins", "Anne Bronte/Agnes Grey/01.flac: The Parsonage"}, []string{
		"Anne Bronte / Agnes Grey / 1 The Parsonage", "Anne Bronte / Poems / 1 Eins", "Jane Austen / Emma / 1 Volume One", "Jane Austen / Poems / 1 One"}},
	{"books in one file", []string{"Jane Austen/Poems.flac", "Anne Bronte/Poems.flac"}, []string{"Anne Bronte / Poems", "Jane Austen / Poems"}},
	{"a book in one file, and one with chapters", []string{"Jane Austen/Poems/01.flac: One", "Jane Austen/Poems/02.flac: Two", "Anne Bronte/Poems.flac"}, []string{
		"Anne Bronte / Poems", "Jane Austen / Poems / 1 One", "Jane Austen / Poems / 2 Two"}},
	{"at the top of the library, by other authors", []string{"a.flac: Poems by Jane Austen", "b.flac: Poems by Anne Bronte"}, []string{"Anne Bronte / Poems", "Jane Austen / Poems"}},
	{"at the top of the library, and in the folder of an author", []string{"a.flac: Poems by Jane Austen", "Anne Bronte/Poems/01.flac: Eins"}, []string{
		"Anne Bronte / Poems / 1 Eins", "Jane Austen / Poems"}},
	{"by one author, in two series", []string{"Jane Austen/Emma/CD 1/01.flac: Volume One", "Jane Austen/Emma/CD 2/01.flac: Volume Two", "Jane Austen/Persuasion/CD 1/01.flac: Chapter 1", "Jane Austen/Persuasion/CD 1/02.flac: Chapter 2", "Jane Austen/Persuasion/CD 2/01.flac: Chapter 3"}, []string{
		"Jane Austen / Emma / CD 1 / 1 Volume One", "Jane Austen / Emma / CD 2 / 1 Volume Two",
		"Jane Austen / Persuasion / CD 1 / 1 Chapter 1", "Jane Austen / Persuasion / CD 1 / 2 Chapter 2", "Jane Austen / Persuasion / CD 2 / 1 Chapter 3"}},
	{"in folders that lie deeper than that", []string{"Audio/Austen/Emma/Part 1/01.flac", "Audio/Austen/Emma/Part 2/01.flac", "Audio/Austen/Emma/Part 2/02.flac"}, []string{
		"Part 1 / 01", "Part 2 / 01", "Part 2 / 02"}},
	{"by two authors, in a series each", []string{"Jane Austen/Emma/Book 1/01.flac: Volume One", "Anne Bronte/Agnes Grey/Book 1/01.flac: The Parsonage", "Anne Bronte/Agnes Grey/Book 1/02.flac: First Lessons"}, []string{
		"Anne Bronte / Agnes Grey / Book 1 / 1 The Parsonage", "Anne Bronte / Agnes Grey / Book 1 / 2 First Lessons", "Jane Austen / Emma / Book 1 / 1 Volume One"}},
}

// titles is what books says without its remarks.
func (f *shelfFixture) titles() []string {
	f.t.Helper()
	return bare(f.books())
}

var remarks = regexp.MustCompile(` <[^>]*>|, without the progress$`)

func bare(books []string) (out []string) {
	for _, line := range books {
		out = append(out, remarks.ReplaceAllString(line, ""))
	}
	slices.Sort(out)
	return out
}

func (f *shelfFixture) wantBooks(when string, want []string) {
	f.t.Helper()
	want = slices.Sorted(slices.Values(want))
	if got := f.books(); !slices.Equal(got, want) {
		f.t.Errorf("%s, the library has\n  %s, want\n  %s", when, strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
	if got := f.left(); got != "" {
		f.t.Errorf("%s, these have no files: %s", when, got)
	}
}

func TestIntegration_SameTitledAudiobooks(t *testing.T) {
	library := newMissingFixture(t, "audiobook")
	for _, tc := range sameTitled {
		t.Run(tc.name+"/one scan", func(t *testing.T) {
			f := library.newShelf(t, tc.files...)
			f.wantBooks("after the scan", tc.want)
			f.scan()
			f.reprobe()
			f.wantBooks("after two more", tc.want)
		})
		t.Run(tc.name+"/file by file", func(t *testing.T) {
			f := library.newShelf(t)
			for _, file := range tc.files {
				f.add(file)
				f.scanFolders(file)
			}
			check := func(when string) {
				t.Helper()
				if got := f.titles(); !slices.Equal(got, tc.want) {
					t.Errorf("%s, the library has\n  %s, want\n  %s", when, strings.Join(got, "\n  "), strings.Join(tc.want, "\n  "))
				}
			}
			check("after the scans of the folders")
			f.scan()
			f.reprobe()
			check("after two full ones")
		})
	}
}

// sameTitlesOf321 is how v3.2.1 found the audiobooks that it made one of: by their titles.
const sameTitlesOf321 = `
	WITH normalized AS (
	    SELECT mi.id, mi.year, mi.poster_path, mi.tmdb_id, mi.created_at, normalize_dedupe_title(mi.title) AS norm,
	           EXISTS (SELECT 1 FROM media_files mf WHERE mf.media_item_id = mi.id AND mf.status = 'active')
	           OR EXISTS (
	               SELECT 1 FROM media_items child
	               JOIN media_files mf ON mf.media_item_id = child.id AND mf.status = 'active'
	               WHERE child.parent_id = mi.id AND child.deleted_at IS NULL
	           ) AS has_content
	    FROM media_items mi
	    WHERE mi.type = 'audiobook' AND mi.library_id = $1 AND mi.deleted_at IS NULL
	),
	ranked AS (
	    SELECT id, year, FIRST_VALUE(id) OVER w AS survivor_id, FIRST_VALUE(year) OVER w AS survivor_year, ROW_NUMBER() OVER w AS rn
	    FROM normalized
	    WHERE norm <> ''
	    WINDOW w AS (PARTITION BY norm ORDER BY has_content DESC, (poster_path IS NOT NULL) DESC, (tmdb_id IS NOT NULL) DESC, created_at ASC, id ASC)
	)
	SELECT id, survivor_id FROM ranked WHERE rn > 1 AND (year IS NULL OR survivor_year IS NULL OR year = survivor_year)`

func (f *shelfFixture) service() *media.Service {
	a := &mediaAdapter{q: f.q}
	return media.NewService(a, a, slog.New(slog.NewTextHandler(io.Discard, nil)))
}

// mix makes one of the audiobooks with one title, as v3.2.1 did at the end of each scan.
func (f *shelfFixture) mix() (merged int) {
	f.t.Helper()
	ctx, svc := context.Background(), f.service()
	rows, err := f.pool.Query(ctx, sameTitlesOf321, f.lib.ID)
	if err != nil {
		f.t.Fatal(err)
	}
	var pairs [][2]uuid.UUID
	for rows.Next() {
		var pair [2]uuid.UUID
		if err := rows.Scan(&pair[0], &pair[1]); err != nil {
			f.t.Fatal(err)
		}
		pairs = append(pairs, pair)
	}
	if err := rows.Err(); err != nil {
		f.t.Fatal(err)
	}
	for _, pair := range pairs {
		if err := svc.MergeIntoTopLevel(ctx, pair[0], pair[1], "audiobook"); err != nil {
			f.t.Fatal(err)
		}
	}
	if _, err := svc.PruneEmptyBookAuthors(ctx, f.lib.ID); err != nil {
		f.t.Fatal(err)
	}
	return len(pairs)
}

// A full scan takes the books apart that an older version has made one of. Each has its own entry
// again, with the progress, the favourites, the edits and the cover.
func TestIntegration_SameTitledAudiobooks_TakenApart(t *testing.T) {
	library := newMissingFixture(t, "audiobook")
	for _, tc := range sameTitled {
		for _, conc := range []scanner.ConcurrencyProvider{oneByOne{}, manyReaders{}} {
			t.Run(tc.name+map[bool]string{true: "/one reader", false: "/many readers"}[conc == oneByOne{}], func(t *testing.T) {
				f := library.newShelf(t, tc.files...)
				if f.mix() == 0 {
					t.Fatal("there is nothing to take apart")
				}
				if got := f.titles(); slices.Equal(got, tc.want) {
					t.Fatalf("for the test, the library has\n  %s", strings.Join(got, "\n  "))
				}
				f.sc = f.newScanner(nil, conc) // the server was updated, and so restarted
				f.scan()
				f.wantBooks("after the scan", tc.want)
				for id, title := range f.was {
					if !f.isFavourite(id) {
						t.Errorf("%s isn't a favourite any more", title)
					}
				}
				f.scan()
				f.sc = f.newScanner(nil, conc)
				f.reprobe()
				f.wantBooks("after two more", tc.want)
			})
		}
	}
}

// edit gives an entry another title, as an admin does.
func (f *shelfFixture) edit(title, to string) {
	f.t.Helper()
	f.exec(`UPDATE media_items SET title = $3, sort_title = $3, locked_fields = locked_fields || '{title}'
		WHERE library_id = $1 AND title = $2 AND deleted_at IS NULL`, f.lib.ID, title, to)
}

// The one that the others are merged into isn't always the oldest, and names, files and books change after
// that. Each book still gets its own entry.
func TestIntegration_SameTitledAudiobooks_ChangedSince(t *testing.T) {
	library := newMissingFixture(t, "audiobook")
	poems := []string{"Jane Austen/Poems/01.flac: One", "Anne Bronte/Poems/01.flac: Eins", "Anne Bronte/Poems/02.flac: Zwei", "Anne Bronte/Poems/03.flac: Drei", "Anne Bronte/Agnes Grey/01.flac: The Parsonage"}
	const agnes = "Anne Bronte / Agnes Grey / 1 The Parsonage"
	for _, tc := range []struct {
		name          string
		files         []string
		before, since func(f *shelfFixture)
		want          []string
	}{
		{"the newer one had the cover", poems, func(f *shelfFixture) {
			f.exec(`UPDATE media_items SET poster_path = NULL WHERE id = $1`, f.above(f.row(f.at("Jane Austen/Poems/01.flac")).MediaItemID)[0])
		}, nil, []string{agnes, "Anne Bronte / Poems / 1 Eins", "Anne Bronte / Poems / 2 Zwei", "Anne Bronte / Poems / 3 Drei", "Jane Austen / Poems / 1 One"}},
		{"the authors have edited names", poems, func(f *shelfFixture) { f.edit("Jane Austen", "J. A."); f.edit("Anne Bronte", "A. B.") }, nil, []string{
			"A. B. <Anne Bronte> / Agnes Grey / 1 The Parsonage", "A. B. <Anne Bronte> / Poems / 1 Eins", "A. B. <Anne Bronte> / Poems / 2 Zwei", "A. B. <Anne Bronte> / Poems / 3 Drei",
			"J. A. <Jane Austen> / Poems / 1 One"}},
		{"the authors have got other names since", poems, nil, func(f *shelfFixture) { f.edit("Jane Austen", "J. A."); f.edit("Anne Bronte", "A. B.") }, []string{
			"A. B. <Anne Bronte> / Agnes Grey / 1 The Parsonage", "A. B. <Anne Bronte> / Poems / 1 Eins", "A. B. <Anne Bronte> / Poems / 2 Zwei", "A. B. <Anne Bronte> / Poems / 3 Drei",
			"J. A. <Jane Austen> / Poems / 1 One"}},
		{"the book has got another title since, and a chapter", poems, nil, func(f *shelfFixture) { f.edit("Poems", "Their Poems"); f.edit("Zwei", "The Second") }, []string{
			agnes, "Anne Bronte / Poems / 1 Eins", "Anne Bronte / Poems / 2 The Second <Zwei>", "Anne Bronte / Poems / 3 Drei", "Jane Austen / Their Poems <Poems> / 1 One"}},
		{"the series has got another title since", []string{"Jane Austen/Emma/CD 1/01.flac: Volume One", "Jane Austen/Persuasion/CD 1/01.flac: Chapter 1", "Jane Austen/Persuasion/CD 1/02.flac: Chapter 2", "Jane Austen/Persuasion/Notes/01.flac: Notes 1"}, nil,
			func(f *shelfFixture) { f.edit("Persuasion", "Persuasion, a Novel") }, []string{
				"Jane Austen / Emma / CD 1 / 1 Volume One", "Jane Austen / Persuasion, a Novel <Persuasion> / CD 1 / 1 Chapter 1", "Jane Austen / Persuasion, a Novel <Persuasion> / CD 1 / 2 Chapter 2",
				"Jane Austen / Persuasion, a Novel <Persuasion> / Notes / 1 Notes 1"}},
		{"the first one is gone", poems, nil, func(f *shelfFixture) { f.move("Jane Austen/Poems/01.flac", "") }, []string{
			agnes, "Anne Bronte / Poems / 1 Eins", "Anne Bronte / Poems / 2 Zwei", "Anne Bronte / Poems / 3 Drei"}},
		{"there is a new file, and its folder is scanned first", poems, nil, func(f *shelfFixture) {
			f.add("Anne Bronte/Poems/04.flac: Vier")
			f.scanFolders("Anne Bronte/Poems/04.flac")
		}, []string{agnes, "Anne Bronte / Poems <new> / 1 Eins <new>, without the progress", "Anne Bronte / Poems <new> / 2 Zwei", "Anne Bronte / Poems <new> / 3 Drei",
			"Anne Bronte / Poems <new> / 4 Vier <new>, without the progress", "Jane Austen / Poems / 1 One"}},
		{"there is a new file, and the entry has an author with an edited name", poems[:4], func(f *shelfFixture) { f.edit("Jane Austen", "J. A.") }, func(f *shelfFixture) {
			f.add("Anne Bronte/Poems/04.flac: Vier")
			f.scanFolders("Anne Bronte/Poems/04.flac")
		}, []string{"Anne Bronte <new> / Poems <new> / 1 Eins <new>, without the progress", "Anne Bronte <new> / Poems <new> / 2 Zwei", "Anne Bronte <new> / Poems <new> / 3 Drei",
			"Anne Bronte <new> / Poems <new> / 4 Vier <new>, without the progress", "J. A. <Jane Austen> / Poems / 1 One"}},
		{"there is another author with that name by now", poems[:4], nil, func(f *shelfFixture) {
			f.add("Anne Bronte/Agnes Grey/01.flac: The Parsonage")
			f.scanFolders("Anne Bronte/Agnes Grey/01.flac")
		}, []string{"Anne Bronte <new> / Agnes Grey <new> / 1 The Parsonage <new>, without the progress",
			"Anne Bronte <new> / Poems <new> / 1 Eins <new>, without the progress", "Anne Bronte <new> / Poems <new> / 2 Zwei", "Anne Bronte <new> / Poems <new> / 3 Drei",
			"Jane Austen / Poems / 1 One"}},
		{"an admin has given the authors one name since", []string{"Frank Herbert/Dune/01.flac: Book One", "Graphic Audio/Dune/01.flac: Book One", "Graphic Audio/Dune/02.flac: Book Two", "Graphic Audio/Sandworms/01.flac: Part 1"}, nil,
			func(f *shelfFixture) { f.edit("Graphic Audio", "frank herbert") }, []string{
				"frank herbert <Graphic Audio> / Dune / 1 Book One", "frank herbert <Graphic Audio> / Dune / 1 Book One", "frank herbert <Graphic Audio> / Dune / 2 Book Two",
				"frank herbert <Graphic Audio> / Sandworms / 1 Part 1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := library.newShelf(t)
			for _, file := range tc.files { // one after the other, so that the first one is the oldest
				f.add(file)
				f.scanFolders(file)
			}
			f.know()
			if tc.before != nil {
				tc.before(f)
			}
			if f.mix() == 0 {
				t.Fatal("there is nothing to take apart")
			}
			f.sc = f.newScanner(nil, manyReaders{})
			if tc.since != nil {
				tc.since(f)
			}
			f.scan()
			f.wantBooks("after the scan", tc.want)
			f.sc = f.newScanner(nil, manyReaders{})
			f.reprobe()
			f.wantBooks("after another one", tc.want)
		})
	}
}

// What is one book stays one, whatever its folders and its author are called.
func TestIntegration_SameTitledAudiobooks_OneBook(t *testing.T) {
	library := newMissingFixture(t, "audiobook")
	for _, tc := range []struct {
		name         string
		first, later string
		then         func(f *shelfFixture)
		want         []string
	}{
		{"an author with two folders", "Jane Austen/Emma/01.flac: Volume One", "Austen, Jane/Emma/02.flac: Volume Two", nil, []string{
			"Jane Austen / Emma / 1 Volume One", "Jane Austen / Emma / 2 Volume Two"}},
		{"an author with initials", "J. R. R. Tolkien/The Hobbit/01.flac: An Unexpected Party", "Tolkien, JRR/The Hobbit/02.flac: Roast Mutton", nil, []string{
			"J R R Tolkien / The Hobbit / 1 An Unexpected Party", "J R R Tolkien / The Hobbit / 2 Roast Mutton"}},
		{"in a series, and not", "Jane Austen/Emma/01.flac: Volume One", "Jane Austen/Novels/Emma/02.flac: Volume Two", nil, []string{
			"Jane Austen / Emma / 1 Volume One", "Jane Austen / Emma / 2 Volume Two"}},
		{"at the top of the library, by one author", "a.flac: Emma by Jane Austen", "b.flac: Emma by Austen, Jane", nil, []string{"Jane Austen / Emma", "Jane Austen / Emma"}},
		{"in one folder, by two authors in the tags", "Sarah J. Maas/Silver Flames/01.flac: Chapter 1", "Sarah J. Maas/Silver Flames/02.flac: Chapter 2", func(f *shelfFixture) {
			// as up to v2.4
			var author, book uuid.UUID
			f.one(&author, `INSERT INTO media_items (library_id, type, title, sort_title) VALUES ($1, 'book_author', 'Graphic Audio LLC.', 'graphic audio llc.') RETURNING id`, f.lib.ID)
			f.one(&book, `INSERT INTO media_items (library_id, type, title, sort_title, original_title, parent_id) VALUES ($1, 'audiobook', 'Silver Flames', 'silver flames', 'Graphic Audio LLC.', $2) RETURNING id`, f.lib.ID, author)
			f.exec(`UPDATE media_items SET parent_id = $1 WHERE id = $2`, book, f.row(f.at("Sarah J. Maas/Silver Flames/02.flac")).MediaItemID)
		}, []string{"Sarah J Maas / Silver Flames / 1 Chapter 1", "Sarah J Maas / Silver Flames / 2 Chapter 2"}},
		{"an admin gives two authors one name", "Frank Herbert/Dune/01.flac: Book One", "Graphic Audio/Dune/02.flac: Book Two", func(f *shelfFixture) {
			f.edit("Graphic Audio", "frank herbert")
		}, []string{"frank herbert <Graphic Audio> / Dune / 1 Book One", "frank herbert <Graphic Audio> / Dune / 2 Book Two"}},
		{"an admin gives two series one name", "Isaac Asimov/Foundation/Book 1/01.flac: The Psychohistorians", "Isaac Asimov/Foundation Series/Book 1/02.flac: The Encyclopedists", func(f *shelfFixture) {
			f.edit("Foundation Series", "Foundation")
		}, []string{"Isaac Asimov / Foundation <Foundation Series> / Book 1 / 1 The Psychohistorians", "Isaac Asimov / Foundation <Foundation Series> / Book 1 / 2 The Encyclopedists"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := library.newShelf(t)
			for _, file := range []string{tc.first, tc.later} {
				f.add(file)
				f.scanFolders(file)
			}
			f.know()
			if tc.then != nil {
				tc.then(f)
				f.scan()
			}
			f.wantBooks("after the scan", tc.want)
			f.sc = f.newScanner(nil, manyReaders{})
			f.scan()
			f.reprobe()
			f.wantBooks("after two more", tc.want)
		})
	}
}

// Each book has its own cover again, and so has its author. The one that was made for the merged book lies
// with the files of the other one now and then, and goes, or it goes along if somebody has chosen it.
func TestIntegration_SameTitledAudiobooks_Covers(t *testing.T) {
	library := newMissingFixture(t, "audiobook")
	const own = "Anne Bronte blue, Jane Austen red, Poems blue, Poems red"
	for _, tc := range []struct {
		name  string
		cover []byte // in the folder of the other book; nil for none
		want  string
	}{
		{"as they were", nil, own},
		{"one from the files of the other book", plate(t, "blue", 90), own},
		{"one that somebody has chosen", []byte("chosen"), "Anne Bronte blue, Jane Austen chosen, Poems blue, Poems chosen"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := library.newShelf(t, "Jane Austen/Poems/01.flac: One", "Jane Austen/Poems/02.flac: Two")
			f.add("Anne Bronte/Poems/01.flac: Eins", "Anne Bronte/Poems/03.flac: Drei")
			f.besides("Anne Bronte/Poems/cover.jpg", "blue")
			f.scan()
			if got := f.covers(); got != own {
				t.Fatalf("for the test, the covers are %s", got)
			}
			f.mix()
			above := f.above(f.row(f.at("Jane Austen/Poems/01.flac")).MediaItemID)
			if tc.cover != nil {
				was := f.posterFile(above[0])
				if err := os.Remove(was); err != nil {
					t.Fatal(err)
				}
				at := "Anne Bronte/Poems/" + filepath.Base(was)
				writeOld(t, f.at(at), tc.cover)
				f.exec(`UPDATE media_items SET poster_path = $1 WHERE id = ANY($2)`, at, above)
			}
			f.sc = f.newScanner(nil, manyReaders{})
			for _, when := range []string{"after the scan", "after another one"} {
				f.scan()
				if got := f.covers(); got != tc.want {
					t.Errorf("%s, the covers are %s, want %s", when, got, tc.want)
				}
				if got := f.uselessCovers(); len(got) > 0 {
					t.Errorf("%s, there are still %q", when, got)
				}
				if got := filepath.Dir(f.posterFile(above[0])); got != f.at("Jane Austen/Poems") {
					t.Errorf("%s, the cover lies in %s", when, got)
				}
			}
		})
	}
}

// Nothing says who wrote a book at the top of the library that has no tags. It isn't the one of an author with
// its title, as it was up to v3.2.1.
func TestIntegration_SameTitledAudiobooks_WithoutAnAuthor(t *testing.T) {
	f := newMissingFixture(t, "audiobook").newShelf(t, "Jane Austen/Poems/01.flac: One")
	writeVorbisFLAC(t, f.at("Poems.flac"), "COMMENT=no tags")
	writeVorbisFLAC(t, f.at("Poems.m4b"), "COMMENT=the same book in another format")
	f.besides("cover.jpg", "red")
	want := []string{"Jane Austen / Poems / 1 One", "Poems", "Poems"}
	f.scan()
	f.scan()
	f.know()
	f.wantBooks("after two scans", want)
	loose := f.row(f.at("Poems.flac")).MediaItemID
	if other := f.row(f.at("Poems.m4b")).MediaItemID; other != loose {
		t.Error("the two formats have an entry each")
	}

	f.exec(`UPDATE media_files SET media_item_id = $1 WHERE media_item_id = $2`, f.above(f.row(f.at("Jane Austen/Poems/01.flac")).MediaItemID)[0], loose)
	f.exec(`DELETE FROM media_items WHERE id = $1`, loose)
	f.sc = f.newScanner(nil, manyReaders{})
	f.scan()
	want = []string{"Jane Austen / Poems / 1 One", "Poems <new>, without the progress", "Poems <new>, without the progress"}
	f.wantBooks("after the update", want)
	f.scan()
	f.wantBooks("after another scan", want)
}

// A book that was deleted in the app stays deleted. Its files are there again, and have another entry.
func TestIntegration_SameTitledAudiobooks_DeletedInTheApp(t *testing.T) {
	poems := []string{"Anne Bronte/Poems/01.flac: Eins", "Anne Bronte/Poems/02.flac: Zwei"}
	f := newMissingFixture(t, "audiobook").newShelf(t, append([]string{"Jane Austen/Poems/01.flac: One"}, poems...)...)
	bookOf := func(file string) uuid.UUID { return f.above(f.row(f.at(file)).MediaItemID)[0] }
	deleted := bookOf("Anne Bronte/Poems/01.flac")
	f.deleteInApp(deleted)
	if err := os.RemoveAll(f.at("Anne Bronte")); err != nil {
		t.Fatal(err)
	}
	f.scan()
	f.add(poems...)
	f.scan()
	again := bookOf("Anne Bronte/Poems/01.flac")
	if again == deleted {
		t.Fatal("for the test, it has the deleted entry")
	}
	f.know()
	f.mix()
	f.sc = f.newScanner(nil, manyReaders{})
	f.scan()
	if got := bookOf("Anne Bronte/Poems/01.flac"); got != again {
		t.Errorf("the book is on another entry; on the deleted one: %v", got == deleted)
	}
	f.wantBooks("after the scan", []string{"Anne Bronte / Poems / 1 Eins", "Anne Bronte / Poems / 2 Zwei", "Jane Austen / Poems / 1 One"})
}
