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

// writeSpy names every setting with a secret in it that the handler writes, and
// the ones it reads before it has asked what can't be read.
type writeSpy struct {
	mockSettingsService
	wrote, early []string
	asked        bool
}

func (s *writeSpy) note(name string) error { s.wrote = append(s.wrote, name); return nil }
func (s *writeSpy) read(name string) {
	if !s.asked {
		s.early = append(s.early, name)
	}
}

func (s *writeSpy) Unreadable(ctx context.Context) ([]string, error) {
	s.asked = true
	return s.mockSettingsService.Unreadable(ctx)
}
func (s *writeSpy) TMDBAPIKey(ctx context.Context) string {
	s.read("tmdb_api_key")
	return s.mockSettingsService.TMDBAPIKey(ctx)
}
func (s *writeSpy) SMTP(ctx context.Context) settings.SMTPConfig {
	s.read("smtp")
	return s.mockSettingsService.SMTP(ctx)
}
func (s *writeSpy) Storage(ctx context.Context) settings.StorageConfig {
	s.read("storage")
	return s.mockSettingsService.Storage(ctx)
}
func (s *writeSpy) TLS(ctx context.Context) settings.TLSConfig {
	s.read("tls")
	return s.mockSettingsService.TLS(ctx)
}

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
// everything that is enough to count as another one, and things that are only a
// detail of what is stored.
var secretForms = []struct {
	name, untouched string
	typed           []string
	details         []string
}{
	{"tmdb_api_key", `""`, []string{`"new"`}, nil},
	{"tvdb_api_key", `""`, []string{`"new"`}, nil},
	{"omdb_api_key", `""`, []string{`"new"`}, nil},
	{"fanarttv_api_key", `""`, []string{`"new"`}, nil},
	{"arr_api_key", `""`, []string{`"new"`}, nil},
	{"opensubtitles", `{"api_key":"","username":"","password":"","languages":"","enabled":false}`,
		[]string{`{"api_key":"new"}`, `{"username":"new"}`, `{"password":"new"}`},
		[]string{`{"languages":"en"}`, `{"enabled":true}`}},
	{"lastfm", `{"api_key":"","shared_secret":""}`, []string{`{"api_key":"new"}`, `{"shared_secret":"new"}`}, nil},
	{"trakt", `{"client_id":"","client_secret":""}`, []string{`{"client_id":"new"}`, `{"client_secret":"new"}`}, nil},
	{"oidc", `{"enabled":false,"display_name":"","issuer_url":"","client_id":"","client_secret":"","scopes":"","username_claim":"","groups_claim":"","admin_group":""}`,
		[]string{`{"issuer_url":"new"}`, `{"client_id":"new"}`, `{"client_secret":"new"}`},
		[]string{`{"enabled":true}`, `{"display_name":"x"}`, `{"scopes":"x"}`, `{"username_claim":"x"}`, `{"groups_claim":"x"}`, `{"admin_group":"x"}`}},
	{"ldap", `{"enabled":false,"display_name":"","host":"","start_tls":false,"use_ldaps":false,"skip_tls_verify":false,"bind_dn":"","bind_password":"","user_search_base":"","user_filter":"","username_attr":"","email_attr":"","admin_group_dn":""}`,
		[]string{`{"host":"new"}`, `{"bind_dn":"new"}`, `{"bind_password":"new"}`},
		[]string{`{"enabled":true}`, `{"start_tls":true}`, `{"use_ldaps":true}`, `{"skip_tls_verify":true}`, `{"display_name":"x"}`, `{"user_search_base":"x"}`,
			`{"user_filter":"x"}`, `{"username_attr":"x"}`, `{"email_attr":"x"}`, `{"admin_group_dn":"x"}`}},
	{"saml", `{"enabled":false,"display_name":"","idp_metadata_url":"","entity_id":"","sp_certificate_pem":"","sp_private_key_pem":"","email_attribute":"","username_attribute":"","groups_attribute":"","admin_group":""}`,
		[]string{`{"idp_metadata_url":"new"}`, `{"sp_certificate_pem":"new"}`, `{"sp_private_key_pem":"new"}`},
		[]string{`{"enabled":true}`, `{"display_name":"x"}`, `{"entity_id":"x"}`, `{"email_attribute":"x"}`, `{"username_attribute":"x"}`, `{"groups_attribute":"x"}`, `{"admin_group":"x"}`}},
	{"smtp", `{"enabled":false,"host":"","port":0,"username":"","password":"","from":""}`,
		[]string{`{"host":"new"}`, `{"username":"new"}`, `{"password":"new"}`},
		[]string{`{"enabled":true}`, `{"port":587}`, `{"from":"x"}`}},
}

func patchStatus(h *SettingsHandler, body string) int {
	rec := httptest.NewRecorder()
	h.Update(rec, httptest.NewRequest(http.MethodPatch, "/api/v1/settings", strings.NewReader(body)))
	return rec.Code
}

// What can't be opened looks empty in Settings. A form that comes back the way
// it was shown must not replace it, and one with another entry in it must. If only
// a detail was entered, saying "saved" would be a lie: the save is refused, with
// everything else in it.
func TestSettings_UnreadableStaysUntilAnotherIsEntered(t *testing.T) {
	try := func(name, what, value string, unreadable []string, status int, written bool) {
		t.Helper()
		// The page says what it was shown. A script, or a page from before v3.3,
		// doesn't, but it may not enter only a part (see the next test).
		list, _ := json.Marshal(append([]string{}, unreadable...))
		for _, says := range []string{`,"unreadable":` + string(list), ``} {
			if says == "" && strings.HasPrefix(what, "entered") {
				continue
			}
			svc := &writeSpy{mockSettingsService: mockSettingsService{unreadable: unreadable}}
			code := patchStatus(NewSettingsHandler(svc, slog.Default()), `{"web_downloads_enabled":true,"`+name+`":`+value+says+`}`)
			if code != status || slices.Contains(svc.wrote, name) != written || svc.setWebDLCalled != (status == http.StatusNoContent) {
				t.Errorf("%s, %s%s: status %d, wrote %v, the rest %v; want %d and %v", name, what, says, code, svc.wrote, svc.setWebDLCalled, status, written)
			}
		}
	}
	const saved, conflict, invalid = http.StatusNoContent, http.StatusConflict, http.StatusUnprocessableEntity
	for _, f := range secretForms {
		lost := []string{f.name}
		try(f.name, "untouched", f.untouched, lost, saved, false)
		try(f.name, "blanks", strings.ReplaceAll(f.untouched, `""`, `"  "`), lost, saved, false)
		for _, v := range f.typed {
			try(f.name, "entered "+v, v, lost, saved, true)
		}
		try(f.name, "another setting is unreadable", f.untouched, []string{"storage"}, saved, true)
		for _, d := range f.details {
			try(f.name, "only "+d, d, lost, invalid, false)
			try(f.name, "readable, only "+d, d, nil, saved, true)
		}
		if strings.HasPrefix(f.untouched, "{") {
			// The mask stands for a secret that the sender was shown.
			masked := `{"api_key":"new","shared_secret":"****","client_id":"new","client_secret":"****","password":"****","host":"x","bind_password":"****","sp_private_key_pem":"****","enabled":true}`
			try(f.name, "a mask for what can't be read", masked, lost, conflict, false)
		} else {
			try(f.name, "the mask", `"****"`, lost, saved, false)
		}
	}
}

// Whoever leaves a secret out wants to keep the one that is stored. SSO and Email
// did so before v3.3, and scripts do. If that one can't be read, the new entry would
// be stored without it and the old one would be lost.
func TestSettings_CantKeepASecretThatCantBeRead(t *testing.T) {
	for name, fields := range map[string][]string{ // the first one is shown, the others are masked
		"opensubtitles": {"username", "api_key", "password"}, "lastfm": {"api_key", "shared_secret"},
		"trakt": {"client_id", "client_secret"}, "oidc": {"issuer_url", "client_secret"}, "ldap": {"host", "bind_password"},
		"saml": {"idp_metadata_url", "sp_private_key_pem"}, "smtp": {"host", "password"},
	} {
		try := func(entry map[string]string, unreadable []string, status int) {
			t.Helper()
			body, _ := json.Marshal(map[string]any{name: entry})
			svc := &writeSpy{mockSettingsService: mockSettingsService{unreadable: unreadable}}
			code := patchStatus(NewSettingsHandler(svc, slog.Default()), string(body))
			if code != status || (len(svc.wrote) > 0) != (status == http.StatusNoContent) {
				t.Errorf("%s, unreadable %v: status %d, wrote %v; want %d", body, unreadable, code, svc.wrote, status)
			}
		}
		lost, entry := []string{name}, map[string]string{}
		for _, f := range fields {
			entry[f] = "new"
		}
		try(entry, lost, http.StatusNoContent)
		for _, secret := range fields[1:] {
			delete(entry, secret)
			try(entry, lost, http.StatusUnprocessableEntity)
			try(entry, nil, http.StatusNoContent) // this one can be kept
			entry[secret] = ""
			try(entry, lost, http.StatusNoContent) // there is none
			entry[secret] = "new"
		}
	}
}

// A page that was open while SECRET_KEY changed, or while somebody else entered or
// removed something, shows something else than what is stored. Its save would
// overwrite that with empty fields, so it is refused as a whole.
func TestSettings_PageThatIsOutOfDateCantSave(t *testing.T) {
	try := func(name, value string, shown string, unreadable []string, status int) {
		t.Helper()
		svc := &writeSpy{mockSettingsService: mockSettingsService{unreadable: unreadable}}
		code := patchStatus(NewSettingsHandler(svc, slog.Default()), `{"`+name+`":`+value+`,"unreadable":`+shown+`}`)
		if code != status || (len(svc.wrote) > 0 && code != http.StatusNoContent) {
			t.Errorf("%s, shown %s, now %v: status %d, wrote %v; want %d", name, shown, unreadable, code, svc.wrote, status)
		}
	}
	for _, f := range secretForms {
		quoted, lost := `["`+f.name+`"]`, []string{f.name}
		try(f.name, f.untouched, quoted, nil, http.StatusConflict)         // the old key is back
		try(f.name, f.typed[0], `[]`, lost, http.StatusConflict)           // another key
		try(f.name, f.untouched, quoted, lost, http.StatusNoContent)       // nothing has changed
		try(f.name, f.typed[0], quoted, lost, http.StatusNoContent)        //
		try(f.name, f.typed[0], `[]`, nil, http.StatusNoContent)           //
		try(f.name, f.untouched, `["storage"]`, nil, http.StatusNoContent) // not part of this save
	}
}

// The media storage has a form of its own, sent back as a whole.
func TestSettings_UnreadableStorageStaysUntilAnotherIsEntered(t *testing.T) {
	const saved, conflict, invalid = http.StatusNoContent, http.StatusConflict, http.StatusUnprocessableEntity
	const empty = `"enabled":false,"backend":"local","endpoint":"","region":"","bucket":"","access_key":"","secret_key":"","use_ssl":true,"media_root":"","path_prefix":"","cdn_base_url":"","path_mappings":{}`
	for _, c := range []struct {
		body    string
		lost    bool
		status  int
		written bool
	}{
		{`{` + empty + `}`, true, saved, false},
		{`{` + empty + `,"unreadable":true}`, true, saved, false},
		{`{` + empty + `,"unreadable":true}`, false, conflict, false},
		{`{` + empty + `,"unreadable":false}`, true, conflict, false},
		{`{` + empty + `,"unreadable":false}`, false, saved, true},
		{`{"enabled":true,"backend":"s3","endpoint":"s3.example","bucket":"b","unreadable":true}`, true, saved, true},
		{`{"enabled":true,"backend":"s3","endpoint":"s3.example","secret_key":"****"}`, true, conflict, false},
		{`{"endpoint":"x"}`, true, saved, true},
		{`{"bucket":"x"}`, true, saved, true},
		{`{"access_key":"x"}`, true, saved, true},
		{`{"secret_key":"x"}`, true, saved, true},
		// Only a detail. The mappings have a Save button of their own, under a
		// connection that would be gone.
		{`{"enabled":true,"backend":"local"}`, true, invalid, false},
		{`{"path_mappings":{"/a":"/b"}}`, true, invalid, false},
		{`{"region":"x"}`, true, invalid, false},
		{`{"media_root":"x"}`, true, invalid, false},
		{`{"path_prefix":"x"}`, true, invalid, false},
		{`{"cdn_base_url":"x"}`, true, invalid, false},
	} {
		svc := &writeSpy{}
		if c.lost {
			svc.unreadable = []string{"storage"}
		}
		rec := httptest.NewRecorder()
		NewSettingsHandler(svc, slog.Default()).UpdateStorage(rec, httptest.NewRequest(http.MethodPut, "/", strings.NewReader(c.body)))
		if rec.Code != c.status || (len(svc.wrote) > 0) != c.written {
			t.Errorf("%s, unreadable %v: status %d, written %v; want %d and %v", c.body, c.lost, rec.Code, svc.wrote, c.status, c.written)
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
// written: "not set" would be a guess, and the next Save would make it true. Nor is
// anything read before the check. A read that fails looks like "not set" too, and if
// the database is back by the time of the check, nobody notices.
func TestSettings_NothingHappensIfTheCheckFails(t *testing.T) {
	for name, handle := range map[string]func(*SettingsHandler, http.ResponseWriter, *http.Request){
		"Get": (*SettingsHandler).Get, "Update": (*SettingsHandler).Update, "GetTLS": (*SettingsHandler).GetTLS,
		"GetStorage": (*SettingsHandler).GetStorage, "UpdateStorage": (*SettingsHandler).UpdateStorage,
	} {
		svc := &writeSpy{mockSettingsService: mockSettingsService{unreadableErr: errors.New("database is down")}}
		rec := httptest.NewRecorder()
		handle(NewSettingsHandler(svc, slog.Default()), rec,
			httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"tmdb_api_key":"new","smtp":{"host":"x"},"endpoint":"s3.example"}`)))
		if rec.Code != http.StatusInternalServerError || len(svc.wrote) > 0 || len(svc.early) > 0 {
			t.Errorf("%s: status %d, wrote %v, read %v before the check", name, rec.Code, svc.wrote, svc.early)
		}
	}
}

// Removing one has to be asked for by name, and a refused save removes nothing.
func TestSettings_ForgetUnreadable(t *testing.T) {
	svc := &mockSettingsService{unreadable: []string{"oidc", "tls", "tmdb_api_key"}}
	h := NewSettingsHandler(svc, slog.Default())
	for body, want := range map[string]int{
		`{"forget_unreadable":["oidc"],"requests":{"quota_movies":-1}}`: http.StatusUnprocessableEntity,
		// ldap can be read, or somebody has removed it: that list is an old one.
		`{"forget_unreadable":["oidc","ldap"]}`: http.StatusConflict,
	} {
		if code := patchStatus(h, body); code != want {
			t.Errorf("%s: status %d, want %d", body, code, want)
		}
		if len(svc.unreadable) != 3 {
			t.Fatalf("%s: a refused save removed something: %v", body, svc.unreadable)
		}
	}
	if code := patchStatus(h, `{"forget_unreadable":["oidc","tls"],"tmdb_api_key":""}`); code != http.StatusNoContent {
		t.Fatalf("status %d", code)
	}
	if !slices.Equal(svc.unreadable, []string{"tmdb_api_key"}) {
		t.Errorf("left: %v", svc.unreadable)
	}
}

// With TLS_CERT_FILE an uploaded certificate isn't used, and its page has no form.
func TestSettings_UnusedCertificateIsntNamed(t *testing.T) {
	for env, want := range map[bool]string{false: `"unreadable":["oidc","tls"]`, true: `"unreadable":["oidc"]`} {
		h := NewSettingsHandler(&mockSettingsService{unreadable: []string{"oidc", "tls"}}, slog.Default()).SetTLSEnvConfigured(env)
		rec := httptest.NewRecorder()
		h.Get(rec, httptest.NewRequest(http.MethodGet, "/", nil))
		if !strings.Contains(rec.Body.String(), want) {
			t.Errorf("certificate files %v: want %s in %s", env, want, rec.Body)
		}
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
