package settings

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/onscreen/onscreen/internal/auth"
)

// The scrobble apps' configs carry secrets (the Last.fm shared secret, the
// Trakt client secret), so they must be on the encrypted-at-rest allowlist;
// rotate-key then re-seals them with the rest of server_settings.
func TestScrobbleAppConfigsAreEncryptedAtRest(t *testing.T) {
	s := &Service{}
	for _, key := range []string{keyLastFMConfig, keyTraktConfig} {
		if !s.isSecretKey(key) {
			t.Errorf("%s must be in secretKeys", key)
		}
	}
}

// The OMDb key is a credential like the TMDB and TVDB keys.
func TestOMDbKeyIsEncryptedAtRest(t *testing.T) {
	if !(&Service{}).isSecretKey(keyOMDbAPIKey) {
		t.Error("omdb_api_key must be in secretKeys")
	}
}

// The fanart.tv key is a credential like the OMDb key.
func TestFanartTVKeyIsEncryptedAtRest(t *testing.T) {
	if !(&Service{}).isSecretKey(keyFanartTVAPIKey) {
		t.Error("fanarttv_api_key must be in secretKeys")
	}
}

func testEncryptor(t *testing.T) *auth.Encryptor {
	t.Helper()
	enc, err := auth.NewEncryptor(auth.DeriveKey32(strings.Repeat("k", 32)))
	if err != nil {
		t.Fatal(err)
	}
	return enc
}

// A v1 (no associated data) ciphertext is interchangeable with every other
// no-AAD ciphertext sealed under SECRET_KEY: TOTP secrets, webhook secrets,
// ListenBrainz tokens. Pasted into a plain setting whose value an admin API
// echoes back (transcode_encoders), it must not come back decrypted — that
// made the settings table a decryption oracle for an admin session.
func TestDecodeStored_V1OnlyDecryptsOnSecretKeys(t *testing.T) {
	enc := testEncryptor(t)
	s := (&Service{logger: slog.New(slog.NewTextHandler(io.Discard, nil))}).WithEncryptor(enc)
	ct, err := enc.Encrypt("JBSWY3DPEHPK3PXP") // e.g. users.totp_secret
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if got := s.decodeStored(ctx, keyTranscodeEncoders, encPrefix+ct); got != "" {
		t.Fatalf("v1 ciphertext in a plain setting decrypted to %q", got)
	}
	// Legacy v1 rows on the secret-bearing keys still read.
	if got := s.decodeStored(ctx, keyTMDBAPIKey, encPrefix+ct); got != "JBSWY3DPEHPK3PXP" {
		t.Fatalf("legacy v1 secret row: got %q", got)
	}
	// v2 binds the key name, so it decrypts only in its own row.
	ct2, _ := enc.EncryptContext("tok", keyTMDBAPIKey)
	if got := s.decodeStored(ctx, keyTMDBAPIKey, encPrefixV2+ct2); got != "tok" {
		t.Fatalf("v2 own row: got %q", got)
	}
	if got := s.decodeStored(ctx, keyTranscodeEncoders, encPrefixV2+ct2); got != "" {
		t.Fatalf("v2 ciphertext moved to another row decrypted to %q", got)
	}
	if got := s.decodeStored(ctx, keyTranscodeEncoders, "h264_nvenc,libx264"); got != "h264_nvenc,libx264" {
		t.Fatalf("plain value: got %q", got)
	}
}

// A plain setting refuses a value carrying an encryption sentinel, so a pasted
// ciphertext is never stored where a later read (or a later move of the key
// onto the encrypted allow-list, or rotate-key) could decrypt it.
func TestEncodeForStore_RefusesSentinelOnPlainKeys(t *testing.T) {
	s := (&Service{logger: slog.New(slog.NewTextHandler(io.Discard, nil))}).WithEncryptor(testEncryptor(t))
	ctx := context.Background()
	for _, v := range []string{"encv1:AAAA", "encv2:AAAA"} {
		if _, err := s.encodeForStore(ctx, keyTranscodeEncoders, v); !errors.Is(err, ErrInvalidSetting) {
			t.Errorf("plain key took %q: err %v", v, err)
		}
	}
	if got, err := s.encodeForStore(ctx, keyTranscodeEncoders, "h264_nvenc"); err != nil || got != "h264_nvenc" {
		t.Errorf("plain value: %q, %v", got, err)
	}
	// A secret key encrypts whatever it is given, sentinel or not.
	got, err := s.encodeForStore(ctx, keyTMDBAPIKey, "encv1:AAAA")
	if err != nil || !strings.HasPrefix(got, encPrefixV2) {
		t.Errorf("secret key: %q, %v", got, err)
	}
	if !IsSecretKey(keyTMDBAPIKey) || IsSecretKey(keyTranscodeEncoders) {
		t.Error("IsSecretKey disagrees with secretKeys")
	}
}
