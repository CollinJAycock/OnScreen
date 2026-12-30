//go:build integration

// Who else has files in a folder (ListTitlesInFolder), and which titles have one picture
// between them (ListSharedArt).
// Run with: go test -tags=integration ./internal/db/gen/...
package gen_test

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/db/gen"
	"github.com/onscreen/onscreen/internal/testdb"
)

func TestSharedArt_Integration(t *testing.T) {
	pool := testdb.New(t)
	q := gen.New(pool)
	ctx := context.Background()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	item := func(library uuid.UUID, parent *uuid.UUID, kind, title string, files ...string) uuid.UUID {
		t.Helper()
		var id uuid.UUID
		if err := pool.QueryRow(ctx, `INSERT INTO media_items (library_id, parent_id, type, title, sort_title) VALUES ($1, $2, $3, $4, $4) RETURNING id`,
			library, parent, kind, title).Scan(&id); err != nil {
			t.Fatal(err)
		}
		for _, path := range files {
			seedMediaFile(ctx, t, q, id, path)
		}
		return id
	}
	lib, other := seedLibrary(ctx, t, q, "a-"+uuid.NewString()[:8]), seedLibrary(ctx, t, q, "b-"+uuid.NewString()[:8])
	alpha := item(lib, nil, "movie", "Alpha", "/m/Box_1/Alpha.mkv", "/m/Box_1/Alpha 4k.mkv", "/m/Alpha.mkv")
	bravo := item(lib, nil, "movie", "Bravo", "/m/Box_1/Bravo/Bravo.mkv")
	exec(`UPDATE media_items SET original_title = 'Der Bravo', year = 2020 WHERE id = $1`, bravo)
	show := item(lib, nil, "show", "Show")
	season := item(lib, &show, "season", "Season 1")
	item(lib, &season, "episode", "Episode 1", "/m/Box_1/Show - S01E01.mkv")
	comic := item(lib, nil, "book", "Comic", "/m/Box_1/Comic.cbz")
	item(lib, nil, "movie", "Next door", "/m/BoxX1/Next door.mkv") // _ is any letter to LIKE
	item(lib, nil, "episode", "Without a show", "/m/Box_1/x.mkv")
	item(lib, nil, "movie", "Without a file")
	gone := item(lib, nil, "movie", "Gone", "/m/Box_1/Gone.mkv")
	exec(`UPDATE media_files SET status = 'missing' WHERE media_item_id = $1`, gone)
	hidden := item(lib, nil, "movie", "Hidden", "/m/Box_1/Hidden.mkv")
	exec(`UPDATE media_items SET deleted_at = NOW() WHERE id = $1`, hidden)
	item(other, nil, "movie", "Another library", "/m/Box_1/Another library.mkv")

	rows, err := q.ListTitlesInFolder(ctx, gen.ListTitlesInFolderParams{LibraryID: lib, FolderPrefix: `/m/Box\_1/`})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, r := range rows {
		original, year := "", int32(0)
		if r.OriginalTitle != nil {
			original = *r.OriginalTitle
		}
		if r.Year != nil {
			year = *r.Year
		}
		got = append(got, fmt.Sprint(r.Title, " ", r.FilePath, " ", original, " ", year))
	}
	slices.Sort(got)
	want := []string{"Alpha /m/Box_1/Alpha.mkv  0", "Bravo /m/Box_1/Bravo/Bravo.mkv Der Bravo 2020", "Comic /m/Box_1/Comic.cbz  0", "Show /m/Box_1/Show - S01E01.mkv  0"}
	if !slices.Equal(got, want) {
		t.Errorf("in the folder are\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	for i := range 60 {
		item(lib, nil, "movie", fmt.Sprint("Film ", i), fmt.Sprintf("/m/All/Film %d.mkv", i))
	}
	if rows, err := q.ListTitlesInFolder(ctx, gen.ListTitlesInFolderParams{LibraryID: lib, FolderPrefix: "/m/All/"}); err != nil || len(rows) != 50 {
		t.Errorf("%d titles of a big folder (%v), want 50", len(rows), err)
	}

	// Pictures.
	exec(`UPDATE media_items SET poster_path = 'Box/poster.jpg', fanart_path = 'Box/fanart.jpg' WHERE id = ANY($1)`, []uuid.UUID{alpha, bravo, hidden})
	exec(`UPDATE media_items SET poster_path = 'Show/poster.jpg', logo_path = '' WHERE id = ANY($1)`, []uuid.UUID{show, season, comic})
	exec(`UPDATE media_items SET logo_path = 'Box/logo.png', last_enrich_attempted_at = '2026-01-02 03:04:05Z' WHERE id = ANY($1)`, []uuid.UUID{alpha, show})
	exec(`UPDATE media_items SET banner_path = 'x', disc_art_path = 'y' WHERE id = ANY($1)`, []uuid.UUID{alpha, bravo})
	exec(`UPDATE media_items SET fanart_path = 'one of its own' WHERE id = $1`, show)
	exec(`UPDATE media_items SET poster_path = 'Box/poster.jpg' WHERE library_id = $1`, other)
	exec(`UPDATE media_items SET poster_path = 'Show/poster.jpg' WHERE type = 'episode'`)
	shared, err := q.ListSharedArt(ctx)
	if err != nil {
		t.Fatal(err)
	}
	names := map[uuid.UUID]string{alpha: "Alpha", bravo: "Bravo", show: "Show", season: "Season", comic: "Comic"}
	got = nil
	for _, r := range shared {
		if r.LibraryID != lib {
			t.Errorf("a picture of another library: %+v", r)
		}
		if r.LastEnrichAttemptedAt.Valid != (r.ID == alpha || r.ID == show) {
			t.Errorf("%s was looked up at %v", names[r.ID], r.LastEnrichAttemptedAt)
		}
		got = append(got, r.Path+" "+r.Kind+" "+names[r.ID])
	}
	// Those of one picture are together.
	want = []string{"Box/fanart.jpg fanart Alpha", "Box/fanart.jpg fanart Bravo", "Box/logo.png logo Alpha", "Box/logo.png logo Show", "Box/poster.jpg poster Alpha", "Box/poster.jpg poster Bravo",
		"Show/poster.jpg poster Comic", "Show/poster.jpg poster Season", "Show/poster.jpg poster Show", "x banner Alpha", "x banner Bravo", "y disc Alpha", "y disc Bravo"}
	if !slices.Equal(got, want) {
		t.Errorf("the shared pictures are\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// A NULL keeps a logo, and an empty path clears it.
func TestSetMediaItemExtraArt_Integration(t *testing.T) {
	pool := testdb.New(t)
	q := gen.New(pool)
	ctx := context.Background()
	id := seedMediaItem(ctx, t, q, seedLibrary(ctx, t, q, "a-"+uuid.NewString()[:8]), "Film")
	str := func(s string) *string { return &s }
	for _, step := range []struct {
		logo, banner, disc *string
		want               [3]string
	}{
		{str("l"), str("b"), str("d"), [3]string{"l", "b", "d"}},
		{nil, nil, nil, [3]string{"l", "b", "d"}},
		{str(""), nil, str("e"), [3]string{"-", "b", "e"}},
		{nil, str(""), str(""), [3]string{"-", "-", "-"}},
		{nil, str(""), nil, [3]string{"-", "-", "-"}},
	} {
		if err := q.SetMediaItemExtraArt(ctx, gen.SetMediaItemExtraArtParams{ID: id, LogoPath: step.logo, BannerPath: step.banner, DiscArtPath: step.disc}); err != nil {
			t.Fatal(err)
		}
		var got [3]string
		if err := pool.QueryRow(ctx, `SELECT COALESCE(logo_path, '-'), COALESCE(banner_path, '-'), COALESCE(disc_art_path, '-') FROM media_items WHERE id = $1`, id).Scan(&got[0], &got[1], &got[2]); err != nil {
			t.Fatal(err)
		}
		if got != step.want {
			t.Errorf("logo, banner and disc are %q, want %q", got, step.want)
		}
	}
}
