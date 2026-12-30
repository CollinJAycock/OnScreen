// Package settings manages application-wide server settings stored in the DB.
package settings

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/sync/singleflight"

	"github.com/onscreen/onscreen/internal/auth"
)

// ErrInvalidSetting is returned when a caller tries to persist a value that
// isn't in the allowed set (e.g. a bogus IntroDetectionMode).
var ErrInvalidSetting = errors.New("invalid setting value")

const keyTMDBAPIKey = "tmdb_api_key"
const keyTVDBAPIKey = "tvdb_api_key"
const keyOMDbAPIKey = "omdb_api_key"
const keyFanartTVAPIKey = "fanarttv_api_key"
const keyOMDbDailyLimit = "omdb_daily_limit"
const keyArrAPIKey = "arr_api_key"
const keyArrPathMappings = "arr_path_mappings"
const keyTranscodeEncoders = "transcode_encoders"
const keyWorkerFleet = "worker_fleet"
const keyTranscodeConfig = "transcode_config"
const keyIntroDetectionMode = "intro_detection_mode"
const keyOpenSubtitlesConfig = "opensubtitles_config"
const keySubtitleAutoDownload = "subtitle_auto_download"
const keyWebDownloadsEnabled = "web_downloads_enabled"
const keyMachineID = "machine_id"
const keyOIDCConfig = "oidc_config"
const keySAMLConfig = "saml_config"
const keyLDAPConfig = "ldap_config"
const keySMTPConfig = "smtp_config"
const keyOTelConfig = "otel_config"
const keyGeneralConfig = "general_config"
const keyStorageConfig = "storage_config"
const keySystemConfig = "system_config"
const keyTLSConfig = "tls_config"
const keyRequestsConfig = "requests_config"
const keyLastFMConfig = "lastfm_config"
const keyTraktConfig = "trakt_config"

// IntroDetectionMode controls whether the worker auto-detects intro and
// credits markers on each scan.
type IntroDetectionMode string

const (
	IntroDetectionOff    IntroDetectionMode = "off"
	IntroDetectionOnScan IntroDetectionMode = "on_scan"
	IntroDetectionManual IntroDetectionMode = "manual"
)

// Service reads and writes server settings to the server_settings table.
//
// When an Encryptor is wired via WithEncryptor, values for keys in the
// secretKeys allowlist are AES-256-GCM-encrypted at rest with the
// `encv1:` sentinel prefix. Reads transparently decrypt; reads of
// unencrypted (legacy) rows for allowlisted keys return the value
// as-is and log a one-shot warning so the operator can re-save the
// setting to migrate it to the encrypted form.
type Service struct {
	db     *pgxpool.Pool
	logger *slog.Logger
	enc    *auth.Encryptor // optional; nil disables at-rest encryption

	// Short-lived cache of the publicReadKeys (see cachedGet). gen counts
	// this process's writes, and its calls of Unreadable: an entry read under
	// an older gen is never served, so a setting saved here shows on the next
	// read.
	cacheMu sync.Mutex
	cache   map[string]cachedSetting
	gen     atomic.Uint64
	loads   singleflight.Group
}

// cachedSetting is one publicReadKeys value as last read from the table.
type cachedSetting struct {
	val string
	at  time.Time
	gen uint64
}

// publicReadKeys are the settings the anonymous, unthrottled status
// endpoints derive their answers from: /system/capabilities (OIDC, LDAP,
// OpenSubtitles, the TMDB key, web downloads) and the login page's
// /auth/{oidc,saml,ldap}/enabled, /email/enabled and
// /auth/forgot-password/enabled (SMTP). Each read was a primary-pool query
// plus an AES-GCM decrypt per request, so a client looping those endpoints
// kept the pool busy for everyone. get serves these keys from an
// in-process cache for readCacheTTL; a write through this Service shows
// at once, a write by another instance within readCacheTTL, or after
// Unreadable at once too.
var publicReadKeys = map[string]struct{}{
	keyOIDCConfig:          {},
	keySAMLConfig:          {},
	keyLDAPConfig:          {},
	keySMTPConfig:          {},
	keyOpenSubtitlesConfig: {},
	keyTMDBAPIKey:          {},
	keyWebDownloadsEnabled: {},
}

// readCacheTTL is how long a publicReadKeys value is reused.
const readCacheTTL = 2 * time.Second

// readCacheLoadTimeout bounds the one shared load behind a cache miss; it
// runs detached from the request that started it (see cachedGet).
const readCacheLoadTimeout = 5 * time.Second

// New creates a Service.
func New(db *pgxpool.Pool, logger *slog.Logger) *Service {
	return &Service{db: db, logger: logger}
}

// WithEncryptor enables at-rest encryption for the secret-bearing
// settings keys. Without it, values land in server_settings as
// plaintext (back-compat for installs predating this change). Returns
// the service for chaining.
func (s *Service) WithEncryptor(enc *auth.Encryptor) *Service {
	s.enc = enc
	return s
}

// encPrefix marks a value encrypted WITHOUT associated data. Legacy: read-only
// for rows written before the v2 envelope. See [encPrefixV2].
const encPrefix = "encv1:"

// encPrefixV2 marks a value encrypted with the settings KEY NAME as AES-GCM
// associated data. All new writes use this.
//
// v1 sealed with nil AAD, so a ciphertext was interchangeable between rows:
// because the read path decrypts anything carrying the sentinel "regardless of
// allowlist", pasting the ciphertext of a genuinely secret row (say
// tmdb_api_key) into a row whose plaintext is echoed back through an admin API
// turned the settings table into a decryption oracle. Binding the key name in
// means a moved ciphertext fails to authenticate instead of decrypting
// cleanly.
//
// v1 rows are still readable on the secretKeys rows — this is a format
// migration, not a break. A row upgrades to v2 the next time it is written,
// and `rotate-key` rewrites every row it touches as v2. A v1 value on any
// other key is ignored (see decodeStored): it can only be a pasted no-AAD
// ciphertext such as a TOTP secret.
const encPrefixV2 = "encv2:"

// secretKeys lists the settings keys whose stored values must be
// encrypted at rest. Keys not in this set stay as plaintext (paths,
// config blobs, encoder lists — operational data, not credentials).
var secretKeys = map[string]struct{}{
	keyTMDBAPIKey:          {},
	keyTVDBAPIKey:          {},
	keyOMDbAPIKey:          {},
	keyFanartTVAPIKey:      {},
	keyArrAPIKey:           {},
	keyOpenSubtitlesConfig: {}, // contains user/password
	keyOIDCConfig:          {}, // contains client_secret
	keySAMLConfig:          {}, // contains SP private key PEM
	keyLDAPConfig:          {}, // contains bind password
	keySMTPConfig:          {}, // contains password
	keyStorageConfig:       {}, // contains object-storage secret key
	keyTLSConfig:           {}, // contains the TLS private key PEM
	keyLastFMConfig:        {}, // contains the Last.fm shared secret
	keyTraktConfig:         {}, // contains the Trakt client secret
	keyLinkIdentity:        {}, // the private key linked servers know this one by
}

func (s *Service) isSecretKey(key string) bool {
	return IsSecretKey(key)
}

// IsSecretKey reports whether a server_settings key is on the encrypted-at-rest
// allow-list. Only these keys may hold a legacy encv1: (no associated data)
// value; cmd/rotate-key uses it to leave a v1 value on any other key alone.
func IsSecretKey(key string) bool {
	_, ok := secretKeys[key]
	return ok
}

// blankConfigs has the JSON of each secret-bearing config with nothing in it.
// Settings ▸ General sends all its sections with every save, so until v3.3 one of
// these was stored, sealed like a real one, for each that nobody had filled in.
var blankConfigs = func() map[string]string {
	out := map[string]string{}
	for key, cfg := range map[string]any{
		keyOpenSubtitlesConfig: OpenSubtitlesConfig{}, keyLastFMConfig: LastFMConfig{}, keyTraktConfig: TraktConfig{},
		keyOIDCConfig: OIDCConfig{}, keySAMLConfig: SAMLConfig{}, keyLDAPConfig: LDAPConfig{},
		keySMTPConfig: SMTPConfig{}, keyStorageConfig: StorageConfig{},
	} {
		b, err := json.Marshal(cfg)
		if err != nil {
			panic(err) // plain structs of strings, bools and numbers
		}
		out[key] = string(b)
	}
	return out
}()

// holdsBlank reports whether val, which can't be opened, is a config with nothing
// in it. Its length tells: anything entered makes the JSON longer.
func holdsBlank(key, val string) bool {
	blank, ok := blankConfigs[key]
	return ok && auth.PlaintextLen(strings.TrimPrefix(strings.TrimPrefix(val, encPrefixV2), encPrefix)) == len(blank)
}

// Unreadable names the settings whose stored value can't be opened, because it
// was sealed under another SECRET_KEY or is damaged: "tmdb_api_key", "oidc" and
// so on, as in GET /settings. To every other read they look like "not set", but
// with the old key, or after rotate-key, they are there again. So whoever writes
// has to ask here first, and leave them alone until an admin enters new ones.
// Configs with nothing in them aren't named.
//
// Nothing that is read from here on comes from the cache any more. Another server
// may just have stored it, and a page that is shown the value from before sends
// that back with its next save.
func (s *Service) Unreadable(ctx context.Context) ([]string, error) {
	s.gen.Add(1)
	keys := make([]string, 0, len(secretKeys))
	for key := range secretKeys {
		keys = append(keys, key)
	}
	rows, err := s.db.Query(ctx, `SELECT key, value FROM server_settings WHERE key = ANY($1)`, keys)
	if err != nil {
		return nil, fmt.Errorf("settings: read secrets: %w", err)
	}
	names := []string{}
	var key, val string
	_, err = pgx.ForEachRow(rows, []any{&key, &val}, func() error {
		if _, err := s.open(key, val); err != nil && !holdsBlank(key, val) {
			names = append(names, publicName(key))
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("settings: read secrets: %w", err)
	}
	slices.Sort(names)
	return names, nil
}

// ForgetUnreadable clears the named settings and returns the ones it cleared.
// One that can be read, or isn't stored, is left alone whatever the caller asks.
func (s *Service) ForgetUnreadable(ctx context.Context, names []string) ([]string, error) {
	lost, err := s.Unreadable(ctx)
	if err != nil {
		return nil, err
	}
	var gone []string
	for key := range secretKeys {
		if name := publicName(key); slices.Contains(names, name) && slices.Contains(lost, name) {
			if err := s.set(ctx, key, ""); err != nil {
				return gone, err
			}
			gone = append(gone, name)
		}
	}
	slices.Sort(gone)
	return gone, nil
}

// publicName is what the admin API calls a secret-bearing setting.
func publicName(key string) string { return strings.TrimSuffix(key, "_config") }

// hasEncSentinel reports whether a value carries an encrypted-value prefix.
func hasEncSentinel(v string) bool {
	return strings.HasPrefix(v, encPrefixV2) || strings.HasPrefix(v, encPrefix)
}

// TMDBAPIKey returns the stored TMDB API key, or "" if not set.
func (s *Service) TMDBAPIKey(ctx context.Context) string {
	return s.get(ctx, keyTMDBAPIKey)
}

// SetTMDBAPIKey persists the TMDB API key (empty string clears it).
func (s *Service) SetTMDBAPIKey(ctx context.Context, key string) error {
	return s.set(ctx, keyTMDBAPIKey, key)
}

// TVDBAPIKey returns the stored TheTVDB API key, or "" if not set.
func (s *Service) TVDBAPIKey(ctx context.Context) string {
	return s.get(ctx, keyTVDBAPIKey)
}

// SetTVDBAPIKey persists the TheTVDB API key (empty string clears it).
func (s *Service) SetTVDBAPIKey(ctx context.Context, key string) error {
	return s.set(ctx, keyTVDBAPIKey, key)
}

// OMDbAPIKey returns the stored OMDb API key (IMDb / Rotten Tomatoes /
// Metacritic scores), or "" if not set.
func (s *Service) OMDbAPIKey(ctx context.Context) string {
	return s.get(ctx, keyOMDbAPIKey)
}

// FanartTVAPIKey returns the stored fanart.tv API key (clear logos,
// banners, disc art), or "" if not set.
func (s *Service) FanartTVAPIKey(ctx context.Context) string {
	return s.get(ctx, keyFanartTVAPIKey)
}

// SetFanartTVAPIKey persists the fanart.tv API key (empty string clears it).
func (s *Service) SetFanartTVAPIKey(ctx context.Context, key string) error {
	return s.set(ctx, keyFanartTVAPIKey, key)
}

// SetOMDbAPIKey persists the OMDb API key (empty string clears it).
func (s *Service) SetOMDbAPIKey(ctx context.Context, key string) error {
	return s.set(ctx, keyOMDbAPIKey, key)
}

// DefaultOMDbDailyLimit is the free OMDb key's daily request limit.
const DefaultOMDbDailyLimit = 1000

// MaxOMDbDailyLimit bounds the setting (OMDb's largest paid tier allows
// 250,000 a day).
const MaxOMDbDailyLimit = 1_000_000

// OMDbDailyLimit returns how many OMDb lookups the key allows a day:
// DefaultOMDbDailyLimit unless an admin set it (a paid key allows more; a
// key shared with another app should get less).
func (s *Service) OMDbDailyLimit(ctx context.Context) int {
	n, err := strconv.Atoi(s.get(ctx, keyOMDbDailyLimit))
	if err != nil || n < 1 || n > MaxOMDbDailyLimit {
		return DefaultOMDbDailyLimit
	}
	return n
}

// SetOMDbDailyLimit persists the OMDb daily limit; out of range is
// ErrInvalidSetting.
func (s *Service) SetOMDbDailyLimit(ctx context.Context, n int) error {
	if n < 1 || n > MaxOMDbDailyLimit {
		return ErrInvalidSetting
	}
	return s.set(ctx, keyOMDbDailyLimit, strconv.Itoa(n))
}

// ArrAPIKey returns the stored API key for arr app notifications, or "" if not set.
func (s *Service) ArrAPIKey(ctx context.Context) string {
	return s.get(ctx, keyArrAPIKey)
}

// SetArrAPIKey persists the arr notification API key.
func (s *Service) SetArrAPIKey(ctx context.Context, key string) error {
	return s.set(ctx, keyArrAPIKey, key)
}

// ArrPathMappings returns path prefix mappings (remote → local) for arr webhooks.
// Returns an empty map if not configured.
func (s *Service) ArrPathMappings(ctx context.Context) map[string]string {
	raw := s.get(ctx, keyArrPathMappings)
	if raw == "" {
		return nil
	}
	var m map[string]string
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		s.logger.ErrorContext(ctx, "parse arr_path_mappings", "err", err)
		return nil
	}
	return m
}

// SetArrPathMappings persists the arr path prefix mappings as JSON.
func (s *Service) SetArrPathMappings(ctx context.Context, mappings map[string]string) error {
	b, err := json.Marshal(mappings)
	if err != nil {
		return err
	}
	return s.set(ctx, keyArrPathMappings, string(b))
}

// TranscodeEncoders returns the encoder override string (e.g. "nvenc,software"), or "" for auto-detect.
func (s *Service) TranscodeEncoders(ctx context.Context) string {
	return s.get(ctx, keyTranscodeEncoders)
}

// SetTranscodeEncoders persists the encoder override (empty string = auto-detect).
func (s *Service) SetTranscodeEncoders(ctx context.Context, value string) error {
	return s.set(ctx, keyTranscodeEncoders, value)
}

// WorkerFleetConfig is the admin-managed fleet of transcode workers.
type WorkerFleetConfig struct {
	EmbeddedEnabled bool               `json:"embedded_enabled"`
	EmbeddedEncoder string             `json:"embedded_encoder"`                // e.g. "h264_nvenc", "" = auto
	EmbeddedMax     int                `json:"embedded_max_sessions,omitempty"` // admin cap on embedded concurrent sessions, 0 = TRANSCODE_MAX_SESSIONS default
	Workers         []WorkerSlotConfig `json:"workers"`
}

// WorkerSlotConfig stores admin overrides for a discovered worker.
// Workers self-register via Valkey; the admin only assigns a name and encoder.
// Addr is the stable key (from the worker's WORKER_ADDR env var) and is
// auto-populated from discovery — the admin never types it.
type WorkerSlotConfig struct {
	Addr        string `json:"addr"`                   // stable key — from worker's WORKER_ADDR env
	Name        string `json:"name,omitempty"`         // admin-assigned friendly label
	Encoder     string `json:"encoder,omitempty"`      // admin encoder override, "" = auto-detect
	MaxSessions int    `json:"max_sessions,omitempty"` // admin override for max concurrent sessions, 0 = use worker default
}

// WorkerFleet returns the fleet configuration, or a default (embedded enabled, no remotes).
func (s *Service) WorkerFleet(ctx context.Context) WorkerFleetConfig {
	raw := s.get(ctx, keyWorkerFleet)
	if raw == "" {
		return WorkerFleetConfig{EmbeddedEnabled: true}
	}
	var cfg WorkerFleetConfig
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		s.logger.ErrorContext(ctx, "parse worker_fleet", "err", err)
		return WorkerFleetConfig{EmbeddedEnabled: true}
	}
	return cfg
}

// SetWorkerFleet persists the fleet configuration.
func (s *Service) SetWorkerFleet(ctx context.Context, cfg WorkerFleetConfig) error {
	b, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	return s.set(ctx, keyWorkerFleet, string(b))
}

// TranscodeConfig holds per-deployment encoder tuning knobs that are
// adjustable from the admin UI. Zero values mean "use server default".
type TranscodeConfig struct {
	NVENCPreset  string  `json:"nvenc_preset,omitempty"`  // p1–p7
	NVENCTune    string  `json:"nvenc_tune,omitempty"`    // hq, ll, ull
	NVENCRC      string  `json:"nvenc_rc,omitempty"`      // vbr, cbr, constqp
	MaxrateRatio float64 `json:"maxrate_ratio,omitempty"` // e.g. 1.5
	// Global output ceilings, formerly env-only (TRANSCODE_MAX_BITRATE_KBPS,
	// TRANSCODE_MAX_WIDTH, TRANSCODE_MAX_HEIGHT). 0 = use the server default.
	MaxBitrateKbps int `json:"max_bitrate_kbps,omitempty"`
	MaxWidth       int `json:"max_width,omitempty"`
	MaxHeight      int `json:"max_height,omitempty"`
	// Adaptive-bitrate ladder (env TRANSCODE_ABR / TRANSCODE_ABR_MAX_HEIGHT /
	// TRANSCODE_ABR_AUTO_MAX_HEIGHT). Pointer-typed so unset means "use env";
	// a stored value wins. Lives here (not SystemConfig) so the UI lives on
	// Settings ▸ Transcode where the rest of the transcoder tuning is.
	ABR              *bool `json:"abr,omitempty"`
	ABRMaxHeight     *int  `json:"abr_max_height,omitempty"`
	ABRAutoMaxHeight *int  `json:"abr_auto_max_height,omitempty"`
	// Internet streaming limit: the bitrate ceiling (kbps) for streams to
	// clients OUTSIDE the home network. 0 = unlimited. A remote client whose
	// source exceeds it is transcoded down instead of direct-played. Read live
	// at each play decision / transcode start — no restart needed.
	RemoteMaxBitrateKbps int `json:"remote_max_bitrate_kbps,omitempty"`
	// LocalNetworks lists extra CIDRs (or bare IPs) to treat as the home
	// network on top of the built-in set — loopback, RFC 1918 / unique-local,
	// link-local, 100.64.0.0/10 (Tailscale / CGNAT) and this host's own IPv6
	// prefixes. For a VPN or office subnet with public addresses.
	LocalNetworks []string `json:"local_networks,omitempty"`
}

// TranscodeConfigGet returns the transcode encoder tuning config.
// Returns zero-value TranscodeConfig if not stored (all defaults).
func (s *Service) TranscodeConfigGet(ctx context.Context) TranscodeConfig {
	raw := s.get(ctx, keyTranscodeConfig)
	if raw == "" {
		return TranscodeConfig{}
	}
	var cfg TranscodeConfig
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		s.logger.ErrorContext(ctx, "parse transcode_config", "err", err)
		return TranscodeConfig{}
	}
	return cfg
}

// SetTranscodeConfig persists the transcode encoder tuning config.
func (s *Service) SetTranscodeConfig(ctx context.Context, cfg TranscodeConfig) error {
	b, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	return s.set(ctx, keyTranscodeConfig, string(b))
}

// IntroDetectionMode returns the current detection mode. Defaults to on_scan
// if nothing is persisted (matches the migration seed).
func (s *Service) IntroDetectionMode(ctx context.Context) IntroDetectionMode {
	v := s.get(ctx, keyIntroDetectionMode)
	switch IntroDetectionMode(v) {
	case IntroDetectionOff, IntroDetectionManual:
		return IntroDetectionMode(v)
	default:
		return IntroDetectionOnScan
	}
}

// SetIntroDetectionMode persists the detection mode. Invalid values are rejected.
func (s *Service) SetIntroDetectionMode(ctx context.Context, mode IntroDetectionMode) error {
	switch mode {
	case IntroDetectionOff, IntroDetectionOnScan, IntroDetectionManual:
		return s.set(ctx, keyIntroDetectionMode, string(mode))
	default:
		return ErrInvalidSetting
	}
}

// WebDownloadsEnabled reports whether the browser "Download" button on
// the watch page is enabled. Defaults to false: a media server's
// default posture is "stream only, no save-as", so an operator opting
// in to letting users pull raw bytes off the disk is an explicit
// decision rather than the out-of-the-box default.
//
// The handler-side gate (DownloadFile) reads this; the client-side
// gate is wired through the public capabilities endpoint so the
// "Download" button doesn't show in the UI when downloads are off.
func (s *Service) WebDownloadsEnabled(ctx context.Context) bool {
	return s.get(ctx, keyWebDownloadsEnabled) == "true"
}

// SetWebDownloadsEnabled persists the toggle. Stored as the literal
// string "true" / "false" so future config inspection via the raw
// settings table reads naturally — same convention as the other bool-
// shape settings already in use.
func (s *Service) SetWebDownloadsEnabled(ctx context.Context, enabled bool) error {
	v := "false"
	if enabled {
		v = "true"
	}
	return s.set(ctx, keyWebDownloadsEnabled, v)
}

// MachineID returns the persisted stable server identifier, or "" if none has
// been stored yet (first boot). Persisting it decouples the public machine_id
// from the master SECRET_KEY — the old derivation hashed the secret directly
// into a value exposed on the capabilities endpoint, UDP discovery, and
// webhooks, and re-derived it every boot so a key rotation silently changed the
// server's identity. See cmd/server resolveMachineID.
func (s *Service) MachineID(ctx context.Context) string {
	return s.get(ctx, keyMachineID)
}

// SetMachineID persists the stable server identifier (written once at first
// boot by resolveMachineID).
func (s *Service) SetMachineID(ctx context.Context, id string) error {
	return s.set(ctx, keyMachineID, id)
}

// RequestsConfig holds the media-request defaults an admin sets for NEW full
// accounts (local register, invite accept, OIDC/SAML/LDAP provisioning): the
// auto_approve_movies / auto_approve_tv values the users row is created with.
// Read once at account creation and copied into the row, so changing a default
// never touches existing users. Managed household profiles ignore it and
// always start with both off. The zero value (both false) is the default — a
// fresh install sends every request to the admin queue.
//
// The quota fields are different: they are live server-wide defaults, read at
// every request, for any user whose own users.request_quota_movies / _tv is
// NULL. QuotaMovies / QuotaTV are requests allowed per QuotaWindowDays-day
// rolling window (0 = unlimited, the default); a request past the limit is
// still created but always waits for an admin. Admins are exempt.
type RequestsConfig struct {
	DefaultAutoApproveMovies bool `json:"default_auto_approve_movies"`
	DefaultAutoApproveTV     bool `json:"default_auto_approve_tv"`
	QuotaMovies              int  `json:"quota_movies"`
	QuotaTV                  int  `json:"quota_tv"`
	QuotaWindowDays          int  `json:"quota_window_days"`
}

// Request quota bounds (Settings ▸ Requests and the per-user overrides).
const (
	DefaultQuotaWindowDays = 7
	MinQuotaWindowDays     = 1
	MaxQuotaWindowDays     = 90
	// MaxRequestQuota caps a per-window limit; anything larger is
	// indistinguishable from unlimited (0) in practice.
	MaxRequestQuota = 1000
)

// ErrInvalidRequestsConfig is returned by Validate for out-of-range values.
var ErrInvalidRequestsConfig = errors.New("settings: invalid requests config")

// Validate checks the quota fields' ranges: quotas 0..MaxRequestQuota, window
// MinQuotaWindowDays..MaxQuotaWindowDays days.
func (c RequestsConfig) Validate() error {
	if c.QuotaMovies < 0 || c.QuotaMovies > MaxRequestQuota {
		return fmt.Errorf("%w: quota_movies must be between 0 and %d", ErrInvalidRequestsConfig, MaxRequestQuota)
	}
	if c.QuotaTV < 0 || c.QuotaTV > MaxRequestQuota {
		return fmt.Errorf("%w: quota_tv must be between 0 and %d", ErrInvalidRequestsConfig, MaxRequestQuota)
	}
	if c.QuotaWindowDays < MinQuotaWindowDays || c.QuotaWindowDays > MaxQuotaWindowDays {
		return fmt.Errorf("%w: quota_window_days must be between %d and %d", ErrInvalidRequestsConfig, MinQuotaWindowDays, MaxQuotaWindowDays)
	}
	return nil
}

// Requests returns the stored request defaults, or the defaults (auto-approve
// off, quotas unlimited, 7-day window) if nothing is persisted. A config saved
// before the quota fields existed reads back with the 7-day window.
func (s *Service) Requests(ctx context.Context) RequestsConfig {
	raw := s.get(ctx, keyRequestsConfig)
	if raw == "" {
		return RequestsConfig{QuotaWindowDays: DefaultQuotaWindowDays}
	}
	var cfg RequestsConfig
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		s.logger.ErrorContext(ctx, "parse requests_config", "err", err)
		return RequestsConfig{QuotaWindowDays: DefaultQuotaWindowDays}
	}
	if cfg.QuotaWindowDays <= 0 {
		cfg.QuotaWindowDays = DefaultQuotaWindowDays
	}
	return cfg
}

// SetRequests persists the request defaults as JSON.
func (s *Service) SetRequests(ctx context.Context, cfg RequestsConfig) error {
	b, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	return s.set(ctx, keyRequestsConfig, string(b))
}

// OpenSubtitlesConfig stores credentials and defaults for the OpenSubtitles
// integration. APIKey is required; Username/Password are optional but bump the
// per-day download quota. Languages is a comma-separated ISO-639-1 list used
// as the default when callers don't override it.
type OpenSubtitlesConfig struct {
	APIKey    string `json:"api_key"`
	Username  string `json:"username,omitempty"`
	Password  string `json:"password,omitempty"`
	Languages string `json:"languages,omitempty"` // e.g. "en,es"
	Enabled   bool   `json:"enabled"`
}

// OpenSubtitles returns the stored OpenSubtitles configuration. Returns the
// zero value if nothing is persisted yet.
func (s *Service) OpenSubtitles(ctx context.Context) OpenSubtitlesConfig {
	raw := s.get(ctx, keyOpenSubtitlesConfig)
	if raw == "" {
		return OpenSubtitlesConfig{}
	}
	var cfg OpenSubtitlesConfig
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		s.logger.ErrorContext(ctx, "parse opensubtitles_config", "err", err)
		return OpenSubtitlesConfig{}
	}
	return cfg
}

// SetOpenSubtitles persists the OpenSubtitles configuration as JSON.
func (s *Service) SetOpenSubtitles(ctx context.Context, cfg OpenSubtitlesConfig) error {
	b, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	return s.set(ctx, keyOpenSubtitlesConfig, string(b))
}

// SubtitleAutoDownloadConfig is the server-wide automatic subtitle download
// setting (the subtitle_auto_download task). Off by default. Languages is a
// comma-separated ISO-639-1 list ("en,es"); a download only ever happens for
// a language the file has no subtitle in yet. PreferHashMatch ranks a
// subtitle timed for the exact file (OpenSubtitles moviehash) first.
// HearingImpaired is "prefer", "avoid" or "any". Libraries can override
// Enabled and Languages (library_subtitle_auto_download, migration 00050).
type SubtitleAutoDownloadConfig struct {
	Enabled         bool   `json:"enabled"`
	Languages       string `json:"languages"`
	PreferHashMatch bool   `json:"prefer_hash_match"`
	HearingImpaired string `json:"hearing_impaired"`
}

// SubtitleAutoDownload returns the automatic download setting, defaulting to
// off, English, hash matches preferred and the hearing-impaired flag ignored.
func (s *Service) SubtitleAutoDownload(ctx context.Context) SubtitleAutoDownloadConfig {
	cfg := SubtitleAutoDownloadConfig{Languages: "en", PreferHashMatch: true, HearingImpaired: "any"}
	s.getJSON(ctx, keySubtitleAutoDownload, &cfg)
	switch cfg.HearingImpaired {
	case "prefer", "avoid", "any":
	default:
		cfg.HearingImpaired = "any"
	}
	return cfg
}

// SetSubtitleAutoDownload persists the automatic download setting. An
// unknown HearingImpaired value is ErrInvalidSetting.
func (s *Service) SetSubtitleAutoDownload(ctx context.Context, cfg SubtitleAutoDownloadConfig) error {
	switch cfg.HearingImpaired {
	case "prefer", "avoid", "any":
	default:
		return ErrInvalidSetting
	}
	return s.setJSON(ctx, keySubtitleAutoDownload, cfg)
}

// LastFMConfig is the operator's Last.fm API account, which users' Last.fm
// scrobbling runs under. Both values come from last.fm/api/account/create.
// Swapping the account invalidates every user's existing link: Last.fm
// sessions belong to the API key that created them.
type LastFMConfig struct {
	APIKey       string `json:"api_key"`
	SharedSecret string `json:"shared_secret"`
}

// LastFM returns the stored Last.fm API account, or the zero value.
func (s *Service) LastFM(ctx context.Context) LastFMConfig {
	var cfg LastFMConfig
	s.getJSON(ctx, keyLastFMConfig, &cfg)
	return cfg
}

// SetLastFM persists the Last.fm API account as JSON.
func (s *Service) SetLastFM(ctx context.Context, cfg LastFMConfig) error {
	return s.setJSON(ctx, keyLastFMConfig, cfg)
}

// TraktConfig is the operator's Trakt API application, which users' Trakt
// scrobbling runs under (trakt.tv/oauth/applications). As with Last.fm,
// swapping the application invalidates every user's link.
type TraktConfig struct {
	ClientID     string `json:"client_id"`
	ClientSecret string `json:"client_secret"`
}

// Trakt returns the stored Trakt application, or the zero value.
func (s *Service) Trakt(ctx context.Context) TraktConfig {
	var cfg TraktConfig
	s.getJSON(ctx, keyTraktConfig, &cfg)
	return cfg
}

// SetTrakt persists the Trakt application as JSON.
func (s *Service) SetTrakt(ctx context.Context, cfg TraktConfig) error {
	return s.setJSON(ctx, keyTraktConfig, cfg)
}

// getJSON decodes a JSON-valued setting into out, leaving it untouched when
// the setting is absent or unreadable (logged).
func (s *Service) getJSON(ctx context.Context, key string, out any) {
	raw := s.get(ctx, key)
	if raw == "" {
		return
	}
	if err := json.Unmarshal([]byte(raw), out); err != nil {
		s.logger.ErrorContext(ctx, "parse setting", "key", key, "err", err)
	}
}

func (s *Service) setJSON(ctx context.Context, key string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return s.set(ctx, key, string(b))
}

// OIDCConfig holds the configuration for a single generic OIDC identity
// provider (Authentik, Keycloak, Auth0, Google Workspace, etc.).
//
// IssuerURL is the discovery base URL — the handler appends
// /.well-known/openid-configuration to find the auth/token/jwks endpoints.
//
// AdminGroup is matched against the configured GroupsClaim from the ID token;
// users present in that group are auto-promoted to admin on each login. Empty
// disables admin sync (only the first-ever user becomes admin, as elsewhere).
type OIDCConfig struct {
	Enabled       bool   `json:"enabled"`
	DisplayName   string `json:"display_name,omitempty"` // shown on the "Sign in with X" button
	IssuerURL     string `json:"issuer_url"`
	ClientID      string `json:"client_id"`
	ClientSecret  string `json:"client_secret,omitempty"`
	Scopes        string `json:"scopes,omitempty"`         // space-separated; default "openid profile email"
	UsernameClaim string `json:"username_claim,omitempty"` // default "preferred_username", falls back to email-prefix
	GroupsClaim   string `json:"groups_claim,omitempty"`   // default "groups"
	AdminGroup    string `json:"admin_group,omitempty"`
}

// OIDC returns the stored OIDC config or the zero value if not persisted.
func (s *Service) OIDC(ctx context.Context) OIDCConfig {
	raw := s.get(ctx, keyOIDCConfig)
	if raw == "" {
		return OIDCConfig{}
	}
	var cfg OIDCConfig
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		s.logger.ErrorContext(ctx, "parse oidc_config", "err", err)
		return OIDCConfig{}
	}
	return cfg
}

// SetOIDC persists the OIDC config as JSON.
func (s *Service) SetOIDC(ctx context.Context, cfg OIDCConfig) error {
	b, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	return s.set(ctx, keyOIDCConfig, string(b))
}

// SAMLConfig holds the configuration for SAML 2.0 SP-initiated SSO.
//
// IdPMetadataURL points at the IdP's published metadata XML (Okta,
// Azure AD, Auth0, OneLogin, ADFS all expose one). The metadata
// carries the IdP's signing cert + SSO endpoint URL — refreshed on
// each login attempt so a cert rotation upstream doesn't require
// an OnScreen restart.
//
// SP cert + key sign the SAMLRequest we send to the IdP and decrypt
// any encrypted assertions in the SAMLResponse. Auto-generated on
// first enable (RSA 2048 + self-signed); the metadata our SP
// publishes at /api/v1/auth/saml/metadata exposes the public cert
// so the IdP admin can register us.
//
// EmailAttribute / UsernameAttribute / GroupsAttribute name the
// SAML AttributeStatement keys carrying the user's identity. Most
// IdPs default to URN names like
// "http://schemas.xmlsoap.org/ws/2005/05/identity/claims/emailaddress"
// — leaving these empty falls back to the SAML Subject NameID for
// email and the email-prefix for username.
type SAMLConfig struct {
	Enabled           bool   `json:"enabled"`
	DisplayName       string `json:"display_name,omitempty"` // shown on the "Sign in with X" button
	IdPMetadataURL    string `json:"idp_metadata_url"`
	EntityID          string `json:"entity_id,omitempty"` // SP entity ID; defaults to baseURL+/api/v1/auth/saml/metadata
	SPCertificatePEM  string `json:"sp_certificate_pem,omitempty"`
	SPPrivateKeyPEM   string `json:"sp_private_key_pem,omitempty"`
	EmailAttribute    string `json:"email_attribute,omitempty"`
	UsernameAttribute string `json:"username_attribute,omitempty"`
	GroupsAttribute   string `json:"groups_attribute,omitempty"`
	AdminGroup        string `json:"admin_group,omitempty"`
}

// SAML returns the stored SAML config or the zero value if not persisted.
func (s *Service) SAML(ctx context.Context) SAMLConfig {
	raw := s.get(ctx, keySAMLConfig)
	if raw == "" {
		return SAMLConfig{}
	}
	var cfg SAMLConfig
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		s.logger.ErrorContext(ctx, "parse saml_config", "err", err)
		return SAMLConfig{}
	}
	return cfg
}

// SetSAML persists the SAML config as JSON.
func (s *Service) SetSAML(ctx context.Context, cfg SAMLConfig) error {
	b, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	return s.set(ctx, keySAMLConfig, string(b))
}

// LDAPConfig holds the configuration for an LDAP/Active Directory login flow.
//
// BindDN/BindPassword are the service-account credentials used to bind for
// the user search. UserSearchBase + UserFilter locate the user record; the
// "{username}" placeholder in UserFilter is replaced with the form value
// (LDAP-escaped). Once located, the handler bind-as-user with the supplied
// password to authenticate.
//
// AdminGroupDN: when set, users that are members of this group (group's
// "member" or "uniqueMember" attribute contains the user's DN) are
// auto-promoted to admin on each login.
type LDAPConfig struct {
	Enabled        bool   `json:"enabled"`
	DisplayName    string `json:"display_name,omitempty"` // e.g. "Company SSO"
	Host           string `json:"host"`                   // host:port, e.g. "ldap.example.com:636"
	StartTLS       bool   `json:"start_tls"`              // upgrade plain LDAP to TLS
	UseLDAPS       bool   `json:"use_ldaps"`              // use ldaps:// (implicit TLS)
	SkipTLSVerify  bool   `json:"skip_tls_verify"`        // dev/self-signed; do not enable in prod
	BindDN         string `json:"bind_dn"`
	BindPassword   string `json:"bind_password,omitempty"`
	UserSearchBase string `json:"user_search_base"` // e.g. "ou=people,dc=example,dc=com"
	UserFilter     string `json:"user_filter"`      // e.g. "(uid={username})" or "(sAMAccountName={username})"
	UsernameAttr   string `json:"username_attr,omitempty"`
	EmailAttr      string `json:"email_attr,omitempty"`
	AdminGroupDN   string `json:"admin_group_dn,omitempty"`
}

// LDAP returns the stored LDAP config or the zero value if not persisted.
func (s *Service) LDAP(ctx context.Context) LDAPConfig {
	raw := s.get(ctx, keyLDAPConfig)
	if raw == "" {
		return LDAPConfig{}
	}
	var cfg LDAPConfig
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		s.logger.ErrorContext(ctx, "parse ldap_config", "err", err)
		return LDAPConfig{}
	}
	return cfg
}

// SetLDAP persists the LDAP config as JSON.
func (s *Service) SetLDAP(ctx context.Context, cfg LDAPConfig) error {
	b, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	return s.set(ctx, keyLDAPConfig, string(b))
}

// SMTPConfig holds the SMTP credentials used to send password-reset and
// invite emails. Disabled or incomplete configs are treated as "email off"
// — the API exposes the disabled state to the UI so admins know which
// flows (password reset, invites) won't work yet.
type SMTPConfig struct {
	Enabled  bool   `json:"enabled"`
	Host     string `json:"host"`
	Port     int    `json:"port"`
	Username string `json:"username,omitempty"`
	Password string `json:"password,omitempty"`
	From     string `json:"from"` // e.g. "OnScreen <noreply@example.com>"
}

// SMTP returns the stored SMTP config or the zero value if not persisted.
func (s *Service) SMTP(ctx context.Context) SMTPConfig {
	raw := s.get(ctx, keySMTPConfig)
	if raw == "" {
		return SMTPConfig{}
	}
	var cfg SMTPConfig
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		s.logger.ErrorContext(ctx, "parse smtp_config", "err", err)
		return SMTPConfig{}
	}
	return cfg
}

// SetSMTP persists the SMTP config as JSON.
func (s *Service) SetSMTP(ctx context.Context, cfg SMTPConfig) error {
	b, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	return s.set(ctx, keySMTPConfig, string(b))
}

// OTelConfig holds the OpenTelemetry OTLP/gRPC tracing configuration.
// Tracing is wired at process startup, so changes here require a restart
// before they take effect — the API surface flags this in its restart_required
// hint.
//
// Endpoint must include a scheme (http:// or https://); TLS is enabled
// automatically for https. SampleRatio is in [0,1]; values outside that range
// are clamped at startup. DeploymentEnv is surfaced as the
// deployment.environment resource attribute on every span.
type OTelConfig struct {
	Enabled       bool    `json:"enabled"`
	Endpoint      string  `json:"endpoint"`
	SampleRatio   float64 `json:"sample_ratio"`
	DeploymentEnv string  `json:"deployment_env,omitempty"`
}

// OTel returns the stored OTel config or the zero value if not persisted.
func (s *Service) OTel(ctx context.Context) OTelConfig {
	raw := s.get(ctx, keyOTelConfig)
	if raw == "" {
		return OTelConfig{}
	}
	var cfg OTelConfig
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		s.logger.ErrorContext(ctx, "parse otel_config", "err", err)
		return OTelConfig{}
	}
	return cfg
}

// SetOTel persists the OTel config as JSON.
func (s *Service) SetOTel(ctx context.Context, cfg OTelConfig) error {
	b, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	return s.set(ctx, keyOTelConfig, string(b))
}

// StorageConfig selects where media bytes live (HA roadmap §3). When Enabled is
// false (the default) the server uses the local filesystem — byte-for-byte the
// behaviour before object storage existed. When Enabled with Backend "s3", the
// media store can offload reads to the bucket / CDN via signed URLs.
//
// The whole blob is encrypted at rest (keyStorageConfig is in secretKeys)
// because it carries SecretKey. The API masks SecretKey on read so the UI never
// receives it back in plaintext.
//
// Endpoint is the S3 host without scheme (e.g. "s3.us-west-2.amazonaws.com",
// "s3.us-west-002.backblazeb2.com", or a MinIO host); UseSSL picks http vs
// https. MediaRoot is the local path prefix stripped from a file's absolute
// FilePath to derive its object key, and PathPrefix is prepended inside the
// bucket — together they map FilePath → object key until content addressing
// lands. CDNBaseURL, when set, is the origin SignedURL builds against for this
// server's own readers (a transcode worker's source). A CDN URL carries no
// signature and no expiry, so clients are never sent there: they get presigned
// bucket URLs (mediastore.ClientURL) or bytes streamed through the server.
type StorageConfig struct {
	Enabled    bool   `json:"enabled"`
	Backend    string `json:"backend"` // "local" | "s3"
	Endpoint   string `json:"endpoint"`
	Region     string `json:"region,omitempty"`
	Bucket     string `json:"bucket"`
	AccessKey  string `json:"access_key,omitempty"`
	SecretKey  string `json:"secret_key,omitempty"`
	UseSSL     bool   `json:"use_ssl"`
	MediaRoot  string `json:"media_root,omitempty"`
	PathPrefix string `json:"path_prefix,omitempty"`
	CDNBaseURL string `json:"cdn_base_url,omitempty"`
	// PathMappings rewrites absolute path prefixes for the local backend (from →
	// to). Used at a multi-site active/passive secondary so a replicated DB's
	// primary-site FilePaths resolve against the standby's own mount. Ignored by
	// the s3 backend (which keys off MediaRoot instead).
	PathMappings map[string]string `json:"path_mappings,omitempty"`
}

// Storage returns the stored storage config or the zero value (local) if not
// persisted.
func (s *Service) Storage(ctx context.Context) StorageConfig {
	raw := s.get(ctx, keyStorageConfig)
	if raw == "" {
		return StorageConfig{}
	}
	var cfg StorageConfig
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		s.logger.ErrorContext(ctx, "parse storage_config", "err", err)
		return StorageConfig{}
	}
	return cfg
}

// SetStorage persists the storage config as JSON.
func (s *Service) SetStorage(ctx context.Context, cfg StorageConfig) error {
	// Local disk and TLS are how the form starts, not something entered.
	if !cfg.Enabled && len(cfg.PathMappings) == 0 && cfg.Endpoint+cfg.Region+cfg.Bucket+cfg.AccessKey+
		cfg.SecretKey+cfg.MediaRoot+cfg.PathPrefix+cfg.CDNBaseURL == "" {
		cfg = StorageConfig{}
	}
	b, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	return s.set(ctx, keyStorageConfig, string(b))
}

// SystemConfig groups cluster-wide server toggles that used to be env-only but
// are safe to manage from the admin UI: behaviour the whole deployment shares,
// read once at startup. Every field is a pointer so "unset" (nil) falls back to
// the corresponding env var / built-in default — existing env-configured installs
// keep working, and the UI overrides going forward. Restart-required, like the
// other startup-read settings.
//
// Deliberately NOT here (must stay env): anything node- or site-specific, because
// server_settings *replicates across sites* in multi-site DR — connection strings,
// SECRET_KEY, bind addresses, file paths, SITE_ID, and per-worker hardware toggles
// (TRANSCODE_QSV_DECODE). Scan concurrency moved here as restart-required; the
// SIGHUP path no longer mutates it (config.Reload), so the two don't fight.
// Transcode output caps + NVENC tuning live in TranscodeConfig (Settings ▸ Transcode).
type SystemConfig struct {
	ServerName       *string `json:"server_name,omitempty"`
	RetainMonths     *int    `json:"retain_months,omitempty"`
	TMDBRateLimit    *int    `json:"tmdb_rate_limit,omitempty"`
	PublicAssetCache *bool   `json:"public_asset_cache,omitempty"`
	StaticABREnabled *bool   `json:"static_abr_enabled,omitempty"`
	// Scanner policy, formerly env-only. MissingFileGraceMinutes is how long a
	// vanished file is remembered before a scan deletes it for good (env
	// MISSING_FILE_GRACE_PERIOD, expressed here in whole minutes). The two
	// concurrency knobs (env SCAN_FILE_CONCURRENCY / SCAN_LIBRARY_CONCURRENCY)
	// tune scan parallelism.
	MissingFileGraceMinutes *int `json:"missing_file_grace_minutes,omitempty"`
	ScanFileConcurrency     *int `json:"scan_file_concurrency,omitempty"`
	ScanLibraryConcurrency  *int `json:"scan_library_concurrency,omitempty"`
	// LAN discovery (env DISCOVERY_ENABLED / DISCOVERY_PORT). Cluster-wide policy
	// — whether the server advertises itself over UDP broadcast, and on which
	// port. Restart-required (the listener binds at startup).
	DiscoveryEnabled *bool `json:"discovery_enabled,omitempty"`
	DiscoveryPort    *int  `json:"discovery_port,omitempty"`
	// TimeZone is the household's IANA zone ("Europe/Berlin"): the clock the
	// parental watch limits run on (allowed hours, the daily reset). Unlike
	// the rest of this struct it applies live (ZoneSource), not at startup.
	// nil = the process zone (TZ env, else the host's /etc/localtime).
	TimeZone *string `json:"time_zone,omitempty"`
}

// System returns the stored system config or the zero value (all nil → use env).
func (s *Service) System(ctx context.Context) SystemConfig {
	raw := s.get(ctx, keySystemConfig)
	if raw == "" {
		return SystemConfig{}
	}
	var cfg SystemConfig
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		s.logger.ErrorContext(ctx, "parse system_config", "err", err)
		return SystemConfig{}
	}
	return cfg
}

// SetSystem persists the system config as JSON.
func (s *Service) SetSystem(ctx context.Context, cfg SystemConfig) error {
	b, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	return s.set(ctx, keySystemConfig, string(b))
}

// TLSConfig holds an admin-uploaded TLS certificate chain + private key (PEM).
// Stored encrypted at rest (the row is in secretKeys). When both are present and
// the env TLS_CERT_FILE/TLS_KEY_FILE are unset, the server serves HTTPS from
// these instead of from files — UI-managed HTTPS without a reverse proxy.
// Cluster-wide (server_settings): the common case is one wildcard/single-host
// cert; per-host certs still need a reverse proxy or the env file path.
type TLSConfig struct {
	CertPEM string `json:"cert_pem,omitempty"` // full chain, PEM
	KeyPEM  string `json:"key_pem,omitempty"`  // private key, PEM
}

// NodeSettings is per-node configuration (see migration 00005) — node/site-
// specific values that must NOT be shared fleet-wide via the replicated
// server_settings. Every field is a pointer: nil falls back to the env var /
// built-in default, so a node with no row behaves exactly as before.
type NodeSettings struct {
	ListenAddr            *string `json:"listen_addr,omitempty"`
	MetricsAddr           *string `json:"metrics_addr,omitempty"`
	WorkerHealthAddr      *string `json:"worker_health_addr,omitempty"`
	CachePath             *string `json:"cache_path,omitempty"`
	StaticABRRoot         *string `json:"static_abr_root,omitempty"`
	SiteID                *string `json:"site_id,omitempty"`
	TranscodeQSVDecode    *bool   `json:"transcode_qsv_decode,omitempty"`
	DisableEmbeddedWorker *bool   `json:"disable_embedded_worker,omitempty"`
}

// NodeSummary lists which nodes have stored config (for the admin node picker).
type NodeSummary struct {
	NodeID    string    `json:"node_id"`
	UpdatedAt time.Time `json:"updated_at"`
}

// NodeSettingsGet returns the stored per-node config for nodeID, or the zero
// value. A missing row or a missing table (pre-migration) is the legitimate
// "nothing configured" case and yields defaults rather than an error.
func (s *Service) NodeSettingsGet(ctx context.Context, nodeID string) NodeSettings {
	var raw string
	err := s.db.QueryRow(ctx,
		`SELECT config FROM node_settings WHERE node_id = $1`, nodeID,
	).Scan(&raw)
	if err != nil {
		if !errors.Is(err, pgx.ErrNoRows) && !isUndefinedTable(err) {
			s.logger.ErrorContext(ctx, "node settings get", "node_id", nodeID, "err", err)
		}
		return NodeSettings{}
	}
	if raw == "" {
		return NodeSettings{}
	}
	var ns NodeSettings
	if err := json.Unmarshal([]byte(raw), &ns); err != nil {
		s.logger.ErrorContext(ctx, "parse node_settings", "node_id", nodeID, "err", err)
		return NodeSettings{}
	}
	return ns
}

// SetNodeSettings upserts the per-node config for nodeID.
func (s *Service) SetNodeSettings(ctx context.Context, nodeID string, ns NodeSettings) error {
	b, err := json.Marshal(ns)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(ctx,
		`INSERT INTO node_settings (node_id, config, updated_at) VALUES ($1, $2, now())
		 ON CONFLICT (node_id) DO UPDATE SET config = EXCLUDED.config, updated_at = now()`,
		nodeID, string(b))
	return err
}

// DeleteNodeSettings removes a node's stored config row. The node reverts to its
// env/built-in defaults on its next restart. No-op if the row doesn't exist.
func (s *Service) DeleteNodeSettings(ctx context.Context, nodeID string) error {
	_, err := s.db.Exec(ctx, `DELETE FROM node_settings WHERE node_id = $1`, nodeID)
	if err != nil && isUndefinedTable(err) {
		return nil
	}
	return err
}

// ListNodes returns every node_settings row, newest-configured first. A missing
// table (pre-migration) returns an empty list, not an error.
func (s *Service) ListNodes(ctx context.Context) ([]NodeSummary, error) {
	rows, err := s.db.Query(ctx,
		`SELECT node_id, updated_at FROM node_settings ORDER BY node_id`)
	if err != nil {
		if isUndefinedTable(err) {
			return nil, nil
		}
		return nil, err
	}
	defer rows.Close()
	var out []NodeSummary
	for rows.Next() {
		var n NodeSummary
		if err := rows.Scan(&n.NodeID, &n.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// isUndefinedTable reports whether err is Postgres 42P01 (relation does not
// exist) — i.e. the migration hasn't been applied yet.
func isUndefinedTable(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "42P01"
}

// TLS returns the stored TLS config or the zero value (no UI-managed cert).
func (s *Service) TLS(ctx context.Context) TLSConfig {
	raw := s.get(ctx, keyTLSConfig)
	if raw == "" {
		return TLSConfig{}
	}
	var cfg TLSConfig
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		s.logger.ErrorContext(ctx, "parse tls_config", "err", err)
		return TLSConfig{}
	}
	return cfg
}

// TLSStored reports whether a UI-managed TLS certificate row EXISTS, without
// attempting to decrypt or parse it.
//
// [TLS] collapses "nothing configured" and "configured but unreadable" into
// the same zero value, which made a decrypt failure (typically a SECRET_KEY
// rotated without running cmd/rotate-key) indistinguishable from "no cert" —
// so the server quietly bound plain HTTP, issuing auth cookies without Secure
// and sending no HSTS, on a deployment the admin had explicitly configured for
// HTTPS. Callers use this to tell the two apart and say so loudly.
func (s *Service) TLSStored(ctx context.Context) bool {
	var val string
	err := s.db.QueryRow(ctx,
		`SELECT value FROM server_settings WHERE key = $1`, keyTLSConfig,
	).Scan(&val)
	return err == nil && val != ""
}

// SetTLS persists the TLS config (encrypted at rest). An empty cfg clears it.
func (s *Service) SetTLS(ctx context.Context, cfg TLSConfig) error {
	if cfg.CertPEM == "" && cfg.KeyPEM == "" {
		return s.set(ctx, keyTLSConfig, "")
	}
	b, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	return s.set(ctx, keyTLSConfig, string(b))
}

// GeneralConfig groups the general server settings that used to live in
// optional environment variables. All three fields are read-once at startup
// (the API surface flags this as restart-required), with the exception of
// BaseURL which is consumed per-request and could be made dynamic later
// without a schema change.
//
// BaseURL is the public URL of the server (used in OAuth/OIDC redirects,
// password-reset emails, and capability discovery). Empty falls back to the
// process-computed default of "http://localhost" + LISTEN_ADDR at startup.
//
// LogLevel maps to slog: debug | info | warn | error. Empty defaults to info.
//
// CORSAllowedOrigins is a list of origins permitted for cross-origin XHR.
// Use ["*"] to allow any origin — safe because the API authenticates via
// Authorization: Bearer headers, not cookies. Empty allows no further
// origins; the first-party TV and desktop apps' webview origins are always
// allowed (see middleware.CORS). The server reads the list once at startup.
type GeneralConfig struct {
	BaseURL            string   `json:"base_url,omitempty"`
	LogLevel           string   `json:"log_level,omitempty"`
	CORSAllowedOrigins []string `json:"cors_allowed_origins,omitempty"`
}

// General returns the stored general server config or the zero value.
func (s *Service) General(ctx context.Context) GeneralConfig {
	raw := s.get(ctx, keyGeneralConfig)
	if raw == "" {
		return GeneralConfig{}
	}
	var cfg GeneralConfig
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		s.logger.ErrorContext(ctx, "parse general_config", "err", err)
		return GeneralConfig{}
	}
	return cfg
}

// SetGeneral persists the general server config as JSON.
func (s *Service) SetGeneral(ctx context.Context, cfg GeneralConfig) error {
	b, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	return s.set(ctx, keyGeneralConfig, string(b))
}

func (s *Service) get(ctx context.Context, key string) string {
	if _, ok := publicReadKeys[key]; ok {
		return s.cachedGet(ctx, key)
	}
	val, _ := s.load(ctx, key)
	return val
}

// cachedGet serves a publicReadKeys value from the in-process cache while
// it is younger than readCacheTTL and no write has happened here since it
// was read. Concurrent misses for a key share one load, which runs detached
// from the request that started it (so the others don't fail with it). A
// failed query is not cached: the next read retries.
func (s *Service) cachedGet(ctx context.Context, key string) string {
	gen := s.gen.Load()
	s.cacheMu.Lock()
	e, ok := s.cache[key]
	s.cacheMu.Unlock()
	if ok && e.gen == gen && time.Since(e.at) < readCacheTTL {
		return e.val
	}
	v, _, _ := s.loads.Do(key+"\x00"+strconv.FormatUint(gen, 10), func() (any, error) {
		lctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), readCacheLoadTimeout)
		defer cancel()
		val, cacheable := s.load(lctx, key)
		if cacheable {
			s.cacheMu.Lock()
			if s.cache == nil {
				s.cache = map[string]cachedSetting{}
			}
			s.cache[key] = cachedSetting{val: val, at: time.Now(), gen: gen}
			s.cacheMu.Unlock()
		}
		return val, nil
	})
	val, _ := v.(string)
	return val
}

// load reads one setting from the table, decrypting it if needed. ok is
// false when the query itself failed (logged; "" returned), so the caller
// must not cache the answer.
func (s *Service) load(ctx context.Context, key string) (val string, ok bool) {
	err := s.db.QueryRow(ctx,
		`SELECT value FROM server_settings WHERE key = $1`, key,
	).Scan(&val)
	if err != nil {
		// pgx.ErrNoRows is the legitimate "key not set yet" case and
		// callers handle the empty return. Anything else (pool exhausted,
		// transient connection drop, query timeout) was previously
		// swallowed silently — the agent factory then cached `nil` for
		// hours of "secret unset" while the row was actually present.
		// Surface it so the same hang can't happen invisibly again.
		if !errors.Is(err, pgx.ErrNoRows) {
			s.logger.ErrorContext(ctx, "settings get: db query failed",
				"key", key, "err", err)
			return "", false
		}
		return "", true
	}
	return s.decodeStored(ctx, key, val), true
}

// decodeStored turns a stored server_settings value into what callers see.
//
// An encv2: value decrypts on any key: it authenticates the key name, so a
// ciphertext relocated from another row fails instead of decrypting, and a
// key later dropped from secretKeys doesn't strand its rows. A legacy encv1:
// value (no associated data) decrypts only on a key in secretKeys: v1
// ciphertexts are interchangeable with every other no-AAD value sealed under
// SECRET_KEY (TOTP secrets, webhook secrets, ListenBrainz tokens), so
// decrypting one in a plain setting whose value an admin API echoes back
// (transcode_encoders) made the table a decryption oracle. Decrypt failure
// (wrong key, corrupted ciphertext) returns "" + a logged error rather than
// handing the cipher back to the caller; [Service.Unreadable] tells it from a
// value that isn't there.
func (s *Service) decodeStored(ctx context.Context, key, val string) string {
	plain, err := s.open(key, val)
	if err != nil {
		if !holdsBlank(key, val) { // with that one, nothing is lost
			s.logger.ErrorContext(ctx, "settings get: decrypt failed", "key", key, "err", err)
		}
		return ""
	}
	// Legacy plaintext on a secret-bearing key: keep working, but flag
	// it so an operator who re-saves the setting migrates the row to
	// encrypted form.
	if s.isSecretKey(key) && val != "" && !hasEncSentinel(val) && s.enc != nil {
		s.logger.WarnContext(ctx, "settings get: legacy plaintext for secret key; re-save in admin UI to encrypt",
			"key", key)
	}
	return plain
}

// open decrypts a stored value; one without an encryption prefix is itself.
func (s *Service) open(key, val string) (string, error) {
	switch {
	case !hasEncSentinel(val):
		return val, nil
	case s.enc == nil:
		return "", errors.New("encrypted value but no encryptor wired")
	case strings.HasPrefix(val, encPrefixV2):
		// v2 authenticates the key name, so a ciphertext relocated from
		// another row fails here instead of decrypting.
		return s.enc.DecryptContext(strings.TrimPrefix(val, encPrefixV2), key)
	case !s.isSecretKey(key):
		return "", errors.New("legacy encrypted value on a key that is not secret-bearing; ignored")
	default:
		return s.enc.Decrypt(strings.TrimPrefix(val, encPrefix))
	}
}

func (s *Service) set(ctx context.Context, key, value string) error {
	stored, err := s.encodeForStore(ctx, key, value)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(ctx, `
		INSERT INTO server_settings (key, value, updated_at)
		VALUES ($1, $2, NOW())
		ON CONFLICT (key) DO UPDATE SET value = $2, updated_at = NOW()
	`, key, stored)
	// After the write, failed or not: a read cached before it (or racing
	// it) is never served again (cachedGet).
	s.gen.Add(1)
	if err != nil {
		s.logger.ErrorContext(ctx, "settings set", "key", key, "err", err)
	}
	return err
}

// encodeForStore returns the form of value stored for key. Secret-bearing keys
// are encrypted when an Encryptor is wired, binding the key name so the
// ciphertext only decrypts in the row it was written for; an empty value, or a
// config with nothing in it, is stored empty (lets the admin clear a secret
// without leaving a ciphertext blob). A plain key refuses a value carrying an encryption sentinel
// (ErrInvalidSetting): no real plain setting starts with one, and a pasted
// ciphertext must never sit where a read, rotate-key or a later move of the
// key onto secretKeys could decrypt it.
func (s *Service) encodeForStore(ctx context.Context, key, value string) (string, error) {
	if !s.isSecretKey(key) {
		if hasEncSentinel(value) {
			return "", fmt.Errorf("%w: %s must not start with an encrypted-value prefix", ErrInvalidSetting, key)
		}
		return value, nil
	}
	if value == "" || value == blankConfigs[key] {
		return "", nil
	}
	if s.enc == nil {
		return value, nil
	}
	ct, err := s.enc.EncryptContext(value, key)
	if err != nil {
		s.logger.ErrorContext(ctx, "settings set: encrypt failed",
			"key", key, "err", err)
		return "", err
	}
	return encPrefixV2 + ct, nil
}
