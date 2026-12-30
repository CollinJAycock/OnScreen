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

// Every secret-bearing setting is either a plain key or a config whose blank form
// is known, so a new one can't be forgotten here.
func TestBlankConfigs_KnowEveryConfig(t *testing.T) {
	for key := range secretKeys {
		_, known := blankConfigs[key]
		if want := strings.HasSuffix(key, "_config") && key != keyTLSConfig; known != want { // SetTLS stores a blank pair as ""
			t.Errorf("%s: known %v, want %v", key, known, want)
		}
	}
}

// Rows from before v3.3 have blank configs, sealed like real ones. Without their
// key only the length can tell, and it must not take a real one for blank.
func TestHoldsBlank(t *testing.T) {
	enc := testEncryptor(t)
	for _, c := range []struct {
		key, json string
		want      bool
	}{
		{keyOpenSubtitlesConfig, `{"api_key":"","enabled":false}`, true},
		{keyOpenSubtitlesConfig, `{"api_key":"","enabled":true}`, false}, // on, with the built-in key
		{keyOpenSubtitlesConfig, `{"api_key":"","languages":"en","enabled":false}`, false},
		{keyLastFMConfig, `{"api_key":"","shared_secret":""}`, true},
		{keyLastFMConfig, `{"api_key":"k","shared_secret":""}`, false},
		{keyTraktConfig, `{"client_id":"","client_secret":""}`, true},
		{keySMTPConfig, `{"enabled":false,"host":"","port":0,"from":""}`, true},
		{keySMTPConfig, `{"enabled":true,"host":"mx","port":25,"from":"a@b.c"}`, false},
		{keyStorageConfig, `{"enabled":false,"backend":"","endpoint":"","bucket":"","use_ssl":false}`, true},
		{keyStorageConfig, `{"enabled":false,"backend":"","endpoint":"","bucket":"","use_ssl":false,"path_mappings":{"/a":"/b"}}`, false},
		{keyTMDBAPIKey, ``, false},
	} {
		sealed, _ := enc.EncryptContext(c.json, c.key)
		legacy, _ := enc.Encrypt(c.json)
		if a, b := holdsBlank(c.key, encPrefixV2+sealed), holdsBlank(c.key, encPrefix+legacy); a != c.want || b != c.want {
			t.Errorf("%s %s: %v and %v, want %v", c.key, c.json, a, b, c.want)
		}
	}
	if holdsBlank(keyLastFMConfig, encPrefixV2+"damaged") {
		t.Error("a damaged value isn't a blank one")
	}
}

// "decrypt failed" in the log means that something is lost with this SECRET_KEY; the
// restore drill goes by it. A config that nobody filled in is no loss.
func TestDecodeStored_ReportsOnlyWhatIsLost(t *testing.T) {
	var out strings.Builder
	s := (&Service{logger: slog.New(slog.NewTextHandler(&out, nil))}).WithEncryptor(testEncryptor(t))
	other, err := auth.NewEncryptor(auth.DeriveKey32("another-secret-key-another-secret"))
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		json     string
		reported bool
	}{{blankConfigs[keyLastFMConfig], false}, {`{"api_key":"k","shared_secret":"s"}`, true}} {
		out.Reset()
		sealed, _ := other.EncryptContext(c.json, keyLastFMConfig)
		if got := s.decodeStored(context.Background(), keyLastFMConfig, encPrefixV2+sealed); got != "" {
			t.Errorf("%s: read as %q", c.json, got)
		}
		if got := strings.Contains(out.String(), "settings get: decrypt failed"); got != c.reported {
			t.Errorf("%s: reported %v, want %v: %s", c.json, got, c.reported, out.String())
		}
	}
}

// Nothing entered is nothing stored.
func TestEncodeForStore_BlankConfig(t *testing.T) {
	s := (&Service{logger: slog.New(slog.NewTextHandler(io.Discard, nil))}).WithEncryptor(testEncryptor(t))
	for key, blank := range blankConfigs {
		if got, err := s.encodeForStore(context.Background(), key, blank); got != "" || err != nil {
			t.Errorf("%s: stored %q, %v", key, got, err)
		}
	}
	if got, _ := s.encodeForStore(context.Background(), keyLastFMConfig, `{"api_key":"k","shared_secret":""}`); !strings.HasPrefix(got, encPrefixV2) {
		t.Errorf("a real one: stored %q", got)
	}
}
