//go:build integration

package main

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/db/gen"
	"github.com/onscreen/onscreen/internal/secretseal"
	"github.com/onscreen/onscreen/internal/testdb"
)

// Rotation re-keys TOTP, webhook and ListenBrainz secrets whether they are
// legacy (no-AAD) or already bound, writes every one in the bound form, and
// skips a value that doesn't open with the old key.
func TestRotateSealedColumns_Integration(t *testing.T) {
	pool := testdb.New(t)
	q := gen.New(pool)
	ctx := context.Background()
	old := mustEnc(t, strings.Repeat("a", 32))
	nw := mustEnc(t, strings.Repeat("b", 32))
	stray := mustEnc(t, strings.Repeat("c", 32))

	user := func(name string) uuid.UUID {
		u, err := q.CreateUser(ctx, gen.CreateUserParams{Username: name})
		if err != nil {
			t.Fatal(err)
		}
		return u.ID
	}
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	legacyTOTP, boundTOTP, strayTOTP := user("rk_legacy"), user("rk_bound"), user("rk_stray")
	ct, _ := old.Encrypt("T-LEGACY")
	exec(`UPDATE users SET totp_secret = $1 WHERE id = $2`, ct, legacyTOTP)
	sealed, _ := secretseal.Seal(old, "T-BOUND", secretseal.TOTPContext(boundTOTP))
	exec(`UPDATE users SET totp_secret = $1 WHERE id = $2`, sealed, boundTOTP)
	strayCT, _ := stray.Encrypt("T-STRAY")
	exec(`UPDATE users SET totp_secret = $1 WHERE id = $2`, strayCT, strayTOTP)

	hook := uuid.New()
	hookCT, _ := old.Encrypt("whsec")
	exec(`INSERT INTO webhook_endpoints (id, url, secret, events) VALUES ($1, 'https://example.invalid/h', $2, '{}')`, hook, hookCT)
	lbCT, _ := old.Encrypt("lb")
	exec(`INSERT INTO user_scrobble (user_id, listenbrainz_token) VALUES ($1, $2)`, legacyTOTP, lbCT)

	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	want := map[string][2]int{ // rotated, skipped
		"users.totp_secret":                {2, 1},
		"webhook_endpoints.secret":         {1, 0},
		"user_scrobble.listenbrainz_token": {1, 0},
	}
	for name, w := range want {
		rot, skip, err := rotateSealedColumn(sealedColumn(name))(ctx, tx, old, nw)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if rot != w[0] || skip != w[1] {
			t.Errorf("%s: rotated=%d skipped=%d, want %d/%d", name, rot, skip, w[0], w[1])
		}
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	read := func(sql string, id uuid.UUID) string {
		t.Helper()
		var v string
		if err := pool.QueryRow(ctx, sql, id).Scan(&v); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		return v
	}
	check := func(name, stored, context, want string) {
		t.Helper()
		if !secretseal.IsSealed(stored) {
			t.Errorf("%s: not bound after rotation", name)
		}
		if got, err := secretseal.Open(nw, stored, context); err != nil || got != want {
			t.Errorf("%s: new-key open got %q err %v, want %q", name, got, err, want)
		}
	}
	check("legacy totp", read(`SELECT totp_secret FROM users WHERE id = $1`, legacyTOTP), secretseal.TOTPContext(legacyTOTP), "T-LEGACY")
	check("bound totp", read(`SELECT totp_secret FROM users WHERE id = $1`, boundTOTP), secretseal.TOTPContext(boundTOTP), "T-BOUND")
	check("webhook", read(`SELECT secret FROM webhook_endpoints WHERE id = $1`, hook), secretseal.WebhookContext(hook), "whsec")
	check("listenbrainz", read(`SELECT listenbrainz_token FROM user_scrobble WHERE user_id = $1`, legacyTOTP),
		secretseal.ListenBrainzContext(legacyTOTP), "lb")
	if got := read(`SELECT totp_secret FROM users WHERE id = $1`, strayTOTP); got != strayCT {
		t.Error("a value the old key can't open was rewritten")
	}
}
