//go:build integration

package settings

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/onscreen/onscreen/internal/auth"
	"github.com/onscreen/onscreen/internal/testdb"
)

// TestService_PublicReadKeysCached_Integration: the settings behind the
// anonymous status endpoints (capabilities, the login page's enabled flags)
// are served from a short in-process cache instead of a primary-pool query
// and a decrypt per request; a write through the Service shows at once, and
// every other key is still read from the table each time.
func TestService_PublicReadKeysCached_Integration(t *testing.T) {
	pool := testdb.New(t)
	enc, err := auth.NewEncryptor(auth.DeriveKey32("settings-read-cache-test-key-32b!"))
	if err != nil {
		t.Fatal(err)
	}
	svc := New(pool, slog.Default()).WithEncryptor(enc)
	ctx := context.Background()

	if err := svc.SetOIDC(ctx, OIDCConfig{Enabled: true, IssuerURL: "https://idp.example", ClientID: "a"}); err != nil {
		t.Fatal(err)
	}
	if got := svc.OIDC(ctx); got.ClientID != "a" {
		t.Fatalf("OIDC after set = %+v", got)
	}
	// A change behind the Service's back (another instance) is not seen
	// within the TTL: the read came from the cache, not the table.
	if _, err := pool.Exec(ctx, `UPDATE server_settings SET value = '' WHERE key = $1`, keyOIDCConfig); err != nil {
		t.Fatal(err)
	}
	if got := svc.OIDC(ctx); got.ClientID != "a" {
		t.Fatalf("OIDC within the TTL = %+v, want the cached config", got)
	}
	// Settings asks first what can't be read. After that it sees what the other
	// instance has just stored: its page sends back what it was shown.
	if _, err := svc.Unreadable(ctx); err != nil {
		t.Fatal(err)
	}
	if got := svc.OIDC(ctx); got.ClientID != "" {
		t.Fatalf("OIDC in Settings = %+v, want what is stored", got)
	}
	// A write through the Service shows on the very next read.
	if err := svc.SetOIDC(ctx, OIDCConfig{Enabled: true, IssuerURL: "https://idp.example", ClientID: "b"}); err != nil {
		t.Fatal(err)
	}
	if got := svc.OIDC(ctx); got.ClientID != "b" {
		t.Fatalf("OIDC after a second set = %+v, want ClientID b", got)
	}
	// And the TTL bounds how long another instance's write goes unseen.
	if _, err := pool.Exec(ctx, `DELETE FROM server_settings WHERE key = $1`, keyOIDCConfig); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(readCacheTTL + 2*time.Second)
	for svc.OIDC(ctx).ClientID != "" {
		if time.Now().After(deadline) {
			t.Fatal("cached OIDC config outlived readCacheTTL")
		}
		time.Sleep(100 * time.Millisecond)
	}

	// Keys outside publicReadKeys are read from the table every time.
	if err := svc.SetTVDBAPIKey(ctx, "one"); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM server_settings WHERE key = $1`, keyTVDBAPIKey); err != nil {
		t.Fatal(err)
	}
	if got := svc.TVDBAPIKey(ctx); got != "" {
		t.Fatalf("TVDB key = %q after the row was deleted, want a fresh read", got)
	}
}
