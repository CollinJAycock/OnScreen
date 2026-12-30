//go:build integration

package settings

import (
	"context"
	"io"
	"log/slog"
	"slices"
	"testing"

	"github.com/onscreen/onscreen/internal/auth"
	"github.com/onscreen/onscreen/internal/testdb"
)

func TestService_Unreadable_Integration(t *testing.T) {
	ctx := context.Background()
	pool := testdb.New(t)
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	other, err := auth.NewEncryptor(auth.DeriveKey32("another-secret-key-another-secret"))
	if err != nil {
		t.Fatal(err)
	}
	svc, foreign := New(pool, quiet).WithEncryptor(testEncryptor(t)), New(pool, quiet).WithEncryptor(other)
	list := func(want ...string) {
		t.Helper()
		got, err := svc.Unreadable(ctx)
		if err != nil || !slices.Equal(got, want) {
			t.Fatalf("unreadable: %v, %v; want %v", got, err, want)
		}
	}
	put := func(key, value string) {
		t.Helper()
		if _, err := pool.Exec(ctx, `INSERT INTO server_settings (key, value) VALUES ($1, $2)
			ON CONFLICT (key) DO UPDATE SET value = $2`, key, value); err != nil {
			t.Fatal(err)
		}
	}
	list()

	// Sealed under another key, damaged, and moved over from another row.
	if err := foreign.SetTMDBAPIKey(ctx, "x"); err != nil {
		t.Fatal(err)
	}
	if err := foreign.SetOIDC(ctx, OIDCConfig{IssuerURL: "https://idp.example"}); err != nil {
		t.Fatal(err)
	}
	put(keyTVDBAPIKey, "encv2:damaged")
	moved, _ := svc.enc.EncryptContext("x", keyTMDBAPIKey)
	put(keyArrAPIKey, encPrefixV2+moved)
	// Readable: own key, both envelopes and the plain text from before, and empty.
	if err := svc.SetTLS(ctx, TLSConfig{CertPEM: "c", KeyPEM: "k"}); err != nil {
		t.Fatal(err)
	}
	legacy, _ := svc.enc.Encrypt("omdb")
	put(keyOMDbAPIKey, encPrefix+legacy)
	put(keyFanartTVAPIKey, "plain")
	put(keySMTPConfig, "")
	// Not a secret: whatever is in there is none of this list's business.
	put(keyTranscodeEncoders, encPrefix+legacy)
	list("arr_api_key", "oidc", "tmdb_api_key", "tvdb_api_key")

	// Nobody entered these: a row from before v3.3, and one saved now.
	blank, _ := other.EncryptContext(blankConfigs[keyLastFMConfig], keyLastFMConfig)
	put(keyLastFMConfig, encPrefixV2+blank)
	for _, err := range []error{foreign.SetTrakt(ctx, TraktConfig{}), foreign.SetLDAP(ctx, LDAPConfig{}),
		foreign.SetStorage(ctx, StorageConfig{Backend: "local", UseSSL: true, PathMappings: map[string]string{}})} {
		if err != nil {
			t.Fatal(err)
		}
	}
	list("arr_api_key", "oidc", "tmdb_api_key", "tvdb_api_key")
	// But this is all that a standby site enters.
	if err := foreign.SetStorage(ctx, StorageConfig{PathMappings: map[string]string{"/a": "/b"}}); err != nil {
		t.Fatal(err)
	}
	list("arr_api_key", "oidc", "storage", "tmdb_api_key", "tvdb_api_key")
	put(keyStorageConfig, "")

	// Entering another value takes a setting off the list.
	if err := svc.SetTMDBAPIKey(ctx, "new"); err != nil {
		t.Fatal(err)
	}
	list("arr_api_key", "oidc", "tvdb_api_key")

	// Clearing touches only what is named and can't be read.
	gone, err := svc.ForgetUnreadable(ctx, []string{"tvdb_api_key", "oidc", "tls", "omdb_api_key", "nonsense"})
	if err != nil || !slices.Equal(gone, []string{"oidc", "tvdb_api_key"}) {
		t.Fatalf("cleared %v, %v", gone, err)
	}
	list("arr_api_key")
	if svc.TLS(ctx).KeyPEM != "k" || svc.OMDbAPIKey(ctx) != "omdb" || svc.TMDBAPIKey(ctx) != "new" {
		t.Error("a readable setting was cleared")
	}

	// Without an encryptor nothing sealed can be read.
	got, err := New(pool, quiet).Unreadable(ctx)
	if err != nil || !slices.Equal(got, []string{"arr_api_key", "omdb_api_key", "tls", "tmdb_api_key"}) {
		t.Errorf("no encryptor: %v, %v", got, err)
	}
	pool.Close()
	if _, err := svc.Unreadable(ctx); err == nil {
		t.Error("a failed query must not look like an empty list")
	}
}
