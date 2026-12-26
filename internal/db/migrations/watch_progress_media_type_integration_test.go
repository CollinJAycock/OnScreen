//go:build integration

package migrations_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/pressly/goose/v3"

	_ "github.com/jackc/pgx/v5/stdlib"

	"github.com/onscreen/onscreen/internal/db/migrations"
	"github.com/onscreen/onscreen/internal/testdb"
)

// TestWatchProgressMediaType_Integration pins 00071: user_watch_state reads
// watch_progress alone (no media_items probe per row), and the
// watch_progress.media_type it reads the resume floor from is right on every
// write path: the watch_events trigger, a played mark, an import mark, a
// reading-progress mark, a row moved to another item, a write of the column
// itself, a rescan that changes the item's type, and the backfill.
//
// Run with: go test -tags 'dev integration' -p 1 -run WatchProgressMediaType ./internal/db/migrations/
func TestWatchProgressMediaType_Integration(t *testing.T) {
	pool, dsn := testdb.NewWithDSN(t)
	ctx := context.Background()

	must := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	var user, lib string
	if err := pool.QueryRow(ctx, `INSERT INTO users (username) VALUES ('wp-media-type') RETURNING id`).Scan(&user); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO libraries (name, type, scan_paths) VALUES ('wpmt', 'movie', '{/tmp/wpmt}') RETURNING id`).Scan(&lib); err != nil {
		t.Fatal(err)
	}
	item := func(typ, title string) string {
		t.Helper()
		var id string
		if err := pool.QueryRow(ctx, `INSERT INTO media_items (library_id, type, title, sort_title) VALUES ($1, $2, $3, $3) RETURNING id`,
			lib, typ, title).Scan(&id); err != nil {
			t.Fatalf("item %s: %v", title, err)
		}
		return id
	}
	base := time.Now().Add(-time.Hour)
	play := func(media string, pos, dur int64) {
		t.Helper()
		must(`INSERT INTO watch_events (user_id, media_id, event_type, position_ms, duration_ms, client_name, occurred_at)
		      VALUES ($1, $2, 'stop', $3, $4, 'Test', $5)`, user, media, pos, dur, base)
	}
	mediaType := func(media string) *string {
		t.Helper()
		var typ *string
		if err := pool.QueryRow(ctx, `SELECT media_type FROM watch_progress WHERE user_id = $1 AND media_id = $2`,
			user, media).Scan(&typ); err != nil {
			t.Fatalf("media_type of %s: %v", media, err)
		}
		return typ
	}
	wantType := func(what, media, want string) {
		t.Helper()
		if got := mediaType(media); got == nil || *got != want {
			t.Errorf("%s: media_type = %v, want %s", what, got, want)
		}
	}
	status := func(media string) (string, int64, bool) {
		t.Helper()
		var s string
		var pos int64
		var resumable bool
		if err := pool.QueryRow(ctx, `SELECT status, position_ms, resumable FROM user_watch_state WHERE user_id = $1 AND media_id = $2`,
			user, media).Scan(&s, &pos, &resumable); err != nil {
			t.Fatalf("state of %s: %v", media, err)
		}
		return s, pos, resumable
	}

	// The view reads watch_progress alone.
	rows, err := pool.Query(ctx, `EXPLAIN (COSTS OFF)
		SELECT media_id, position_ms FROM user_watch_state WHERE user_id = $1 AND resumable`, user)
	if err != nil {
		t.Fatal(err)
	}
	lines, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	if plan := strings.Join(lines, "\n"); strings.Contains(plan, "media_items") {
		t.Errorf("user_watch_state still reads media_items per row:\n%s", plan)
	}

	// Event path (the watch_events trigger), and the floor it drives: a film
	// sampled for 30 s isn't started, a track at 5 s is.
	film := item("movie", "film")
	play(film, 30_000, 7_200_000)
	wantType("event", film, "movie")
	if s, pos, res := status(film); s != "unwatched" || pos != 0 || res {
		t.Errorf("film at 30 s: %s %d %v, want unwatched 0 false", s, pos, res)
	}
	track := item("track", "track")
	play(track, 5_000, 240_000)
	wantType("event", track, "track")
	if s, _, res := status(track); s != "in_progress" || !res {
		t.Errorf("track at 5 s: %s %v, want in_progress resumable", s, res)
	}

	// Mark paths: played/unplayed, import, reading progress (the three
	// INSERT ... (user_id, media_id, mark_state, marked_at) shapes).
	marked := item("episode", "marked")
	must(`INSERT INTO watch_progress (user_id, media_id, mark_state, marked_at) VALUES ($1, $2, 'watched', now())
	      ON CONFLICT (user_id, media_id) DO UPDATE SET mark_state = EXCLUDED.mark_state, marked_at = EXCLUDED.marked_at`, user, marked)
	wantType("mark", marked, "episode")

	// A rescan re-typing the item carries over, and the floor follows it: the
	// 30 s film re-identified as a track (floor 1 ms) is now in progress.
	must(`UPDATE media_items SET type = 'track' WHERE id = $1`, film)
	wantType("retyped item", film, "track")
	if s, pos, _ := status(film); s != "in_progress" || pos != 30_000 {
		t.Errorf("retyped film: %s %d, want in_progress at 30000", s, pos)
	}
	must(`UPDATE media_items SET type = 'movie' WHERE id = $1`, film)
	wantType("retyped back", film, "movie")
	// An update that leaves the type alone doesn't touch the rows.
	must(`UPDATE media_items SET title = 'film 2', type = 'movie' WHERE id = $1`, film)
	wantType("same type", film, "movie")

	// The column can't be written to a lie, and a row moved to another item
	// takes that item's type.
	must(`UPDATE watch_progress SET media_type = 'track' WHERE user_id = $1 AND media_id = $2`, user, film)
	wantType("direct write", film, "movie")
	moved := item("home_video", "moved")
	must(`UPDATE watch_progress SET media_id = $3 WHERE user_id = $1 AND media_id = $2`, user, marked, moved)
	wantType("moved row", moved, "home_video")
	// A heartbeat upsert keeps it (the ON CONFLICT path doesn't clear it).
	play(film, 200_000, 7_200_000)
	wantType("heartbeat", film, "movie")
	if s, pos, res := status(film); s != "in_progress" || pos != 200_000 || !res {
		t.Errorf("film at 3:20: %s %d %v, want in_progress 200000 true", s, pos, res)
	}

	// Down drops the column and restores the join; Up backfills rows written
	// in between.
	db, err := goose.OpenDBWithDriver("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	goose.SetBaseFS(migrations.FS)
	if err := goose.SetDialect("postgres"); err != nil {
		t.Fatal(err)
	}
	if err := goose.DownToContext(ctx, db, ".", 70); err != nil {
		t.Fatalf("down to 70: %v", err)
	}
	if s, _, _ := status(film); s != "in_progress" {
		t.Errorf("after Down, film at 3:20: %s, want in_progress", s)
	}
	late := item("movie", "late")
	play(late, 30_000, 7_200_000)
	// Up with a request in the way that has locked the view (as COMMENT does)
	// and not yet the table: every request is in that position for a moment.
	request, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer request.Rollback(ctx)
	if _, err := request.Exec(ctx, `COMMENT ON VIEW user_watch_state IS NULL`); err != nil {
		t.Fatal(err)
	}
	up := make(chan error, 1)
	go func() { up <- goose.UpContext(ctx, db, ".") }()
	for waiting := false; !waiting && len(up) == 0; time.Sleep(20 * time.Millisecond) {
		if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_locks WHERE relation = 'user_watch_state'::regclass AND NOT granted)`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := request.Exec(ctx, `SELECT 1 FROM watch_progress`); err != nil {
		t.Errorf("the request: %v", err)
	}
	if err := request.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-up; err != nil {
		t.Fatalf("up again: %v", err)
	}
	wantType("backfill", late, "movie")
	wantType("backfill", track, "track")
	if s, _, _ := status(late); s != "unwatched" {
		t.Errorf("after Up, late film at 30 s: %s, want unwatched", s)
	}
}
