//go:build integration

// Internal test package: it EXPLAINs the generated query text itself, so the
// indexes from 00073 are checked against exactly what production runs.
package gen

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/onscreen/onscreen/internal/testdb"
)

// explainPlans returns the custom plan Postgres picks for query with args,
// and the generic plan it would cache for the prepared statement (EXPLAIN
// (GENERIC_PLAN), Postgres 16+), joined. pgx runs prepared statements, so
// after five executions Postgres may switch to the generic plan: both have
// to use the index.
func explainPlans(t *testing.T, conn *pgx.Conn, query string, args ...any) string {
	t.Helper()
	ctx := context.Background()
	rows, err := conn.Query(ctx, "EXPLAIN (COSTS OFF) "+query, args...)
	if err != nil {
		t.Fatalf("explain: %v", err)
	}
	lines, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	// The simple protocol sends the $n placeholders through untouched.
	res, err := conn.PgConn().Exec(ctx, "EXPLAIN (GENERIC_PLAN, COSTS OFF) "+query).ReadAll()
	if err != nil {
		t.Fatalf("explain generic: %v", err)
	}
	lines = append(lines, "-- generic --")
	for _, r := range res {
		for _, row := range r.Rows {
			lines = append(lines, string(row[0]))
		}
	}
	return strings.Join(lines, "\n")
}

// TestM3ULookupIndexes_Integration: the M3U import's suffix and tag lookups
// are index probes (00073), not a regexp / lower() pass over every file and
// track per import.
func TestM3ULookupIndexes_Integration(t *testing.T) {
	pool := testdb.New(t)
	ctx := context.Background()
	q := New(pool)
	lib := createLookupTestLibrary(t, ctx, q)
	for _, p := range []string{`/srv/music/A/01 Intro.FLAC`, `M:\Music\B\02 Song.flac`, `/srv/music/C/03 other.flac`} {
		createLookupTestFile(t, ctx, q, lib, p)
	}
	// A library big enough that the planner prefers a selective index to
	// reading every track, as it would on a real one.
	if _, err := pool.Exec(ctx, `
		WITH items AS (
			INSERT INTO media_items (library_id, type, title, sort_title)
			SELECT $1, 'track', 'Track ' || g, 'track ' || g FROM generate_series(1, 5000) g
			RETURNING id, title)
		INSERT INTO media_files (media_item_id, file_path, file_size)
		SELECT id, '/srv/music/Artist/Album/' || title || '.flac', 1 FROM items`, lib); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, "ANALYZE media_items; ANALYZE media_files"); err != nil {
		t.Fatal(err)
	}
	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()

	names := []string{"01 intro.flac", "02 song.flac"}
	plan := explainPlans(t, conn.Conn(), findM3UFilesByBasename,
		names, nil, nil, nil, nil, int32(50000))
	if strings.Count(plan, "idx_media_files_active_basename") != 2 {
		t.Errorf("FindM3UFilesByBasename does not use idx_media_files_active_basename in both plans:\n%s", plan)
	}
	plan = explainPlans(t, conn.Conn(), findM3UTracksByTitle,
		names, nil, nil, nil, nil, int32(50000))
	if strings.Count(plan, "idx_media_items_track_title_lower") != 2 {
		t.Errorf("FindM3UTracksByTitle does not use idx_media_items_track_title_lower in both plans:\n%s", plan)
	}

	// And the indexed expression finds what the query's own expression
	// did: Windows and POSIX separators, case folded.
	got, err := q.FindM3UFilesByBasename(ctx, FindM3UFilesByBasenameParams{Basenames: names, Lim: 100})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("FindM3UFilesByBasename = %d rows, want 2: %+v", len(got), got)
	}
	tracks, err := q.FindM3UTracksByTitle(ctx, FindM3UTracksByTitleParams{Titles: []string{"track 17"}, Lim: 100})
	if err != nil {
		t.Fatal(err)
	}
	if len(tracks) != 1 || tracks[0].Title != "Track 17" {
		t.Fatalf("FindM3UTracksByTitle = %+v, want Track 17", tracks)
	}
}

func createLookupTestLibrary(t *testing.T, ctx context.Context, q *Queries) uuid.UUID {
	t.Helper()
	lib, err := q.CreateLibrary(ctx, CreateLibraryParams{
		Name: "Music", Type: "music", ScanPaths: []string{"/srv/music"}, Agent: "musicbrainz", Language: "en",
		ScanInterval: time.Hour, MetadataRefreshInterval: 24 * time.Hour,
	})
	if err != nil {
		t.Fatalf("CreateLibrary: %v", err)
	}
	return lib.ID
}

func createLookupTestFile(t *testing.T, ctx context.Context, q *Queries, lib uuid.UUID, path string) {
	t.Helper()
	item, err := q.CreateMediaItem(ctx, CreateMediaItemParams{LibraryID: lib, Type: "track", Title: path, SortTitle: path})
	if err != nil {
		t.Fatalf("CreateMediaItem: %v", err)
	}
	if _, err := q.CreateMediaFile(ctx, CreateMediaFileParams{MediaItemID: item.ID, FilePath: path, FileSize: 1}); err != nil {
		t.Fatalf("CreateMediaFile: %v", err)
	}
}
