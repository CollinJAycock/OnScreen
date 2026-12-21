//go:build integration

// Run with: go test -tags 'dev integration' -p 1 -run Revoke ./cmd/rotate-key/
package main

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/onscreen/onscreen/internal/db/gen"
	"github.com/onscreen/onscreen/internal/testdb"
)

// Refresh tokens and API keys are plain SHA-256 hashes, so a rotation that only
// re-encrypts secrets leaves every credential minted while the old key was
// compromised (a forged admin's API key, a refresh session from a claimed
// pairing code) working under the new key. -revoke-sessions ends them all in
// the rotation's transaction: every sign-in and API key deleted, every session
// epoch bumped. A dry run (rolled back) changes nothing.
func TestRevokeCredentials_Integration(t *testing.T) {
	pool := testdb.New(t)
	q := gen.New(pool)
	ctx := context.Background()

	hash := "placeholder-bcrypt-hash"
	var users []uuid.UUID
	for _, name := range []string{"rk_alice", "rk_bob"} {
		u, err := q.CreateUser(ctx, gen.CreateUserParams{Username: name, PasswordHash: &hash})
		if err != nil {
			t.Fatal(err)
		}
		users = append(users, u.ID)
		if _, err := q.CreateSession(ctx, gen.CreateSessionParams{
			UserID: u.ID, TokenHash: "tok-" + name,
			ExpiresAt: pgtype.Timestamptz{Time: time.Now().Add(time.Hour), Valid: true},
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := q.CreateAPIKey(ctx, gen.CreateAPIKeyParams{
			UserID: u.ID, Name: "k", KeyHash: "key-" + name, KeyPrefix: "osk_test", Scope: "full",
		}); err != nil {
			t.Fatal(err)
		}
	}
	epochs := func() []int64 {
		var out []int64
		for _, id := range users {
			e, err := q.GetSessionEpoch(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			out = append(out, e)
		}
		return out
	}
	count := func(table string) int {
		var n int
		if err := pool.QueryRow(ctx, "SELECT count(*) FROM "+table).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	before := epochs()

	// Dry run: counted, then rolled back.
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	c, err := revokeCredentials(ctx, tx)
	if err != nil {
		t.Fatal(err)
	}
	if c.epochsBumped != 2 || c.sessionsDeleted != 2 || c.apiKeysDeleted != 2 {
		t.Errorf("dry-run counts = %+v, want 2/2/2", c)
	}
	_ = tx.Rollback(ctx)
	if count("sessions") != 2 || count("api_keys") != 2 {
		t.Fatal("a rolled-back run deleted credentials")
	}

	// Applied.
	tx, err = pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := revokeCredentials(ctx, tx); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if n := count("sessions"); n != 0 {
		t.Errorf("%d sessions survived", n)
	}
	if n := count("api_keys"); n != 0 {
		t.Errorf("%d API keys survived", n)
	}
	for i, e := range epochs() {
		if e != before[i]+1 {
			t.Errorf("user %d epoch %d -> %d, want one bump", i, before[i], e)
		}
	}
}
