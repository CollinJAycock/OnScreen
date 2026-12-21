//go:build integration

// Similar-artist profiles and the instant mix's genre sample.
//
// Run with: go test -tags 'dev integration' -p 1 -run Integration_Music ./internal/db/gen/
package gen

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/onscreen/onscreen/internal/testdb"
)

// oldArtistProfiles is ListArtistProfiles as it was before the profiles
// were split into a gated listing and per-library statistics: three
// correlated subqueries per artist. The reference the new queries must
// agree with.
const oldArtistProfiles = `
SELECT ar.id, ar.title, ar.poster_path, ar.updated_at,
       COALESCE((
           SELECT array_agg(DISTINCT lower(btrim(g)))
           FROM (
               SELECT unnest(ar.genres) AS g
               UNION ALL
               SELECT unnest(al.genres)
               FROM media_items al
               WHERE al.parent_id = ar.id AND al.type = 'album' AND al.deleted_at IS NULL
           ) gs
           WHERE btrim(g) <> ''
       ), '{}')::text[] AS genres,
       COALESCE((
           SELECT percentile_disc(0.5) WITHIN GROUP (ORDER BY COALESCE(al.original_year, al.year))
           FROM media_items al
           WHERE al.parent_id = ar.id AND al.type = 'album' AND al.deleted_at IS NULL
             AND COALESCE(al.original_year, al.year) IS NOT NULL
       ), 0)::int AS median_year,
       (
           SELECT COUNT(*)
           FROM media_items t
           JOIN media_items al ON al.id = t.parent_id
           WHERE al.parent_id = ar.id AND al.deleted_at IS NULL
             AND t.type = 'track' AND t.deleted_at IS NULL
       )::bigint AS track_count
FROM media_items ar
WHERE ar.library_id = $1
  AND ar.type = 'artist'
  AND ar.parent_id IS NULL
  AND ar.deleted_at IS NULL
  AND ($2::int IS NULL OR content_rating_rank(ar.content_rating) <= $2)
  AND media_item_labels_permitted(ar.labels, ar.parent_id, $3::text[], $4::text[])
ORDER BY ar.id`

type musicFixtureIDs struct {
	lib, other              uuid.UUID
	rock, quiet, even, gone uuid.UUID
}

func seedMusicProfiles(ctx context.Context, t *testing.T, q *Queries) musicFixtureIDs {
	t.Helper()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := q.db.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	id := func(sql string, args ...any) uuid.UUID {
		t.Helper()
		var v uuid.UUID
		if err := q.db.QueryRow(ctx, sql, args...).Scan(&v); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		return v
	}
	var f musicFixtureIDs
	f.lib = id(`INSERT INTO libraries (name, type, scan_paths) VALUES ($1, 'music', '{/m}') RETURNING id`, "mp-"+uuid.NewString()[:8])
	f.other = id(`INSERT INTO libraries (name, type, scan_paths) VALUES ($1, 'music', '{/m2}') RETURNING id`, "mp2-"+uuid.NewString()[:8])
	n := 0
	item := func(lib uuid.UUID, parent *uuid.UUID, typ string, genres []string, year, origYear *int, rating string) uuid.UUID {
		t.Helper()
		n++
		var p, r any
		if parent != nil {
			p = *parent
		}
		if rating != "" {
			r = rating
		}
		return id(`INSERT INTO media_items (library_id, parent_id, type, title, sort_title, genres, year, original_year, content_rating)
		           VALUES ($1, $2, $3, $4, $4, $5, $6, $7, $8) RETURNING id`,
			lib, p, typ, fmt.Sprintf("%s %d", typ, n), genres, year, origYear, r)
	}
	yr := func(y int) *int { return &y }
	tracks := func(album uuid.UUID, k int) {
		for i := 0; i < k; i++ {
			item(f.lib, &album, "track", nil, nil, nil, "")
		}
	}

	f.rock = item(f.lib, nil, "artist", []string{"Rock", " rock ", "", "  "}, nil, nil, "G")
	a1 := item(f.lib, &f.rock, "album", []string{"Indie", "ROCK"}, yr(1990), yr(1988), "")
	a2 := item(f.lib, &f.rock, "album", nil, yr(2000), nil, "")
	a3 := item(f.lib, &f.rock, "album", []string{"Jazz"}, yr(1950), nil, "")
	item(f.lib, &f.rock, "album", []string{"Blues"}, nil, nil, "")
	tracks(a1, 3)
	tracks(a2, 2)
	tracks(a3, 2)
	exec(`UPDATE media_items SET deleted_at = now() WHERE id = $1`, a3) // its genres, year and tracks drop out
	deadTrack := item(f.lib, &a1, "track", nil, nil, nil, "")
	exec(`UPDATE media_items SET deleted_at = now() WHERE id = $1`, deadTrack)
	item(f.lib, &f.rock, "music_video", []string{"Video"}, yr(2010), nil, "")

	f.quiet = item(f.lib, nil, "artist", nil, nil, nil, "R")

	f.even = item(f.lib, nil, "artist", []string{"Pop"}, nil, nil, "PG")
	for _, y := range []int{1970, 2000, 1980, 1990} {
		al := item(f.lib, &f.even, "album", []string{"Synth"}, yr(y), nil, "")
		tracks(al, 1)
	}
	exec(`UPDATE media_items SET labels = '{explicit}' WHERE id = $1`, f.even)

	f.gone = item(f.lib, nil, "artist", []string{"Gone"}, nil, nil, "")
	exec(`UPDATE media_items SET deleted_at = now() WHERE id = $1`, f.gone)
	elsewhere := item(f.other, nil, "artist", []string{"Elsewhere"}, nil, nil, "")
	al := item(f.other, &elsewhere, "album", []string{"Folk"}, yr(1999), nil, "")
	item(f.other, &al, "track", nil, nil, nil, "")
	return f
}

// TestIntegration_Music_ArtistProfilesMatchCorrelated: the gated listing
// plus the per-library statistics say exactly what the old one-query
// profiles said, artist by artist, under every gate.
func TestIntegration_Music_ArtistProfilesMatchCorrelated(t *testing.T) {
	pool := testdb.New(t)
	ctx := context.Background()
	q := New(pool)
	f := seedMusicProfiles(ctx, t, q)

	stats, err := q.ListArtistProfileStats(ctx, f.lib)
	if err != nil {
		t.Fatal(err)
	}
	byID := map[uuid.UUID]ListArtistProfileStatsRow{}
	for _, s := range stats {
		if _, dup := byID[s.ID]; dup {
			t.Fatalf("artist %s twice in the statistics", s.ID)
		}
		byID[s.ID] = s
	}

	pg := int32(1)
	for _, gate := range []struct {
		name    string
		rank    *int32
		blocked []string
	}{
		{"none", nil, nil},
		{"PG ceiling", &pg, nil},
		{"explicit blocked", nil, []string{"explicit"}},
	} {
		rows, err := pool.Query(ctx, oldArtistProfiles, f.lib, gate.rank, gate.blocked, []string(nil))
		if err != nil {
			t.Fatal(err)
		}
		type old struct {
			ID         uuid.UUID
			Title      string
			PosterPath *string
			UpdatedAt  any
			Genres     []string
			MedianYear int32
			TrackCount int64
		}
		want, err := pgx.CollectRows(rows, pgx.RowToStructByPos[old])
		if err != nil {
			t.Fatal(err)
		}
		visible, err := q.ListVisibleArtists(ctx, ListVisibleArtistsParams{
			LibraryID: f.lib, MaxRatingRank: gate.rank, BlockedLabels: gate.blocked,
		})
		if err != nil {
			t.Fatal(err)
		}
		slices.SortFunc(visible, func(a, b ListVisibleArtistsRow) int { return compareUUID(a.ID, b.ID) })
		if len(visible) != len(want) {
			t.Fatalf("[%s] %d visible artists, want %d", gate.name, len(visible), len(want))
		}
		for i, w := range want {
			v := visible[i]
			s, ok := byID[w.ID]
			if v.ID != w.ID || v.Title != w.Title || !ok {
				t.Errorf("[%s] artist %d: visible %+v, stats found %v; want %+v", gate.name, i, v, ok, w)
				continue
			}
			if !slices.Equal(s.Genres, w.Genres) || s.MedianYear != w.MedianYear || s.TrackCount != w.TrackCount {
				t.Errorf("[%s] %s: stats genres %q year %d tracks %d; correlated genres %q year %d tracks %d",
					gate.name, w.Title, s.Genres, s.MedianYear, s.TrackCount, w.Genres, w.MedianYear, w.TrackCount)
			}
		}
	}
	// Spot checks, so a shared mistake in both can't pass.
	if s := byID[f.rock]; !slices.Equal(s.Genres, []string{"blues", "indie", "rock"}) || s.MedianYear != 1988 || s.TrackCount != 5 {
		t.Errorf("rock artist: %+v, want [blues indie rock] 1988 5", s)
	}
	if s := byID[f.even]; s.MedianYear != 1980 || s.TrackCount != 4 {
		t.Errorf("even artist: %+v, want median 1980 (the lower middle) and 4 tracks", s)
	}
	if s, ok := byID[f.quiet]; !ok || len(s.Genres) != 0 || s.Genres == nil || s.MedianYear != 0 || s.TrackCount != 0 {
		t.Errorf("artist with nothing: %+v (found %v), want empty genres, 0, 0", s, ok)
	}
	if _, ok := byID[f.gone]; ok {
		t.Error("a deleted artist has statistics")
	}
	if len(byID) != 3 {
		t.Errorf("%d artists in the statistics, want 3 (other libraries' left out)", len(byID))
	}
}

func compareUUID(a, b uuid.UUID) int {
	for i := range a {
		if a[i] != b[i] {
			return int(a[i]) - int(b[i])
		}
	}
	return 0
}

// TestIntegration_Music_GenreMixSamplesFirst: the genre mix draws its
// sample from the tracks alone, then looks up the best file and the
// caller's rating for those rows only, not for every genre match; every
// row it returns has a file to play and passes the filters.
func TestIntegration_Music_GenreMixSamplesFirst(t *testing.T) {
	pool := testdb.New(t)
	ctx := context.Background()
	q := New(pool)
	f := seedMusicProfiles(ctx, t, q)

	user := uuid.Nil
	if err := pool.QueryRow(ctx, `INSERT INTO users (username) VALUES ($1) RETURNING id`, "mix-"+uuid.NewString()[:8]).Scan(&user); err != nil {
		t.Fatal(err)
	}
	var bulk, excluded uuid.UUID
	if err := pool.QueryRow(ctx, `INSERT INTO media_items (library_id, type, title, sort_title) VALUES ($1, 'artist', 'Bulk', 'bulk') RETURNING id`, f.lib).Scan(&bulk); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO media_items (library_id, type, title, sort_title) VALUES ($1, 'artist', 'Excluded', 'excluded') RETURNING id`, f.lib).Scan(&excluded); err != nil {
		t.Fatal(err)
	}
	// 3 albums x 40 tracks of "Rock" for Bulk, one album for Excluded; one
	// track in three has an active file, the rest only a missing one.
	if _, err := pool.Exec(ctx, `
		WITH al AS (
			INSERT INTO media_items (library_id, parent_id, type, title, sort_title, genres)
			SELECT $1, CASE WHEN a = 4 THEN $3::uuid ELSE $2::uuid END, 'album', 'Album ' || a, 'album ' || a, '{Rock}'
			FROM generate_series(1, 4) a RETURNING id),
		tr AS (
			INSERT INTO media_items (library_id, parent_id, type, title, sort_title)
			SELECT $1, al.id, 'track', 'T' || g, 't' || g FROM al, generate_series(1, 40) g RETURNING id, title)
		INSERT INTO media_files (media_item_id, file_path, file_size, status)
		SELECT tr.id, '/m/' || tr.id || '.flac', 1,
		       CASE WHEN substr(tr.title, 2)::int % 3 = 0 THEN 'active' ELSE 'missing' END
		FROM tr`, f.lib, bulk, excluded); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `VACUUM ANALYZE media_items`); err != nil {
		t.Fatal(err)
	}

	params := ListMixTracksByGenresParams{
		UserID: user, LibraryID: f.lib, Genres: []string{"rock"}, ExcludeArtistIds: []uuid.UUID{excluded},
		ResultLimit: 10,
	}
	rows, err := q.ListMixTracksByGenres(ctx, params)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 10 {
		t.Fatalf("%d rows, want 10", len(rows))
	}
	for _, r := range rows {
		var status string
		var artist uuid.UUID
		if err := pool.QueryRow(ctx, `SELECT f.status, al.parent_id FROM media_files f
			JOIN media_items t ON t.id = f.media_item_id JOIN media_items al ON al.id = t.parent_id
			WHERE f.id = $1`, r.FileID).Scan(&status, &artist); err != nil {
			t.Fatal(err)
		}
		if status != "active" || artist == excluded {
			t.Errorf("row %s: file %s %s, artist %s", r.Title, r.FileID, status, artist)
		}
	}

	// The best-file lookup (the lateral LIMIT 1 over media_files) runs for
	// the sample, not for each of the ~120 genre matches.
	var plan []map[string]any
	if err := pool.QueryRow(ctx, "EXPLAIN (ANALYZE, FORMAT JSON) "+listMixTracksByGenres,
		params.UserID, params.LibraryID, params.ExcludeArtistIds, params.Genres, params.MaxRatingRank,
		params.BlockedLabels, params.AllowedLabels, params.ResultLimit).Scan(&plan); err != nil {
		t.Fatalf("explain: %v", err)
	}
	var walk func(n map[string]any) bool
	maxLoops := 0.0
	// walk reports whether n reads media_files, recording the loops of each
	// Limit node over a media_files read.
	walk = func(n map[string]any) bool {
		reads := n["Relation Name"] == "media_files"
		kids, _ := n["Plans"].([]any)
		for _, k := range kids {
			if walk(k.(map[string]any)) {
				reads = true
			}
		}
		if reads && n["Node Type"] == "Limit" {
			if l, _ := n["Actual Loops"].(float64); l > maxLoops {
				maxLoops = l
			}
		}
		return reads
	}
	walk(plan[0]["Plan"].(map[string]any))
	if maxLoops == 0 || maxLoops > float64(params.ResultLimit) {
		b, _ := json.MarshalIndent(plan, "", " ")
		t.Errorf("best-file lookup ran %v times for a sample of %d; plan:\n%s", maxLoops, params.ResultLimit, b)
	}
}
