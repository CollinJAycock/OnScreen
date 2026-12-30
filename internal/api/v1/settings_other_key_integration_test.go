//go:build integration

package v1

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/onscreen/onscreen/internal/auth"
	"github.com/onscreen/onscreen/internal/domain/settings"
	"github.com/onscreen/onscreen/internal/testdb"
)

// settingsWithKey is the settings service of a server that runs with key.
func settingsWithKey(t *testing.T, pool *pgxpool.Pool, key string) *settings.Service {
	t.Helper()
	enc, err := auth.NewEncryptor(auth.DeriveKey32(strings.Repeat(key, 32)))
	if err != nil {
		t.Fatal(err)
	}
	return settings.New(pool, slog.New(slog.NewTextHandler(io.Discard, nil))).WithEncryptor(enc)
}

// secretsOf is everything svc can read of the settings with secrets in them.
func secretsOf(ctx context.Context, svc *settings.Service) map[string]any {
	return map[string]any{
		"tmdb_api_key": svc.TMDBAPIKey(ctx), "tvdb_api_key": svc.TVDBAPIKey(ctx), "omdb_api_key": svc.OMDbAPIKey(ctx),
		"fanarttv_api_key": svc.FanartTVAPIKey(ctx), "arr_api_key": svc.ArrAPIKey(ctx),
		"opensubtitles": svc.OpenSubtitles(ctx), "lastfm": svc.LastFM(ctx), "trakt": svc.Trakt(ctx),
		"oidc": svc.OIDC(ctx), "ldap": svc.LDAP(ctx), "saml": svc.SAML(ctx), "smtp": svc.SMTP(ctx),
		"storage": svc.Storage(ctx), "tls": svc.TLS(ctx),
	}
}

func storeSecrets(ctx context.Context, t *testing.T, svc *settings.Service) {
	t.Helper()
	for _, err := range []error{
		svc.SetTMDBAPIKey(ctx, "tmdb"), svc.SetTVDBAPIKey(ctx, "tvdb"), svc.SetOMDbAPIKey(ctx, "omdb"),
		svc.SetFanartTVAPIKey(ctx, "fanart"), svc.SetArrAPIKey(ctx, "arr"),
		svc.SetOpenSubtitles(ctx, settings.OpenSubtitlesConfig{APIKey: "os", Username: "u", Password: "p", Languages: "en", Enabled: true}),
		svc.SetLastFM(ctx, settings.LastFMConfig{APIKey: "lfm", SharedSecret: "s"}),
		svc.SetTrakt(ctx, settings.TraktConfig{ClientID: "id", ClientSecret: "s"}),
		svc.SetOIDC(ctx, settings.OIDCConfig{Enabled: true, IssuerURL: "https://idp.example", ClientID: "c", ClientSecret: "s"}),
		svc.SetLDAP(ctx, settings.LDAPConfig{Enabled: true, Host: "ldap.example:636", BindDN: "cn=x", BindPassword: "p"}),
		svc.SetSAML(ctx, settings.SAMLConfig{Enabled: true, IdPMetadataURL: "https://idp.example/m", SPCertificatePEM: "c", SPPrivateKeyPEM: "k"}),
		svc.SetSMTP(ctx, settings.SMTPConfig{Enabled: true, Host: "mail.example", Port: 587, Password: "p"}),
		svc.SetStorage(ctx, settings.StorageConfig{Enabled: true, Backend: "s3", Endpoint: "s3.example", Bucket: "b", AccessKey: "a", SecretKey: "s"}),
		svc.SetTLS(ctx, settings.TLSConfig{CertPEM: "c", KeyPEM: "k"}),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
}

func request(t *testing.T, handle http.HandlerFunc, method, body string) map[string]any {
	t.Helper()
	rec := httptest.NewRecorder()
	handle(rec, httptest.NewRequest(method, "/", strings.NewReader(body)))
	if rec.Code >= 300 {
		t.Fatalf("%s: %d %s", method, rec.Code, rec.Body)
	}
	var out map[string]any
	if rec.Body.Len() > 0 {
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
	}
	if data, ok := out["data"].(map[string]any); ok {
		return data
	}
	return out
}

// openPages loads each page in Settings from h. The result saves them all through a
// server, which may be another one by then, and returns the status codes. A page
// sends back every field it was given, and what it was told about them, so this is
// what saving does without anybody typing anything.
func openPages(t *testing.T, h *SettingsHandler) func(*SettingsHandler) []int {
	t.Helper()
	shown := request(t, h.Get, "GET", "")
	var bodies []string
	for _, page := range [][]string{
		{"tmdb_api_key", "tvdb_api_key", "omdb_api_key", "fanarttv_api_key", "omdb_daily_limit", "arr_api_key",
			"opensubtitles", "lastfm", "trakt", "general", "web_downloads_enabled"},
		{"oidc"}, {"ldap"}, {"saml"}, {"smtp"},
	} {
		body := map[string]any{"unreadable": shown["unreadable"]}
		for _, field := range page {
			body[field] = shown[field]
		}
		b, _ := json.Marshal(body)
		bodies = append(bodies, string(b))
	}
	storage, _ := json.Marshal(request(t, h.GetStorage, "GET", ""))
	return func(h *SettingsHandler) (codes []int) {
		save := func(handle http.HandlerFunc, body string) {
			rec := httptest.NewRecorder()
			handle(rec, httptest.NewRequest("PUT", "/", strings.NewReader(body)))
			codes = append(codes, rec.Code)
		}
		for _, body := range bodies {
			save(h.Update, body)
		}
		save(h.UpdateStorage, string(storage))
		return codes
	}
}

// allSame checks that svc reads what it read before.
func allSame(ctx context.Context, t *testing.T, svc *settings.Service, want map[string]any) {
	t.Helper()
	got := secretsOf(ctx, svc)
	for name := range want {
		if !reflect.DeepEqual(got[name], want[name]) {
			t.Errorf("%s was overwritten: %+v", name, got[name])
		}
	}
}

// A page stays open while the server gets another SECRET_KEY, or its old one back.
// Its empty fields, or its masks, must not take the place of what is stored.
func TestSettings_PageOpenWhileTheKeyChanges_Integration(t *testing.T) {
	ctx := context.Background()
	pool := testdb.New(t)
	first, other := settingsWithKey(t, pool, "a"), settingsWithKey(t, pool, "b")
	storeSecrets(ctx, t, first)
	want := secretsOf(ctx, first)
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	conflicts := slices.Repeat([]int{http.StatusConflict}, 6)

	save := openPages(t, NewSettingsHandler(other, quiet))
	if codes := save(NewSettingsHandler(first, quiet)); !slices.Equal(codes, conflicts) {
		t.Errorf("opened without the key, saved with it: %v", codes)
	}
	save = openPages(t, NewSettingsHandler(first, quiet))
	if codes := save(NewSettingsHandler(other, quiet)); !slices.Equal(codes, conflicts) {
		t.Errorf("opened with the key, saved without it: %v", codes)
	}
	allSame(ctx, t, settingsWithKey(t, pool, "a"), want)
	if codes := save(NewSettingsHandler(first, quiet)); !slices.Equal(codes, slices.Repeat([]int{http.StatusNoContent}, 6)) {
		t.Errorf("nothing has changed: %v", codes)
	}
	allSame(ctx, t, settingsWithKey(t, pool, "a"), want)
}

// A server that runs with another SECRET_KEY can't open the secrets that are
// stored. Opening Settings and saving it must not cost anybody those secrets:
// with the old key, or after rotate-key, all of them have to be there again.
func TestSettings_OtherSecretKeyKeepsWhatItCantRead_Integration(t *testing.T) {
	ctx := context.Background()
	pool := testdb.New(t)
	before := settingsWithKey(t, pool, "a")
	storeSecrets(ctx, t, before)
	want := secretsOf(ctx, before)

	h := NewSettingsHandler(settingsWithKey(t, pool, "b"), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if codes := openPages(t, h)(h); !slices.Equal(codes, slices.Repeat([]int{http.StatusNoContent}, 6)) {
		t.Errorf("saving each page: %v", codes)
	}
	allSame(ctx, t, settingsWithKey(t, pool, "a"), want)

	// The pages name all of them, and stop once another value is entered.
	unreadable := func() (names []string) {
		for _, n := range request(t, h.Get, "GET", "")["unreadable"].([]any) {
			names = append(names, n.(string))
		}
		return names
	}
	if all := slices.Sorted(maps.Keys(want)); !slices.Equal(unreadable(), all) {
		t.Errorf("unreadable: %v, want %v", unreadable(), all)
	}
	if request(t, h.GetStorage, "GET", "")["unreadable"] != true || request(t, h.GetTLS, "GET", "")["unreadable"] != true {
		t.Error("the storage and certificate pages don't say it")
	}
	request(t, h.Update, "PATCH", `{"tmdb_api_key":"new","smtp":{"host":"new.example","port":25,"password":""},"forget_unreadable":["ldap","tls"]}`)
	if left := unreadable(); len(left) != len(want)-4 {
		t.Errorf("still unreadable: %v", left)
	}
	svc := settingsWithKey(t, pool, "b")
	if svc.TMDBAPIKey(ctx) != "new" || svc.SMTP(ctx).Host != "new.example" {
		t.Error("the new values weren't stored")
	}
}
