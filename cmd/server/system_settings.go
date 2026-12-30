package main

import (
	"context"
	"crypto/tls"
	"log/slog"
	"slices"
	"time"

	"github.com/onscreen/onscreen/internal/config"
	"github.com/onscreen/onscreen/internal/domain/settings"
	"github.com/onscreen/onscreen/internal/transcode"
)

// applySystemSettings overrides the env-derived config with any cluster-wide
// System settings configured in the admin UI. A nil field falls back to the env
// value already in cfg, so env-configured installs are unaffected and the UI
// takes precedence once an admin sets a value. Mutates cfg in place; call before
// any consumer reads it. Restart-required, matching the other startup-read
// settings.
func applySystemSettings(_ context.Context, cfg *config.Config, sys settings.SystemConfig, logger *slog.Logger) {
	changed := 0
	if sys.ServerName != nil {
		cfg.ServerName = *sys.ServerName
		changed++
	}
	if sys.RetainMonths != nil && *sys.RetainMonths > 0 {
		cfg.RetainMonths = *sys.RetainMonths
		changed++
	}
	if sys.TMDBRateLimit != nil && *sys.TMDBRateLimit > 0 {
		cfg.TMDBRateLimit = *sys.TMDBRateLimit
		changed++
	}
	if sys.PublicAssetCache != nil {
		cfg.PublicAssetCache = *sys.PublicAssetCache
		changed++
	}
	if sys.StaticABREnabled != nil {
		cfg.StaticABREnabled = *sys.StaticABREnabled
		changed++
	}
	if sys.MissingFileGraceMinutes != nil && *sys.MissingFileGraceMinutes > 0 {
		cfg.MissingFileGracePeriod = time.Duration(*sys.MissingFileGraceMinutes) * time.Minute
		changed++
	}
	if sys.ScanFileConcurrency != nil && *sys.ScanFileConcurrency > 0 {
		cfg.ScanFileConcurrency = *sys.ScanFileConcurrency
		changed++
	}
	if sys.ScanLibraryConcurrency != nil && *sys.ScanLibraryConcurrency > 0 {
		cfg.ScanLibraryConcurrency = *sys.ScanLibraryConcurrency
		changed++
	}
	if sys.DiscoveryEnabled != nil {
		cfg.DiscoveryEnabled = *sys.DiscoveryEnabled
		changed++
	}
	if sys.DiscoveryPort != nil && *sys.DiscoveryPort > 0 {
		cfg.DiscoveryPort = *sys.DiscoveryPort
		changed++
	}
	if changed > 0 {
		logger.Info("applied System settings over env config", "overrides", changed)
	}
}

// applyNodeSettings overrides node/site-specific config with this node's row in
// the node_settings table (Settings ▸ Nodes). Unlike applySystemSettings, these
// values are per-node — each node reads only its own row, so they're safe to
// edit without affecting the rest of a multi-site fleet. The per-node DB value
// wins over env; set IGNORE_NODE_DB_CONFIG=true on a node to skip this entirely
// (break-glass for a node locked out by a bad bind address). A nil field keeps
// the env value. Mutates cfg in place; call before any consumer reads it.
func applyNodeSettings(cfg *config.Config, ns settings.NodeSettings, logger *slog.Logger) {
	changed := 0
	if ns.ListenAddr != nil && *ns.ListenAddr != "" {
		cfg.ListenAddr = *ns.ListenAddr
		changed++
	}
	if ns.MetricsAddr != nil && *ns.MetricsAddr != "" {
		cfg.MetricsAddr = *ns.MetricsAddr
		changed++
	}
	if ns.WorkerHealthAddr != nil && *ns.WorkerHealthAddr != "" {
		cfg.WorkerHealthAddr = *ns.WorkerHealthAddr
		changed++
	}
	if ns.CachePath != nil && *ns.CachePath != "" {
		cfg.CachePath = *ns.CachePath
		changed++
	}
	if ns.StaticABRRoot != nil {
		cfg.StaticABRRoot = *ns.StaticABRRoot
		changed++
	}
	if ns.SiteID != nil {
		cfg.SiteID = *ns.SiteID
		changed++
	}
	if ns.TranscodeQSVDecode != nil {
		cfg.TranscodeQSVDecode = *ns.TranscodeQSVDecode
		changed++
	}
	if ns.DisableEmbeddedWorker != nil {
		cfg.DisableEmbeddedWorker = *ns.DisableEmbeddedWorker
		changed++
	}
	if changed > 0 {
		logger.Info("applied per-node settings over env config", "node_id", cfg.NodeID, "overrides", changed)
	}
}

// nodeEffective snapshots the per-node knobs from the merged config so the API
// can show running values as defaults where this node has no stored override.
func nodeEffective(cfg *config.Config) settings.NodeSettings {
	return settings.NodeSettings{
		ListenAddr:            strPtr(cfg.ListenAddr),
		MetricsAddr:           strPtr(cfg.MetricsAddr),
		WorkerHealthAddr:      strPtr(cfg.WorkerHealthAddr),
		CachePath:             strPtr(cfg.CachePath),
		StaticABRRoot:         strPtr(cfg.StaticABRRoot),
		SiteID:                strPtr(cfg.SiteID),
		TranscodeQSVDecode:    boolPtr(cfg.TranscodeQSVDecode),
		DisableEmbeddedWorker: boolPtr(cfg.DisableEmbeddedWorker),
	}
}

// applyTranscodeConfig overrides the env-derived transcoder knobs with any
// values set in Settings ▸ Transcode (stored in TranscodeConfig): encoder
// tuning and output ceilings (zero = "unset, keep env default") and the ABR
// ladder (pointer fields, nil = "unset"). The server reads cfg.TranscodeMax* /
// TranscodeABR* when starting a session and hands cfg.TranscodeNVENC* /
// TranscodeMaxrateRatio to the embedded worker and the download runner when
// it builds them, so merging here (before any of that) is all that's required.
// Remote workers keep their own TRANSCODE_NVENC_* / TRANSCODE_MAXRATE_RATIO.
func applyTranscodeConfig(cfg *config.Config, tc settings.TranscodeConfig, logger *slog.Logger) {
	changed := 0
	if tc.NVENCPreset != "" {
		cfg.TranscodeNVENCPreset = tc.NVENCPreset
		changed++
	}
	if tc.NVENCTune != "" {
		cfg.TranscodeNVENCTune = tc.NVENCTune
		changed++
	}
	if tc.NVENCRC != "" {
		cfg.TranscodeNVENCRC = tc.NVENCRC
		changed++
	}
	if tc.MaxrateRatio > 0 {
		cfg.TranscodeMaxrateRatio = tc.MaxrateRatio
		changed++
	}
	if tc.MaxBitrateKbps > 0 {
		cfg.TranscodeMaxBitrate = tc.MaxBitrateKbps
		changed++
	}
	if tc.MaxWidth > 0 {
		cfg.TranscodeMaxWidth = tc.MaxWidth
		changed++
	}
	if tc.MaxHeight > 0 {
		cfg.TranscodeMaxHeight = tc.MaxHeight
		changed++
	}
	if tc.ABR != nil {
		cfg.TranscodeABR = *tc.ABR
		changed++
	}
	if tc.ABRMaxHeight != nil {
		cfg.TranscodeABRMaxHeight = *tc.ABRMaxHeight
		changed++
	}
	if tc.ABRAutoMaxHeight != nil {
		cfg.TranscodeABRAutoMaxHeight = *tc.ABRAutoMaxHeight
		changed++
	}
	if changed > 0 {
		logger.Info("applied Transcode settings over env config", "overrides", changed)
	}
}

// systemEffective snapshots the cluster-wide System knobs from the (already
// merged) config, so the settings API can show the running values as defaults.
func systemEffective(cfg *config.Config) settings.SystemConfig {
	return settings.SystemConfig{
		ServerName:              strPtr(cfg.ServerName),
		RetainMonths:            intPtr(cfg.RetainMonths),
		TMDBRateLimit:           intPtr(cfg.TMDBRateLimit),
		PublicAssetCache:        boolPtr(cfg.PublicAssetCache),
		StaticABREnabled:        boolPtr(cfg.StaticABREnabled),
		MissingFileGraceMinutes: intPtr(int(cfg.MissingFileGracePeriod / time.Minute)),
		ScanFileConcurrency:     intPtr(cfg.ScanFileConcurrency),
		ScanLibraryConcurrency:  intPtr(cfg.ScanLibraryConcurrency),
		DiscoveryEnabled:        boolPtr(cfg.DiscoveryEnabled),
		DiscoveryPort:           intPtr(cfg.DiscoveryPort),
	}
}

// transcodeEffective snapshots the transcoder knobs the UI fills as defaults
// (encoder tuning, output ceilings, ABR ladder) from the merged config, so a
// blank stored row shows the running values rather than zeros / false.
func transcodeEffective(cfg *config.Config) settings.TranscodeConfig {
	return settings.TranscodeConfig{
		NVENCPreset:      cfg.TranscodeNVENCPreset,
		NVENCTune:        cfg.TranscodeNVENCTune,
		NVENCRC:          cfg.TranscodeNVENCRC,
		MaxrateRatio:     cfg.TranscodeMaxrateRatio,
		MaxBitrateKbps:   cfg.TranscodeMaxBitrate,
		MaxWidth:         cfg.TranscodeMaxWidth,
		MaxHeight:        cfg.TranscodeMaxHeight,
		ABR:              boolPtr(cfg.TranscodeABR),
		ABRMaxHeight:     intPtr(cfg.TranscodeABRMaxHeight),
		ABRAutoMaxHeight: intPtr(cfg.TranscodeABRAutoMaxHeight),
	}
}

// configuredEncoders resolves the encoders a node encodes with: the fleet's
// per-node override, else Settings ▸ Transcode's encoder list, else the
// TRANSCODE_ENCODERS env, else everything detected — and never an encoder
// that wasn't actually detected.
func configuredEncoders(fleetOverride, dbOverride, envOverride string, detected []transcode.Encoder) []transcode.Encoder {
	override := fleetOverride
	if override == "" {
		override = dbOverride
	}
	if override == "" {
		override = envOverride
	}
	encoders := detected
	if override != "" {
		encoders = transcode.ParseOverride(override)
	}
	return transcode.FilterAvailable(encoders, detected)
}

func strPtr(s string) *string { return &s }
func intPtr(i int) *int       { return &i }
func boolPtr(b bool) *bool    { return &b }

// loadDBTLSConfig builds an in-memory tls.Config from an admin-uploaded
// certificate (Settings ▸ Security) so the server can serve HTTPS without a
// cert file on disk. Returns nil — serve plain HTTP / use env files — when the
// env TLS file paths are set (they win), nothing is stored, or the stored pair
// fails to parse (logged, not fatal: a bad upload shouldn't take the server
// down, it falls back to HTTP).
func loadDBTLSConfig(ctx context.Context, svc *settings.Service, cfg *config.Config, logger *slog.Logger) *tls.Config {
	if cfg.TLSEnabled() {
		return nil // env TLS_CERT_FILE/TLS_KEY_FILE take precedence
	}
	tc := svc.TLS(ctx)
	if tc.CertPEM == "" || tc.KeyPEM == "" {
		// Distinguish "no cert configured" (normal) from "a cert IS configured
		// but we could not read it" (a silent security downgrade). Both used to
		// return nil identically, so an unreadable cert dropped the server to
		// plain HTTP with nothing in the log tying that to TLS.
		if svc.TLSStored(ctx) {
			logger.Error("a UI-managed TLS certificate is configured but could not be " +
				"read (decrypt or parse failed — most often SECRET_KEY was changed " +
				"without running cmd/rotate-key). SERVING PLAIN HTTP: auth cookies " +
				"will be issued without Secure and HSTS will not be sent. Re-upload " +
				"the certificate under Settings ▸ Security, or set TLS_CERT_FILE and " +
				"TLS_KEY_FILE.")
		}
		return nil
	}
	cert, err := tls.X509KeyPair([]byte(tc.CertPEM), []byte(tc.KeyPEM))
	if err != nil {
		logger.Error("stored TLS certificate invalid — falling back to plain HTTP", "err", err)
		return nil
	}
	logger.Info("UI-managed TLS certificate loaded — serving HTTPS")
	return apiTLSConfig(cert)
}

// unreadableSettings is the part of settings.Service that names what is stored but
// can't be opened with this SECRET_KEY.
type unreadableSettings interface {
	Unreadable(ctx context.Context) ([]string, error)
}

// logUnreadableSettings names these once, at the start: on the pages in Settings
// they look like "not set". An uploaded certificate isn't used while certificate
// files are set, and has no form there to remove it, so it isn't named then.
func logUnreadableSettings(ctx context.Context, svc unreadableSettings, certFiles bool, logger *slog.Logger) {
	lost, err := svc.Unreadable(ctx)
	if err != nil {
		logger.Warn("check stored settings", "err", err)
		return
	}
	if certFiles {
		lost = slices.DeleteFunc(lost, func(name string) bool { return name == "tls" })
	}
	if len(lost) > 0 {
		logger.Error("settings are stored that can't be read with this SECRET_KEY; they are kept, "+
			"see docs/key-rotation.md", "settings", lost)
	}
}

// tmdbKeyStore is what seedTMDBKey needs of settings.Service.
type tmdbKeyStore interface {
	unreadableSettings
	TMDBAPIKey(ctx context.Context) string
	SetTMDBAPIKey(ctx context.Context, key string) error
}

// seedTMDBKey stores the environment's TMDB key on the first run. A stored key
// stays, also one that can't be opened with this SECRET_KEY: the environment's
// is used in its place (agentFn), and replacing it would lose it for good.
func seedTMDBKey(ctx context.Context, svc tmdbKeyStore, envKey string) error {
	if envKey == "" || svc.TMDBAPIKey(ctx) != "" {
		return nil
	}
	unreadable, err := svc.Unreadable(ctx)
	if err != nil || slices.Contains(unreadable, "tmdb_api_key") {
		return err
	}
	return svc.SetTMDBAPIKey(ctx, envKey)
}

// apiTLSConfig is the TLS config the API listener serves with, for both an
// admin-uploaded certificate and TLS_CERT_FILE/TLS_KEY_FILE (ListenAndServeTLS
// loads the files into a clone of it).
//
// It deliberately leaves CurvePreferences at Go's default. Since Go 1.24 that
// default offers the hybrid post-quantum key exchange X25519MLKEM768 (Go 1.26
// adds SecP256r1MLKEM768 and SecP384r1MLKEM1024). A client that offers none of
// them falls back to a classical curve (P-384, P-521, X25519 or P-256; Go
// 1.26.12 put the P-384 and P-521 pair first), so nothing that connects today
// stops connecting. A classical-only CurvePreferences list, or a `godebug
// tlsmlkem=0` line in go.mod, would quietly turn post-quantum key exchange off
// for every client. TestAPITLSConfig_NegotiatesPostQuantumKeyExchange fails if
// either happens.
func apiTLSConfig(certs ...tls.Certificate) *tls.Config {
	return &tls.Config{Certificates: certs}
}
