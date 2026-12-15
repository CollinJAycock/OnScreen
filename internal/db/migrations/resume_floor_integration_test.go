//go:build integration

package migrations_test

import (
	"context"
	"testing"
	"time"

	"github.com/pressly/goose/v3"

	_ "github.com/jackc/pgx/v5/stdlib"

	"github.com/onscreen/onscreen/internal/db/migrations"
	"github.com/onscreen/onscreen/internal/testdb"
)

// TestResumeFloor_Integration pins 00067: a film, an episode or a home video
// is only started (in progress, resumable, with a resume point) past 2 minutes
// or 5% of a shorter runtime; every other type still counts from the first
// millisecond; a rewatch under the floor stays watched with no resume point;
// and Down brings back "any position counts".
//
// Run with: go test -tags 'dev integration' -p 1 -run ResumeFloor ./internal/db/migrations/
func TestResumeFloor_Integration(t *testing.T) {
	pool, dsn := testdb.NewWithDSN(t)
	ctx := context.Background()

	db, err := goose.OpenDBWithDriver("pgx", dsn)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	goose.SetBaseFS(migrations.FS)
	if err := goose.SetDialect("postgres"); err != nil {
		t.Fatalf("set dialect: %v", err)
	}

	must := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	var user, lib string
	if err := pool.QueryRow(ctx, `INSERT INTO users (username) VALUES ('resume-floor') RETURNING id`).Scan(&user); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO libraries (name, type, scan_paths) VALUES ('rf', 'movie', '{/tmp/rf}') RETURNING id`).Scan(&lib); err != nil {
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
	play := func(media string, pos, dur int64, at time.Duration) {
		t.Helper()
		must(`INSERT INTO watch_events (user_id, media_id, event_type, position_ms, duration_ms, client_name, occurred_at)
		      VALUES ($1, $2, 'stop', $3, $4, 'Test', $5)`, user, media, pos, dur, base.Add(at))
	}

	const twoHours, tenMin, episode, chapter = int64(7_200_000), int64(600_000), int64(1_320_000), int64(1_800_000)
	cases := []struct {
		name       string
		typ        string
		pos, dur   int64
		wantStatus string
		wantPos    int64
		wantResume bool
		oldStatus  string // under 00066
	}{
		{"film sampled for 30 s", "movie", 30_000, twoHours, "unwatched", 0, false, "in_progress"},
		{"film at 1:59", "movie", 119_000, twoHours, "unwatched", 0, false, "in_progress"},
		{"film at 2:00", "movie", 120_000, twoHours, "in_progress", 120_000, true, "in_progress"},
		{"10-minute film at 20 s (floor 30 s)", "movie", 20_000, tenMin, "unwatched", 0, false, "in_progress"},
		{"10-minute film at 40 s", "movie", 40_000, tenMin, "in_progress", 40_000, true, "in_progress"},
		{"22-minute episode at 60 s (floor 66 s)", "episode", 60_000, episode, "unwatched", 0, false, "in_progress"},
		{"22-minute episode at 70 s", "episode", 70_000, episode, "in_progress", 70_000, true, "in_progress"},
		{"home video at 5 s of 3 minutes (floor 9 s)", "home_video", 5_000, 180_000, "unwatched", 0, false, "in_progress"},
		{"audiobook chapter at 10 s", "audiobook_chapter", 10_000, chapter, "in_progress", 10_000, true, "in_progress"},
		{"podcast episode at 10 s", "podcast_episode", 10_000, chapter, "in_progress", 10_000, true, "in_progress"},
		{"track at 5 s", "track", 5_000, 240_000, "in_progress", 5_000, true, "in_progress"},
	}
	ids := make([]string, len(cases))
	for i, tc := range cases {
		ids[i] = item(tc.typ, tc.name)
		play(ids[i], tc.pos, tc.dur, 0)
	}
	// A watched film rewatched for 30 s: still watched, no resume point.
	rewatch := item("movie", "rewatch")
	play(rewatch, 7_000_000, twoHours, 0)
	play(rewatch, 30_000, twoHours, time.Minute)

	type state struct {
		status    string
		pos       int64
		resumable bool
	}
	read := func(media string) state {
		t.Helper()
		var s state
		if err := pool.QueryRow(ctx, `SELECT status, position_ms, resumable FROM user_watch_state WHERE user_id = $1 AND media_id = $2`,
			user, media).Scan(&s.status, &s.pos, &s.resumable); err != nil {
			t.Fatalf("read state: %v", err)
		}
		return s
	}

	for i, tc := range cases {
		got := read(ids[i])
		if got != (state{tc.wantStatus, tc.wantPos, tc.wantResume}) {
			t.Errorf("%s: got %+v, want {%s %d %v}", tc.name, got, tc.wantStatus, tc.wantPos, tc.wantResume)
		}
	}
	if got := read(rewatch); got != (state{"watched", 0, false}) {
		t.Errorf("rewatch under the floor: got %+v, want watched, no resume point", got)
	}

	// Down: any position counts again.
	if err := goose.DownToContext(ctx, db, ".", 66); err != nil {
		t.Fatalf("down to 66: %v", err)
	}
	for i, tc := range cases {
		if got := read(ids[i]); got.status != tc.oldStatus || got.pos != tc.pos {
			t.Errorf("after Down, %s: got %+v, want %s at %d", tc.name, got, tc.oldStatus, tc.pos)
		}
	}
	if got := read(rewatch); got != (state{"watched", 30_000, true}) {
		t.Errorf("after Down, rewatch: got %+v, want watched and resumable at 30 s", got)
	}
	if err := goose.UpContext(ctx, db, "."); err != nil {
		t.Fatalf("up again: %v", err)
	}
	if got := read(ids[0]); got.status != "unwatched" {
		t.Errorf("after Up again, film sampled for 30 s: %+v", got)
	}
}
