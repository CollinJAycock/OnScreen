package v1

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/onscreen/onscreen/internal/domain/settings"
)

// writeSpy names every setting with a secret in it that the handler writes.
type writeSpy struct {
	mockSettingsService
	wrote []string
}

func (s *writeSpy) note(name string) error { s.wrote = append(s.wrote, name); return nil }

func (s *writeSpy) SetTMDBAPIKey(context.Context, string) error { return s.note("tmdb_api_key") }
func (s *writeSpy) SetTVDBAPIKey(context.Context, string) error { return s.note("tvdb_api_key") }
func (s *writeSpy) SetOMDbAPIKey(context.Context, string) error { return s.note("omdb_api_key") }
func (s *writeSpy) SetFanartTVAPIKey(context.Context, string) error {
	return s.note("fanarttv_api_key")
}
func (s *writeSpy) SetArrAPIKey(context.Context, string) error { return s.note("arr_api_key") }
func (s *writeSpy) SetOpenSubtitles(context.Context, settings.OpenSubtitlesConfig) error {
	return s.note("opensubtitles")
}
func (s *writeSpy) SetLastFM(context.Context, settings.LastFMConfig) error { return s.note("lastfm") }
func (s *writeSpy) SetTrakt(context.Context, settings.TraktConfig) error   { return s.note("trakt") }
func (s *writeSpy) SetOIDC(context.Context, settings.OIDCConfig) error     { return s.note("oidc") }
func (s *writeSpy) SetLDAP(context.Context, settings.LDAPConfig) error     { return s.note("ldap") }
func (s *writeSpy) SetSAML(context.Context, settings.SAMLConfig) error     { return s.note("saml") }
func (s *writeSpy) SetSMTP(context.Context, settings.SMTPConfig) error     { return s.note("smtp") }
func (s *writeSpy) SetStorage(context.Context, settings.StorageConfig) error {
	return s.note("storage")
}
func (s *writeSpy) SetTLS(context.Context, settings.TLSConfig) error { return s.note("tls") }

// For each setting with a secret: what its page sends when nobody typed anything,
// and the least that counts as entering another one.
var secretForms = []struct{ name, untouched, typed string }{
	{"tmdb_api_key", `""`, `"new"`},
	{"tvdb_api_key", `""`, `"new"`},
	{"omdb_api_key", `""`, `"new"`},
	{"fanarttv_api_key", `""`, `"new"`},
	{"arr_api_key", `""`, `"new"`},
	{"opensubtitles", `{"api_key":"","username":"","password":"","languages":"","enabled":false}`, `{"api_key":"new"}`},
	{"lastfm", `{"api_key":"","shared_secret":""}`, `{"shared_secret":"new"}`},
	{"trakt", `{"client_id":"","client_secret":""}`, `{"client_id":"new"}`},
	{"oidc", `{"enabled":true,"display_name":"Company","issuer_url":"","client_id":"","client_secret":"","scopes":"openid"}`, `{"issuer_url":"https://idp.example"}`},
	{"ldap", `{"enabled":true,"host":"","bind_dn":"","bind_password":"","user_filter":"(uid={username})"}`, `{"host":"ldap.example"}`},
	{"saml", `{"enabled":true,"idp_metadata_url":"","entity_id":"","sp_certificate_pem":""}`, `{"idp_metadata_url":"https://idp.example/m"}`},
	{"smtp", `{"enabled":true,"host":"","port":587,"username":"","password":"","from":""}`, `{"host":"mail.example"}`},
}

func patchStatus(h *SettingsHandler, body string) int {
	rec := httptest.NewRecorder()
	h.Update(rec, httptest.NewRequest(http.MethodPatch, "/api/v1/settings", strings.NewReader(body)))
	return rec.Code
}

// What can't be opened looks empty in Settings. A form that comes back the way
// it was shown must not replace it, and one with something entered must.
func TestSettings_UnreadableStaysUntilAnotherIsEntered(t *testing.T) {
	for _, f := range secretForms {
		for _, c := range []struct {
			what, value string
			unreadable  []string
			written     bool
		}{
			{"untouched", f.untouched, []string{f.name}, false},
			{"masked", strings.ReplaceAll(f.typed, "new", "****"), []string{f.name}, strings.Contains(f.typed, "example")},
			{"blanks", strings.ReplaceAll(f.typed, "new", "  "), []string{f.name}, strings.Contains(f.typed, "example")},
			{"entered", f.typed, []string{f.name}, true},
			{"another setting is unreadable", f.untouched, []string{"storage"}, true},
		} {
			svc := &writeSpy{mockSettingsService: mockSettingsService{unreadable: c.unreadable}}
			if code := patchStatus(NewSettingsHandler(svc, slog.Default()), `{"`+f.name+`":`+c.value+`}`); code != http.StatusNoContent {
				t.Fatalf("%s, %s: status %d", f.name, c.what, code)
			}
			if got := slices.Contains(svc.wrote, f.name); got != c.written {
				t.Errorf("%s, %s: written=%v, want %v", f.name, c.what, got, c.written)
			}
		}
	}
}

// The media storage has a form of its own, sent back as a whole.
func TestSettings_UnreadableStorageStaysUntilAnotherIsEntered(t *testing.T) {
	for body, written := range map[string]bool{
		`{"enabled":false,"backend":"","use_ssl":false,"unreadable":true}`:                        false,
		`{"enabled":true,"backend":"s3","secret_key":"****","use_ssl":true}`:                      false,
		`{"enabled":true,"backend":"s3","endpoint":"s3.example","bucket":"b","path_mappings":{}}`: true,
	} {
		svc := &writeSpy{mockSettingsService: mockSettingsService{unreadable: []string{"storage"}}}
		rec := httptest.NewRecorder()
		NewSettingsHandler(svc, slog.Default()).UpdateStorage(rec, httptest.NewRequest(http.MethodPut, "/", strings.NewReader(body)))
		if rec.Code != http.StatusNoContent || (len(svc.wrote) > 0) != written {
			t.Errorf("%s: status %d, written %v, want %v", body, rec.Code, svc.wrote, written)
		}
	}
}

// Looking at Settings stores nothing. It used to make up a key for the Radarr,
// Sonarr and Lidarr notifications that nobody could ever read, and with another
// SECRET_KEY that replaced the real one.
func TestSettings_GetWritesNothing(t *testing.T) {
	svc := &writeSpy{mockSettingsService: mockSettingsService{unreadable: []string{"arr_api_key"}}}
	rec := httptest.NewRecorder()
	NewSettingsHandler(svc, slog.Default()).Get(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	var out struct {
		Data struct {
			ArrAPIKey  string   `json:"arr_api_key"`
			Unreadable []string `json:"unreadable"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if len(svc.wrote) > 0 || out.Data.ArrAPIKey != "" || !slices.Equal(out.Data.Unreadable, []string{"arr_api_key"}) {
		t.Errorf("wrote %v, answered %+v", svc.wrote, out.Data)
	}
}

// If the stored settings can't be checked, nothing is answered and nothing is
// written: "not set" would be a guess, and the next Save would make it true.
func TestSettings_NothingHappensIfTheCheckFails(t *testing.T) {
	svc := &writeSpy{mockSettingsService: mockSettingsService{unreadableErr: errors.New("database is down")}}
	h := NewSettingsHandler(svc, slog.Default())
	for name, handle := range map[string]http.HandlerFunc{
		"Get": h.Get, "Update": h.Update, "GetStorage": h.GetStorage, "UpdateStorage": h.UpdateStorage, "GetTLS": h.GetTLS,
	} {
		rec := httptest.NewRecorder()
		handle(rec, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"tmdb_api_key":"new","endpoint":"s3.example"}`)))
		if rec.Code != http.StatusInternalServerError || len(svc.wrote) > 0 {
			t.Errorf("%s: status %d, wrote %v", name, rec.Code, svc.wrote)
		}
	}
}

// Removing one has to be asked for by name, and a refused save removes nothing.
func TestSettings_ForgetUnreadable(t *testing.T) {
	svc := &mockSettingsService{unreadable: []string{"oidc", "tls", "tmdb_api_key"}}
	h := NewSettingsHandler(svc, slog.Default())
	if code := patchStatus(h, `{"forget_unreadable":["oidc"],"requests":{"quota_movies":-1}}`); code != http.StatusUnprocessableEntity {
		t.Fatalf("status %d", code)
	}
	if len(svc.unreadable) != 3 {
		t.Fatalf("a refused save removed something: %v", svc.unreadable)
	}
	if code := patchStatus(h, `{"forget_unreadable":["oidc","tls"],"tmdb_api_key":""}`); code != http.StatusNoContent {
		t.Fatalf("status %d", code)
	}
	if !slices.Equal(svc.unreadable, []string{"tmdb_api_key"}) {
		t.Errorf("left: %v", svc.unreadable)
	}
}

func TestGetTLS_SaysThatTheCertificateCantBeRead(t *testing.T) {
	for _, c := range []struct {
		env, want  bool
		unreadable []string
	}{{false, true, []string{"tls"}}, {false, false, []string{"oidc"}}, {true, false, []string{"tls"}}} {
		h := NewSettingsHandler(&mockSettingsService{unreadable: c.unreadable}, slog.Default()).SetTLSEnvConfigured(c.env)
		rec := httptest.NewRecorder()
		h.GetTLS(rec, httptest.NewRequest(http.MethodGet, "/", nil))
		if got := strings.Contains(rec.Body.String(), `"unreadable":true`); got != c.want {
			t.Errorf("%+v: %s", c, rec.Body)
		}
	}
}
