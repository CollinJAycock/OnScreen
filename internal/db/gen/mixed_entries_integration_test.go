//go:build integration

// The queries by which a scan finds files that share an item with something else,
// and puts them right: the shows in a folder (ListShowsInFolder) and in a library
// (ListShowFiles) with their files, the items with several files
// (ListItemsWithSeveralFiles), an episode that moves to another show (MoveEpisode)
// and a video that leaves an event folder (LeaveEventCollections).
// Run with: go test -tags=integration ./internal/db/gen/...
package gen_test

import (
	"context"
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/onscreen/onscreen/internal/db/gen"
	"github.com/onscreen/onscreen/internal/testdb"
)

func TestMixedEntries_Integration(t *testing.T) {
	pool := testdb.New(t)
	q := gen.New(pool)
	ctx := context.Background()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	item := func(library uuid.UUID, parent *uuid.UUID, kind, title string, number any) (id uuid.UUID) {
		t.Helper()
		if err := pool.QueryRow(ctx, `
			INSERT INTO media_items (library_id, parent_id, type, title, sort_title, index)
			VALUES ($1, $2, $3, $4, $4, $5) RETURNING id`, library, parent, kind, title, number).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	// file adds a file that the library has known for so many days.
	file := func(item uuid.UUID, path string, days int) {
		t.Helper()
		id := seedMediaFile(ctx, t, q, item, path)
		exec(`UPDATE media_files SET created_at = NOW() - make_interval(days => $2), file_hash = 'content of ' || file_path WHERE id = $1`, id, days)
	}
	hide := func(id uuid.UUID) { t.Helper(); exec(`UPDATE media_items SET deleted_at = NOW() WHERE id = $1`, id) }

	lib, other := seedLibrary(ctx, t, q, "mixed-"+uuid.NewString()[:8]), seedLibrary(ctx, t, q, "other-"+uuid.NewString()[:8])
	folder := "/" + uuid.NewString() + "/in_coming/"
	// "Newer" has the older entry, but its first file came later.
	newer, older := item(lib, nil, "show", "Newer", nil), item(lib, nil, "show", "Older", nil)
	exec(`UPDATE media_items SET original_title = 'Älter' WHERE id = $1`, older)
	newerS1, olderS1, olderS2 := item(lib, &newer, "season", "Season 1", 1), item(lib, &older, "season", "Season 1", 1), item(lib, &older, "season", "Season 2", 2)
	newerE1, olderE1, olderE2 := item(lib, &newerS1, "episode", "One", 1), item(lib, &olderS1, "episode", "One", 1), item(lib, &olderS2, "episode", "Two", 2)
	file(newerE1, folder+"n1.mkv", 5)
	file(olderE1, folder+"o1.mkv", 7)
	file(olderE1, folder+"o1 copy.mkv", 3)
	file(olderE2, folder+"sub/o2.mkv", 6)
	file(olderE1, "/elsewhere"+folder+"o1.mkv", 9)
	file(olderE2, folder+"gone.mkv", 8)
	exec(`UPDATE media_files SET status = 'missing' WHERE file_path = $1`, folder+"gone.mkv")
	hidden := item(lib, nil, "show", "Hidden", nil)
	hiddenS1 := item(lib, &hidden, "season", "Season 1", 1)
	file(item(lib, &hiddenS1, "episode", "One", 1), folder+"h1.mkv", 9)
	hide(hidden)
	elsewhere := item(other, nil, "show", "Elsewhere", nil)
	elsewhereS1 := item(other, &elsewhere, "season", "Season 1", 1)
	file(item(other, &elsewhereS1, "episode", "One", 1), folder+"e1.mkv", 9)
	item(lib, nil, "show", "Without a file", nil)
	loose := item(lib, nil, "episode", "Loose", nil)
	file(loose, folder+"loose.mkv", 9)

	t.Run("ListShowsInFolder", func(t *testing.T) {
		rows, err := q.ListShowsInFolder(ctx, gen.ListShowsInFolderParams{LibraryID: lib, FolderPrefix: folder})
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) != 2 || rows[0].ID != older || rows[1].ID != newer {
			t.Fatalf("got %+v, want the two shows, the one with the oldest file there first", rows)
		}
		if r := rows[0]; r.Title != "Older" || r.OriginalTitle == nil || *r.OriginalTitle != "Älter" ||
			!slices.Equal(r.FilePaths, []string{folder + "o1.mkv", folder + "sub/o2.mkv", folder + "o1 copy.mkv"}) {
			t.Errorf("got %+v, want its active files in the folder, the oldest first", r)
		}
		if rows, err := q.ListShowsInFolder(ctx, gen.ListShowsInFolderParams{LibraryID: lib, FolderPrefix: "/nothing/"}); err != nil || len(rows) != 0 {
			t.Errorf("another folder: %v, %v", rows, err)
		}
	})
	t.Run("ListShowFiles", func(t *testing.T) {
		rows, err := q.ListShowFiles(ctx, lib)
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) != 2 || rows[0].ID != newer || rows[1].ID != older {
			t.Fatalf("got %+v, want the two shows in their order", rows)
		}
		if r := rows[1]; r.Title != "Older" || r.OriginalTitle == nil ||
			!slices.Equal(r.FilePaths, []string{"/elsewhere" + folder + "o1.mkv", folder + "o1.mkv", folder + "sub/o2.mkv", folder + "o1 copy.mkv"}) ||
			!slices.Equal(r.EpisodeIds, []uuid.UUID{olderE1, olderE1, olderE2, olderE1}) {
			t.Errorf("got %+v, want its active files, the oldest first, each with its episode", r)
		}
	})
	t.Run("ListFilesWithHash", func(t *testing.T) { // the rest of it is in TestMissingFiles_Integration
		hash := "content of " + folder + "o1.mkv"
		rows, err := q.ListFilesWithHash(ctx, gen.ListFilesWithHashParams{LibraryID: lib, FileHash: &hash})
		if err != nil || len(rows) != 1 || rows[0].MediaItemID != olderE1 {
			t.Errorf("got %+v, %v, want the file with the item it is on", rows, err)
		}
	})
	t.Run("ListItemsWithSeveralFiles", func(t *testing.T) {
		video, hiddenVideo := item(lib, nil, "home_video", "Christmas", nil), item(lib, nil, "home_video", "Birthday", nil)
		for i, id := range []uuid.UUID{video, hiddenVideo} {
			path := folder + string(rune('a'+i))
			file(id, path+"1.mp4", 1)
			file(id, path+"2.mp4", 2)
		}
		exec(`UPDATE media_files SET file_hash = NULL WHERE file_path = $1`, folder+"a1.mp4")
		hide(hiddenVideo)
		one := item(lib, nil, "home_video", "One", nil)
		file(one, folder+"one.mp4", 1)
		file(one, folder+"one, missing.mp4", 1)
		exec(`UPDATE media_files SET status = 'missing' WHERE file_path = $1`, folder+"one, missing.mp4")
		rows, err := q.ListItemsWithSeveralFiles(ctx, lib)
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) != 2 || rows[0].ID != olderE1 || rows[1].ID != video {
			t.Fatalf("got %+v, want the episode and the video", rows)
		}
		if r := rows[0]; r.Type != "episode" || r.Index == nil || *r.Index != 1 || len(r.FilePaths) != 3 {
			t.Errorf("got %+v, want the episode with its number", r)
		}
		if r := rows[1]; !slices.Equal(r.FilePaths, []string{folder + "a2.mp4", folder + "a1.mp4"}) || !slices.Equal(r.FileHashes, []string{"content of " + folder + "a2.mp4", ""}) {
			t.Errorf("got %+v, want the files and their hashes, the oldest first", r)
		}
	})
	t.Run("MoveEpisode", func(t *testing.T) {
		read := func(id uuid.UUID) (parent uuid.UUID, left string) {
			t.Helper()
			if err := pool.QueryRow(ctx, `SELECT parent_id, concat_ws('|', title, sort_title, COALESCE(summary, '-'), COALESCE(rating::text, '-'),
				COALESCE(originally_available_at::text, '-'), COALESCE(thumb_path, '-'), COALESCE(last_enrich_attempted_at::text, '-'), index)
				FROM media_items WHERE id = $1`, id).Scan(&parent, &left); err != nil {
				t.Fatal(err)
			}
			return parent, left
		}
		for i, tc := range []struct {
			locked []string
			want   string
		}{
			{[]string{}, "Episode|Episode|-|-|-|-|-|"},
			{[]string{"title", "summary", "rating", "originally_available_at"}, "Old|Old|About it|7.0|2020-01-02|-|-|"},
			{[]string{"sort_title"}, "Episode|Old|-|-|-|-|-|"},
		} {
			number := 20 + i
			id := item(lib, &olderS2, "episode", "Old", number)
			exec(`UPDATE media_items SET summary = 'About it', rating = 7, originally_available_at = '2020-01-02', thumb_path = 'x.jpg',
				last_enrich_attempted_at = NOW(), locked_fields = $2 WHERE id = $1`, id, tc.locked)
			if err := q.MoveEpisode(ctx, gen.MoveEpisodeParams{ID: id, SeasonID: pgtype.UUID{Bytes: newerS1, Valid: true}, Title: "Episode"}); err != nil {
				t.Fatal(err)
			}
			parent, left := read(id)
			if want := tc.want + string(rune('0'+number/10)) + string(rune('0'+number%10)); parent != newerS1 || left != want {
				t.Errorf("locked %q: in the new season = %v, %q; want %q", tc.locked, parent == newerS1, left, want)
			}
		}
		film := item(lib, nil, "movie", "Film", nil)
		gone := item(lib, &olderS2, "episode", "Gone", 30)
		hide(gone)
		for _, id := range []uuid.UUID{film, gone} {
			if err := q.MoveEpisode(ctx, gen.MoveEpisodeParams{ID: id, SeasonID: pgtype.UUID{Bytes: newerS1, Valid: true}, Title: "Episode"}); err != nil {
				t.Fatal(err)
			}
			var title string
			if err := pool.QueryRow(ctx, `SELECT title FROM media_items WHERE id = $1`, id).Scan(&title); err != nil || title == "Episode" {
				t.Errorf("%q has moved (%v), and is no episode of the library", title, err)
			}
		}
	})
	t.Run("LeaveEventCollections", func(t *testing.T) {
		video, another := item(lib, nil, "home_video", "Day 1", nil), item(lib, nil, "home_video", "Day 2", nil)
		collections := map[string]uuid.UUID{}
		for name, kind := range map[string]string{"Trip": "event_folder", "Another trip": "event_folder", "Favourites": "playlist"} {
			var id uuid.UUID
			if err := pool.QueryRow(ctx, `INSERT INTO collections (library_id, name, type) VALUES ($1, $2, $3) RETURNING id`, lib, name, kind).Scan(&id); err != nil {
				t.Fatal(err)
			}
			collections[name] = id
			for _, it := range []uuid.UUID{video, another} {
				exec(`INSERT INTO collection_items (collection_id, media_item_id) VALUES ($1, $2)`, id, it)
			}
		}
		in := func(id uuid.UUID) (names string) {
			t.Helper()
			if err := pool.QueryRow(ctx, `SELECT COALESCE(string_agg(c.name, ', ' ORDER BY c.name), '') FROM collection_items ci
				JOIN collections c ON c.id = ci.collection_id WHERE ci.media_item_id = $1`, id).Scan(&names); err != nil {
				t.Fatal(err)
			}
			return names
		}
		for _, tc := range []struct {
			events []string
			want   string
		}{{[]string{"Trip", "Another trip"}, "Another trip, Favourites, Trip"}, {[]string{"", "Trip"}, "Favourites, Trip"}, {[]string{}, "Favourites"}} {
			if err := q.LeaveEventCollections(ctx, gen.LeaveEventCollectionsParams{MediaItemID: video, Events: tc.events}); err != nil {
				t.Fatal(err)
			}
			if got := in(video); got != tc.want {
				t.Errorf("with files in %q, it is in %q; want %q", tc.events, got, tc.want)
			}
		}
		if got := in(another); got != "Another trip, Favourites, Trip" {
			t.Errorf("another video has left %q", got)
		}
	})
}
