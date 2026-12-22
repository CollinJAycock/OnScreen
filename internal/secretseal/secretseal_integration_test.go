//go:build integration

package secretseal

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/db/gen"
	"github.com/onscreen/onscreen/internal/testdb"
)

// UpgradeLegacy re-seals every legacy row in the three columns, bound to its
// row; leaves sealed, empty and undecryptable rows alone; and finds nothing
// to do on a second run.
func TestUpgradeLegacy(t *testing.T) {
	ctx := context.Background()
	pool := testdb.New(t)
	q := gen.New(pool)
	enc := testEnc(t, strings.Repeat("s", 32))
	other := testEnc(t, strings.Repeat("o", 32))

	user := func() uuid.UUID {
		u, err := q.CreateUser(ctx, gen.CreateUserParams{Username: "u-" + uuid.NewString()[:8]})
		if err != nil {
			t.Fatalf("create user: %v", err)
		}
		return u.ID
	}
	legacy := func(plain string) string {
		ct, err := enc.Encrypt(plain)
		if err != nil {
			t.Fatalf("encrypt: %v", err)
		}
		return ct
	}
	exec := func(sql string, args ...any) {
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}

	// users.totp_secret: one legacy, one already sealed, one under another key.
	legacyUser, sealedUser, strayUser := user(), user(), user()
	exec(`UPDATE users SET totp_secret = $1 WHERE id = $2`, legacy("TOTPLEGACY"), legacyUser)
	sealedTOTP, err := Seal(enc, "TOTPSEALED", TOTPContext(sealedUser))
	if err != nil {
		t.Fatalf("seal: %v", err)
	}
	exec(`UPDATE users SET totp_secret = $1 WHERE id = $2`, sealedTOTP, sealedUser)
	strayCT, _ := other.Encrypt("TOTPSTRAY")
	exec(`UPDATE users SET totp_secret = $1 WHERE id = $2`, strayCT, strayUser)

	// webhook_endpoints.secret: one legacy, one without a secret.
	hookID, bareHook := uuid.New(), uuid.New()
	exec(`INSERT INTO webhook_endpoints (id, url, secret, events) VALUES ($1, 'https://example.invalid/h', $2, '{}')`,
		hookID, legacy("whsec"))
	exec(`INSERT INTO webhook_endpoints (id, url, secret, events) VALUES ($1, 'https://example.invalid/b', NULL, '{}')`,
		bareHook)

	// user_scrobble.listenbrainz_token: one legacy.
	lbUser := user()
	exec(`INSERT INTO user_scrobble (user_id, listenbrainz_token, listenbrainz_enabled) VALUES ($1, $2, true)`,
		lbUser, legacy("lb-token"))

	results, err := UpgradeLegacy(ctx, pool, enc)
	if err != nil {
		t.Fatalf("UpgradeLegacy: %v", err)
	}
	byCol := map[string]Result{}
	for _, r := range results {
		byCol[r.Column] = r
	}
	if r := byCol["users.totp_secret"]; r.Upgraded != 1 || r.Undecryptable != 1 {
		t.Errorf("totp: %+v, want 1 upgraded, 1 undecryptable", r)
	}
	if r := byCol["webhook_endpoints.secret"]; r.Upgraded != 1 {
		t.Errorf("webhook: %+v, want 1 upgraded", r)
	}
	if r := byCol["user_scrobble.listenbrainz_token"]; r.Upgraded != 1 {
		t.Errorf("listenbrainz: %+v, want 1 upgraded", r)
	}

	read := func(sql string, id uuid.UUID) string {
		var v *string
		if err := pool.QueryRow(ctx, sql, id).Scan(&v); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		if v == nil {
			return ""
		}
		return *v
	}
	check := func(name, stored, context, want string) {
		t.Helper()
		if !IsSealed(stored) {
			t.Errorf("%s: not sealed after upgrade: %q", name, stored)
			return
		}
		got, err := Open(enc, stored, context)
		if err != nil || got != want {
			t.Errorf("%s: open got %q err %v, want %q", name, got, err, want)
		}
	}
	check("totp", read(`SELECT totp_secret FROM users WHERE id = $1`, legacyUser), TOTPContext(legacyUser), "TOTPLEGACY")
	check("webhook", read(`SELECT secret FROM webhook_endpoints WHERE id = $1`, hookID), WebhookContext(hookID), "whsec")
	check("listenbrainz", read(`SELECT listenbrainz_token FROM user_scrobble WHERE user_id = $1`, lbUser),
		ListenBrainzContext(lbUser), "lb-token")

	if got := read(`SELECT totp_secret FROM users WHERE id = $1`, sealedUser); got != sealedTOTP {
		t.Error("an already-sealed row was rewritten")
	}
	if got := read(`SELECT totp_secret FROM users WHERE id = $1`, strayUser); got != strayCT {
		t.Error("an undecryptable row was changed")
	}
	if got := read(`SELECT secret FROM webhook_endpoints WHERE id = $1`, bareHook); got != "" {
		t.Errorf("a webhook without a secret gained one: %q", got)
	}

	// Second run: only the undecryptable row is still legacy.
	again, err := UpgradeLegacy(ctx, pool, enc)
	if err != nil {
		t.Fatalf("UpgradeLegacy (2nd): %v", err)
	}
	for _, r := range again {
		if r.Upgraded != 0 || r.Raced != 0 {
			t.Errorf("2nd run changed %s: %+v", r.Column, r)
		}
	}
}
