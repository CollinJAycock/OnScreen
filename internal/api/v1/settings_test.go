package v1

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/onscreen/onscreen/internal/domain/settings"
	"github.com/onscreen/onscreen/internal/transcode"
)

// ── mock worker lister ──────────────────────────────────────────────────────

type mockWorkerLister struct {
	workers []transcode.WorkerRegistration
}

func (m *mockWorkerLister) ListWorkers(_ context.Context) ([]transcode.WorkerRegistration, error) {
	return m.workers, nil
}

// ── mock settings service ────────────────────────────────────────────────────

type mockSettingsService struct {
	key            string
	tvdbKey        string
	omdbKey        string
	fanartKey      string
	omdbLimit      int
	setErr         error
	setTVDBErr     error
	fleet          settings.WorkerFleetConfig
	setFleetErr    error
	setFleetCall   *settings.WorkerFleetConfig // captures last SetWorkerFleet call
	transcodeCfg   settings.TranscodeConfig
	tlsCfg         settings.TLSConfig
	nodeCfg        map[string]settings.NodeSettings
	nodes          []settings.NodeSummary
	oidc           settings.OIDCConfig
	ldap           settings.LDAPConfig
	saml           settings.SAMLConfig
	smtp           settings.SMTPConfig
	otel           settings.OTelConfig
	general        settings.GeneralConfig
	webDownloads   bool
	setWebDLErr    error
	setWebDLCalled bool
	storage        settings.StorageConfig
	system         settings.SystemConfig
	requests       settings.RequestsConfig
	unreadable     []string
	unreadableErr  error
}

func (m *mockSettingsService) TMDBAPIKey(_ context.Context) string {
	return m.key
}
func (m *mockSettingsService) SetTMDBAPIKey(_ context.Context, key string) error {
	if m.setErr != nil {
		return m.setErr
	}
	m.key = key
	return nil
}
func (m *mockSettingsService) TVDBAPIKey(_ context.Context) string {
	return m.tvdbKey
}
func (m *mockSettingsService) SetTVDBAPIKey(_ context.Context, key string) error {
	if m.setTVDBErr != nil {
		return m.setTVDBErr
	}
	if m.setErr != nil {
		return m.setErr
	}
	m.tvdbKey = key
	return nil
}
func (m *mockSettingsService) OMDbAPIKey(_ context.Context) string { return m.omdbKey }
func (m *mockSettingsService) FanartTVAPIKey(_ context.Context) string {
	return m.fanartKey
}
func (m *mockSettingsService) SetFanartTVAPIKey(_ context.Context, key string) error {
	m.fanartKey = key
	return nil
}
func (m *mockSettingsService) OMDbDailyLimit(_ context.Context) int {
	if m.omdbLimit == 0 {
		return settings.DefaultOMDbDailyLimit
	}
	return m.omdbLimit
}
func (m *mockSettingsService) SetOMDbDailyLimit(_ context.Context, n int) error {
	if n < 1 || n > settings.MaxOMDbDailyLimit {
		return settings.ErrInvalidSetting
	}
	m.omdbLimit = n
	return nil
}
func (m *mockSettingsService) SetOMDbAPIKey(_ context.Context, key string) error {
	m.omdbKey = key
	return nil
}
func (m *mockSettingsService) Unreadable(context.Context) ([]string, error) {
	return m.unreadable, m.unreadableErr
}
func (m *mockSettingsService) ForgetUnreadable(_ context.Context, names []string) ([]string, error) {
	var gone []string
	m.unreadable = slices.DeleteFunc(slices.Clone(m.unreadable), func(n string) bool {
		if !slices.Contains(names, n) {
			return false
		}
		gone = append(gone, n)
		return true
	})
	return gone, nil
}
func (m *mockSettingsService) ArrAPIKey(_ context.Context) string                  { return "" }
func (m *mockSettingsService) SetArrAPIKey(_ context.Context, _ string) error      { return nil }
func (m *mockSettingsService) ArrPathMappings(_ context.Context) map[string]string { return nil }
func (m *mockSettingsService) SetArrPathMappings(_ context.Context, _ map[string]string) error {
	return nil
}
func (m *mockSettingsService) TranscodeEncoders(_ context.Context) string { return "" }
func (m *mockSettingsService) SetTranscodeEncoders(_ context.Context, v string) error {
	// Mirrors settings.Service: a plain key refuses an encryption sentinel.
	if strings.HasPrefix(v, "encv1:") || strings.HasPrefix(v, "encv2:") {
		return fmt.Errorf("%w: transcode_encoders", settings.ErrInvalidSetting)
	}
	return nil
}
func (m *mockSettingsService) TranscodeConfigGet(_ context.Context) settings.TranscodeConfig {
	return m.transcodeCfg
}
func (m *mockSettingsService) TLS(_ context.Context) settings.TLSConfig { return m.tlsCfg }
func (m *mockSettingsService) SetTLS(_ context.Context, c settings.TLSConfig) error {
	m.tlsCfg = c
	return nil
}
func (m *mockSettingsService) NodeSettingsGet(_ context.Context, nodeID string) settings.NodeSettings {
	return m.nodeCfg[nodeID]
}
func (m *mockSettingsService) SetNodeSettings(_ context.Context, nodeID string, ns settings.NodeSettings) error {
	if m.nodeCfg == nil {
		m.nodeCfg = map[string]settings.NodeSettings{}
	}
	m.nodeCfg[nodeID] = ns
	return nil
}
func (m *mockSettingsService) DeleteNodeSettings(_ context.Context, nodeID string) error {
	delete(m.nodeCfg, nodeID)
	return nil
}
func (m *mockSettingsService) ListNodes(_ context.Context) ([]settings.NodeSummary, error) {
	return m.nodes, nil
}
func (m *mockSettingsService) SetTranscodeConfig(_ context.Context, _ settings.TranscodeConfig) error {
	return nil
}
func (m *mockSettingsService) WorkerFleet(_ context.Context) settings.WorkerFleetConfig {
	return m.fleet
}
func (m *mockSettingsService) SetWorkerFleet(_ context.Context, cfg settings.WorkerFleetConfig) error {
	if m.setFleetErr != nil {
		return m.setFleetErr
	}
	m.fleet = cfg
	m.setFleetCall = &cfg
	return nil
}
func (m *mockSettingsService) OpenSubtitles(_ context.Context) settings.OpenSubtitlesConfig {
	return settings.OpenSubtitlesConfig{}
}
func (m *mockSettingsService) LastFM(_ context.Context) settings.LastFMConfig {
	return settings.LastFMConfig{}
}
func (m *mockSettingsService) SetLastFM(_ context.Context, _ settings.LastFMConfig) error {
	return nil
}
func (m *mockSettingsService) Trakt(_ context.Context) settings.TraktConfig {
	return settings.TraktConfig{}
}
func (m *mockSettingsService) SetTrakt(_ context.Context, _ settings.TraktConfig) error {
	return nil
}
func (m *mockSettingsService) SetOpenSubtitles(_ context.Context, _ settings.OpenSubtitlesConfig) error {
	return nil
}
func (m *mockSettingsService) OIDC(_ context.Context) settings.OIDCConfig {
	return m.oidc
}
func (m *mockSettingsService) SetOIDC(_ context.Context, cfg settings.OIDCConfig) error {
	if m.setErr != nil {
		return m.setErr
	}
	m.oidc = cfg
	return nil
}
func (m *mockSettingsService) LDAP(_ context.Context) settings.LDAPConfig {
	return m.ldap
}
func (m *mockSettingsService) SetLDAP(_ context.Context, cfg settings.LDAPConfig) error {
	if m.setErr != nil {
		return m.setErr
	}
	m.ldap = cfg
	return nil
}
func (m *mockSettingsService) SAML(_ context.Context) settings.SAMLConfig {
	return m.saml
}
func (m *mockSettingsService) SetSAML(_ context.Context, cfg settings.SAMLConfig) error {
	if m.setErr != nil {
		return m.setErr
	}
	m.saml = cfg
	return nil
}
func (m *mockSettingsService) SMTP(_ context.Context) settings.SMTPConfig {
	return m.smtp
}
func (m *mockSettingsService) SetSMTP(_ context.Context, cfg settings.SMTPConfig) error {
	if m.setErr != nil {
		return m.setErr
	}
	m.smtp = cfg
	return nil
}
func (m *mockSettingsService) OTel(_ context.Context) settings.OTelConfig {
	return m.otel
}
func (m *mockSettingsService) SetOTel(_ context.Context, cfg settings.OTelConfig) error {
	if m.setErr != nil {
		return m.setErr
	}
	m.otel = cfg
	return nil
}
func (m *mockSettingsService) General(_ context.Context) settings.GeneralConfig {
	return m.general
}
func (m *mockSettingsService) SetGeneral(_ context.Context, cfg settings.GeneralConfig) error {
	if m.setErr != nil {
		return m.setErr
	}
	m.general = cfg
	return nil
}
func (m *mockSettingsService) WebDownloadsEnabled(_ context.Context) bool         { return m.webDownloads }
func (m *mockSettingsService) Requests(_ context.Context) settings.RequestsConfig { return m.requests }
func (m *mockSettingsService) SetRequests(_ context.Context, cfg settings.RequestsConfig) error {
	if m.setErr != nil {
		return m.setErr
	}
	m.requests = cfg
	return nil
}
func (m *mockSettingsService) SetWebDownloadsEnabled(_ context.Context, enabled bool) error {
	if m.setWebDLErr != nil {
		return m.setWebDLErr
	}
	m.webDownloads = enabled
	m.setWebDLCalled = true
	return nil
}
func (m *mockSettingsService) Storage(_ context.Context) settings.StorageConfig { return m.storage }
func (m *mockSettingsService) SetStorage(_ context.Context, cfg settings.StorageConfig) error {
	if m.setErr != nil {
		return m.setErr
	}
	m.storage = cfg
	return nil
}
func (m *mockSettingsService) System(_ context.Context) settings.SystemConfig { return m.system }
func (m *mockSettingsService) SetSystem(_ context.Context, cfg settings.SystemConfig) error {
	if m.setErr != nil {
		return m.setErr
	}
	m.system = cfg
	return nil
}

func newSettingsHandler(svc *mockSettingsService) *SettingsHandler {
	return NewSettingsHandler(svc, slog.Default())
}

// ── Get ──────────────────────────────────────────────────────────────────────

func TestSettings_Get(t *testing.T) {
	svc := &mockSettingsService{key: "abc123"}
	h := newSettingsHandler(svc)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/", nil)
	h.Get(rec, req)

	if rec.Code != http.StatusOK {
		t.Errorf("status: got %d, want %d", rec.Code, http.StatusOK)
	}
	var resp struct {
		Data struct {
			TMDBAPIKey string `json:"tmdb_api_key"`
		} `json:"data"`
	}
	json.Unmarshal(rec.Body.Bytes(), &resp)
	// Mask returns bare "****" — the prior `key[:4] + "****"` form leaked
	// 16 bits of entropy on a 32-hex TMDB v3 key. The other secret fields
	// in this handler (SMTP password, OIDC client secret, LDAP bind
	// password, SAML private key) all return bare "****"; the API keys
	// are now consistent with that posture.
	if resp.Data.TMDBAPIKey != "****" {
		t.Errorf("tmdb_api_key: got %q, want %q", resp.Data.TMDBAPIKey, "****")
	}
}

func TestSettings_Get_Empty(t *testing.T) {
	svc := &mockSettingsService{key: ""}
	h := newSettingsHandler(svc)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/", nil)
	h.Get(rec, req)

	if rec.Code != http.StatusOK {
		t.Errorf("status: got %d, want %d", rec.Code, http.StatusOK)
	}
}

// ── Update ───────────────────────────────────────────────────────────────────

func TestSettings_Update_Success(t *testing.T) {
	svc := &mockSettingsService{}
	h := newSettingsHandler(svc)

	body := `{"tmdb_api_key":"newkey"}`
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("PATCH", "/", strings.NewReader(body))
	h.Update(rec, req)

	if rec.Code != http.StatusNoContent {
		t.Errorf("status: got %d, want %d", rec.Code, http.StatusNoContent)
	}
	if svc.key != "newkey" {
		t.Errorf("key not set: got %q, want %q", svc.key, "newkey")
	}
}

func TestSettings_Update_InvalidBody(t *testing.T) {
	h := newSettingsHandler(&mockSettingsService{})

	rec := httptest.NewRecorder()
	req := httptest.NewRequest("PATCH", "/", strings.NewReader("not json"))
	h.Update(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Errorf("status: got %d, want %d", rec.Code, http.StatusBadRequest)
	}
}

func TestSettings_Update_ServiceError(t *testing.T) {
	svc := &mockSettingsService{setErr: errors.New("db down")}
	h := newSettingsHandler(svc)

	body := `{"tmdb_api_key":"key"}`
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("PATCH", "/", strings.NewReader(body))
	h.Update(rec, req)

	if rec.Code != http.StatusInternalServerError {
		t.Errorf("status: got %d, want %d", rec.Code, http.StatusInternalServerError)
	}
}

// TestSettings_Update_SAMLRoundTrip covers the new SAML admin surface
// (settings DTO field + Update handler block). Exercises the four
// behaviors the form depends on:
//  1. Fields are accepted and persisted.
//  2. The "****" private-key sentinel is not written back over the
//     stored value (so toggling Enabled doesn't wipe the SP key).
//  3. Auto-generation of SP keypair on first Enable when not supplied.
//  4. Mask round-trip — GET returns "****" for the stored private key.
func TestSettings_Update_SAMLRoundTrip(t *testing.T) {
	t.Run("persists supplied SAML fields", func(t *testing.T) {
		svc := &mockSettingsService{}
		h := newSettingsHandler(svc)
		body := `{"saml":{"enabled":true,"display_name":"Company SSO","idp_metadata_url":"https://idp.example/metadata","sp_certificate_pem":"CERT-PEM","sp_private_key_pem":"KEY-PEM","email_attribute":"email","admin_group":"admins"}}`
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("PATCH", "/", strings.NewReader(body))
		h.Update(rec, req)
		if rec.Code != http.StatusNoContent {
			t.Fatalf("status: got %d, want %d", rec.Code, http.StatusNoContent)
		}
		if !svc.saml.Enabled {
			t.Errorf("Enabled not persisted: %+v", svc.saml)
		}
		if svc.saml.IdPMetadataURL != "https://idp.example/metadata" {
			t.Errorf("IdPMetadataURL: got %q", svc.saml.IdPMetadataURL)
		}
		if svc.saml.SPCertificatePEM != "CERT-PEM" {
			t.Errorf("SPCertificatePEM: got %q", svc.saml.SPCertificatePEM)
		}
		if svc.saml.SPPrivateKeyPEM != "KEY-PEM" {
			t.Errorf("SPPrivateKeyPEM: got %q", svc.saml.SPPrivateKeyPEM)
		}
	})

	t.Run("**** sentinel preserves stored private key", func(t *testing.T) {
		svc := &mockSettingsService{
			saml: settings.SAMLConfig{
				Enabled:          true,
				SPCertificatePEM: "STORED-CERT",
				SPPrivateKeyPEM:  "STORED-KEY",
			},
		}
		h := newSettingsHandler(svc)
		body := `{"saml":{"display_name":"renamed","sp_private_key_pem":"****"}}`
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("PATCH", "/", strings.NewReader(body))
		h.Update(rec, req)
		if rec.Code != http.StatusNoContent {
			t.Fatalf("status: got %d", rec.Code)
		}
		if svc.saml.SPPrivateKeyPEM != "STORED-KEY" {
			t.Errorf("private key clobbered by **** sentinel: %q", svc.saml.SPPrivateKeyPEM)
		}
		if svc.saml.DisplayName != "renamed" {
			t.Errorf("DisplayName: got %q", svc.saml.DisplayName)
		}
	})

	t.Run("auto-generates SP keypair when enabled with empty cert+key", func(t *testing.T) {
		svc := &mockSettingsService{}
		h := newSettingsHandler(svc)
		body := `{"saml":{"enabled":true,"idp_metadata_url":"https://idp.example/metadata"}}`
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("PATCH", "/", strings.NewReader(body))
		h.Update(rec, req)
		if rec.Code != http.StatusNoContent {
			t.Fatalf("status: got %d", rec.Code)
		}
		if !strings.Contains(svc.saml.SPCertificatePEM, "BEGIN CERTIFICATE") {
			t.Errorf("SP certificate not auto-generated: %q", svc.saml.SPCertificatePEM)
		}
		if !strings.Contains(svc.saml.SPPrivateKeyPEM, "BEGIN PRIVATE KEY") {
			t.Errorf("SP private key not auto-generated: %q", svc.saml.SPPrivateKeyPEM)
		}
	})

	t.Run("Get masks the stored private key", func(t *testing.T) {
		svc := &mockSettingsService{
			saml: settings.SAMLConfig{
				Enabled:          true,
				SPCertificatePEM: "PUBLIC-CERT",
				SPPrivateKeyPEM:  "SECRET-KEY",
			},
		}
		h := newSettingsHandler(svc)
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("GET", "/", nil)
		h.Get(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status: got %d", rec.Code)
		}
		var resp struct {
			Data struct {
				SAML samlSettingDTO `json:"saml"`
			} `json:"data"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if resp.Data.SAML.SPPrivateKeyPEM != "****" {
			t.Errorf("private key not masked: %q", resp.Data.SAML.SPPrivateKeyPEM)
		}
		if resp.Data.SAML.SPCertificatePEM != "PUBLIC-CERT" {
			t.Errorf("certificate should not be masked: %q", resp.Data.SAML.SPCertificatePEM)
		}
	})
}

func TestSettings_Update_OnlyTVDBKey(t *testing.T) {
	svc := &mockSettingsService{key: "existing-tmdb"}
	h := newSettingsHandler(svc)

	body := `{"tvdb_api_key":"new-tvdb-key"}`
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("PATCH", "/", strings.NewReader(body))
	h.Update(rec, req)

	if rec.Code != http.StatusNoContent {
		t.Errorf("status: got %d, want %d", rec.Code, http.StatusNoContent)
	}
	if svc.tvdbKey != "new-tvdb-key" {
		t.Errorf("tvdb key: got %q, want %q", svc.tvdbKey, "new-tvdb-key")
	}
	// TMDB key should remain unchanged since it was not in the request body.
	if svc.key != "existing-tmdb" {
		t.Errorf("tmdb key changed unexpectedly: got %q, want %q", svc.key, "existing-tmdb")
	}
}

func TestSettings_Update_OnlyTMDBKey(t *testing.T) {
	svc := &mockSettingsService{tvdbKey: "existing-tvdb"}
	h := newSettingsHandler(svc)

	body := `{"tmdb_api_key":"new-tmdb-key"}`
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("PATCH", "/", strings.NewReader(body))
	h.Update(rec, req)

	if rec.Code != http.StatusNoContent {
		t.Errorf("status: got %d, want %d", rec.Code, http.StatusNoContent)
	}
	if svc.key != "new-tmdb-key" {
		t.Errorf("tmdb key: got %q, want %q", svc.key, "new-tmdb-key")
	}
	if svc.tvdbKey != "existing-tvdb" {
		t.Errorf("tvdb key changed unexpectedly: got %q, want %q", svc.tvdbKey, "existing-tvdb")
	}
}

func TestSettings_Update_BothKeys(t *testing.T) {
	svc := &mockSettingsService{}
	h := newSettingsHandler(svc)

	body := `{"tmdb_api_key":"tmdb-val","tvdb_api_key":"tvdb-val"}`
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("PATCH", "/", strings.NewReader(body))
	h.Update(rec, req)

	if rec.Code != http.StatusNoContent {
		t.Errorf("status: got %d, want %d", rec.Code, http.StatusNoContent)
	}
	if svc.key != "tmdb-val" {
		t.Errorf("tmdb key: got %q, want %q", svc.key, "tmdb-val")
	}
	if svc.tvdbKey != "tvdb-val" {
		t.Errorf("tvdb key: got %q, want %q", svc.tvdbKey, "tvdb-val")
	}
}

func TestSettings_Update_TVDBServiceError(t *testing.T) {
	svc := &mockSettingsService{setTVDBErr: errors.New("tvdb write failed")}
	h := newSettingsHandler(svc)

	body := `{"tvdb_api_key":"key"}`
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("PATCH", "/", strings.NewReader(body))
	h.Update(rec, req)

	if rec.Code != http.StatusInternalServerError {
		t.Errorf("status: got %d, want %d", rec.Code, http.StatusInternalServerError)
	}
}

func TestSettings_Update_EmptyBody(t *testing.T) {
	svc := &mockSettingsService{key: "unchanged", tvdbKey: "also-unchanged"}
	h := newSettingsHandler(svc)

	// Neither key is present — should succeed as a no-op.
	body := `{}`
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("PATCH", "/", strings.NewReader(body))
	h.Update(rec, req)

	if rec.Code != http.StatusNoContent {
		t.Errorf("status: got %d, want %d", rec.Code, http.StatusNoContent)
	}
	if svc.key != "unchanged" {
		t.Errorf("tmdb key changed unexpectedly: got %q", svc.key)
	}
	if svc.tvdbKey != "also-unchanged" {
		t.Errorf("tvdb key changed unexpectedly: got %q", svc.tvdbKey)
	}
}

// ── Fleet ───────────────────────────────────────────────────────────────────���

func TestSettings_GetFleet_Default(t *testing.T) {
	svc := &mockSettingsService{fleet: settings.WorkerFleetConfig{EmbeddedEnabled: true}}
	h := newSettingsHandler(svc)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/settings/fleet", nil)
	h.GetFleet(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status: got %d, want %d", rec.Code, http.StatusOK)
	}
	var resp struct {
		Data struct {
			EmbeddedEnabled bool `json:"embedded_enabled"`
			EmbeddedOnline  bool `json:"embedded_online"`
			Workers         []struct {
				Name   string `json:"name"`
				Addr   string `json:"addr"`
				Online bool   `json:"online"`
			} `json:"workers"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !resp.Data.EmbeddedEnabled {
		t.Error("embedded_enabled: want true")
	}
	if resp.Data.EmbeddedOnline {
		t.Error("embedded_online: want false (no worker lister)")
	}
	if len(resp.Data.Workers) != 0 {
		t.Errorf("workers: want 0, got %d", len(resp.Data.Workers))
	}
}

func TestSettings_GetFleet_WithDiscoveredWorkers(t *testing.T) {
	// Fleet config stores overrides keyed by addr.
	svc := &mockSettingsService{
		fleet: settings.WorkerFleetConfig{
			EmbeddedEnabled: false,
			Workers: []settings.WorkerSlotConfig{
				{Addr: "10.0.0.5:7073", Name: "GPU Box", Encoder: "h264_nvenc"},
				{Addr: "10.0.0.6:7073", Name: "AMD Box", Encoder: "h264_amf"},
			},
		},
	}
	h := newSettingsHandler(svc)

	// Simulate two live workers discovered via Valkey.
	h.SetWorkerLister(&mockWorkerLister{workers: []transcode.WorkerRegistration{
		// w1: budget 8×100=800 centi; 400 centi in flight (≈ one 4K stream) → 50% load. GPU tonemap capable.
		{ID: "w1", Addr: "10.0.0.5:7073", Capabilities: []string{"h264_nvenc", "libx264"}, MaxSessions: 8, ActiveSessions: 2, ActiveCostCenti: 400, HasGPUTonemap: true},
		{ID: "w2", Addr: "10.0.0.6:7073", Capabilities: []string{"h264_amf", "libx264"}, MaxSessions: 4, ActiveSessions: 0},
	}})

	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/settings/fleet", nil)
	h.GetFleet(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status: got %d, want %d", rec.Code, http.StatusOK)
	}
	var resp struct {
		Data struct {
			EmbeddedEnabled bool `json:"embedded_enabled"`
			Workers         []struct {
				Addr           string   `json:"addr"`
				Name           string   `json:"name"`
				Encoder        string   `json:"encoder"`
				Online         bool     `json:"online"`
				ActiveSessions int      `json:"active_sessions"`
				MaxSessions    int      `json:"max_sessions"`
				LoadPercent    int      `json:"load_percent"`
				GPUTonemap     bool     `json:"gpu_tonemap"`
				Capabilities   []string `json:"capabilities"`
			} `json:"workers"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if resp.Data.EmbeddedEnabled {
		t.Error("embedded_enabled: want false")
	}
	if len(resp.Data.Workers) != 2 {
		t.Fatalf("workers: want 2, got %d", len(resp.Data.Workers))
	}
	// Workers should have both live data and saved overrides merged.
	w0 := resp.Data.Workers[0]
	if w0.Name != "GPU Box" {
		t.Errorf("workers[0].name: got %q", w0.Name)
	}
	if w0.Encoder != "h264_nvenc" {
		t.Errorf("workers[0].encoder: got %q", w0.Encoder)
	}
	if !w0.Online {
		t.Error("workers[0].online: want true")
	}
	if w0.ActiveSessions != 2 {
		t.Errorf("workers[0].active_sessions: got %d", w0.ActiveSessions)
	}
	if w0.MaxSessions != 8 {
		t.Errorf("workers[0].max_sessions: got %d", w0.MaxSessions)
	}
	// Cost-weighted load: 400 centi against an 800-centi budget = 50%.
	if w0.LoadPercent != 50 {
		t.Errorf("workers[0].load_percent: got %d, want 50", w0.LoadPercent)
	}
	if !w0.GPUTonemap {
		t.Error("workers[0].gpu_tonemap: want true")
	}
	w1 := resp.Data.Workers[1]
	if w1.LoadPercent != 0 {
		t.Errorf("workers[1].load_percent: got %d, want 0", w1.LoadPercent)
	}
	if w1.GPUTonemap {
		t.Error("workers[1].gpu_tonemap: want false")
	}
	if w1.Addr != "10.0.0.6:7073" {
		t.Errorf("workers[1].addr: got %q", w1.Addr)
	}
	if w1.Name != "AMD Box" {
		t.Errorf("workers[1].name: got %q", w1.Name)
	}
}

func TestSettings_GetFleet_SavedOfflineWorkers(t *testing.T) {
	// Saved fleet has 3 workers (one with addr, two manually-added without addr),
	// but only 1 is live — the others should appear as offline in the response.
	svc := &mockSettingsService{
		fleet: settings.WorkerFleetConfig{
			EmbeddedEnabled: true,
			Workers: []settings.WorkerSlotConfig{
				{Addr: "10.0.0.5:7073", Name: "GPU Box", Encoder: "h264_nvenc"},
				{Addr: "", Name: "CPU Box", Encoder: "libx264"},
				{Addr: "", Name: "Planned", Encoder: "h264_qsv"},
			},
		},
	}
	h := newSettingsHandler(svc)

	// Only one worker is live.
	h.SetWorkerLister(&mockWorkerLister{workers: []transcode.WorkerRegistration{
		{ID: "w1", Addr: "10.0.0.5:7073", Capabilities: []string{"h264_nvenc"}, MaxSessions: 4, ActiveSessions: 1},
	}})

	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/settings/fleet", nil)
	h.GetFleet(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status: got %d, want %d", rec.Code, http.StatusOK)
	}
	var resp struct {
		Data struct {
			Workers []struct {
				ID      string `json:"id"`
				Addr    string `json:"addr"`
				Name    string `json:"name"`
				Encoder string `json:"encoder"`
				Online  bool   `json:"online"`
			} `json:"workers"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(resp.Data.Workers) != 3 {
		t.Fatalf("workers: want 3, got %d", len(resp.Data.Workers))
	}
	// First worker should be online (live), id = addr.
	if !resp.Data.Workers[0].Online {
		t.Error("workers[0]: want online")
	}
	if resp.Data.Workers[0].ID != "10.0.0.5:7073" {
		t.Errorf("workers[0].id: got %q", resp.Data.Workers[0].ID)
	}
	if resp.Data.Workers[0].Name != "GPU Box" {
		t.Errorf("workers[0].name: got %q", resp.Data.Workers[0].Name)
	}
	// Second and third are manually-added (no addr) — should get unique IDs.
	if resp.Data.Workers[1].Online {
		t.Error("workers[1]: want offline")
	}
	if resp.Data.Workers[1].ID != "manual-1" {
		t.Errorf("workers[1].id: got %q, want %q", resp.Data.Workers[1].ID, "manual-1")
	}
	if resp.Data.Workers[1].Name != "CPU Box" {
		t.Errorf("workers[1].name: got %q", resp.Data.Workers[1].Name)
	}
	if resp.Data.Workers[2].ID != "manual-2" {
		t.Errorf("workers[2].id: got %q, want %q", resp.Data.Workers[2].ID, "manual-2")
	}
	if resp.Data.Workers[2].Encoder != "h264_qsv" {
		t.Errorf("workers[2].encoder: got %q", resp.Data.Workers[2].Encoder)
	}
}

func TestSettings_UpdateFleet_Success(t *testing.T) {
	svc := &mockSettingsService{fleet: settings.WorkerFleetConfig{EmbeddedEnabled: true}}
	h := newSettingsHandler(svc)

	body := `{"embedded_enabled":false,"embedded_encoder":"h264_amf","workers":[{"addr":"10.0.0.5:7073","name":"NV","encoder":"h264_nvenc"}]}`
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("PUT", "/settings/fleet", strings.NewReader(body))
	h.UpdateFleet(rec, req)

	if rec.Code != http.StatusNoContent {
		t.Fatalf("status: got %d, want %d", rec.Code, http.StatusNoContent)
	}
	if svc.setFleetCall == nil {
		t.Fatal("SetWorkerFleet was not called")
	}
	if svc.setFleetCall.EmbeddedEnabled {
		t.Error("embedded_enabled: want false")
	}
	if svc.setFleetCall.EmbeddedEncoder != "h264_amf" {
		t.Errorf("embedded_encoder: got %q", svc.setFleetCall.EmbeddedEncoder)
	}
	if len(svc.setFleetCall.Workers) != 1 {
		t.Fatalf("workers: want 1, got %d", len(svc.setFleetCall.Workers))
	}
	if svc.setFleetCall.Workers[0].Name != "NV" {
		t.Errorf("workers[0].name: got %q", svc.setFleetCall.Workers[0].Name)
	}
	if svc.setFleetCall.Workers[0].Encoder != "h264_nvenc" {
		t.Errorf("workers[0].encoder: got %q", svc.setFleetCall.Workers[0].Encoder)
	}
}

type mockEmbeddedWorker struct{ maxSessions int }

func (m *mockEmbeddedWorker) SetMaxSessions(n int) { m.maxSessions = n }

func TestSettings_UpdateFleet_EmbeddedMaxSessionsAppliedLive(t *testing.T) {
	svc := &mockSettingsService{fleet: settings.WorkerFleetConfig{EmbeddedEnabled: true}}
	h := newSettingsHandler(svc)
	emb := &mockEmbeddedWorker{}
	h.SetEmbeddedWorker(emb)

	body := `{"embedded_enabled":true,"embedded_encoder":"","embedded_max_sessions":6,"workers":[]}`
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("PUT", "/settings/fleet", strings.NewReader(body))
	h.UpdateFleet(rec, req)

	if rec.Code != http.StatusNoContent {
		t.Fatalf("status: got %d, want %d", rec.Code, http.StatusNoContent)
	}
	// Persisted to config…
	if svc.setFleetCall == nil || svc.setFleetCall.EmbeddedMax != 6 {
		t.Fatalf("embedded_max_sessions not persisted: %+v", svc.setFleetCall)
	}
	// …and applied to the live worker without a restart.
	if emb.maxSessions != 6 {
		t.Errorf("live SetMaxSessions: got %d, want 6", emb.maxSessions)
	}
}

func TestSettings_UpdateFleet_InvalidBody(t *testing.T) {
	h := newSettingsHandler(&mockSettingsService{})

	rec := httptest.NewRecorder()
	req := httptest.NewRequest("PUT", "/settings/fleet", strings.NewReader("not json"))
	h.UpdateFleet(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Errorf("status: got %d, want %d", rec.Code, http.StatusBadRequest)
	}
}

func TestSettings_UpdateFleet_ServiceError(t *testing.T) {
	svc := &mockSettingsService{setFleetErr: errors.New("db down")}
	h := newSettingsHandler(svc)

	body := `{"embedded_enabled":true,"embedded_encoder":"","workers":[]}`
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("PUT", "/settings/fleet", strings.NewReader(body))
	h.UpdateFleet(rec, req)

	if rec.Code != http.StatusInternalServerError {
		t.Errorf("status: got %d, want %d", rec.Code, http.StatusInternalServerError)
	}
}

func TestSettings_UpdateFleet_EmptyWorkerList(t *testing.T) {
	svc := &mockSettingsService{}
	h := newSettingsHandler(svc)

	body := `{"embedded_enabled":true,"embedded_encoder":"","workers":[]}`
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("PUT", "/settings/fleet", strings.NewReader(body))
	h.UpdateFleet(rec, req)

	if rec.Code != http.StatusNoContent {
		t.Fatalf("status: got %d, want %d", rec.Code, http.StatusNoContent)
	}
	if svc.setFleetCall == nil {
		t.Fatal("SetWorkerFleet was not called")
	}
	if len(svc.setFleetCall.Workers) != 0 {
		t.Errorf("workers: want 0, got %d", len(svc.setFleetCall.Workers))
	}
}

func TestSettings_UpdateFleet_MultipleWorkers(t *testing.T) {
	svc := &mockSettingsService{}
	h := newSettingsHandler(svc)

	body := `{
		"embedded_enabled": true,
		"embedded_encoder": "",
		"workers": [
			{"name": "NVIDIA", "addr": "10.0.0.5:7073", "encoder": "h264_nvenc"},
			{"name": "AMD",    "addr": "10.0.0.6:7073", "encoder": "h264_amf"},
			{"name": "Intel",  "addr": "10.0.0.7:7073", "encoder": "h264_qsv"}
		]
	}`
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("PUT", "/settings/fleet", strings.NewReader(body))
	h.UpdateFleet(rec, req)

	if rec.Code != http.StatusNoContent {
		t.Fatalf("status: got %d, want %d", rec.Code, http.StatusNoContent)
	}
	if len(svc.setFleetCall.Workers) != 3 {
		t.Fatalf("workers: want 3, got %d", len(svc.setFleetCall.Workers))
	}
	encoders := []string{
		svc.setFleetCall.Workers[0].Encoder,
		svc.setFleetCall.Workers[1].Encoder,
		svc.setFleetCall.Workers[2].Encoder,
	}
	want := []string{"h264_nvenc", "h264_amf", "h264_qsv"}
	for i, w := range want {
		if encoders[i] != w {
			t.Errorf("workers[%d].encoder: got %q, want %q", i, encoders[i], w)
		}
	}
}

// ── GetWorkers ──────────────────────────────────────────────────���────────────

func TestSettings_GetWorkers_NilLister(t *testing.T) {
	h := newSettingsHandler(&mockSettingsService{})
	// workerLister is nil by default

	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/settings/workers", nil)
	h.GetWorkers(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status: got %d, want %d", rec.Code, http.StatusOK)
	}
	var resp struct {
		Data []interface{} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(resp.Data) != 0 {
		t.Errorf("want empty array, got %d items", len(resp.Data))
	}
}

// ── OIDC + LDAP DTO masking ─────────────────────────────────────────────────

func TestSettings_GetMasksOIDCSecret(t *testing.T) {
	svc := &mockSettingsService{
		oidc: settings.OIDCConfig{
			Enabled: true, IssuerURL: "https://idp", ClientID: "cid",
			ClientSecret: "supersecret",
		},
	}
	h := newSettingsHandler(svc)
	rec := httptest.NewRecorder()
	h.Get(rec, httptest.NewRequest("GET", "/", nil))

	var resp struct {
		Data struct {
			OIDC struct {
				ClientID     string `json:"client_id"`
				ClientSecret string `json:"client_secret"`
			} `json:"oidc"`
		} `json:"data"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	if resp.Data.OIDC.ClientID != "cid" {
		t.Errorf("client_id should not be masked: got %q", resp.Data.OIDC.ClientID)
	}
	if resp.Data.OIDC.ClientSecret != "****" {
		t.Errorf("client_secret should be masked: got %q", resp.Data.OIDC.ClientSecret)
	}
}

func TestSettings_GetMasksLDAPPassword(t *testing.T) {
	svc := &mockSettingsService{
		ldap: settings.LDAPConfig{
			Enabled: true, Host: "ldap.example.com:389",
			BindDN: "cn=svc", BindPassword: "topsecret",
		},
	}
	h := newSettingsHandler(svc)
	rec := httptest.NewRecorder()
	h.Get(rec, httptest.NewRequest("GET", "/", nil))

	var resp struct {
		Data struct {
			LDAP struct {
				BindDN       string `json:"bind_dn"`
				BindPassword string `json:"bind_password"`
			} `json:"ldap"`
		} `json:"data"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	if resp.Data.LDAP.BindDN != "cn=svc" {
		t.Errorf("bind_dn should not be masked: got %q", resp.Data.LDAP.BindDN)
	}
	if resp.Data.LDAP.BindPassword != "****" {
		t.Errorf("bind_password should be masked: got %q", resp.Data.LDAP.BindPassword)
	}
}

func TestSettings_UpdateOIDC_PreservesMaskedSecret(t *testing.T) {
	svc := &mockSettingsService{
		oidc: settings.OIDCConfig{
			Enabled: true, IssuerURL: "https://idp", ClientID: "cid",
			ClientSecret: "original-secret",
		},
	}
	h := newSettingsHandler(svc)
	body := `{"oidc":{"enabled":true,"client_secret":"****","display_name":"Authentik"}}`
	req := httptest.NewRequest("PATCH", "/", strings.NewReader(body))
	rec := httptest.NewRecorder()
	h.Update(rec, req)

	if rec.Code != http.StatusNoContent {
		t.Fatalf("status: got %d, want 204; body=%s", rec.Code, rec.Body.String())
	}
	if svc.oidc.ClientSecret != "original-secret" {
		t.Errorf("masked secret was overwritten: got %q", svc.oidc.ClientSecret)
	}
	if svc.oidc.DisplayName != "Authentik" {
		t.Errorf("display_name not updated: got %q", svc.oidc.DisplayName)
	}
}

func TestSettings_UpdateOIDC_ReplacesNewSecret(t *testing.T) {
	svc := &mockSettingsService{
		oidc: settings.OIDCConfig{ClientSecret: "original-secret"},
	}
	h := newSettingsHandler(svc)
	body := `{"oidc":{"client_secret":"new-secret"}}`
	req := httptest.NewRequest("PATCH", "/", strings.NewReader(body))
	rec := httptest.NewRecorder()
	h.Update(rec, req)

	if rec.Code != http.StatusNoContent {
		t.Fatalf("status: got %d, want 204", rec.Code)
	}
	if svc.oidc.ClientSecret != "new-secret" {
		t.Errorf("secret not replaced: got %q", svc.oidc.ClientSecret)
	}
}

func TestSettings_UpdateLDAP_PreservesMaskedPassword(t *testing.T) {
	svc := &mockSettingsService{
		ldap: settings.LDAPConfig{
			Enabled: true, Host: "ldap.example.com:389",
			BindDN: "cn=svc", BindPassword: "original-pw",
		},
	}
	h := newSettingsHandler(svc)
	body := `{"ldap":{"enabled":true,"bind_password":"****","host":"ldap.example.com:389","bind_dn":"cn=svc2"}}`
	req := httptest.NewRequest("PATCH", "/", strings.NewReader(body))
	rec := httptest.NewRecorder()
	h.Update(rec, req)

	if rec.Code != http.StatusNoContent {
		t.Fatalf("status: got %d, want 204; body=%s", rec.Code, rec.Body.String())
	}
	if svc.ldap.BindPassword != "original-pw" {
		t.Errorf("masked password was overwritten: got %q", svc.ldap.BindPassword)
	}
	if svc.ldap.BindDN != "cn=svc2" {
		t.Errorf("bind_dn not updated: got %q", svc.ldap.BindDN)
	}
}

// Re-pointing LDAP at a new host while round-tripping the mask is refused:
// the next bind would send the stored password to the new host. Nothing is
// written.
func TestSettings_UpdateLDAP_NewHostWithMaskRefused(t *testing.T) {
	svc := &mockSettingsService{
		ldap: settings.LDAPConfig{
			Enabled: true, Host: "ldap.example.com:389",
			BindDN: "cn=svc", BindPassword: "original-pw",
		},
	}
	h := newSettingsHandler(svc)
	body := `{"ldap":{"enabled":true,"bind_password":"****","host":"new-host:636"}}`
	req := httptest.NewRequest("PATCH", "/", strings.NewReader(body))
	rec := httptest.NewRecorder()
	h.Update(rec, req)

	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status: got %d, want 422; body=%s", rec.Code, rec.Body.String())
	}
	if svc.ldap.Host != "ldap.example.com:389" || svc.ldap.BindPassword != "original-pw" {
		t.Errorf("refused update was applied: %+v", svc.ldap)
	}
}

func TestSettings_UpdateLDAP_ReplacesNewPassword(t *testing.T) {
	svc := &mockSettingsService{
		ldap: settings.LDAPConfig{BindPassword: "original-pw"},
	}
	h := newSettingsHandler(svc)
	body := `{"ldap":{"bind_password":"new-pw"}}`
	req := httptest.NewRequest("PATCH", "/", strings.NewReader(body))
	rec := httptest.NewRecorder()
	h.Update(rec, req)

	if rec.Code != http.StatusNoContent {
		t.Fatalf("status: got %d, want 204", rec.Code)
	}
	if svc.ldap.BindPassword != "new-pw" {
		t.Errorf("password not replaced: got %q", svc.ldap.BindPassword)
	}
}

func TestSettings_OMDbDailyLimit(t *testing.T) {
	svc := &mockSettingsService{}
	h := newSettingsHandler(svc)

	rec := httptest.NewRecorder()
	h.Get(rec, httptest.NewRequest(http.MethodGet, "/api/v1/settings", nil))
	var resp struct {
		Data struct {
			OMDbDailyLimit int `json:"omdb_daily_limit"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || resp.Data.OMDbDailyLimit != 1000 {
		t.Errorf("default limit = %d %v, want 1000", resp.Data.OMDbDailyLimit, err)
	}

	rec = httptest.NewRecorder()
	h.Update(rec, httptest.NewRequest(http.MethodPatch, "/api/v1/settings", strings.NewReader(`{"omdb_daily_limit":100000}`)))
	if rec.Code != http.StatusNoContent || svc.omdbLimit != 100000 {
		t.Errorf("set: status %d, limit %d", rec.Code, svc.omdbLimit)
	}
	for _, bad := range []string{`0`, `-5`, `2000000`} {
		rec = httptest.NewRecorder()
		h.Update(rec, httptest.NewRequest(http.MethodPatch, "/api/v1/settings", strings.NewReader(`{"omdb_daily_limit":`+bad+`}`)))
		if rec.Code != http.StatusUnprocessableEntity || svc.omdbLimit != 100000 {
			t.Errorf("limit %s: status %d, limit %d; want 422 and unchanged", bad, rec.Code, svc.omdbLimit)
		}
	}
}

// A ciphertext pasted into transcode_encoders (whose value GET /settings
// echoes) is refused with 422, not stored and not a 500.
func TestSettings_TranscodeEncodersRefusesCiphertext(t *testing.T) {
	h := newSettingsHandler(&mockSettingsService{})
	rec := httptest.NewRecorder()
	h.Update(rec, httptest.NewRequest(http.MethodPatch, "/api/v1/settings",
		strings.NewReader(`{"transcode_encoders":"encv1:AAAA"}`)))
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status %d, want 422 (body=%s)", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	h.Update(rec, httptest.NewRequest(http.MethodPatch, "/api/v1/settings",
		strings.NewReader(`{"transcode_encoders":"h264_nvenc"}`)))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("plain encoder list: status %d (body=%s)", rec.Code, rec.Body.String())
	}
}
