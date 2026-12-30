//go:build integration

// What a library knows of its items by which another copy of one is recognized:
// of those that it has hidden, as their files are missing (ListRememberedItems),
// and of those that are there (ListItemFilePaths).
// Run with: go test -tags=integration ./internal/db/gen/...
package gen_test

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/db/gen"
	"github.com/onscreen/onscreen/internal/testdb"
)

func TestRememberedItems_Integration(t *testing.T) {
	pool := testdb.New(t)
	q := gen.New(pool)
	ctx := context.Background()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	library := func(kind string) uuid.UUID {
		t.Helper()
		id := seedLibrary(ctx, t, q, kind+"-"+uuid.NewString()[:8])
		exec(`UPDATE libraries SET type = $2 WHERE id = $1`, id, kind)
		return id
	}
	// item adds an item, hidden or not, with these files. A name that starts with
	// "-" is one that is missing.
	item := func(library uuid.UUID, parent *uuid.UUID, kind, title string, number any, hidden bool, files ...string) uuid.UUID {
		t.Helper()
		var id uuid.UUID
		if err := pool.QueryRow(ctx, `
			INSERT INTO media_items (library_id, parent_id, type, title, sort_title, index, deleted_at)
			VALUES ($1, $2, $3, $4, $4, $5, CASE WHEN $6 THEN NOW() END) RETURNING id`,
			library, parent, kind, title, number, hidden).Scan(&id); err != nil {
			t.Fatal(err)
		}
		for _, name := range files {
			path := fmt.Sprintf("/%s/%s", library, name[1:])
			file := seedMediaFile(ctx, t, q, id, path)
			if name[0] == '-' {
				if err := q.MarkMediaFileMissing(ctx, file); err != nil {
					t.Fatal(err)
				}
			}
		}
		return id
	}

	shows := library("show")
	gone := item(shows, nil, "show", "Gone", nil, true)
	exec(`UPDATE media_items SET original_title = 'Weg', year = 2020, tmdb_id = 7 WHERE id = $1`, gone)
	goneS1 := item(shows, &gone, "season", "Season 1", 1, true)
	goneS2 := item(shows, &gone, "season", "Season 2", 2, true)
	e1 := item(shows, &goneS1, "episode", "Episode 1", 1, true, "-1.mkv", "-1b.mkv")
	e2 := item(shows, &goneS1, "episode", "Episode 2", 2, true, "-2.mkv")
	item(shows, &goneS1, "episode", "Episode 3", 3, true)          // deleted in the app: no files
	item(shows, &goneS2, "episode", "Episode 1", 1, true)          // the same, and so is all of season 2
	item(shows, nil, "show", "Deleted", nil, true)                 // the same
	there := item(shows, nil, "show", "There", nil, false)         // has one episode that is missing
	thereS1 := item(shows, &there, "season", "Season 1", 1, false) //
	item(shows, &thereS1, "episode", "Episode 1", 1, false, "+3.mkv", "-3b.mkv")
	missing := item(shows, &thereS1, "episode", "Episode 2", 2, true, "-4.mkv")
	item(library("show"), nil, "show", "Elsewhere", nil, true, "-5.mkv")
	item(shows, nil, "show", "Merged into another", nil, true, "+7.mkv")
	recordings := library("dvr")
	item(recordings, nil, "movie", "News", nil, true, "-6.mkv")

	rows, err := q.ListRememberedItems(ctx, shows)
	if err != nil {
		t.Fatal(err)
	}
	got := map[uuid.UUID]gen.ListRememberedItemsRow{}
	for _, r := range rows {
		got[r.ID] = r
	}
	path := func(names ...string) (out []string) {
		for _, name := range names {
			out = append(out, fmt.Sprintf("/%s/%s", shows, name))
		}
		return out
	}
	for id, files := range map[uuid.UUID][]string{
		gone: path("1.mkv", "1b.mkv", "2.mkv"), goneS1: path("1.mkv", "1b.mkv", "2.mkv"),
		e1: path("1.mkv", "1b.mkv"), e2: path("2.mkv"), missing: path("4.mkv"),
	} {
		r, ok := got[id]
		slices.Sort(r.FilePaths) // the database sorts by its language: "1b.mkv" before "1.mkv" in English
		if !ok || !slices.Equal(r.FilePaths, files) {
			t.Errorf("item %v (%v): files %q, want %q", id, ok, r.FilePaths, files)
		}
	}
	if len(rows) != 5 {
		t.Errorf("%d items, want 5: %+v", len(rows), rows)
	}
	if len(rows) > 0 && rows[0].ID != gone {
		t.Errorf("%s comes first, want the item that has been matched", rows[0].Title)
	}
	if r := got[gone]; r.Type != "show" || r.Title != "Gone" || r.OriginalTitle == nil || *r.OriginalTitle != "Weg" ||
		r.Year == nil || *r.Year != 2020 || r.TmdbID == nil || *r.TmdbID != 7 || r.ParentID.Valid || r.Index != nil {
		t.Errorf("the show is %+v", r)
	}
	if r := got[e2]; r.Type != "episode" || r.Index == nil || *r.Index != 2 || !r.ParentID.Valid || r.ParentID.Bytes != goneS1 || r.DiscNumber != nil {
		t.Errorf("the episode is %+v", r)
	}

	// Of a live show, the files of its episodes that are there count.
	exec(`UPDATE media_items SET tmdb_id = 8 WHERE id = $1`, there)
	item(shows, nil, "show", "No files", nil, false)
	live, err := q.ListItemFilePaths(ctx, gen.ListItemFilePathsParams{LibraryID: shows, Type: "show"})
	if err != nil || len(live) != 1 || live[0].ID != there || live[0].Type != "show" || live[0].TmdbID == nil || *live[0].TmdbID != 8 || !slices.Equal(live[0].FilePaths, path("3.mkv")) {
		t.Errorf("live shows: %+v, %v; want the one with its episode's file", live, err)
	}
	films := library("movie")
	film := item(films, nil, "movie", "Film", nil, false, "+8.mkv", "+9.mkv", "-10.mkv")
	item(films, nil, "home_video", "Another type", nil, false, "+11.mkv")
	if live, err := q.ListItemFilePaths(ctx, gen.ListItemFilePathsParams{LibraryID: films, Type: "movie"}); err != nil || len(live) != 1 || live[0].ID != film || len(live[0].FilePaths) != 2 || live[0].TmdbID != nil {
		t.Errorf("live films: %+v, %v; want the one with two files", live, err)
	}
	item(recordings, nil, "movie", "Quiz", nil, false, "+12.mkv")
	if live, err := q.ListItemFilePaths(ctx, gen.ListItemFilePathsParams{LibraryID: recordings, Type: "movie"}); err != nil || len(live) != 0 {
		t.Errorf("%d live recordings (%v), want none", len(live), err)
	}

	// Another "News" is another recording.
	if rows, err := q.ListRememberedItems(ctx, recordings); err != nil || len(rows) != 0 {
		t.Errorf("a DVR library remembers %d items (%v), want none", len(rows), err)
	}
}
