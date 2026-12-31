//go:build integration

package main

import (
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/auth"
	"github.com/onscreen/onscreen/internal/db/gen"
	"github.com/onscreen/onscreen/internal/testdb"
)

// A box starts with a date from weeks ago, somebody signs in, and then it gets
// internet and the right time.
func TestClockKeeper_Integration(t *testing.T) {
	const day = 24 * time.Hour
	for name, tc := range map[string]struct {
		by   time.Duration // how far the clock is put right
		want string        // the sign-ins that still work
	}{
		"40 days forward": {40 * day, "just now, long ago"},
		"a year back":     {-365 * day, "just now, long ago"},
		"not at all":      {0, "just now, long ago"},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, pool := t.Context(), testdb.New(t)
			var user uuid.UUID
			if err := pool.QueryRow(ctx, `INSERT INTO users (username) VALUES ('anna') RETURNING id`).Scan(&user); err != nil {
				t.Fatal(err)
			}
			// The database's clock is right; the box's was wrong by tc.by until now.
			add := func(what string, seen time.Time) {
				if _, err := pool.Exec(ctx, `INSERT INTO sessions (user_id, token_hash, client_name, created_at, last_seen, expires_at, absolute_expires_at)
					VALUES ($1, $2, $2, $3, $3, $4, $5)`, user, what, seen, seen.Add(auth.RefreshTokenTTL), seen.Add(90*day)); err != nil {
					t.Fatal(err)
				}
			}
			now := time.Now()
			add("just now", now.Add(-tc.by-time.Minute)) // written by the wrong clock
			add("long ago", now.Add(-10*day))            // by the right one, before the box was off
			add("too long ago", now.Add(-31*day))
			k := &clockKeeper{clock: auth.JumpedClock(tc.by), q: gen.New(pool), uptime: func() time.Duration { return 2 * time.Hour }, logger: slog.Default()}
			for range 2 { // the second time there is nothing left to do
				if _, err := (settledRetention{gen.New(pool), k}).DeleteExpiredSessions(ctx); err != nil {
					t.Fatal(err)
				}
			}
			var left string
			var ends time.Time
			if err := pool.QueryRow(ctx, `SELECT string_agg(client_name, ', ' ORDER BY client_name), max(expires_at) FROM sessions`).Scan(&left, &ends); err != nil {
				t.Fatal(err)
			}
			if left != tc.want {
				t.Errorf("signed in: %q, want %q", left, tc.want)
			}
			if d := ends.Sub(now) - auth.RefreshTokenTTL; d.Abs() > 5*time.Minute {
				t.Errorf("the newest sign-in ends %v after 30 days, want 30 days from now", d)
			}
		})
	}
}
