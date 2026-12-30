package v1

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/api/middleware"
	"github.com/onscreen/onscreen/internal/api/respond"
	"github.com/onscreen/onscreen/internal/audit"
	"github.com/onscreen/onscreen/internal/domain/settings"
	"github.com/onscreen/onscreen/internal/i18n"
	"github.com/onscreen/onscreen/internal/mediastore"
	"github.com/onscreen/onscreen/internal/transcode"
)

// SettingsServiceIface is the subset of settings.Service used by the handler.
type SettingsServiceIface interface {
	TMDBAPIKey(ctx context.Context) string
	SetTMDBAPIKey(ctx context.Context, key string) error
	TVDBAPIKey(ctx context.Context) string
	SetTVDBAPIKey(ctx context.Context, key string) error
	OMDbAPIKey(ctx context.Context) string
	SetOMDbAPIKey(ctx context.Context, key string) error
	FanartTVAPIKey(ctx context.Context) string
	SetFanartTVAPIKey(ctx context.Context, key string) error
	OMDbDailyLimit(ctx context.Context) int
	SetOMDbDailyLimit(ctx context.Context, n int) error
	ArrAPIKey(ctx context.Context) string
	SetArrAPIKey(ctx context.Context, key string) error
	ArrPathMappings(ctx context.Context) map[string]string
	SetArrPathMappings(ctx context.Context, mappings map[string]string) error
	TranscodeEncoders(ctx context.Context) string
	SetTranscodeEncoders(ctx context.Context, value string) error
	WorkerFleet(ctx context.Context) settings.WorkerFleetConfig
	SetWorkerFleet(ctx context.Context, cfg settings.WorkerFleetConfig) error
	TranscodeConfigGet(ctx context.Context) settings.TranscodeConfig
	SetTranscodeConfig(ctx context.Context, cfg settings.TranscodeConfig) error
	OpenSubtitles(ctx context.Context) settings.OpenSubtitlesConfig
	SetOpenSubtitles(ctx context.Context, cfg settings.OpenSubtitlesConfig) error
	LastFM(ctx context.Context) settings.LastFMConfig
	SetLastFM(ctx context.Context, cfg settings.LastFMConfig) error
	Trakt(ctx context.Context) settings.TraktConfig
	SetTrakt(ctx context.Context, cfg settings.TraktConfig) error
	OIDC(ctx context.Context) settings.OIDCConfig
	SetOIDC(ctx context.Context, cfg settings.OIDCConfig) error
	LDAP(ctx context.Context) settings.LDAPConfig
	SetLDAP(ctx context.Context, cfg settings.LDAPConfig) error
	SAML(ctx context.Context) settings.SAMLConfig
	SetSAML(ctx context.Context, cfg settings.SAMLConfig) error
	SMTP(ctx context.Context) settings.SMTPConfig
	SetSMTP(ctx context.Context, cfg settings.SMTPConfig) error
	OTel(ctx context.Context) settings.OTelConfig
	SetOTel(ctx context.Context, cfg settings.OTelConfig) error
	General(ctx context.Context) settings.GeneralConfig
	SetGeneral(ctx context.Context, cfg settings.GeneralConfig) error
	WebDownloadsEnabled(ctx context.Context) bool
	SetWebDownloadsEnabled(ctx context.Context, enabled bool) error
	Requests(ctx context.Context) settings.RequestsConfig
	SetRequests(ctx context.Context, cfg settings.RequestsConfig) error
	Storage(ctx context.Context) settings.StorageConfig
	SetStorage(ctx context.Context, cfg settings.StorageConfig) error
	System(ctx context.Context) settings.SystemConfig
	SetSystem(ctx context.Context, cfg settings.SystemConfig) error
	TLS(ctx context.Context) settings.TLSConfig
	SetTLS(ctx context.Context, cfg settings.TLSConfig) error
	NodeSettingsGet(ctx context.Context, nodeID string) settings.NodeSettings
	SetNodeSettings(ctx context.Context, nodeID string, ns settings.NodeSettings) error
	DeleteNodeSettings(ctx context.Context, nodeID string) error
	ListNodes(ctx context.Context) ([]settings.NodeSummary, error)
	Unreadable(ctx context.Context) ([]string, error)
	ForgetUnreadable(ctx context.Context, names []string) ([]string, error)
}

// WorkerLister lists registered transcode workers from the session store.
type WorkerLister interface {
	ListWorkers(ctx context.Context) ([]transcode.WorkerRegistration, error)
}

// EmbeddedWorkerControl lets the fleet admin retune the in-process worker live.
// Implemented by *transcode.Worker. Optional (nil when the embedded worker is
// disabled), so callers must nil-check.
type EmbeddedWorkerControl interface {
	SetMaxSessions(n int)
}

// ReauthVerifier re-checks the current user's password (and second factor, if
// 2FA is enabled) for step-up auth before revealing secrets.
type ReauthVerifier interface {
	VerifyReauth(ctx context.Context, userID uuid.UUID, password, totpCode string) error
}

// SettingsHandler handles GET/PATCH /api/v1/settings.
type SettingsHandler struct {
	svc              SettingsServiceIface
	logger           *slog.Logger
	audit            *audit.Logger
	detectedEncoders []transcode.EncoderEntry // populated at startup by DetectEncoders
	workerLister     WorkerLister             // set at startup to query registered workers
	embedded         EmbeddedWorkerControl    // in-process worker, for live retuning (nil if disabled)
	embeddedDisabled bool                     // true when DISABLE_EMBEDDED_WORKER env is set

	// Worker connection secrets, revealed by WorkerCredentials after step-up
	// reauth. Set at startup from config so a fleet operator can copy the exact
	// values a worker node needs without hunting for the server's .env.
	reauth         ReauthVerifier
	cfgDatabaseURL string
	cfgValkeyURL   string
	cfgSecretKey   string

	// storeProvider is the hot-swappable media-byte backend. When set, saving
	// storage settings rebuilds and swaps the live backend without a restart.
	// Optional — nil in tests / when storage isn't wired.
	storeProvider *mediastore.Provider
	// storageRoots lists library roots for validating storage path mappings
	// (settings_storage.go). nil = no mapping can be saved.
	storageRoots StorageLibraryRoots

	// systemDefaults is the effective (env-derived) value of each cluster-wide
	// System knob, so GET /settings/system can show the running config where no
	// override is stored. Set at startup via SetSystemDefaults.
	systemDefaults settings.SystemConfig
	// transcodeDefaults is the effective transcode output ceiling, so
	// GET /settings/transcode-config can fill unset (0) caps with running values.
	transcodeDefaults settings.TranscodeConfig
	// tlsEnvConfigured is true when TLS_CERT_FILE/TLS_KEY_FILE are set, so the
	// TLS endpoint reports the env-file source and refuses UI uploads (env wins).
	tlsEnvConfigured bool
	// nodeID + nodeDefaults describe THIS node, so the Nodes endpoints can mark
	// the current node and fill its unset fields with running (env) values.
	nodeID       string
	nodeDefaults settings.NodeSettings
	// dvr backs GET/PUT /settings/dvr (nil = endpoints 404); dvrEnv is the
	// env-only part shown read-only. See settings_dvr.go.
	dvr    DVRSettingsStore
	dvrEnv DVREnvInfo
}

// SetSystemDefaults records the env-effective System config so the System
// settings endpoint can surface running values as defaults. Returns the handler
// for chaining.
func (h *SettingsHandler) SetSystemDefaults(d settings.SystemConfig) *SettingsHandler {
	h.systemDefaults = d
	return h
}

// SetTranscodeDefaults records the env-effective transcode output ceilings so
// GetTranscodeConfig can show running values where no override is stored.
func (h *SettingsHandler) SetTranscodeDefaults(d settings.TranscodeConfig) *SettingsHandler {
	h.transcodeDefaults = d
	return h
}

// SetTLSEnvConfigured records whether TLS is pinned via env file paths, so the
// TLS endpoint reports the right source and blocks UI uploads when env wins.
func (h *SettingsHandler) SetTLSEnvConfigured(env bool) *SettingsHandler {
	h.tlsEnvConfigured = env
	return h
}

// SetNodeIdentity records this node's id and its env-effective per-node config,
// so the Nodes endpoints can identify the current node and show running values
// as defaults where it has no stored override.
func (h *SettingsHandler) SetNodeIdentity(nodeID string, defaults settings.NodeSettings) *SettingsHandler {
	h.nodeID = nodeID
	h.nodeDefaults = defaults
	return h
}

// NewSettingsHandler creates a SettingsHandler.
func NewSettingsHandler(svc SettingsServiceIface, logger *slog.Logger) *SettingsHandler {
	return &SettingsHandler{svc: svc, logger: logger}
}

// WithAudit attaches an audit logger. Returns the handler for chaining.
func (h *SettingsHandler) WithAudit(a *audit.Logger) *SettingsHandler {
	h.audit = a
	return h
}

// SetDetectedEncoders stores the encoder entries discovered at startup.
func (h *SettingsHandler) SetDetectedEncoders(entries []transcode.EncoderEntry) {
	h.detectedEncoders = entries
}

// SetWorkerLister wires the session store for querying registered workers.
func (h *SettingsHandler) SetWorkerLister(wl WorkerLister) {
	h.workerLister = wl
}

// SetEmbeddedDisabled marks that the DISABLE_EMBEDDED_WORKER env var is set.
func (h *SettingsHandler) SetEmbeddedDisabled(disabled bool) {
	h.embeddedDisabled = disabled
}

// SetEmbeddedWorker wires the in-process worker so fleet edits (e.g. max
// sessions) apply live without a restart.
func (h *SettingsHandler) SetEmbeddedWorker(w EmbeddedWorkerControl) {
	h.embedded = w
}

// SetMediaStoreProvider wires the hot-swappable media-byte backend so the
// storage settings endpoints can apply a new backend live. Returns the handler
// for chaining.
func (h *SettingsHandler) SetMediaStoreProvider(p *mediastore.Provider) *SettingsHandler {
	h.storeProvider = p
	return h
}

// SetWorkerCredentials wires the step-up reauth verifier + the connection
// secrets a worker node needs, revealed by the worker-credentials endpoint.
func (h *SettingsHandler) SetWorkerCredentials(reauth ReauthVerifier, databaseURL, valkeyURL, secretKey string) {
	h.reauth = reauth
	h.cfgDatabaseURL = databaseURL
	h.cfgValkeyURL = valkeyURL
	h.cfgSecretKey = secretKey
}

// rewriteHostToLAN swaps a loopback host in a DSN for the server's LAN IP so a
// remote worker can connect. Targeted string replace (not URL parse) to avoid
// re-encoding the password. No-op when lan is empty.
func rewriteHostToLAN(rawURL, lan string) string {
	if lan == "" {
		return rawURL
	}
	out := rawURL
	out = strings.ReplaceAll(out, "@localhost:", "@"+lan+":") // DATABASE_URL host
	out = strings.ReplaceAll(out, "@127.0.0.1:", "@"+lan+":")
	out = strings.ReplaceAll(out, "//localhost:", "//"+lan+":") // VALKEY_URL host
	out = strings.ReplaceAll(out, "//127.0.0.1:", "//"+lan+":")
	return out
}

// WorkerCredentials handles POST /api/v1/settings/worker-credentials.
// Step-up auth: the admin re-enters their password (+ TOTP if 2FA is on) to
// reveal the exact DATABASE_URL / VALKEY_URL / SECRET_KEY a worker node needs.
// Loopback hosts in the DSNs are rewritten to the server's LAN IP. Admin-only
// (mounted under AdminRequired).
func (h *SettingsHandler) WorkerCredentials(w http.ResponseWriter, r *http.Request) {
	if h.reauth == nil {
		respond.Fail(w, r, http.StatusNotImplemented, "NOT_CONFIGURED", "error.settings.workerCredentialsUnavailable", nil)
		return
	}
	claims := middleware.ClaimsFromContext(r.Context())
	if claims == nil {
		respond.Forbidden(w, r)
		return
	}
	var body struct {
		Password string `json:"password"`
		TOTPCode string `json:"totp_code"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		respond.BadRequest(w, r, "invalid request body")
		return
	}
	if err := h.reauth.VerifyReauth(r.Context(), claims.UserID, body.Password, body.TOTPCode); err != nil {
		if h.audit != nil {
			actor := claims.UserID
			h.audit.Log(r.Context(), &actor, "settings.worker_credentials.denied", "worker-credentials", nil, audit.ClientIP(r))
		}
		// Not 401: the web app would renew the session and ask again, and the
		// wrong password would count twice.
		respond.Fail(w, r, http.StatusForbidden, "REAUTH_FAILED", "error.reauth.incorrect", nil)
		return
	}

	lan := detectLANIP()
	if h.audit != nil {
		actor := claims.UserID
		h.audit.Log(r.Context(), &actor, "settings.worker_credentials.revealed", "worker-credentials", nil, audit.ClientIP(r))
	}
	respond.Success(w, r, map[string]string{
		"database_url": rewriteHostToLAN(h.cfgDatabaseURL, lan),
		"valkey_url":   rewriteHostToLAN(h.cfgValkeyURL, lan),
		"secret_key":   h.cfgSecretKey,
	})
}

// GetEncoders handles GET /api/v1/settings/encoders — returns available hw encoders.
// Merges server-detected encoders with capabilities reported by live workers.
func (h *SettingsHandler) GetEncoders(w http.ResponseWriter, r *http.Request) {
	current := h.svc.TranscodeEncoders(r.Context())

	// Start with server-detected encoders.
	seen := make(map[transcode.Encoder]bool, len(h.detectedEncoders))
	merged := make([]transcode.EncoderEntry, len(h.detectedEncoders))
	copy(merged, h.detectedEncoders)
	for _, e := range h.detectedEncoders {
		seen[e.Encoder] = true
	}

	// Add encoders reported by live workers that the server doesn't have,
	// using the worker's own GPU-detected labels (e.g. "NVIDIA GeForce RTX 5080").
	if h.workerLister != nil {
		workers, err := h.workerLister.ListWorkers(r.Context())
		if err == nil {
			for _, w := range workers {
				for _, cap := range w.Capabilities {
					enc := transcode.Encoder(cap)
					if !seen[enc] {
						seen[enc] = true
						label := w.EncoderLabels[cap]
						if label == "" {
							label = transcode.EncoderLabel(enc)
						}
						merged = append(merged, transcode.EncoderEntry{
							Encoder: enc,
							Label:   label,
						})
					}
				}
			}
		}
	}

	respond.Success(w, r, struct {
		Detected []transcode.EncoderEntry `json:"detected"`
		Current  string                   `json:"current"`
	}{
		Detected: merged,
		Current:  current,
	})
}

// GetWorkers handles GET /api/v1/settings/workers — returns registered transcode workers.
func (h *SettingsHandler) GetWorkers(w http.ResponseWriter, r *http.Request) {
	if h.workerLister == nil {
		respond.Success(w, r, []transcode.WorkerRegistration{})
		return
	}
	workers, err := h.workerLister.ListWorkers(r.Context())
	if err != nil {
		h.logger.ErrorContext(r.Context(), "list workers", "err", err)
		respond.Success(w, r, []transcode.WorkerRegistration{})
		return
	}
	if workers == nil {
		workers = []transcode.WorkerRegistration{}
	}
	respond.Success(w, r, workers)
}

// GetFleet handles GET /api/v1/settings/fleet — returns the worker fleet configuration.
// Workers self-register via Valkey; the fleet config stores admin overrides (name, encoder).
// The response merges live worker data with saved overrides.
func (h *SettingsHandler) GetFleet(w http.ResponseWriter, r *http.Request) {
	fleet := h.svc.WorkerFleet(r.Context())

	// Fetch live workers from Valkey.
	var liveWorkers []transcode.WorkerRegistration
	if h.workerLister != nil {
		liveWorkers, _ = h.workerLister.ListWorkers(r.Context())
	}

	// Index saved overrides by worker addr.
	overrides := make(map[string]settings.WorkerSlotConfig, len(fleet.Workers))
	for _, slot := range fleet.Workers {
		overrides[slot.Addr] = slot
	}

	type workerStatus struct {
		ID             string `json:"id"`
		Addr           string `json:"addr"`
		Name           string `json:"name"`
		Encoder        string `json:"encoder"`
		Online         bool   `json:"online"`
		ActiveSessions int    `json:"active_sessions"`
		MaxSessions    int    `json:"max_sessions"`
		// LoadPercent is cost-weighted utilization (0–100): a single 4K stream
		// reads far higher than a single 480p one, unlike ActiveSessions. See
		// transcode.JobCostCenti.
		LoadPercent int `json:"load_percent"`
		// GPUTonemap is true when the node has a GPU HDR→SDR tonemap path
		// (libplacebo/tonemap_cuda/tonemap_opencl); the dispatcher routes HDR
		// jobs here in preference to software-only nodes.
		GPUTonemap   bool     `json:"gpu_tonemap"`
		Capabilities []string `json:"capabilities"`
		// EncoderLabels maps each capability (e.g. "h264_nvenc") to the worker-
		// reported human label ("NVIDIA GeForce RTX 4080 Laptop GPU"). The UI
		// needs this per-worker so the Device dropdown shows only the encoders
		// THIS worker actually has — previously every worker row rendered the
		// host's merged encoder list (RTX 5080 + AMD Radeon + libx264) which
		// was misleading on a laptop with QSV + a different NVIDIA GPU.
		EncoderLabels map[string]string `json:"encoder_labels,omitempty"`
	}

	// Check embedded worker status.
	embeddedOnline := false
	embeddedActive, embeddedMax, embeddedCost := 0, 0, 0
	embeddedTonemap := false
	var embeddedCaps []string

	seen := make(map[string]bool, len(liveWorkers))
	var workers []workerStatus
	for _, live := range liveWorkers {
		// The embedded worker listens on 127.0.0.1:7073 — show it in the
		// embedded section, not as a local worker.
		if live.Addr == "127.0.0.1:7073" {
			embeddedOnline = true
			embeddedActive = live.ActiveSessions
			embeddedMax = live.MaxSessions
			embeddedCost = live.ActiveCostCenti
			embeddedTonemap = live.HasGPUTonemap
			embeddedCaps = live.Capabilities
			continue
		}

		seen[live.Addr] = true
		ws := workerStatus{
			ID:             live.Addr,
			Addr:           live.Addr,
			Online:         true,
			ActiveSessions: live.ActiveSessions,
			MaxSessions:    live.MaxSessions,
			GPUTonemap:     live.HasGPUTonemap,
			Capabilities:   live.Capabilities,
			EncoderLabels:  live.EncoderLabels,
		}
		if override, ok := overrides[live.Addr]; ok {
			ws.Name = override.Name
			ws.Encoder = override.Encoder
			if override.MaxSessions > 0 {
				ws.MaxSessions = override.MaxSessions
			}
		}
		ws.LoadPercent = loadPercent(live.ActiveCostCenti, ws.MaxSessions)
		workers = append(workers, ws)
	}

	// Append saved (manually-added) workers that aren't currently live.
	manualIdx := 0
	for _, slot := range fleet.Workers {
		if slot.Addr == "127.0.0.1:7073" {
			continue
		}
		if slot.Addr != "" && seen[slot.Addr] {
			continue
		}
		id := slot.Addr
		if id == "" {
			manualIdx++
			id = fmt.Sprintf("manual-%d", manualIdx)
		}
		workers = append(workers, workerStatus{
			ID:          id,
			Addr:        slot.Addr,
			Name:        slot.Name,
			Encoder:     slot.Encoder,
			MaxSessions: slot.MaxSessions,
			Online:      false,
		})
	}

	if workers == nil {
		workers = []workerStatus{}
	}

	// If the env var forces embedded off, override the DB value.
	embeddedEnabled := fleet.EmbeddedEnabled
	if h.embeddedDisabled {
		embeddedEnabled = false
	}
	// Surface the admin-configured cap even if the worker's heartbeat hasn't yet
	// re-reported it (live SetMaxSessions reflects within ~workerRefresh), and so
	// the value persists in the UI when the embedded worker is offline.
	if fleet.EmbeddedMax > 0 {
		embeddedMax = fleet.EmbeddedMax
	}

	respond.Success(w, r, struct {
		EmbeddedEnabled  bool           `json:"embedded_enabled"`
		EmbeddedDisabled bool           `json:"embedded_disabled_by_env"`
		EmbeddedEncoder  string         `json:"embedded_encoder"`
		EmbeddedOnline   bool           `json:"embedded_online"`
		EmbeddedActive   int            `json:"embedded_active_sessions"`
		EmbeddedMax      int            `json:"embedded_max_sessions"`
		EmbeddedLoad     int            `json:"embedded_load_percent"`
		EmbeddedTonemap  bool           `json:"embedded_gpu_tonemap"`
		EmbeddedCaps     []string       `json:"embedded_capabilities"`
		Workers          []workerStatus `json:"workers"`
		// ServerLANIP is this host's LAN address, so the UI can show a
		// worker-reachable DATABASE_URL/VALKEY_URL instead of "localhost".
		ServerLANIP string `json:"server_lan_ip"`
	}{
		EmbeddedEnabled:  embeddedEnabled,
		EmbeddedDisabled: h.embeddedDisabled,
		EmbeddedEncoder:  fleet.EmbeddedEncoder,
		EmbeddedOnline:   embeddedOnline,
		EmbeddedActive:   embeddedActive,
		EmbeddedMax:      embeddedMax,
		EmbeddedLoad:     loadPercent(embeddedCost, embeddedMax),
		EmbeddedTonemap:  embeddedTonemap,
		EmbeddedCaps:     embeddedCaps,
		Workers:          workers,
		ServerLANIP:      detectLANIP(),
	})
}

// loadPercent converts a worker's in-flight cost (centi-units of a 1080p
// transcode) into a 0–100 utilization figure against its cost budget
// (maxSessions × 100 centi). Returns 0 when the worker reports no capacity.
func loadPercent(activeCostCenti, maxSessions int) int {
	if maxSessions <= 0 {
		return 0
	}
	pct := activeCostCenti / maxSessions // (cost / (max*100)) * 100
	if pct < 0 {
		pct = 0
	}
	if pct > 100 {
		pct = 100
	}
	return pct
}

// detectLANIP returns this host's primary LAN IPv4 ("" if none). The UDP
// "dial" sends no packets, but the OS selects the egress interface, whose
// local IP is the address other machines on the network reach this server
// on. Falls back to scanning up, non-loopback interfaces.
func detectLANIP() string {
	// 2-second bound is generous; the UDP "dial" is purely local kernel work
	// (no packets sent), but a misconfigured routing table could otherwise
	// block this on a sync DNS lookup.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var d net.Dialer
	if conn, err := d.DialContext(ctx, "udp", "8.8.8.8:80"); err == nil {
		defer conn.Close()
		if ua, ok := conn.LocalAddr().(*net.UDPAddr); ok && ua.IP != nil {
			if v4 := ua.IP.To4(); v4 != nil && !v4.IsLoopback() {
				return v4.String()
			}
		}
	}
	ifaces, _ := net.Interfaces()
	for _, ifc := range ifaces {
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, _ := ifc.Addrs()
		for _, a := range addrs {
			if ipn, ok := a.(*net.IPNet); ok {
				if v4 := ipn.IP.To4(); v4 != nil && !v4.IsLoopback() {
					return v4.String()
				}
			}
		}
	}
	return ""
}

// UpdateFleet handles PUT /api/v1/settings/fleet — saves the worker fleet configuration.
func (h *SettingsHandler) UpdateFleet(w http.ResponseWriter, r *http.Request) {
	var body settings.WorkerFleetConfig
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		respond.BadRequest(w, r, "invalid request body")
		return
	}
	ctx := r.Context()
	if err := h.svc.SetWorkerFleet(ctx, body); err != nil {
		h.logger.ErrorContext(ctx, "update fleet config", "err", err)
		respond.InternalError(w, r)
		return
	}
	// Apply the embedded-worker session cap live so it takes effect without a
	// restart (the persisted value also re-applies at next startup).
	if h.embedded != nil && body.EmbeddedMax > 0 {
		h.embedded.SetMaxSessions(body.EmbeddedMax)
	}
	if h.audit != nil {
		claims := middleware.ClaimsFromContext(ctx)
		if claims != nil {
			h.audit.Log(ctx, &claims.UserID, audit.ActionSettingsUpdate, "", map[string]any{
				"worker_fleet": "changed",
			}, audit.ClientIP(r))
		}
	}
	respond.NoContent(w)
}

type settingsResponse struct {
	TMDBAPIKey          string                  `json:"tmdb_api_key"`
	TVDBAPIKey          string                  `json:"tvdb_api_key"`
	OMDbAPIKey          string                  `json:"omdb_api_key"`
	FanartTVAPIKey      string                  `json:"fanarttv_api_key"`
	OMDbDailyLimit      int                     `json:"omdb_daily_limit"`
	ArrAPIKey           string                  `json:"arr_api_key"`
	ArrWebhookURL       string                  `json:"arr_webhook_url"`
	ArrPathMappings     map[string]string       `json:"arr_path_mappings,omitempty"`
	TranscodeEncoders   string                  `json:"transcode_encoders"`
	WebDownloadsEnabled bool                    `json:"web_downloads_enabled"`
	OpenSubtitles       openSubtitlesSettingDTO `json:"opensubtitles"`
	LastFM              lastFMSettingDTO        `json:"lastfm"`
	Trakt               traktSettingDTO         `json:"trakt"`
	OIDC                oidcSettingDTO          `json:"oidc"`
	LDAP                ldapSettingDTO          `json:"ldap"`
	SAML                samlSettingDTO          `json:"saml"`
	SMTP                smtpSettingDTO          `json:"smtp"`
	OTel                otelSettingDTO          `json:"otel"`
	General             generalSettingDTO       `json:"general"`
	Requests            requestsSettingDTO      `json:"requests"`
	// Unreadable names what is stored but can't be opened with this SECRET_KEY.
	// It looks empty above. "storage" and "tls", which have endpoints of their
	// own, are in here too.
	Unreadable []string `json:"unreadable"`
}

// requestsSettingDTO mirrors settings.RequestsConfig: the media-request
// auto-approval toggles a NEW full account starts with (changing them never
// touches existing users; managed profiles always start with both off), and
// the live server-wide request quotas for users without their own (0 =
// unlimited) over a quota_window_days rolling window.
type requestsSettingDTO struct {
	DefaultAutoApproveMovies bool `json:"default_auto_approve_movies"`
	DefaultAutoApproveTV     bool `json:"default_auto_approve_tv"`
	QuotaMovies              int  `json:"quota_movies"`
	QuotaTV                  int  `json:"quota_tv"`
	QuotaWindowDays          int  `json:"quota_window_days"`
}

func toRequestsDTO(cfg settings.RequestsConfig) requestsSettingDTO {
	return requestsSettingDTO{
		DefaultAutoApproveMovies: cfg.DefaultAutoApproveMovies,
		DefaultAutoApproveTV:     cfg.DefaultAutoApproveTV,
		QuotaMovies:              cfg.QuotaMovies,
		QuotaTV:                  cfg.QuotaTV,
		QuotaWindowDays:          cfg.QuotaWindowDays,
	}
}

// generalSettingDTO mirrors settings.GeneralConfig — no secrets, surfaces the
// public URL, log level and CORS allow-list. All restart-required.
type generalSettingDTO struct {
	BaseURL            string   `json:"base_url"`
	LogLevel           string   `json:"log_level"`
	CORSAllowedOrigins []string `json:"cors_allowed_origins"`
}

func toGeneralDTO(cfg settings.GeneralConfig) generalSettingDTO {
	origins := cfg.CORSAllowedOrigins
	if origins == nil {
		origins = []string{}
	}
	return generalSettingDTO{
		BaseURL:            cfg.BaseURL,
		LogLevel:           cfg.LogLevel,
		CORSAllowedOrigins: origins,
	}
}

// otelSettingDTO mirrors settings.OTelConfig — no secrets to mask, but kept
// as a typed DTO so the frontend has a stable shape and we can add the
// "restart required" hint alongside if it ever becomes data-dependent.
type otelSettingDTO struct {
	Enabled       bool    `json:"enabled"`
	Endpoint      string  `json:"endpoint"`
	SampleRatio   float64 `json:"sample_ratio"`
	DeploymentEnv string  `json:"deployment_env"`
}

func toOTelDTO(cfg settings.OTelConfig) otelSettingDTO {
	return otelSettingDTO{
		Enabled:       cfg.Enabled,
		Endpoint:      cfg.Endpoint,
		SampleRatio:   cfg.SampleRatio,
		DeploymentEnv: cfg.DeploymentEnv,
	}
}

// smtpSettingDTO masks the SMTP password before returning to the client.
type smtpSettingDTO struct {
	Enabled  bool   `json:"enabled"`
	Host     string `json:"host"`
	Port     int    `json:"port"`
	Username string `json:"username"`
	Password string `json:"password"` // "****" if set, "" if empty
	From     string `json:"from"`
}

func toSMTPDTO(cfg settings.SMTPConfig) smtpSettingDTO {
	pw := ""
	if cfg.Password != "" {
		pw = maskedSecret
	}
	return smtpSettingDTO{
		Enabled:  cfg.Enabled,
		Host:     cfg.Host,
		Port:     cfg.Port,
		Username: cfg.Username,
		Password: pw,
		From:     cfg.From,
	}
}

// oidcSettingDTO masks the client secret before returning to the client.
type oidcSettingDTO struct {
	Enabled       bool   `json:"enabled"`
	DisplayName   string `json:"display_name"`
	IssuerURL     string `json:"issuer_url"`
	ClientID      string `json:"client_id"`
	ClientSecret  string `json:"client_secret"` // "****" if set, "" if empty
	Scopes        string `json:"scopes"`
	UsernameClaim string `json:"username_claim"`
	GroupsClaim   string `json:"groups_claim"`
	AdminGroup    string `json:"admin_group"`
}

func toOIDCDTO(cfg settings.OIDCConfig) oidcSettingDTO {
	cs := ""
	if cfg.ClientSecret != "" {
		cs = maskedSecret
	}
	return oidcSettingDTO{
		Enabled:       cfg.Enabled,
		DisplayName:   cfg.DisplayName,
		IssuerURL:     cfg.IssuerURL,
		ClientID:      cfg.ClientID,
		ClientSecret:  cs,
		Scopes:        cfg.Scopes,
		UsernameClaim: cfg.UsernameClaim,
		GroupsClaim:   cfg.GroupsClaim,
		AdminGroup:    cfg.AdminGroup,
	}
}

// ldapSettingDTO masks the bind password before returning to the client.
type ldapSettingDTO struct {
	Enabled        bool   `json:"enabled"`
	DisplayName    string `json:"display_name"`
	Host           string `json:"host"`
	StartTLS       bool   `json:"start_tls"`
	UseLDAPS       bool   `json:"use_ldaps"`
	SkipTLSVerify  bool   `json:"skip_tls_verify"`
	BindDN         string `json:"bind_dn"`
	BindPassword   string `json:"bind_password"` // "****" if set, "" if empty
	UserSearchBase string `json:"user_search_base"`
	UserFilter     string `json:"user_filter"`
	UsernameAttr   string `json:"username_attr"`
	EmailAttr      string `json:"email_attr"`
	AdminGroupDN   string `json:"admin_group_dn"`
}

func toLDAPDTO(cfg settings.LDAPConfig) ldapSettingDTO {
	pw := ""
	if cfg.BindPassword != "" {
		pw = maskedSecret
	}
	return ldapSettingDTO{
		Enabled:        cfg.Enabled,
		DisplayName:    cfg.DisplayName,
		Host:           cfg.Host,
		StartTLS:       cfg.StartTLS,
		UseLDAPS:       cfg.UseLDAPS,
		SkipTLSVerify:  cfg.SkipTLSVerify,
		BindDN:         cfg.BindDN,
		BindPassword:   pw,
		UserSearchBase: cfg.UserSearchBase,
		UserFilter:     cfg.UserFilter,
		UsernameAttr:   cfg.UsernameAttr,
		EmailAttr:      cfg.EmailAttr,
		AdminGroupDN:   cfg.AdminGroupDN,
	}
}

// samlSettingDTO masks the SP private key (and IdP-supplied secret if any)
// before returning the config to the client. The certificate stays plain
// because admins copy-paste it into IdP registration UIs.
type samlSettingDTO struct {
	Enabled           bool   `json:"enabled"`
	DisplayName       string `json:"display_name"`
	IdPMetadataURL    string `json:"idp_metadata_url"`
	EntityID          string `json:"entity_id"`
	SPCertificatePEM  string `json:"sp_certificate_pem"`
	SPPrivateKeyPEM   string `json:"sp_private_key_pem"` // "****" if set, "" if empty
	EmailAttribute    string `json:"email_attribute"`
	UsernameAttribute string `json:"username_attribute"`
	GroupsAttribute   string `json:"groups_attribute"`
	AdminGroup        string `json:"admin_group"`
}

func toSAMLDTO(cfg settings.SAMLConfig) samlSettingDTO {
	pk := ""
	if cfg.SPPrivateKeyPEM != "" {
		pk = maskedSecret
	}
	return samlSettingDTO{
		Enabled:           cfg.Enabled,
		DisplayName:       cfg.DisplayName,
		IdPMetadataURL:    cfg.IdPMetadataURL,
		EntityID:          cfg.EntityID,
		SPCertificatePEM:  cfg.SPCertificatePEM,
		SPPrivateKeyPEM:   pk,
		EmailAttribute:    cfg.EmailAttribute,
		UsernameAttribute: cfg.UsernameAttribute,
		GroupsAttribute:   cfg.GroupsAttribute,
		AdminGroup:        cfg.AdminGroup,
	}
}

// openSubtitlesSettingDTO masks the API key and password before returning the
// config to the client — secrets should never leave the server in plaintext.
type openSubtitlesSettingDTO struct {
	APIKey    string `json:"api_key"`
	Username  string `json:"username"`
	Password  string `json:"password"` // "****" if set, "" if empty
	Languages string `json:"languages"`
	Enabled   bool   `json:"enabled"`
}

func toOpenSubtitlesDTO(cfg settings.OpenSubtitlesConfig) openSubtitlesSettingDTO {
	pw := ""
	if cfg.Password != "" {
		pw = maskedSecret
	}
	return openSubtitlesSettingDTO{
		APIKey:    maskAPIKey(cfg.APIKey),
		Username:  cfg.Username,
		Password:  pw,
		Languages: cfg.Languages,
		Enabled:   cfg.Enabled,
	}
}

// lastFMSettingDTO is the Last.fm API account users' scrobbling runs under.
// The API key is an identifier (it's in every user's approval link) and is
// shown; the shared secret is masked.
type lastFMSettingDTO struct {
	APIKey       string `json:"api_key"`
	SharedSecret string `json:"shared_secret"` // "****" if set, "" if empty
}

func toLastFMDTO(cfg settings.LastFMConfig) lastFMSettingDTO {
	return lastFMSettingDTO{APIKey: cfg.APIKey, SharedSecret: maskAPIKey(cfg.SharedSecret)}
}

// traktSettingDTO is the Trakt application users' scrobbling runs under. As
// with OIDC, the client id is shown and the secret masked.
type traktSettingDTO struct {
	ClientID     string `json:"client_id"`
	ClientSecret string `json:"client_secret"` // "****" if set, "" if empty
}

func toTraktDTO(cfg settings.TraktConfig) traktSettingDTO {
	return traktSettingDTO{ClientID: cfg.ClientID, ClientSecret: maskAPIKey(cfg.ClientSecret)}
}

// endpointMovesStoredSecret reports whether a settings PATCH would point an
// integration at a different endpoint while keeping its stored secret — i.e.
// the endpoint changes, a secret is stored, and the request neither supplies a
// new one nor clears it (nil or the round-tripped mask).
func endpointMovesStoredSecret(curEndpoint string, newEndpoint *string, curSecret string, newSecret *string) bool {
	if newEndpoint == nil {
		return false
	}
	norm := func(s string) string { return strings.TrimRight(strings.TrimSpace(s), "/") }
	if strings.EqualFold(norm(curEndpoint), norm(*newEndpoint)) {
		return false
	}
	return storedSecretKept(curSecret, newSecret)
}

// storedSecretKept reports whether a PATCH leaves a stored secret in place: one
// is stored and the request neither supplies a new one nor clears it (nil or
// the round-tripped mask).
func storedSecretKept(curSecret string, newSecret *string) bool {
	return curSecret != "" && (newSecret == nil || *newSecret == maskedSecret)
}

// smtpEndpoint is the SMTP relay address the stored password is sent to.
// Host and port together: re-pointing only the port (e.g. to a listener that
// doesn't offer TLS, or a different service on the same host) moves the
// password just as a new host does.
func smtpEndpoint(host string, port int) string {
	return net.JoinHostPort(strings.TrimSpace(host), fmt.Sprint(port))
}

// nextSMTPEndpoint is the SMTP endpoint a PATCH would leave in place, or nil
// when it touches neither host nor port.
func nextSMTPEndpoint(cur settings.SMTPConfig, host *string, port *int) *string {
	if host == nil && port == nil {
		return nil
	}
	h, p := cur.Host, cur.Port
	if host != nil {
		h = *host
	}
	if port != nil {
		p = *port
	}
	e := smtpEndpoint(h, p)
	return &e
}

// ldapTLSDowngraded reports whether a PATCH weakens the transport the LDAP
// bind password travels over on the same host: TLS (LDAPS or StartTLS — the
// dialer enforces either) switched off, or certificate verification switched
// off while TLS stays on. Either exposes the stored password to a network
// attacker as surely as re-pointing the host does. nil fields are unchanged.
func ldapTLSDowngraded(cur settings.LDAPConfig, startTLS, useLDAPS, skipVerify *bool) bool {
	next := cur
	if startTLS != nil {
		next.StartTLS = *startTLS
	}
	if useLDAPS != nil {
		next.UseLDAPS = *useLDAPS
	}
	if skipVerify != nil {
		next.SkipTLSVerify = *skipVerify
	}
	curTLS := cur.StartTLS || cur.UseLDAPS
	nextTLS := next.StartTLS || next.UseLDAPS
	if curTLS && !nextTLS {
		return true
	}
	return curTLS && !cur.SkipTLSVerify && next.SkipTLSVerify
}

// maskedSecret is the placeholder every secret-returning field emits instead
// of its real value. It is also the write-side sentinel: a PATCH carrying
// exactly this string means "leave the stored secret alone". Both directions
// must use this one constant — the arr/TMDB/TVDB keys were briefly writable
// with the literal mask because the read side and the write side were spelled
// separately and only the read side got updated.
const maskedSecret = "****"

// maskAPIKey returns "****" when a key is set, "" when not.
//
// Earlier versions returned `key[:4] + "****"` to surface a recognisable
// prefix, but that's meaningful entropy disclosure once paired with a
// log line, screenshot shared with support, or a backup snapshot —
// 4 hex chars of a 32-hex TMDB v3 key narrows a brute-force search
// space. Other secret fields in this same handler (SMTP password,
// OIDC client secret, LDAP bind password, SAML SP private key) all
// return bare `****`; align the API keys with that posture.
func maskAPIKey(key string) string {
	if key == "" {
		return ""
	}
	return maskedSecret
}

// Get handles GET /api/v1/settings.
func (h *SettingsHandler) Get(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	unreadable, err := h.svc.Unreadable(ctx)
	if err != nil {
		h.logger.ErrorContext(ctx, "get settings", "err", err)
		respond.InternalError(w, r)
		return
	}
	if h.tlsEnvConfigured {
		// An uploaded certificate isn't used then, and its page can't take one.
		unreadable = slices.DeleteFunc(unreadable, func(name string) bool { return name == "tls" })
	}

	// Build the webhook URL from the request so the admin can copy it
	// into arr apps. The API key is sent via the X-Api-Key header (configure
	// it under the connection's "Custom Headers" in Sonarr/Radarr/Lidarr) —
	// query-string keys leak into access logs / browser history / referer.
	scheme := "http"
	if r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https" {
		scheme = "https"
	}
	webhookURL := scheme + "://" + r.Host + "/api/v1/arr/webhook"

	respond.Success(w, r, settingsResponse{
		TMDBAPIKey:          maskAPIKey(h.svc.TMDBAPIKey(ctx)),
		TVDBAPIKey:          maskAPIKey(h.svc.TVDBAPIKey(ctx)),
		OMDbAPIKey:          maskAPIKey(h.svc.OMDbAPIKey(ctx)),
		FanartTVAPIKey:      maskAPIKey(h.svc.FanartTVAPIKey(ctx)),
		OMDbDailyLimit:      h.svc.OMDbDailyLimit(ctx),
		ArrAPIKey:           maskAPIKey(h.svc.ArrAPIKey(ctx)),
		ArrWebhookURL:       webhookURL,
		ArrPathMappings:     h.svc.ArrPathMappings(ctx),
		TranscodeEncoders:   h.svc.TranscodeEncoders(ctx),
		WebDownloadsEnabled: h.svc.WebDownloadsEnabled(ctx),
		OpenSubtitles:       toOpenSubtitlesDTO(h.svc.OpenSubtitles(ctx)),
		LastFM:              toLastFMDTO(h.svc.LastFM(ctx)),
		Trakt:               toTraktDTO(h.svc.Trakt(ctx)),
		OIDC:                toOIDCDTO(h.svc.OIDC(ctx)),
		LDAP:                toLDAPDTO(h.svc.LDAP(ctx)),
		SAML:                toSAMLDTO(h.svc.SAML(ctx)),
		SMTP:                toSMTPDTO(h.svc.SMTP(ctx)),
		OTel:                toOTelDTO(h.svc.OTel(ctx)),
		General:             toGeneralDTO(h.svc.General(ctx)),
		Requests:            toRequestsDTO(h.svc.Requests(ctx)),
		Unreadable:          unreadable,
	})
}

// Update handles PATCH /api/v1/settings.
func (h *SettingsHandler) Update(w http.ResponseWriter, r *http.Request) {
	var body struct {
		TMDBAPIKey          *string            `json:"tmdb_api_key"`
		TVDBAPIKey          *string            `json:"tvdb_api_key"`
		OMDbAPIKey          *string            `json:"omdb_api_key"`
		FanartTVAPIKey      *string            `json:"fanarttv_api_key"`
		OMDbDailyLimit      *int               `json:"omdb_daily_limit"`
		ArrAPIKey           *string            `json:"arr_api_key"`
		ArrPathMappings     *map[string]string `json:"arr_path_mappings"`
		TranscodeEncoders   *string            `json:"transcode_encoders"`
		WebDownloadsEnabled *bool              `json:"web_downloads_enabled"`
		OpenSubtitles       *struct {
			APIKey    *string `json:"api_key"`
			Username  *string `json:"username"`
			Password  *string `json:"password"`
			Languages *string `json:"languages"`
			Enabled   *bool   `json:"enabled"`
		} `json:"opensubtitles"`
		LastFM *struct {
			APIKey       *string `json:"api_key"`
			SharedSecret *string `json:"shared_secret"`
		} `json:"lastfm"`
		Trakt *struct {
			ClientID     *string `json:"client_id"`
			ClientSecret *string `json:"client_secret"`
		} `json:"trakt"`
		OIDC *struct {
			Enabled       *bool   `json:"enabled"`
			DisplayName   *string `json:"display_name"`
			IssuerURL     *string `json:"issuer_url"`
			ClientID      *string `json:"client_id"`
			ClientSecret  *string `json:"client_secret"`
			Scopes        *string `json:"scopes"`
			UsernameClaim *string `json:"username_claim"`
			GroupsClaim   *string `json:"groups_claim"`
			AdminGroup    *string `json:"admin_group"`
		} `json:"oidc"`
		LDAP *struct {
			Enabled        *bool   `json:"enabled"`
			DisplayName    *string `json:"display_name"`
			Host           *string `json:"host"`
			StartTLS       *bool   `json:"start_tls"`
			UseLDAPS       *bool   `json:"use_ldaps"`
			SkipTLSVerify  *bool   `json:"skip_tls_verify"`
			BindDN         *string `json:"bind_dn"`
			BindPassword   *string `json:"bind_password"`
			UserSearchBase *string `json:"user_search_base"`
			UserFilter     *string `json:"user_filter"`
			UsernameAttr   *string `json:"username_attr"`
			EmailAttr      *string `json:"email_attr"`
			AdminGroupDN   *string `json:"admin_group_dn"`
		} `json:"ldap"`
		SAML *struct {
			Enabled           *bool   `json:"enabled"`
			DisplayName       *string `json:"display_name"`
			IdPMetadataURL    *string `json:"idp_metadata_url"`
			EntityID          *string `json:"entity_id"`
			SPCertificatePEM  *string `json:"sp_certificate_pem"`
			SPPrivateKeyPEM   *string `json:"sp_private_key_pem"`
			EmailAttribute    *string `json:"email_attribute"`
			UsernameAttribute *string `json:"username_attribute"`
			GroupsAttribute   *string `json:"groups_attribute"`
			AdminGroup        *string `json:"admin_group"`
		} `json:"saml"`
		SMTP *struct {
			Enabled  *bool   `json:"enabled"`
			Host     *string `json:"host"`
			Port     *int    `json:"port"`
			Username *string `json:"username"`
			Password *string `json:"password"`
			From     *string `json:"from"`
		} `json:"smtp"`
		OTel *struct {
			Enabled       *bool    `json:"enabled"`
			Endpoint      *string  `json:"endpoint"`
			SampleRatio   *float64 `json:"sample_ratio"`
			DeploymentEnv *string  `json:"deployment_env"`
		} `json:"otel"`
		General *struct {
			BaseURL            *string   `json:"base_url"`
			LogLevel           *string   `json:"log_level"`
			CORSAllowedOrigins *[]string `json:"cors_allowed_origins"`
		} `json:"general"`
		Requests *struct {
			DefaultAutoApproveMovies *bool `json:"default_auto_approve_movies"`
			DefaultAutoApproveTV     *bool `json:"default_auto_approve_tv"`
			QuotaMovies              *int  `json:"quota_movies"`
			QuotaTV                  *int  `json:"quota_tv"`
			QuotaWindowDays          *int  `json:"quota_window_days"`
		} `json:"requests"`
		// Unreadable is the list that the sender's page got from GET.
		// ForgetUnreadable names entries of it to remove.
		Unreadable       *[]string `json:"unreadable"`
		ForgetUnreadable []string  `json:"forget_unreadable"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		respond.BadRequest(w, r, "invalid request body")
		return
	}
	ctx := r.Context()
	unreadable, err := h.svc.Unreadable(ctx)
	if err != nil {
		h.logger.ErrorContext(ctx, "update settings", "err", err)
		respond.InternalError(w, r)
		return
	}
	var entries []sealedEntry
	for name, key := range map[string]**string{
		"tmdb_api_key": &body.TMDBAPIKey, "tvdb_api_key": &body.TVDBAPIKey, "omdb_api_key": &body.OMDbAPIKey,
		"fanarttv_api_key": &body.FanartTVAPIKey, "arr_api_key": &body.ArrAPIKey,
	} {
		if *key != nil {
			entries = append(entries, sealedEntry{name: name, secrets: []*string{*key}, leave: func() { *key = nil }})
		}
	}
	if b := body.OpenSubtitles; b != nil {
		entries = append(entries, sealedEntry{name: "opensubtitles", label: "OpenSubtitles",
			core: []*string{b.Username}, secrets: []*string{b.APIKey, b.Password}, more: []*string{b.Languages},
			on: isOn(b.Enabled), leave: func() { body.OpenSubtitles = nil }})
	}
	if b := body.LastFM; b != nil {
		entries = append(entries, sealedEntry{name: "lastfm", label: "Last.fm",
			core: []*string{b.APIKey}, secrets: []*string{b.SharedSecret}, leave: func() { body.LastFM = nil }})
	}
	if b := body.Trakt; b != nil {
		entries = append(entries, sealedEntry{name: "trakt", label: "Trakt",
			core: []*string{b.ClientID}, secrets: []*string{b.ClientSecret}, leave: func() { body.Trakt = nil }})
	}
	if b := body.OIDC; b != nil {
		entries = append(entries, sealedEntry{name: "oidc", label: "OpenID Connect",
			core: []*string{b.IssuerURL, b.ClientID}, secrets: []*string{b.ClientSecret},
			more: []*string{b.DisplayName, b.Scopes, b.UsernameClaim, b.GroupsClaim, b.AdminGroup},
			on:   isOn(b.Enabled), leave: func() { body.OIDC = nil }})
	}
	if b := body.LDAP; b != nil {
		entries = append(entries, sealedEntry{name: "ldap", label: "LDAP",
			core: []*string{b.Host, b.BindDN}, secrets: []*string{b.BindPassword},
			more: []*string{b.DisplayName, b.UserSearchBase, b.UserFilter, b.UsernameAttr, b.EmailAttr, b.AdminGroupDN},
			on:   isOn(b.Enabled, b.StartTLS, b.UseLDAPS, b.SkipTLSVerify), leave: func() { body.LDAP = nil }})
	}
	if b := body.SAML; b != nil {
		entries = append(entries, sealedEntry{name: "saml", label: "SAML",
			core: []*string{b.IdPMetadataURL, b.SPCertificatePEM}, secrets: []*string{b.SPPrivateKeyPEM},
			more: []*string{b.DisplayName, b.EntityID, b.EmailAttribute, b.UsernameAttribute, b.GroupsAttribute, b.AdminGroup},
			on:   isOn(b.Enabled), leave: func() { body.SAML = nil }})
	}
	if b := body.SMTP; b != nil {
		entries = append(entries, sealedEntry{name: "smtp", label: "SMTP",
			core: []*string{b.Host, b.Username}, secrets: []*string{b.Password}, more: []*string{b.From},
			on: isOn(b.Enabled) || (b.Port != nil && *b.Port != 0), leave: func() { body.SMTP = nil }})
	}
	if err := keepUnreadable(unreadable, body.Unreadable, entries); err != nil {
		refuseSave(w, r, err)
		return
	}
	// Whoever asks to remove something else has an old list.
	if slices.ContainsFunc(body.ForgetUnreadable, func(name string) bool { return !slices.Contains(unreadable, name) }) {
		refuseSave(w, r, errSettingsChanged)
		return
	}
	// A stored credential must not follow its endpoint to a new host. The UI
	// round-trips the masked secret, so re-pointing SMTP / LDAP / OIDC at a
	// different server while keeping the stored password would hand it to
	// whatever host was just typed in on the next test email, bind or token
	// exchange. Checked before anything is written so a refused save cannot
	// half-apply. SMTP compares host:port; LDAP also refuses a TLS downgrade on
	// the same host, which would send the bind password in the clear (or to an
	// unverified peer).
	if body.SMTP != nil {
		cur := h.svc.SMTP(ctx)
		if endpointMovesStoredSecret(smtpEndpoint(cur.Host, cur.Port), nextSMTPEndpoint(cur, body.SMTP.Host, body.SMTP.Port), cur.Password, body.SMTP.Password) {
			respond.ValidationErrorT(w, r, "error.settings.reenterSMTPPassword", nil)
			return
		}
	}
	if body.LDAP != nil {
		cur := h.svc.LDAP(ctx)
		if endpointMovesStoredSecret(cur.Host, body.LDAP.Host, cur.BindPassword, body.LDAP.BindPassword) {
			respond.ValidationErrorT(w, r, "error.settings.reenterLDAPPasswordHost", nil)
			return
		}
		if storedSecretKept(cur.BindPassword, body.LDAP.BindPassword) &&
			ldapTLSDowngraded(cur, body.LDAP.StartTLS, body.LDAP.UseLDAPS, body.LDAP.SkipTLSVerify) {
			respond.ValidationErrorT(w, r, "error.settings.reenterLDAPPasswordTLS", nil)
			return
		}
	}
	if body.OIDC != nil && endpointMovesStoredSecret(h.svc.OIDC(ctx).IssuerURL, body.OIDC.IssuerURL, h.svc.OIDC(ctx).ClientSecret, body.OIDC.ClientSecret) {
		respond.ValidationErrorT(w, r, "error.settings.reenterOIDCSecret", nil)
		return
	}
	// Request quotas are range-checked up front too, so a bad value refuses
	// the whole save rather than half-applying it.
	var nextRequests settings.RequestsConfig
	if body.Requests != nil {
		// Read-modify-write so flipping one field doesn't reset the others.
		nextRequests = h.svc.Requests(ctx)
		if nextRequests.QuotaWindowDays <= 0 {
			nextRequests.QuotaWindowDays = settings.DefaultQuotaWindowDays
		}
		if body.Requests.DefaultAutoApproveMovies != nil {
			nextRequests.DefaultAutoApproveMovies = *body.Requests.DefaultAutoApproveMovies
		}
		if body.Requests.DefaultAutoApproveTV != nil {
			nextRequests.DefaultAutoApproveTV = *body.Requests.DefaultAutoApproveTV
		}
		if body.Requests.QuotaMovies != nil {
			nextRequests.QuotaMovies = *body.Requests.QuotaMovies
		}
		if body.Requests.QuotaTV != nil {
			nextRequests.QuotaTV = *body.Requests.QuotaTV
		}
		if body.Requests.QuotaWindowDays != nil {
			nextRequests.QuotaWindowDays = *body.Requests.QuotaWindowDays
		}
		if err := nextRequests.Validate(); err != nil {
			respond.ValidationError(w, r, strings.TrimPrefix(err.Error(), settings.ErrInvalidRequestsConfig.Error()+": "))
			return
		}
	}
	var forgotten []string
	if len(body.ForgetUnreadable) > 0 {
		if forgotten, err = h.svc.ForgetUnreadable(ctx, body.ForgetUnreadable); err != nil {
			h.logger.ErrorContext(ctx, "update settings", "key", "forget_unreadable", "err", err)
			respond.InternalError(w, r)
			return
		}
	}
	// maskedSecret is the sentinel GET writes in place of every stored secret
	// (see maskAPIKey). A PATCH carrying it back means "unchanged" — the admin
	// UI round-trips whatever GET handed it, so treating the mask as a new
	// value OVERWRITES the real secret with four asterisks.
	//
	// That is not hypothetical: it is how the arr webhook credential became a
	// published string. GET returns "****", the settings page binds it to a
	// text input, Save sends it straight back, and the unconditional writes
	// below sealed it. The webhook route authenticates with a constant-time
	// compare against that value and is mounted OUTSIDE user auth, so any
	// unauthenticated caller who sent `X-Api-Key: ****` was accepted. Every
	// other secret on this handler already had this guard; these three did not.
	if body.TMDBAPIKey != nil && *body.TMDBAPIKey != maskedSecret {
		if err := h.svc.SetTMDBAPIKey(ctx, *body.TMDBAPIKey); err != nil {
			h.logger.ErrorContext(ctx, "update settings", "key", "tmdb_api_key", "err", err)
			respond.InternalError(w, r)
			return
		}
	}
	if body.TVDBAPIKey != nil && *body.TVDBAPIKey != maskedSecret {
		if err := h.svc.SetTVDBAPIKey(ctx, *body.TVDBAPIKey); err != nil {
			h.logger.ErrorContext(ctx, "update settings", "key", "tvdb_api_key", "err", err)
			respond.InternalError(w, r)
			return
		}
	}
	if body.OMDbDailyLimit != nil {
		if err := h.svc.SetOMDbDailyLimit(ctx, *body.OMDbDailyLimit); err != nil {
			if errors.Is(err, settings.ErrInvalidSetting) {
				respond.ValidationErrorT(w, r, "error.settings.omdbDailyLimit",
					i18n.Params{"max": strconv.Itoa(settings.MaxOMDbDailyLimit)})
				return
			}
			h.logger.ErrorContext(ctx, "update settings", "key", "omdb_daily_limit", "err", err)
			respond.InternalError(w, r)
			return
		}
	}
	if body.OMDbAPIKey != nil && *body.OMDbAPIKey != maskedSecret {
		if err := h.svc.SetOMDbAPIKey(ctx, strings.TrimSpace(*body.OMDbAPIKey)); err != nil {
			h.logger.ErrorContext(ctx, "update settings", "key", "omdb_api_key", "err", err)
			respond.InternalError(w, r)
			return
		}
	}
	if body.FanartTVAPIKey != nil && *body.FanartTVAPIKey != maskedSecret {
		if err := h.svc.SetFanartTVAPIKey(ctx, strings.TrimSpace(*body.FanartTVAPIKey)); err != nil {
			h.logger.ErrorContext(ctx, "update settings", "key", "fanarttv_api_key", "err", err)
			respond.InternalError(w, r)
			return
		}
	}
	if body.ArrAPIKey != nil && *body.ArrAPIKey != maskedSecret {
		if err := h.svc.SetArrAPIKey(ctx, *body.ArrAPIKey); err != nil {
			h.logger.ErrorContext(ctx, "update settings", "key", "arr_api_key", "err", err)
			respond.InternalError(w, r)
			return
		}
	}
	if body.ArrPathMappings != nil {
		if err := h.svc.SetArrPathMappings(ctx, *body.ArrPathMappings); err != nil {
			h.logger.ErrorContext(ctx, "update settings", "key", "arr_path_mappings", "err", err)
			respond.InternalError(w, r)
			return
		}
	}
	if body.TranscodeEncoders != nil {
		if err := h.svc.SetTranscodeEncoders(ctx, *body.TranscodeEncoders); err != nil {
			if errors.Is(err, settings.ErrInvalidSetting) {
				// An encrypted-value sentinel: a pasted ciphertext, never an
				// encoder list.
				respond.ValidationError(w, r, "transcode_encoders is not a valid encoder list")
				return
			}
			h.logger.ErrorContext(ctx, "update settings", "key", "transcode_encoders", "err", err)
			respond.InternalError(w, r)
			return
		}
	}
	if body.WebDownloadsEnabled != nil {
		if err := h.svc.SetWebDownloadsEnabled(ctx, *body.WebDownloadsEnabled); err != nil {
			h.logger.ErrorContext(ctx, "update settings", "key", "web_downloads_enabled", "err", err)
			respond.InternalError(w, r)
			return
		}
	}
	if body.OpenSubtitles != nil {
		// Read-modify-write so partial updates (e.g. toggling Enabled without
		// re-sending the API key) don't clobber the stored credentials.
		cur := h.svc.OpenSubtitles(ctx)
		// The API key is masked on GET like every other secret, so a save that
		// round-trips the form sends "****" back. Treat the mask as "unchanged"
		// — it was the one secret field missing this check, so every Settings
		// save replaced the real key with the literal mask.
		if body.OpenSubtitles.APIKey != nil && *body.OpenSubtitles.APIKey != maskedSecret {
			cur.APIKey = *body.OpenSubtitles.APIKey
		}
		if body.OpenSubtitles.Username != nil {
			cur.Username = *body.OpenSubtitles.Username
		}
		if body.OpenSubtitles.Password != nil && *body.OpenSubtitles.Password != maskedSecret {
			cur.Password = *body.OpenSubtitles.Password
		}
		if body.OpenSubtitles.Languages != nil {
			cur.Languages = *body.OpenSubtitles.Languages
		}
		if body.OpenSubtitles.Enabled != nil {
			cur.Enabled = *body.OpenSubtitles.Enabled
		}
		if err := h.svc.SetOpenSubtitles(ctx, cur); err != nil {
			h.logger.ErrorContext(ctx, "update settings", "key", "opensubtitles", "err", err)
			respond.InternalError(w, r)
			return
		}
	}
	if body.LastFM != nil {
		// Read-modify-write; the round-tripped mask means "keep the secret".
		cur := h.svc.LastFM(ctx)
		if body.LastFM.APIKey != nil {
			cur.APIKey = strings.TrimSpace(*body.LastFM.APIKey)
		}
		if body.LastFM.SharedSecret != nil && *body.LastFM.SharedSecret != maskedSecret {
			cur.SharedSecret = strings.TrimSpace(*body.LastFM.SharedSecret)
		}
		if err := h.svc.SetLastFM(ctx, cur); err != nil {
			h.logger.ErrorContext(ctx, "update settings", "key", "lastfm", "err", err)
			respond.InternalError(w, r)
			return
		}
	}
	if body.Trakt != nil {
		cur := h.svc.Trakt(ctx)
		if body.Trakt.ClientID != nil {
			cur.ClientID = strings.TrimSpace(*body.Trakt.ClientID)
		}
		if body.Trakt.ClientSecret != nil && *body.Trakt.ClientSecret != maskedSecret {
			cur.ClientSecret = strings.TrimSpace(*body.Trakt.ClientSecret)
		}
		if err := h.svc.SetTrakt(ctx, cur); err != nil {
			h.logger.ErrorContext(ctx, "update settings", "key", "trakt", "err", err)
			respond.InternalError(w, r)
			return
		}
	}
	if body.OIDC != nil {
		cur := h.svc.OIDC(ctx)
		if body.OIDC.Enabled != nil {
			cur.Enabled = *body.OIDC.Enabled
		}
		if body.OIDC.DisplayName != nil {
			cur.DisplayName = *body.OIDC.DisplayName
		}
		if body.OIDC.IssuerURL != nil {
			cur.IssuerURL = *body.OIDC.IssuerURL
		}
		if body.OIDC.ClientID != nil {
			cur.ClientID = *body.OIDC.ClientID
		}
		if body.OIDC.ClientSecret != nil && *body.OIDC.ClientSecret != maskedSecret {
			cur.ClientSecret = *body.OIDC.ClientSecret
		}
		if body.OIDC.Scopes != nil {
			cur.Scopes = *body.OIDC.Scopes
		}
		if body.OIDC.UsernameClaim != nil {
			cur.UsernameClaim = *body.OIDC.UsernameClaim
		}
		if body.OIDC.GroupsClaim != nil {
			cur.GroupsClaim = *body.OIDC.GroupsClaim
		}
		if body.OIDC.AdminGroup != nil {
			cur.AdminGroup = *body.OIDC.AdminGroup
		}
		if err := h.svc.SetOIDC(ctx, cur); err != nil {
			h.logger.ErrorContext(ctx, "update settings", "key", "oidc", "err", err)
			respond.InternalError(w, r)
			return
		}
	}
	if body.LDAP != nil {
		cur := h.svc.LDAP(ctx)
		if body.LDAP.Enabled != nil {
			cur.Enabled = *body.LDAP.Enabled
		}
		if body.LDAP.DisplayName != nil {
			cur.DisplayName = *body.LDAP.DisplayName
		}
		if body.LDAP.Host != nil {
			cur.Host = *body.LDAP.Host
		}
		if body.LDAP.StartTLS != nil {
			cur.StartTLS = *body.LDAP.StartTLS
		}
		if body.LDAP.UseLDAPS != nil {
			cur.UseLDAPS = *body.LDAP.UseLDAPS
		}
		if body.LDAP.SkipTLSVerify != nil {
			cur.SkipTLSVerify = *body.LDAP.SkipTLSVerify
		}
		if body.LDAP.BindDN != nil {
			cur.BindDN = *body.LDAP.BindDN
		}
		if body.LDAP.BindPassword != nil && *body.LDAP.BindPassword != maskedSecret {
			cur.BindPassword = *body.LDAP.BindPassword
		}
		if body.LDAP.UserSearchBase != nil {
			cur.UserSearchBase = *body.LDAP.UserSearchBase
		}
		if body.LDAP.UserFilter != nil {
			cur.UserFilter = *body.LDAP.UserFilter
		}
		if body.LDAP.UsernameAttr != nil {
			cur.UsernameAttr = *body.LDAP.UsernameAttr
		}
		if body.LDAP.EmailAttr != nil {
			cur.EmailAttr = *body.LDAP.EmailAttr
		}
		if body.LDAP.AdminGroupDN != nil {
			cur.AdminGroupDN = *body.LDAP.AdminGroupDN
		}
		if err := h.svc.SetLDAP(ctx, cur); err != nil {
			h.logger.ErrorContext(ctx, "update settings", "key", "ldap", "err", err)
			respond.InternalError(w, r)
			return
		}
	}
	if body.SAML != nil {
		// Read-modify-write so toggling enabled or rotating one field
		// doesn't clobber the SP keypair (which the IdP has registered
		// against and that an admin would have to re-publish if lost).
		cur := h.svc.SAML(ctx)
		if body.SAML.Enabled != nil {
			cur.Enabled = *body.SAML.Enabled
		}
		if body.SAML.DisplayName != nil {
			cur.DisplayName = *body.SAML.DisplayName
		}
		if body.SAML.IdPMetadataURL != nil {
			cur.IdPMetadataURL = *body.SAML.IdPMetadataURL
		}
		if body.SAML.EntityID != nil {
			cur.EntityID = *body.SAML.EntityID
		}
		if body.SAML.SPCertificatePEM != nil {
			cur.SPCertificatePEM = *body.SAML.SPCertificatePEM
		}
		if body.SAML.SPPrivateKeyPEM != nil && *body.SAML.SPPrivateKeyPEM != maskedSecret {
			cur.SPPrivateKeyPEM = *body.SAML.SPPrivateKeyPEM
		}
		if body.SAML.EmailAttribute != nil {
			cur.EmailAttribute = *body.SAML.EmailAttribute
		}
		if body.SAML.UsernameAttribute != nil {
			cur.UsernameAttribute = *body.SAML.UsernameAttribute
		}
		if body.SAML.GroupsAttribute != nil {
			cur.GroupsAttribute = *body.SAML.GroupsAttribute
		}
		if body.SAML.AdminGroup != nil {
			cur.AdminGroup = *body.SAML.AdminGroup
		}
		// Auto-generate SP keypair on first enable so the admin doesn't
		// have to know how to invoke openssl. Skip when the admin has
		// already supplied one (cert OR key non-empty), and skip when
		// disabling — generating a keypair just to immediately set
		// Enabled=false would surprise.
		if cur.Enabled && cur.SPCertificatePEM == "" && cur.SPPrivateKeyPEM == "" {
			seed := cur.EntityID
			if seed == "" {
				seed = "onscreen"
			}
			if cert, key, err := GenerateSPKeyPair(seed); err == nil {
				cur.SPCertificatePEM = cert
				cur.SPPrivateKeyPEM = key
			} else {
				h.logger.ErrorContext(ctx, "saml: auto-generate SP keypair", "err", err)
				respond.InternalError(w, r)
				return
			}
		}
		if err := h.svc.SetSAML(ctx, cur); err != nil {
			h.logger.ErrorContext(ctx, "update settings", "key", "saml", "err", err)
			respond.InternalError(w, r)
			return
		}
	}
	if body.SMTP != nil {
		cur := h.svc.SMTP(ctx)
		if body.SMTP.Enabled != nil {
			cur.Enabled = *body.SMTP.Enabled
		}
		if body.SMTP.Host != nil {
			cur.Host = *body.SMTP.Host
		}
		if body.SMTP.Port != nil {
			cur.Port = *body.SMTP.Port
		}
		if body.SMTP.Username != nil {
			cur.Username = *body.SMTP.Username
		}
		if body.SMTP.Password != nil && *body.SMTP.Password != maskedSecret {
			cur.Password = *body.SMTP.Password
		}
		if body.SMTP.From != nil {
			cur.From = *body.SMTP.From
		}
		if err := h.svc.SetSMTP(ctx, cur); err != nil {
			h.logger.ErrorContext(ctx, "update settings", "key", "smtp", "err", err)
			respond.InternalError(w, r)
			return
		}
	}
	if body.OTel != nil {
		cur := h.svc.OTel(ctx)
		if body.OTel.Enabled != nil {
			cur.Enabled = *body.OTel.Enabled
		}
		if body.OTel.Endpoint != nil {
			cur.Endpoint = *body.OTel.Endpoint
		}
		if body.OTel.SampleRatio != nil {
			cur.SampleRatio = *body.OTel.SampleRatio
		}
		if body.OTel.DeploymentEnv != nil {
			cur.DeploymentEnv = *body.OTel.DeploymentEnv
		}
		if err := h.svc.SetOTel(ctx, cur); err != nil {
			h.logger.ErrorContext(ctx, "update settings", "key", "otel", "err", err)
			respond.InternalError(w, r)
			return
		}
	}
	if body.General != nil {
		cur := h.svc.General(ctx)
		if body.General.BaseURL != nil {
			cur.BaseURL = *body.General.BaseURL
		}
		if body.General.LogLevel != nil {
			cur.LogLevel = *body.General.LogLevel
		}
		if body.General.CORSAllowedOrigins != nil {
			cur.CORSAllowedOrigins = *body.General.CORSAllowedOrigins
		}
		if err := h.svc.SetGeneral(ctx, cur); err != nil {
			h.logger.ErrorContext(ctx, "update settings", "key", "general", "err", err)
			respond.InternalError(w, r)
			return
		}
	}
	if body.Requests != nil {
		// Built and validated above, before anything was written.
		if err := h.svc.SetRequests(ctx, nextRequests); err != nil {
			h.logger.ErrorContext(ctx, "update settings", "key", "requests", "err", err)
			respond.InternalError(w, r)
			return
		}
	}
	if h.audit != nil {
		detail := map[string]any{}
		if body.TMDBAPIKey != nil {
			detail["tmdb_api_key"] = "changed"
		}
		if body.TVDBAPIKey != nil {
			detail["tvdb_api_key"] = "changed"
		}
		if body.OMDbAPIKey != nil {
			detail["omdb_api_key"] = "changed"
		}
		if body.FanartTVAPIKey != nil {
			detail["fanarttv_api_key"] = "changed"
		}
		if body.OMDbDailyLimit != nil {
			detail["omdb_daily_limit"] = *body.OMDbDailyLimit
		}
		if body.ArrAPIKey != nil {
			detail["arr_api_key"] = "changed"
		}
		if body.ArrPathMappings != nil {
			detail["arr_path_mappings"] = "changed"
		}
		if body.TranscodeEncoders != nil {
			detail["transcode_encoders"] = *body.TranscodeEncoders
		}
		if body.OpenSubtitles != nil {
			detail["opensubtitles"] = "changed"
		}
		if body.LastFM != nil {
			detail["lastfm"] = "changed"
		}
		if body.Trakt != nil {
			detail["trakt"] = "changed"
		}
		if body.OIDC != nil {
			detail["oidc"] = "changed"
		}
		if body.LDAP != nil {
			detail["ldap"] = "changed"
		}
		if body.SAML != nil {
			detail["saml"] = "changed"
		}
		if body.SMTP != nil {
			detail["smtp"] = "changed"
		}
		if body.OTel != nil {
			detail["otel"] = "changed"
		}
		if body.General != nil {
			detail["general"] = "changed"
		}
		if body.Requests != nil {
			// Record the resulting values, not just "changed": these decide
			// whether new accounts' requests bypass admin review.
			cur := h.svc.Requests(ctx)
			detail["requests"] = map[string]any{
				"default_auto_approve_movies": cur.DefaultAutoApproveMovies,
				"default_auto_approve_tv":     cur.DefaultAutoApproveTV,
				"quota_movies":                cur.QuotaMovies,
				"quota_tv":                    cur.QuotaTV,
				"quota_window_days":           cur.QuotaWindowDays,
			}
		}
		if len(forgotten) > 0 {
			detail["forget_unreadable"] = forgotten
		}
		// Always log, even if claims are somehow nil — the route is admin-gated,
		// so a missing actor here means an invariant break worth recording.
		var actor *uuid.UUID
		if claims := middleware.ClaimsFromContext(r.Context()); claims != nil {
			actor = &claims.UserID
		}
		h.audit.Log(r.Context(), actor, audit.ActionSettingsUpdate, "", detail, audit.ClientIP(r))
	}
	respond.NoContent(w)
}

// GetTranscodeConfig handles GET /api/v1/settings/transcode-config. Unset
// encoder tuning and output ceilings are filled with the effective running
// values so the page shows (and re-saves) what's active rather than blanks.
func (h *SettingsHandler) GetTranscodeConfig(w http.ResponseWriter, r *http.Request) {
	tc := h.svc.TranscodeConfigGet(r.Context())
	if tc.NVENCPreset == "" {
		tc.NVENCPreset = h.transcodeDefaults.NVENCPreset
	}
	if tc.NVENCTune == "" {
		tc.NVENCTune = h.transcodeDefaults.NVENCTune
	}
	if tc.NVENCRC == "" {
		tc.NVENCRC = h.transcodeDefaults.NVENCRC
	}
	if tc.MaxrateRatio <= 0 {
		tc.MaxrateRatio = h.transcodeDefaults.MaxrateRatio
	}
	if tc.MaxBitrateKbps == 0 {
		tc.MaxBitrateKbps = h.transcodeDefaults.MaxBitrateKbps
	}
	if tc.MaxWidth == 0 {
		tc.MaxWidth = h.transcodeDefaults.MaxWidth
	}
	if tc.MaxHeight == 0 {
		tc.MaxHeight = h.transcodeDefaults.MaxHeight
	}
	// ABR fields are pointer-typed (nil = "unset, use env default"); fill from
	// the env-effective defaults so the page never shows a false-y blank when
	// the env actually has it enabled.
	if tc.ABR == nil {
		tc.ABR = h.transcodeDefaults.ABR
	}
	if tc.ABRMaxHeight == nil {
		tc.ABRMaxHeight = h.transcodeDefaults.ABRMaxHeight
	}
	if tc.ABRAutoMaxHeight == nil {
		tc.ABRAutoMaxHeight = h.transcodeDefaults.ABRAutoMaxHeight
	}
	respond.Success(w, r, tc)
}

// validateEncoderTuning refuses NVENC preset / tune / rate-control and
// maxrate-ratio values ffmpeg wouldn't take. Empty / 0 means "unset".
func validateEncoderTuning(tc settings.TranscodeConfig) error {
	oneOf := func(field, v string, allowed ...string) error {
		if v == "" || slices.Contains(allowed, v) {
			return nil
		}
		return fmt.Errorf("%s must be one of %s", field, strings.Join(allowed, ", "))
	}
	if err := oneOf("nvenc_preset", tc.NVENCPreset, "p1", "p2", "p3", "p4", "p5", "p6", "p7"); err != nil {
		return err
	}
	if err := oneOf("nvenc_tune", tc.NVENCTune, "hq", "ll", "ull"); err != nil {
		return err
	}
	if err := oneOf("nvenc_rc", tc.NVENCRC, "vbr", "cbr", "constqp"); err != nil {
		return err
	}
	if tc.MaxrateRatio != 0 && (tc.MaxrateRatio < 1 || tc.MaxrateRatio > 5) {
		return errors.New("maxrate_ratio must be between 1 and 5 (0 = default)")
	}
	return nil
}

// UpdateTranscodeConfig handles PUT /api/v1/settings/transcode-config.
func (h *SettingsHandler) UpdateTranscodeConfig(w http.ResponseWriter, r *http.Request) {
	var body settings.TranscodeConfig
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		respond.BadRequest(w, r, "invalid request body")
		return
	}
	// Encoder tuning goes straight onto the ffmpeg command line, so only the
	// values the page offers are accepted (empty = keep the server default).
	if err := validateEncoderTuning(body); err != nil {
		respond.BadRequest(w, r, err.Error())
		return
	}
	// Internet streaming limit: 0 = unlimited; the extra home networks must
	// all parse, so a typo is refused rather than silently matching nothing.
	if body.RemoteMaxBitrateKbps < 0 {
		respond.BadRequest(w, r, "remote_max_bitrate_kbps must be 0 (unlimited) or positive")
		return
	}
	if _, err := ParseLocalNetworks(body.LocalNetworks); err != nil {
		var bad *badLocalNetworkError
		if errors.As(err, &bad) {
			respond.BadRequestT(w, r, "error.settings.localNetworkInvalid", i18n.Params{"entry": strconv.Quote(bad.entry)})
			return
		}
		respond.BadRequest(w, r, "local_networks: "+err.Error())
		return
	}
	nets := body.LocalNetworks[:0:0]
	for _, n := range body.LocalNetworks {
		if n = strings.TrimSpace(n); n != "" {
			nets = append(nets, n)
		}
	}
	body.LocalNetworks = nets
	ctx := r.Context()
	if err := h.svc.SetTranscodeConfig(ctx, body); err != nil {
		h.logger.ErrorContext(ctx, "update transcode config", "err", err)
		respond.InternalError(w, r)
		return
	}
	if h.audit != nil {
		claims := middleware.ClaimsFromContext(ctx)
		if claims != nil {
			h.audit.Log(ctx, &claims.UserID, audit.ActionSettingsUpdate, "", map[string]any{
				"transcode_config": "changed",
			}, audit.ClientIP(r))
		}
	}
	respond.NoContent(w)
}
