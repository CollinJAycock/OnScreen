//go:build integration

// Audiobooks with one title: which ones a scan has to look at, and what it brings back of one that an older
// version has merged into another one.
//
// Run with: go test -tags "dev integration" -run Integration ./internal/db/gen/...
package gen_test

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/db/gen"
)

// file adds one to a chapter, or to a book.
func (b *bookShelf) file(item uuid.UUID, path string) uuid.UUID {
	b.t.Helper()
	id := seedMediaFile(context.Background(), b.t, b.q, item, path)
	b.exec(`UPDATE media_files SET created_at = '2026-01-01'::timestamptz + (SELECT count(*) FROM media_files) * interval '1 hour' WHERE id = $1`, id)
	return id
}

func (b *bookShelf) hide(ids ...uuid.UUID) {
	b.t.Helper()
	b.exec(`UPDATE media_items SET deleted_at = NOW() WHERE id = ANY($1)`, ids)
}

// live lists the titles of what is below an item and isn't hidden, with their numbers.
func (b *bookShelf) live(item uuid.UUID) (titles string) {
	b.t.Helper()
	if err := b.pool.QueryRow(context.Background(), `SELECT COALESCE(string_agg(COALESCE(index || ' ', '') || title, ', ' ORDER BY index, title), '')
		FROM media_items WHERE parent_id = $1 AND deleted_at IS NULL`, item).Scan(&titles); err != nil {
		b.t.Fatal(err)
	}
	return titles
}

func TestListAudiobooksOfOneTitle_Integration(t *testing.T) {
	b := newBookShelf(t)
	austen, bronte := b.item("book_author", "Jane Austen", uuid.Nil, -1), b.item("book_author", "Anne Bronte", uuid.Nil, -1)
	novels := b.item("book_series", "Novels", austen, -1)
	names := map[uuid.UUID]string{}
	book := func(name, title string, parent uuid.UUID, files ...string) uuid.UUID {
		id := b.item("audiobook", title, parent, -1)
		b.exec(`UPDATE media_items SET created_at = '2026-01-01'::timestamptz + $2 * interval '1 hour' WHERE id = $1`, id, len(names))
		for _, path := range files {
			if strings.HasSuffix(path, ".m4b") {
				b.file(id, path)
			} else {
				b.file(b.item("audiobook_chapter", path, id, -1), path)
			}
		}
		names[id] = name
		return id
	}
	first := book("first", "Poems", austen, "/b/Jane Austen/Poems/01.mp3")
	b.exec(`UPDATE media_items SET original_title = 'Jane Austen', year = 1816 WHERE id = $1`, first)
	poster := book("poster", "The Poems", bronte, "/b/Anne Bronte/Poems/01.mp3")
	b.exec(`UPDATE media_items SET poster_path = 'a.jpg' WHERE id = $1`, poster)
	edited := book("edited", "Poems (2010)", novels, "/b/Jane Austen/Novels/Poems.m4b")
	b.exec(`UPDATE media_items SET locked_fields = '{summary}' WHERE id = $1`, edited)
	book("alone", "Emma", austen, "/b/Jane Austen/Emma/01.mp3")
	empty := book("without files", "Poems", austen)
	gone := book("gone", "Poems", bronte, "/b/gone/01.mp3")
	b.exec(`UPDATE media_files SET status = 'missing' WHERE file_path LIKE '/b/gone/%'`)
	b.hide(book("hidden", "Poems", austen, "/b/hidden/01.mp3"))
	book("東京", "東京", austen, "/b/tokyo/01.mp3")
	book("大阪", "大阪", austen, "/b/osaka/01.mp3")

	list := func() (out []string) {
		t.Helper()
		rows, err := b.q.ListAudiobooksOfOneTitle(context.Background(), b.lib)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range rows {
			line := []string{names[r.ID], r.TitleKey, r.FirstAuthor, r.Author, r.Series}
			if r.Year != nil {
				line = append(line, "with a year")
			}
			if r.AuthorID.Valid != (r.Author != "") || r.SeriesID.Valid != (r.Series != "") {
				t.Errorf("%s has the author %v and the series %v", names[r.ID], r.AuthorID, r.SeriesID)
			}
			out = append(out, strings.Join(line, "|"))
		}
		return out
	}
	lines := map[string]string{
		"edited": "edited|poems||Jane Austen|Novels",
		"poster": "poster|poems||Anne Bronte|",
		"first":  "first|poems|Jane Austen|Jane Austen||with a year",
	}
	if got, want := list(), []string{lines["edited"], lines["poster"], lines["first"]}; !slices.Equal(got, want) {
		t.Errorf("got\n  %s, want\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
	b.exec(`UPDATE media_items SET locked_fields = '{}' WHERE id = $1`, edited)
	b.exec(`UPDATE media_items SET tmdb_id = 1 WHERE id = $1`, edited)
	for _, tc := range []struct {
		name   string
		change string
		id     uuid.UUID
		want   [3]string
	}{
		{"nothing is edited", `SELECT $1::uuid`, austen, [3]string{"poster", "edited", "first"}},
		{"the series is", `UPDATE media_items SET locked_fields = '{title}' WHERE id = $1`, novels, [3]string{"edited", "poster", "first"}},
		{"the author is, too", `UPDATE media_items SET locked_fields = '{title}' WHERE id = $1`, austen, [3]string{"edited", "first", "poster"}},
	} {
		b.exec(tc.change, tc.id)
		if got, want := list(), []string{lines[tc.want[0]], lines[tc.want[1]], lines[tc.want[2]]}; !slices.Equal(got, want) {
			t.Errorf("%s: got\n  %s, want\n  %s", tc.name, strings.Join(got, "\n  "), strings.Join(want, "\n  "))
		}
	}
	b.hide(first, edited, gone, empty)
	if got := list(); len(got) > 0 {
		t.Errorf("with only one left with that title, got %q", got)
	}
}

func TestListAudiobooksOfOneFolder_Integration(t *testing.T) {
	b := newBookShelf(t)
	names := map[uuid.UUID]string{}
	book := func(name string, parent uuid.UUID, files ...string) uuid.UUID {
		id := b.item("audiobook", name, parent, -1)
		b.exec(`UPDATE media_items SET created_at = '2026-01-01'::timestamptz + $2 * interval '1 hour' WHERE id = $1`, id, len(names))
		for _, path := range files {
			if strings.HasSuffix(path, ".m4b") {
				b.file(id, path)
			} else {
				b.file(b.item("audiobook_chapter", path, id, -1), path)
			}
		}
		names[id] = name
		return id
	}
	want := func(when string, want ...string) {
		t.Helper()
		rows, err := b.q.ListAudiobooksOfOneFolder(context.Background(), b.lib)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, r := range rows {
			got = append(got, names[r.LoserID]+" into "+names[r.SurvivorID])
		}
		if slices.Sort(got); !slices.Equal(got, want) {
			t.Errorf("%s, got %q, want %q", when, got, want)
		}
	}
	author, edited := b.item("book_author", "Jane Austen", uuid.Nil, -1), b.item("book_author", "J. A.", uuid.Nil, -1)
	b.exec(`UPDATE media_items SET locked_fields = '{title}' WHERE id = $1`, edited)
	series := b.item("book_series", "Novels", edited, -1)
	book("one", author, "/b/one/01.mp3", "/b/one/02.mp3")
	two := book("two", author, "/b/one/03.mp3")
	book("of Windows", author, `C:\b\one\01.mp3`)
	book("of Windows, too", author, `C:\b\one\02.mp3`, `C:\b\one\03.mp3`)
	book("alone", author, "/b/two/01.mp3")
	book("in two folders", author, "/b/one/04.mp3", "/b/three/01.mp3")
	book("in one file", author, "/b/one/Emma.m4b")
	book("in another one", author, "/b/one/Persuasion.m4b")
	b.hide(book("hidden", author, "/b/two/02.mp3"))
	gone := book("gone", author, "/b/two/03.mp3")
	b.exec(`UPDATE media_files SET status = 'missing' WHERE file_path = '/b/two/03.mp3'`)
	want("by age", "of Windows, too into of Windows", "two into one")
	b.exec(`UPDATE media_items SET tmdb_id = 1 WHERE id = $1`, two)
	want("with an ID", "of Windows, too into of Windows", "one into two")
	three := book("three", author, "/b/one/05.mp3")
	b.exec(`UPDATE media_items SET poster_path = 'a.jpg' WHERE id = $1`, three)
	want("with a cover", "of Windows, too into of Windows", "one into three", "two into three")
	four := book("four", series, "/b/one/06.mp3")
	want("by an edited author, in a series", "of Windows, too into of Windows", "one into four", "three into four", "two into four")
	b.hide(three, four, two)
	b.exec(`UPDATE media_files SET status = 'active' WHERE file_path = '/b/two/03.mp3'`)
	b.exec(`UPDATE media_items SET locked_fields = '{summary}' WHERE id = $1`, gone)
	want("back, and edited", "alone into gone", "of Windows, too into of Windows")
}

func TestListSpreadAudiobooks_Integration(t *testing.T) {
	b := newBookShelf(t)
	names := map[uuid.UUID]string{}
	book := func(title string, chapters map[string][]string, files ...string) {
		id := b.item("audiobook", title, uuid.Nil, -1)
		b.exec(`UPDATE media_items SET created_at = '2026-01-01'::timestamptz + $2 * interval '1 hour' WHERE id = $1`, id, len(names))
		names[id] = title
		for _, path := range files {
			names[b.file(id, path)] = path
		}
		for _, chapter := range slices.Sorted(maps.Keys(chapters)) {
			item := b.item("audiobook_chapter", chapter, id, -1)
			names[item] = chapter
			for _, path := range chapters[chapter] {
				names[b.file(item, path)] = path
			}
		}
	}
	book("in one folder", map[string][]string{"A": {"/b/one/01.mp3", "/b/one/01.m4b"}, "B": {"/b/one/02.mp3"}})
	book("in two", map[string][]string{"C": {"/b/two/01.mp3", "/b/three/01.mp3"}, "D": {"/b/two/02.mp3"}})
	book("in two of Windows", map[string][]string{"E": {`C:\b\four\01.mp3`}, "F": {`C:\b\five\02.mp3`}})
	book("in one file", nil, "/b/six.mp3")
	book("in two files", nil, "/b/seven.mp3", "/b/seven.m4b")
	book("in a file and a folder", map[string][]string{"G": {"/b/eight/01.mp3"}}, "/b/eight.m4b")
	book("in a missing one", map[string][]string{"H": {"/b/nine/01.mp3"}, "I": {"/b/missing/02.mp3"}})
	b.exec(`UPDATE media_files SET status = 'missing' WHERE file_path LIKE '/b/missing/%'`)
	book("with a hidden chapter", map[string][]string{"J": {"/b/ten/01.mp3"}, "K": {"/b/eleven/02.mp3"}})
	b.exec(`UPDATE media_items SET deleted_at = NOW() WHERE title = 'K'`)
	book("hidden", map[string][]string{"L": {"/b/twelve/01.mp3"}, "M": {"/b/thirteen/02.mp3"}})
	b.exec(`UPDATE media_items SET deleted_at = NOW() WHERE title = 'hidden'`)
	b.exec(`UPDATE media_items SET index = 7 WHERE title = 'D'`)

	rows, err := b.q.ListSpreadAudiobooks(context.Background(), b.lib)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for i, r := range rows {
		line := names[r.BookID] + ": " + names[r.ItemID] + " " + r.FilePath
		if r.Index != nil {
			line = fmt.Sprint(line, ", number ", *r.Index)
		}
		if got = append(got, line); names[r.FileID] != r.FilePath {
			t.Errorf("%s has the ID of %s", r.FilePath, names[r.FileID])
		}
		if i > 0 && rows[i-1].BookID == r.BookID && !rows[i-1].CreatedAt.Time.Before(r.CreatedAt.Time) {
			t.Errorf("%s comes after a newer one", r.FilePath)
		}
	}
	want := []string{
		"in two: C /b/two/01.mp3", "in two: C /b/three/01.mp3", "in two: D /b/two/02.mp3, number 7",
		`in two of Windows: E C:\b\four\01.mp3`, `in two of Windows: F C:\b\five\02.mp3`,
		"in two files: in two files /b/seven.mp3", "in two files: in two files /b/seven.m4b",
		"in a file and a folder: in a file and a folder /b/eight.m4b", "in a file and a folder: G /b/eight/01.mp3",
	}
	if !slices.Equal(got, want) {
		t.Errorf("got\n  %s, want\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
	if rows, err = b.q.ListSpreadAudiobooks(context.Background(), seedLibrary(context.Background(), t, b.q, "other-"+uuid.NewString()[:8])); err != nil || len(rows) > 0 {
		t.Errorf("another library has %v, %v", rows, err)
	}
}

func TestListAudiobookNamesakes_Integration(t *testing.T) {
	b := newBookShelf(t)
	austen := b.item("book_author", "Jane Austen", uuid.Nil, -1)
	emma, notes := b.item("book_series", "Emma", austen, -1), b.item("book_series", "Notes", austen, -1)
	b.exec(`UPDATE media_items SET locked_fields = '{title}' WHERE id = $1`, notes)
	titles := map[uuid.UUID]string{}
	for i, book := range []struct {
		title  string
		parent uuid.UUID
	}{{"CD 1", emma}, {"cd-1", notes}, {"CD 1", austen}, {"Poems", uuid.Nil}, {"CD 2", emma}, {"東京", austen}} {
		id := b.item("audiobook", book.title, book.parent, -1)
		b.exec(`UPDATE media_items SET created_at = '2026-01-01'::timestamptz - $2 * interval '1 hour' WHERE id = $1`, id, i)
		titles[id] = book.title
		if book.title == "cd-1" {
			b.hide(id, b.item("audiobook_chapter", "Two", id, 2), b.item("audiobook_chapter", "One", id, 1), b.item("audiobook_chapter", "None", id, -1))
			b.item("audiobook_chapter", "Three", id, 3)
			b.exec(`UPDATE media_items SET original_title = 'J. A.' WHERE id = $1`, id)
		}
	}
	b.item("audiobook_chapter", "Poems", emma, -1)
	rows, err := b.q.ListAudiobookNamesakes(context.Background(), gen.ListAudiobookNamesakesParams{LibraryID: b.lib, Titles: []string{"CD 1", "Poems", "大阪"}})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, r := range rows {
		line := []string{titles[r.ID], r.FirstAuthor, r.Author, r.Series}
		if r.SeriesRetitled {
			line = append(line, "edited")
		}
		if r.DeletedAt.Valid {
			line = append(line, "hidden")
		}
		if len(r.HiddenChapters) > 0 {
			line = append(line, fmt.Sprint(r.HiddenChapters))
		}
		if r.AuthorID.Valid != (r.Author != "") || r.SeriesID.Valid != (r.Series != "") {
			t.Errorf("%s has the author %v and the series %v", titles[r.ID], r.AuthorID, r.SeriesID)
		}
		got = append(got, strings.Join(line, "|"))
	}
	if want := []string{"Poems|||", "CD 1||Jane Austen|", "cd-1|J. A.|Jane Austen|Notes|edited|hidden|[1 2]", "CD 1||Jane Austen|Emma"}; !slices.Equal(got, want) {
		t.Errorf("got\n  %s, want\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
}

func TestRestoreAudiobookChapters_Integration(t *testing.T) {
	b := newBookShelf(t)
	book, other := b.item("audiobook", "Poems", uuid.Nil, -1), b.item("audiobook", "Other", uuid.Nil, -1)
	add := func(title string, in uuid.UUID, number int32) uuid.UUID {
		return b.item("audiobook_chapter", title, in, number)
	}
	b.hide(add("One", book, 1), add("Two", book, 2), add("Three", book, 3), add("Four", book, 4), add("LOOSE", book, -1))
	b.hide(add("Two, again", book, 2), add("Note", book, -1), add("Note", book, -1), add("Not of this book", other, 1))
	add("The first one", book, 1)
	going := []uuid.UUID{add("Drei", other, 3), add("four", other, -1), add("Loose", other, 7)}
	if err := b.q.RestoreAudiobookChapters(context.Background(), gen.RestoreAudiobookChaptersParams{BookID: book, Going: going}); err != nil {
		t.Fatal(err)
	}
	if got := b.live(book); got != "1 The first one, 2 Two, Note" {
		t.Errorf("the book has %s", got)
	}
	if got := b.live(other); got != "3 Drei, 7 Loose, four" {
		t.Errorf("the other one has %s", got)
	}
	if err := b.q.RestoreAudiobookChapters(context.Background(), gen.RestoreAudiobookChaptersParams{BookID: book, Going: nil}); err != nil {
		t.Fatal(err)
	}
	if got := b.live(book); got != "1 The first one, 2 Two, 3 Three, 4 Four, LOOSE, Note" {
		t.Errorf("without the others, the book has %s", got)
	}
}

func TestListRetitledBooks_Integration(t *testing.T) {
	b := newBookShelf(t)
	names := map[uuid.UUID]string{}
	item := func(kind, title string, parent uuid.UUID, edited string) uuid.UUID {
		id := b.item(kind, title, parent, -1)
		names[id] = title
		b.exec(`UPDATE media_items SET locked_fields = $2 WHERE id = $1`, id, "{"+edited+"}")
		if kind == "audiobook" {
			b.exec(`UPDATE media_items SET original_title = 'by ' || title WHERE id = $1 AND title <> 'Letters'`, id)
		}
		return id
	}
	file := func(on uuid.UUID, path string) { names[b.file(on, path)] = path }
	chapter := func(book uuid.UUID, path string) uuid.UUID {
		id := item("audiobook_chapter", path, book, "")
		file(id, path)
		return id
	}
	jane := item("book_author", "Jane", uuid.Nil, "summary,title")
	novels := item("book_series", "Novels", jane, "")
	emma := item("audiobook", "Emma", novels, "title")
	chapter(emma, "/b/Jane/Novels/Emma/02.mp3")
	chapter(emma, "/b/Jane/Novels/Emma/01.mp3")
	chapter(emma, `C:\b\Emma\01.mp3`)
	b.exec(`UPDATE media_files SET status = 'missing' WHERE file_path = $1`, names[b.lastFile()])
	b.hide(chapter(emma, "/b/Jane/hidden/01.mp3"))
	file(item("audiobook", "Letters", jane, "summary"), "/b/Jane/Letters.m4b")
	file(item("audiobook", "Poems", jane, ""), "/b/Jane/Poems.m4b")
	item("audiobook", "Without files", jane, "title")
	b.hide(item("book_author", "Hidden", uuid.Nil, "title"))
	anne := item("book_author", "Anne", uuid.Nil, "")
	works := item("book_series", "Works", anne, "title")
	chapter(item("audiobook", "Agnes", works, ""), `C:\b\Anne\Works\Agnes\01.mp3`)
	chapter(item("audiobook", "Wildfell", anne, ""), "/b/Anne/Wildfell/01.mp3")
	chapter(item("audiobook", "Alone", uuid.Nil, "title"), "/b/Alone/01.mp3")
	item("track", "A song", uuid.Nil, "title")

	rows, err := b.q.ListRetitledBooks(context.Background(), b.lib)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, r := range rows {
		if names[r.FileID] != r.FilePath || !r.CreatedAt.Valid {
			t.Errorf("%s has the ID of %s, and is from %v", r.FilePath, names[r.FileID], r.CreatedAt)
		}
		got = append(got, strings.Join([]string{r.RetitledType, names[r.RetitledID], names[r.BookID], r.FirstAuthor, r.FilePath}, "|"))
	}
	slices.Sort(got)
	want := []string{
		"audiobook|Alone|Alone|by Alone|/b/Alone/01.mp3",
		"audiobook|Emma|Emma|by Emma|/b/Jane/Novels/Emma/02.mp3", // the oldest one
		"book_author|Jane|Emma|by Emma|/b/Jane/Novels/Emma/02.mp3",
		"book_author|Jane|Letters||/b/Jane/Letters.m4b",
		"book_author|Jane|Poems|by Poems|/b/Jane/Poems.m4b",
		`book_series|Works|Agnes|by Agnes|C:\b\Anne\Works\Agnes\01.mp3`,
	}
	if !slices.Equal(got, want) {
		t.Errorf("got\n  %s, want\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
}

// lastFile is the newest one.
func (b *bookShelf) lastFile() (id uuid.UUID) {
	b.t.Helper()
	if err := b.pool.QueryRow(context.Background(), `SELECT id FROM media_files ORDER BY created_at DESC LIMIT 1`).Scan(&id); err != nil {
		b.t.Fatal(err)
	}
	return id
}

// An entry that an admin has given the title of another one is the one that stays.
func TestListDuplicates_RetitledBooks_Integration(t *testing.T) {
	b := newBookShelf(t)
	ctx := context.Background()
	named := func(kind, title string, parent uuid.UUID, edited bool) uuid.UUID {
		id := b.item(kind, title, parent, -1)
		if edited {
			b.exec(`UPDATE media_items SET locked_fields = '{title}' WHERE id = $1`, id)
		} else {
			b.exec(`UPDATE media_items SET poster_path = 'a.jpg', tmdb_id = 1, year = 2000 WHERE id = $1`, id)
		}
		return id
	}
	want := func(kind string, loser, survivor, gotLoser, gotSurvivor uuid.UUID) {
		t.Helper()
		if gotLoser != loser || gotSurvivor != survivor {
			t.Errorf("%s: the edited one stays: %v", kind, gotSurvivor == survivor)
		}
	}
	for _, kind := range []string{"book_author", "movie"} {
		other, edited := named(kind, "Frank Herbert", uuid.Nil, false), named(kind, "frank herbert", uuid.Nil, true)
		survivor, loser := edited, other
		if kind == "movie" {
			survivor, loser = other, edited
		}
		all, err := b.q.ListDuplicateTopLevelItems(ctx, gen.ListDuplicateTopLevelItemsParams{Type: kind, LibraryID: pgID(b.lib)})
		if err != nil || len(all) != 1 {
			t.Fatalf("%s: %v, %v", kind, all, err)
		}
		want(kind, loser, survivor, all[0].LoserID, all[0].SurvivorID)
		some, err := b.q.ListDuplicateTopLevelItemsIn(ctx, gen.ListDuplicateTopLevelItemsInParams{ItemIds: []uuid.UUID{other}, ItemType: kind, LibraryID: b.lib})
		if err != nil || len(some) != 1 {
			t.Fatalf("%s: %v, %v", kind, some, err)
		}
		want(kind, loser, survivor, some[0].LoserID, some[0].SurvivorID)
	}
	author := b.item("book_author", "Isaac Asimov", uuid.Nil, -1)
	for _, kind := range []string{"book_series", "audiobook", "album"} {
		other, edited := named(kind, "Foundation", author, false), named(kind, "foundation", author, true)
		survivor, loser := edited, other
		if kind == "album" {
			survivor, loser = other, edited
		}
		rows, err := b.q.ListDuplicateChildItems(ctx, gen.ListDuplicateChildItemsParams{Type: kind, ParentID: pgID(author)})
		if err != nil || len(rows) != 1 {
			t.Fatalf("%s: %v, %v", kind, rows, err)
		}
		want(kind, loser, survivor, rows[0].LoserID, rows[0].SurvivorID)
	}
}
