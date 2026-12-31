// cmd/server is the OnScreen API server entrypoint.
// It wires all dependencies, starts the HTTP server, and handles graceful shutdown.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	httppprof "net/http/pprof"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	// Zone names resolve in images without system tzdata (System ▸ Time
	// zone, TZ, and the per-user zones of the stats pages).
	_ "time/tzdata"

	"golang.org/x/sync/errgroup"

	"github.com/onscreen/onscreen/internal/api"
	"github.com/onscreen/onscreen/internal/api/middleware"
	v1 "github.com/onscreen/onscreen/internal/api/v1"
	"github.com/onscreen/onscreen/internal/artwork"
	"github.com/onscreen/onscreen/internal/audit"
	"github.com/onscreen/onscreen/internal/auth"
	"github.com/onscreen/onscreen/internal/bulkedit"
	"github.com/onscreen/onscreen/internal/collections"
	"github.com/onscreen/onscreen/internal/config"
	"github.com/onscreen/onscreen/internal/db"
	"github.com/onscreen/onscreen/internal/db/gen"
	dbmigrations "github.com/onscreen/onscreen/internal/db/migrations"
	"github.com/onscreen/onscreen/internal/digest"
	"github.com/onscreen/onscreen/internal/discovery"
	"github.com/onscreen/onscreen/internal/domain/library"
	"github.com/onscreen/onscreen/internal/domain/media"
	"github.com/onscreen/onscreen/internal/domain/people"
	"github.com/onscreen/onscreen/internal/domain/ratings"
	"github.com/onscreen/onscreen/internal/domain/settings"
	"github.com/onscreen/onscreen/internal/domain/watchevent"
	"github.com/onscreen/onscreen/internal/domain/watchlimit"
	"github.com/onscreen/onscreen/internal/domain/watchstatus"
	"github.com/onscreen/onscreen/internal/downloads"
	"github.com/onscreen/onscreen/internal/email"
	"github.com/onscreen/onscreen/internal/externalratings"
	"github.com/onscreen/onscreen/internal/faces"
	"github.com/onscreen/onscreen/internal/franchise"
	"github.com/onscreen/onscreen/internal/intromarker"
	"github.com/onscreen/onscreen/internal/itemlabel"
	"github.com/onscreen/onscreen/internal/linkshare"
	"github.com/onscreen/onscreen/internal/livetv"
	"github.com/onscreen/onscreen/internal/loudness"
	"github.com/onscreen/onscreen/internal/lyrics"
	"github.com/onscreen/onscreen/internal/mediastore"
	"github.com/onscreen/onscreen/internal/metadata"
	"github.com/onscreen/onscreen/internal/metadata/anilist"
	"github.com/onscreen/onscreen/internal/metadata/animedb"
	"github.com/onscreen/onscreen/internal/metadata/audiodb"
	"github.com/onscreen/onscreen/internal/metadata/coverartarchive"
	"github.com/onscreen/onscreen/internal/metadata/fanarttv"
	"github.com/onscreen/onscreen/internal/metadata/tmdb"
	"github.com/onscreen/onscreen/internal/metadata/tvdb"
	"github.com/onscreen/onscreen/internal/notification"
	"github.com/onscreen/onscreen/internal/notifyagents"
	"github.com/onscreen/onscreen/internal/observability"
	"github.com/onscreen/onscreen/internal/photoimage"
	"github.com/onscreen/onscreen/internal/plugin"
	"github.com/onscreen/onscreen/internal/podcast"
	"github.com/onscreen/onscreen/internal/portmap"
	"github.com/onscreen/onscreen/internal/preencode"
	"github.com/onscreen/onscreen/internal/requests"
	"github.com/onscreen/onscreen/internal/safehttp"
	"github.com/onscreen/onscreen/internal/scanner"
	"github.com/onscreen/onscreen/internal/scheduler"
	"github.com/onscreen/onscreen/internal/scrobble"
	"github.com/onscreen/onscreen/internal/serverimport"
	"github.com/onscreen/onscreen/internal/staticabr"
	"github.com/onscreen/onscreen/internal/streaming"
	"github.com/onscreen/onscreen/internal/studios"
	"github.com/onscreen/onscreen/internal/subtitles"
	"github.com/onscreen/onscreen/internal/subtitles/ocr"
	"github.com/onscreen/onscreen/internal/transcode"
	"github.com/onscreen/onscreen/internal/trickplay"
	"github.com/onscreen/onscreen/internal/userstats"
	"github.com/onscreen/onscreen/internal/valkey"
	"github.com/onscreen/onscreen/internal/worker"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
)

// version and buildTime are injected by the Makefile via ldflags.
var (
	version   = "dev"
	buildTime = "unknown"
)

// defaultTMDBAPIKey / defaultOpenSubtitlesAPIKey are OnScreen's own registered
// application keys, injected at release-build time via ldflags
// (-X main.defaultTMDBAPIKey=...). They're the LAST fallback — an operator's
// own key (Settings, then env) always wins — so a fresh install gets working
// metadata + subtitle search without every operator registering and BYO-ing a
// personal key (which is what got one rate-limited/banned at app scale: TMDB
// and OpenSubtitles rate-limit per-IP for a registered application, so a shared
// application key spread across many self-hosters behaves, the Jellyfin model).
// Empty on an un-stamped build, in which case behaviour is unchanged
// (operator-key-or-nothing).
var (
	defaultTMDBAPIKey          = ""
	defaultOpenSubtitlesAPIKey = ""
)

func main() {
	// `server.exe migrate` applies the embedded DB migrations and exits.
	// By default the server does NOT auto-migrate (it only gates on schema
	// version); deployments apply migrations explicitly — Docker via
	// `goose up`, the Linux installer via migrate.sh, and the Windows
	// installer by invoking this subcommand from postinstall before the
	// service starts. The exception is AUTO_MIGRATE=true (see run()), for
	// single-container deploys with no separate migrate step.
	if len(os.Args) > 1 && os.Args[1] == "migrate" {
		if err := runMigrate(slog.New(slog.NewTextHandler(os.Stderr, nil))); err != nil {
			fmt.Fprintf(os.Stderr, "migrate: %v\n", err)
			os.Exit(1)
		}
		return
	}
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "fatal: %v\n", err)
		os.Exit(1)
	}
}

// runMigrate applies all pending embedded migrations to DATABASE_URL using
// goose, then returns. Idempotent — goose only runs what's missing. See
// db.Migrate for the time it allows (longer when a pending migration builds
// an index CONCURRENTLY) and the waiting-on log lines.
func runMigrate(logger *slog.Logger) error {
	loadDotEnv()
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		return errors.New("DATABASE_URL not set")
	}
	if err := db.Migrate(dsn, dbmigrations.FS, logger); err != nil {
		return err
	}
	fmt.Println("migrations applied")
	return nil
}

// loadDotEnv populates process env vars from a `.env` file if one exists.
//
// Search order: working directory first, then the directory the binary
// itself lives in. Existing env vars always win — vars set by WinSW
// (service deploy), Docker, or a shell `set`/`export` are not
// overwritten. Missing file is silent; unreadable file is silent.
//
// Format mirrors `.env.dev` and the PowerShell start.ps1 parser:
//   - blank lines and `#` comments are ignored
//   - `KEY=value` and `export KEY=value` both work
//   - surrounding double-or-single quotes are stripped
func loadDotEnv() {
	candidates := []string{".env"}
	if exe, err := os.Executable(); err == nil {
		candidates = append(candidates, filepath.Join(filepath.Dir(exe), ".env"))
	}
	for _, path := range candidates {
		f, err := os.Open(path)
		if err != nil {
			continue
		}
		scanner := bufio.NewScanner(f)
		for scanner.Scan() {
			line := strings.TrimSpace(scanner.Text())
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			line = strings.TrimPrefix(line, "export ")
			eq := strings.IndexByte(line, '=')
			if eq <= 0 {
				continue
			}
			key := strings.TrimSpace(line[:eq])
			val := strings.TrimSpace(line[eq+1:])
			if (strings.HasPrefix(val, `"`) && strings.HasSuffix(val, `"`)) ||
				(strings.HasPrefix(val, `'`) && strings.HasSuffix(val, `'`)) {
				val = val[1 : len(val)-1]
			}
			if _, set := os.LookupEnv(key); !set {
				_ = os.Setenv(key, val)
			}
		}
		_ = f.Close()
		return // first hit wins
	}
}

func run() error {
	// Auto-load .env so the binary works out of the box from a fresh
	// install dir without needing a wrapper script. Looks first in the
	// current working directory (dev/start.ps1 case), then next to the
	// executable (C:\OnScreen\server.exe invoked from anywhere else).
	// Existing env vars always win — WinSW-injected service env and
	// shell-exported vars take precedence over the file.
	loadDotEnv()

	// ── Config ────────────────────────────────────────────────────────────────
	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}

	// ── Bootstrap settings (one-shot pgx.Conn, no pool) ──────────────────────
	// General config (BaseURL, LogLevel, CORS) lives in server_settings; we
	// read it before the logger and HTTP handlers are built. Missing row /
	// missing table degrades to GeneralConfig{} so fresh installs still boot.
	bootCtx, bootCancel := context.WithTimeout(context.Background(), 5*time.Second)
	generalCfg := settings.LoadGeneralConfig(bootCtx, cfg.DatabaseURL)
	bootCancel()

	// ── Logging ───────────────────────────────────────────────────────────────
	logLevel, err := observability.NewLogLevelVar(generalCfg.LogLevel)
	if err != nil {
		return fmt.Errorf("log level: %w", err)
	}
	logger, logBuffer := observability.NewLogger(logLevel)
	slog.SetDefault(logger)

	logger.Info("starting onscreen server", "version", version, "build_time", buildTime)

	// AUTO_MIGRATE: apply pending embedded migrations before anything queries the
	// DB. For single-container deploys (e.g. the TrueNAS Custom App) with no
	// separate migrate step — without it, a code update that adds migrations
	// serves against a stale schema and login 401s. Fail fast if it errors:
	// better to not boot than to serve broken auth that looks like bad passwords.
	if cfg.AutoMigrate {
		logger.Info("AUTO_MIGRATE set — applying pending DB migrations")
		if err := runMigrate(logger); err != nil {
			return fmt.Errorf("auto-migrate: %w", err)
		}
	}

	// Make the bundled ffmpeg (next to server.exe in the installer layout)
	// resolvable for the embedded worker + live-tv/trickplay exec calls, even
	// when this process didn't inherit the service XML's PATH.
	transcode.EnsureFFmpegOnPath(logger)

	// Resolve BaseURL — settings value wins; fall back to localhost on the
	// configured listen addr so the discovery info and OAuth redirects have
	// a sensible default before an admin sets the public URL.
	baseURL := generalCfg.BaseURL
	if baseURL == "" {
		scheme := "http"
		if cfg.TLSEnabled() {
			scheme = "https"
		}
		baseURL = scheme + "://localhost" + cfg.ListenAddr
	}
	corsAllowedOrigins := generalCfg.CORSAllowedOrigins

	// ── Prometheus ────────────────────────────────────────────────────────────
	promReg := prometheus.NewRegistry()
	promReg.MustRegister(collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	metrics := observability.NewMetrics(promReg)

	// ── Database (rw + ro, ADR-021) ───────────────────────────────────────────
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// ── OpenTelemetry tracing ────────────────────────────────────────────────
	// Tracing config lives in server_settings (admin Settings → Observability).
	// We bootstrap a one-shot pgx.Conn here — no pool, no instrumentation —
	// because the TracerProvider must be in place BEFORE the instrumented
	// pgxpool is built (otelpgx caches the global TP at NewWithConfig time).
	// Disabled when no Endpoint is set; missing settings table degrades to off.
	otelCfg := settings.LoadOTelConfig(ctx, cfg.DatabaseURL)
	otelEndpoint := ""
	if otelCfg.Enabled {
		otelEndpoint = otelCfg.Endpoint
	}
	tp, err := observability.NewTracerProvider(ctx, observability.TracerOptions{
		Endpoint:       otelEndpoint,
		ServiceName:    "onscreen",
		ServiceVersion: version,
		DeploymentEnv:  otelCfg.DeploymentEnv,
		SampleRatio:    otelCfg.SampleRatio,
	})
	if err != nil {
		return fmt.Errorf("tracing: %w", err)
	}
	defer observability.ShutdownTracer(context.Background(), tp)
	if tp != nil {
		logger.Info("otel tracing enabled", "endpoint", otelCfg.Endpoint, "sample_ratio", otelCfg.SampleRatio)
	}

	// Time every query into onscreen_db_query_duration_seconds, labelled by SQL
	// verb (bounded cardinality). Wraps the otelpgx tracer, doesn't replace it.
	dbObserver := db.WithQueryObserver(func(verb string, seconds float64) {
		metrics.DBQueryDuration.WithLabelValues(verb).Observe(seconds)
	})

	rwPool, err := db.NewPool(ctx, cfg.DatabaseURL, dbObserver)
	if err != nil {
		return fmt.Errorf("rw db pool: %w", err)
	}
	defer rwPool.Close()
	db.WarnIfSuperuser(ctx, rwPool, logger)

	// The read pool serves request-path reads (plus a few short background
	// reads), so it gets a statement_timeout (db.WithStatementTimeout): a few
	// runaway reads can't hold every connection while other requests wait
	// in Acquire. The rw pool runs matview refreshes, backups and purges and
	// keeps no limit. A background read on the read pool with a longer budget
	// of its own (trending, static-ABR popularity) goes through
	// db.LongReads(roPool, …), which lifts the limit for that query only.
	roPool, err := db.NewPool(ctx, cfg.DatabaseROURL, dbObserver, db.WithStatementTimeout(db.ReadStatementTimeout))
	if err != nil {
		return fmt.Errorf("ro db pool: %w", err)
	}
	defer roPool.Close()

	// ── Valkey ────────────────────────────────────────────────────────────────
	// Sentinel (HA) when VALKEY_SENTINEL_ADDRS is set, else a single node.
	var valkeyClient *valkey.Client
	if len(cfg.ValkeySentinelAddrs) > 0 {
		logger.Info("connecting to Valkey via Sentinel", "master", cfg.ValkeySentinelMaster, "sentinels", cfg.ValkeySentinelAddrs)
		valkeyClient, err = valkey.NewFailover(ctx, cfg.ValkeySentinelMaster, cfg.ValkeySentinelAddrs, cfg.ValkeySentinelPassword, cfg.ValkeyURL)
	} else {
		valkeyClient, err = valkey.New(ctx, cfg.ValkeyURL)
	}
	if err != nil {
		return fmt.Errorf("valkey: %w", err)
	}
	defer valkeyClient.Close()

	// ── Auth ──────────────────────────────────────────────────────────────────
	secretKey := auth.DeriveKey32(cfg.SecretKey)
	tokenMaker, err := auth.NewTokenMaker(secretKey)
	if err != nil {
		return fmt.Errorf("token maker: %w", err)
	}
	var box *clockKeeper
	if cfg.Outpost {
		box = &clockKeeper{clock: auth.NewClock(), q: gen.New(rwPool), uptime: boxUptime, logger: logger}
		tokenMaker.WithClock(box.clock.Now)
		go box.Run(ctx)
	}
	encryptor, err := auth.NewEncryptor(secretKey)
	if err != nil {
		return fmt.Errorf("encryptor: %w", err)
	}
	upgradeSealedSecrets(ctx, rwPool, encryptor, logger)

	// ── Rate limiter ──────────────────────────────────────────────────────────
	rateLimiter := valkey.NewRateLimiter(valkeyClient, logger,
		func() { metrics.RateLimitFailOpen.Inc() })

	// ── Domain services ───────────────────────────────────────────────────────
	rwQ := &libraryAdapter{q: gen.New(rwPool)}
	roQ := &libraryAdapter{q: gen.New(roPool)}
	rwMQ := &mediaAdapter{q: gen.New(rwPool)}
	roMQ := &mediaAdapter{q: gen.New(roPool)}

	mediaSvc := media.NewService(rwMQ, roMQ, logger)

	// ── Settings service ─────────────────────────────────────────────────────
	// WithEncryptor turns on AES-256-GCM at-rest for secret-bearing keys
	// (TMDB/TVDB API keys, OIDC client_secret, SAML SP private key, LDAP
	// bind password, SMTP password, OpenSubtitles password). Existing
	// plaintext rows keep working — they migrate to encrypted form on
	// the next admin save of that setting.
	settingsSvc := settings.New(rwPool, logger).WithEncryptor(encryptor)

	// Merge cluster-wide System settings over the env-derived config: a value set
	// in the admin UI wins, otherwise the env var / built-in default stands. Done
	// here, before any consumer reads cfg, so the rest of startup is unchanged.
	// Only cluster-wide, startup-read knobs live here — node/site-specific config
	// (connection strings, bind addrs, paths, SITE_ID, per-worker hardware) stays
	// env, since server_settings replicates across sites in multi-site DR.
	applySystemSettings(ctx, cfg, settingsSvc.System(ctx), logger)
	// Same idea for the transcode output ceilings (Settings ▸ Transcode).
	applyTranscodeConfig(cfg, settingsSvc.TranscodeConfigGet(ctx), logger)
	// Per-node config (Settings ▸ Nodes): this node's row wins over env, unless
	// IGNORE_NODE_DB_CONFIG is set (break-glass for a bad bind address).
	if !cfg.IgnoreNodeDBConfig {
		applyNodeSettings(cfg, settingsSvc.NodeSettingsGet(ctx, cfg.NodeID), logger)
	}
	// UI-managed HTTPS: serve TLS from an admin-uploaded cert when no env TLS
	// file paths are set. nil → plain HTTP (or env-file TLS below).
	dbTLSConfig := loadDBTLSConfig(ctx, settingsSvc, cfg, logger)

	// ── Hot-reloadable config (ADR-027) ───────────────────────────────────────
	// Built from the *merged* cfg so a UI-set scan concurrency is the startup
	// value. SIGHUP reload no longer mutates scan concurrency (config.Reload), so
	// the env value can't silently clobber the UI override on a reload.
	hot := config.NewHotReloadable(cfg)
	config.WatchSIGHUP(logger, hot, cfg)

	logUnreadableSettings(ctx, settingsSvc, cfg.TLSEnabled(), logger)

	// Seed TMDB key from environment on first run (won't overwrite a DB value).
	if err := seedTMDBKey(ctx, settingsSvc, cfg.TMDBAPIKey); err != nil {
		logger.Warn("failed to seed TMDB key from env", "err", err)
	}

	// ── Artwork ───────────────────────────────────────────────────────────────
	// Pre-flight the cache directory at boot — when it's not writable (the
	// most common cause is a container running as a non-root user that can't
	// create `~/.onscreen/cache/artwork` because `~` is read-only or
	// non-existent), every artwork request silently re-resizes from scratch
	// (animedb hits the same path and complains too). Log a loud error
	// once at startup with the actionable fix so the operator doesn't have
	// to diagnose it via slow-page symptoms.
	if err := os.MkdirAll(cfg.CachePath, 0o755); err != nil {
		logger.Error("artwork cache path is not writable — resize results will NOT be cached, "+
			"every artwork request will re-decode the source. Set CACHE_PATH to a writable directory "+
			"(e.g. /var/lib/onscreen/cache) and restart.",
			"cache_path", cfg.CachePath, "err", err)
	} else if probe, err := os.CreateTemp(cfg.CachePath, "writable-probe-*.tmp"); err != nil {
		logger.Error("artwork cache path exists but rejects writes — same impact as above (no caching).",
			"cache_path", cfg.CachePath, "err", err)
	} else {
		_ = probe.Close()
		_ = os.Remove(probe.Name())
	}
	artworkMgr := artwork.New(cfg.CachePath).WithLogger(logger)

	// ── Photo image server ────────────────────────────────────────────────────
	// Shares the cache root with artwork but uses a different subdirectory so
	// the two pipelines don't collide on cache key SHA prefixes.
	photoImageSrv := photoimage.New(cfg.CacheSubdir("photos"))

	// ── Metadata enricher ─────────────────────────────────────────────────────
	// agentFn is called per newly discovered file and returns a TMDB client
	// built from the current DB setting, or nil if no key is configured.
	// This allows changing the API key at runtime without restarting.
	var (
		agentMu    sync.Mutex
		agentKey   string
		agentCache metadata.Agent
	)
	agentFn := func() metadata.Agent {
		// Use a non-cancellable context so that scan goroutines (which outlive
		// the signal context) can still read the TMDB key during shutdown drain.
		key := settingsSvc.TMDBAPIKey(context.WithoutCancel(ctx))
		if key == "" {
			key = cfg.TMDBAPIKey // fallback: env var (used before migration runs)
		}
		if key == "" {
			key = defaultTMDBAPIKey // last resort: OnScreen's bundled application key
		}
		agentMu.Lock()
		defer agentMu.Unlock()
		// Don't poison a previously-good cache with an empty live read.
		// settings.get returns "" on transient DB errors as well as "key
		// not set" — under load (bulk re-enrich hammering this) the
		// pool can drop a query, return "", and the old code would
		// cache nil indefinitely until the read returned something
		// different. Real bug from QA: 18 of 20 bulk re-enrich items
		// silently no-op'd against an apparently-unconfigured TMDB
		// agent while the row was sitting in server_settings the
		// whole time. The /api/v1/settings PATCH path explicitly
		// clears the agent on a real key change (see SetTMDBAPIKey
		// callers), so the only legitimate "go to nil" trigger is
		// admin action, not a transient read failure.
		if key == "" {
			return agentCache
		}
		if key != agentKey {
			agentKey = key
			// The rate provider is read live by the client on every
			// request, so admin-UI changes to System ▸ TMDB Rate Limit
			// take effect without a key rotation or server restart.
			agentCache = tmdb.New(key, cfg.TMDBRateLimit, "").
				WithRateProvider(func() int { return cfg.TMDBRateLimit }).
				// Disk-backed response cache (tmdb subdir under the cache
				// volume, same convention as animedb/photos). Slashes the
				// repeat traffic that got a real key revoked — see cache.go.
				WithCacheDir(cfg.CacheSubdir("tmdb"))
		}
		return agentCache
	}
	// scanPathsFn returns all active library scan paths — used by the enricher
	// to convert absolute artwork paths to paths relative to the library root.
	// Initially returns an empty slice; once libSvc is created we replace it.
	var scanPathsFn func() []string
	scanPathsFn = func() []string { return nil }
	// artworkRootsFn returns the same paths grouped by library so the artwork
	// handler can ACL-check against the owning library before serving a file.
	// Reassigned below once libSvc exists. Unlike scanPathsFn it isn't passed
	// into any closure before the reassignment, so no placeholder is needed.
	var artworkRootsFn func() []api.ArtworkRoot
	metaAgent := scanner.NewEnricher(agentFn, artworkMgr, mediaSvc, func() []string { return scanPathsFn() }, logger)
	// Manual collections whose members aren't hand-picked: smart (rule-based)
	// ones, and ones imported from movie.nfo <set> / <tag> as movies are
	// enriched (libraries.nfo_collections).
	smartCollections := collections.NewSmart(gen.New(rwPool), logger)
	nfoCollections := collections.NewNFOImporter(gen.New(rwPool), logger)
	metaAgent.SetNFOCollectionImporter(nfoCollections)

	// Wire TVDB fallback — reads key from DB setting, falls back to env var.
	// Uses lazy init so the key can be set at runtime via the settings UI.
	var (
		tvdbMu    sync.Mutex
		tvdbKey   string
		tvdbCache scanner.TVDBFallback
	)
	metaAgent.SetTVDBFallbackFn(func() scanner.TVDBFallback {
		key := settingsSvc.TVDBAPIKey(context.WithoutCancel(ctx))
		if key == "" {
			key = cfg.TVDBAPIKey
		}
		if key == "" {
			return nil
		}
		tvdbMu.Lock()
		defer tvdbMu.Unlock()
		if key != tvdbKey {
			tvdbKey = key
			tvdbCache = tvdb.New(key)
			logger.Info("tvdb fallback enabled for TV episode enrichment")
		}
		return tvdbCache
	})

	// Wire AniList anime metadata client. No API key required (read
	// queries are open). AniList sits between TMDB and TVDB in the
	// show-enrichment fallback chain — anime is the most common
	// reason TMDB returns no result for a TV show, and AniList is
	// anime-native. Singleton client; lazy factory shape kept for
	// parity with TVDB and future per-library opt-out.
	anilistClient := anilist.New()
	metaAgent.SetAniListFn(func() scanner.AniListAgent { return anilistClient })

	// Offline title→AniList-ID resolver (manami-project anime-offline-
	// database). Recovers fansub-style folder names AniList live
	// search misses ("Akame ga Kill Theater" → "Akame ga Kill!
	// Gaiden: Theater"). The dataset auto-refreshes weekly; first
	// load downloads ~30 MB JSON, subsequent boots hit the cached
	// file. Cache lives in an "animedb" subdir UNDER the cache root —
	// same convention as photos/livetv/dvr — so the existing writable
	// volume mount (CACHE_PATH, /var/cache/onscreen in the container)
	// covers it without new env wiring. (Using filepath.Dir here would
	// put it a level up, e.g. /var/cache, which is root-owned in the
	// locked-down container and not writable by the runtime user.)
	// Open is best-effort: if even this dir is read-only it falls back
	// to a temp dir, and a total failure logs a warning while live
	// AniList search remains the resolution path.
	animeDBCachePath := cfg.CacheSubdir("animedb")
	animeDBClient := animedb.New(animeDBCachePath, logger)
	go func() {
		// Run in background so a slow first-time download doesn't block
		// boot. Subsequent calls to Lookup return false until Open
		// completes — that's the fall-through-to-live-search behaviour
		// we want during the grace window.
		openCtx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
		defer cancel()
		if err := animeDBClient.Open(openCtx); err != nil {
			logger.Warn("animedb open failed; offline fallback disabled until next refresh",
				"err", err)
		}
	}()
	metaAgent.SetAnimeDBFn(func() scanner.AnimeDBLookup { return animeDBClient })

	// Per-library is_anime flag promotes AniList from fallback to
	// primary on libraries the admin has flagged as anime. Reads
	// against the read replica (the flag is only updated from the
	// library settings PATCH path; staleness across replication lag
	// just means the next scan picks the new value up). The
	// libraryAdapter satisfies scanner.LibraryAnimeChecker via its
	// IsLibraryAnime method.
	metaAgent.SetLibraryAnimeCheckerFn(func() scanner.LibraryAnimeChecker { return roQ })
	// Library default episode order (aired / DVD / absolute) for shows
	// without one of their own. Same read-replica reasoning as above.
	metaAgent.SetLibraryEpisodeOrderFn(func() scanner.LibraryEpisodeOrderer { return roQ })

	// Wire TheAudioDB for music enrichment — no API key required.
	audiodbClient := audiodb.New()
	metaAgent.SetMusicAgentFn(func() metadata.MusicAgent { return audiodbClient })

	// Cover Art Archive fallback runs after TheAudioDB for albums with
	// MusicBrainz IDs in their tags but no TheAudioDB match. CAA
	// indexes indie / classical / compilation releases TheAudioDB
	// doesn't track, closing a chunk of the "missing album art" gap.
	// No API key required.
	caaClient := coverartarchive.New()
	metaAgent.SetAlbumCoverByMBIDFn(func() scanner.AlbumCoverByMBIDAgent { return caaClient })
	// Franchise collections: every enriched movie reports its TMDB
	// collection (belongs_to_collection) so "Alien Collection"-style
	// collections appear once two of its films are in the server.
	franchiseSvc := franchise.New(gen.New(rwPool),
		func() franchise.TMDB { return &franchiseTMDBAdapter{agentFn: agentFn} }, logger)
	metaAgent.SetFranchiseRecorder(franchiseSvc)

	// Studios / networks, clear logos, banners and disc art, and NFO
	// writing (libraries.save_nfo) — the enricher's post-write steps.
	studioSvc := studios.New(gen.New(rwPool))
	metaAgent.SetItemExtras(&enricherExtrasAdapter{rw: gen.New(rwPool), studios: studioSvc})
	// fanart.tv: key from the admin UI (Settings ▸ General), read per
	// enrichment so setting or clearing it applies without a restart. No
	// key = no lookup; local Kodi-named files and AniList banners still
	// apply.
	var (
		fanartMu    sync.Mutex
		fanartKey   string
		fanartCache metadata.ExtraArtAgent
	)
	metaAgent.SetExtraArtFn(func() metadata.ExtraArtAgent {
		key := settingsSvc.FanartTVAPIKey(context.WithoutCancel(ctx))
		fanartMu.Lock()
		defer fanartMu.Unlock()
		if key == "" {
			fanartKey, fanartCache = "", nil
			return nil
		}
		if key != fanartKey {
			fanartKey = key
			fanartCache = fanarttv.New(key)
		}
		return fanartCache
	})

	libScanner := scanner.New(mediaSvc, metaAgent, hot, logger).WithMetrics(metrics).
		// Admin-set missing-file grace (System settings override the env
		// default); read per scan so a change applies without a restart.
		WithMissingFileGrace(func() time.Duration { return cfg.MissingFileGracePeriod }).
		// Featured-artist credits (track_artists): "Appears on" on the
		// artist page.
		WithArtistCredits(musicCreditStore{q: gen.New(rwPool)}).
		// Photo items keyed by file, and RAW + JPEG pairing.
		WithPhotoStore(photoScanStore{q: gen.New(rwPool)})
	// Relayed through Valkey so an event published on one API instance
	// reaches the user's SSE streams on every instance.
	notifBrokerEarly := notification.NewBroker().WithRelay(ctx, valkeyClient, logger)
	notifServiceEarly := notification.NewService(gen.New(rwPool), notifBrokerEarly, logger)
	libEnqueuer := &scanEnqueuer{
		scanner:       libScanner,
		libSvc:        nil,
		db:            gen.New(rwPool),
		logger:        logger,
		serverCtx:     ctx,
		watchers:      make(map[uuid.UUID]*scanner.Watcher),
		notifService:  notifServiceEarly,
		settingsSvc:   settingsSvc,
		introDetector: intromarker.New(rwPool, mediaSvc, logger),
		scanGate:      newScanGate(hot.ScanLibraryConcurrency),
	}
	// The library list behind scanPathsFn and artworkRootsFn, held in memory
	// and dropped whenever this process changes a library (the rw querier
	// below is wrapped to report it); see libraryListCache.
	var libSvc *library.Service
	libList := newLibraryListCache(func(c context.Context) ([]library.Library, error) { return libSvc.List(c) })
	libSvc = library.NewService(libraryChangeNotifier{Querier: rwQ, onChange: libList.Invalidate}, roQ, libEnqueuer, logger)
	libEnqueuer.libSvc = libSvc

	// Now that libSvc exists, wire up scanPathsFn for artwork path resolution
	// and artworkRootsFn for ACL-scoped artwork serving.
	scanPathsFn = func() []string {
		libs, err := libList.Libraries(context.WithoutCancel(ctx))
		if err != nil {
			return nil
		}
		var paths []string
		for _, lib := range libs {
			paths = append(paths, lib.Paths...)
		}
		return paths
	}
	artworkRootsFn = func() []api.ArtworkRoot {
		libs, err := libList.Libraries(context.WithoutCancel(ctx))
		if err != nil {
			return nil
		}
		roots := make([]api.ArtworkRoot, 0, len(libs))
		for _, lib := range libs {
			if lib.Linked() {
				roots = append(roots, api.ArtworkRoot{LibraryID: lib.ID, Paths: []string{linkArtDir(cfg)}, IsPrivate: true, Linked: true})
				continue
			}
			roots = append(roots, api.ArtworkRoot{
				LibraryID: lib.ID,
				Paths:     lib.Paths,
				// Carried so the artwork route can refuse to mark a private
				// library's art shared-cacheable — that response passed a
				// per-user ACL check and must not sit in a CDN.
				IsPrivate: lib.IsPrivate,
			})
		}
		return roots
	}

	// External scrobbling (ListenBrainz, Last.fm, Trakt) — per-user, opt-in.
	// The dispatcher is fed play / pause / stop events by the watch-event
	// service below and submits through the SSRF-guarded public client. The
	// Last.fm / Trakt API credentials are the operator's, from Settings.
	scrobbleStore := scrobble.NewStore(rwPool, encryptor, logger)
	scrobbleSvc := scrobble.NewService(scrobbleStore, scrobbleStore, scrobbleAppsAdapter{svc: settingsSvc},
		encryptor, safehttp.Default(), logger)
	scrobbleHandler := v1.NewScrobbleHandler(scrobbleSvc, logger)

	// Parental watch limits — per-user daily cap + allowed-hours, enforced at
	// the progress + transcode-start chokepoints and surfaced to clients via
	// the watch-limit endpoints. Raw-SQL store over the read-write pool.
	// Evaluated in the household zone (System ▸ Time zone), read live.
	watchLimitStore := watchlimit.NewStore(rwPool).WithZone(settings.NewZoneSource(settingsSvc).Location)
	watchLimitHandler := v1.NewWatchLimitHandler(watchLimitStore)

	// Watch event service (Phase 2).
	rwWQ := &watchEventAdapter{q: gen.New(rwPool)}
	roWQ := &watchEventAdapter{q: gen.New(roPool)}
	watchSvc := watchevent.NewService(rwWQ, roWQ, logger).
		WithMetrics(metrics).
		WithScrobbleHook(scrobbleSvc.OnPlayback)

	// Watching-status mirror — Plan to Watch / Watching / Completed /
	// On Hold / Dropped. Generic per-(user, item) feature shipped to
	// land anime-tracker UX while applying to every type.
	watchStatusSvc := watchstatus.New(&watchStatusAdapter{q: gen.New(rwPool)})

	// ── Transcode session store + segment token (Phase 2) ─────────────────────
	sessionStore := transcode.NewSessionStore(valkeyClient).WithMetrics(metrics)
	segTokenMgr := transcode.NewSegmentTokenManager(valkeyClient)

	// ── API handlers ──────────────────────────────────────────────────────────
	authSvc := &authService{
		db:          gen.New(rwPool),
		tokens:      tokenMaker,
		enc:         encryptor, // at-rest encryption for the TOTP secret
		logger:      logger,
		rateLimiter: rateLimiter, // per-username brute-force throttle
		// usernamePepper keys the HMAC used for Valkey rate-limit keys
		// and any operator-log fields that would otherwise carry raw
		// attempted usernames. SECRET_KEY is already a per-deployment
		// secret so re-using it as the pepper costs nothing and avoids
		// introducing a separate config knob.
		usernamePepper: secretKey,
		// Single-use TOTP codes across instances (in-process fallback built in).
		totpReplay: valkey.NewTOTPReplayGuard(valkeyClient),
		// Single-use TOTP login challenges across instances (same fallback).
		totpChallenges: valkey.NewTOTPChallengeGuard(valkeyClient),
		// HLS segment tokens die with the session family on refresh-token theft.
		segTokens: segTokenMgr,
		// New accounts start with the admin's media-request auto-approval defaults.
		reqDefaults: settingsSvc,
	}

	// Epoch reads go to the PRIMARY: a replica would delay revocation by its lag.
	// API key lookups too: a deleted key must stop working on the next request.
	authMiddleware := middleware.NewAuthenticator(tokenMaker).
		WithEpochReader(&sessionEpochAdapter{q: gen.New(rwPool)}).
		WithAPIKeys(&apiKeyAdapter{q: gen.New(rwPool)})

	auditLogger := audit.New(gen.New(rwPool), logger)
	libHandler := v1.NewLibraryHandler(libSvc, logger).
		WithMedia(mediaSvc).
		WithDetector(libEnqueuer.introDetector).
		WithAudit(auditLogger).
		WithWatchState(gen.New(roPool)).
		WithParentTitles(gen.New(roPool)).
		WithNFOSweeper(nfoCollections).
		WithEpisodeOrderReenrich(mediaSvc, metaAgent).
		WithEventFolderVisibility(gen.New(roPool))
	webhookSvc := newWebhookService(gen.New(rwPool), encryptor, logger)
	webhookHandler := v1.NewWebhookHandler(webhookSvc, logger).WithAudit(auditLogger)

	authHandler := v1.NewAuthHandler(authSvc, logger).WithAudit(auditLogger).
		WithSetupPolicy(cfg.AllowPublicSetup)
	totpHandler := v1.NewTOTPHandler(authSvc, logger).WithAudit(auditLogger)

	// Native device pairing — short-lived PIN codes stored in Valkey, claimed
	// by an authenticated browser session to authorise a TV/phone.
	pairHandler := v1.NewPairHandler(
		&pairStore{v: valkeyClient},
		pairTokenIssuer(authSvc, gen.New(rwPool)),
		logger,
	).WithAudit(auditLogger).WithHousehold(func(ctx context.Context, outpost, user uuid.UUID) (bool, error) {
		people, err := gen.New(rwPool).ListHousehold(ctx, outpost)
		return slices.ContainsFunc(people, func(p gen.ListHouseholdRow) bool { return p.ID == user }), err
	}, func(ctx context.Context, user, session uuid.UUID) (bool, error) {
		return gen.New(rwPool).IsSessionLive(ctx, gen.IsSessionLiveParams{ID: session, UserID: user})
	})

	userSvc := newUserService(gen.New(rwPool))

	userHandler := v1.NewUserHandler(userSvc).
		WithDB(gen.New(rwPool)).
		WithTokenMaker(tokenMaker, logger).
		WithAudit(auditLogger).
		WithLibraryAccess(&userLibraryAccessAdapter{lib: libSvc, q: gen.New(roPool)}).
		WithSegmentTokenRevoker(segTokenMgr).
		WithPINThrottle(rateLimiter)
	// Signed-in devices. Primary pool: a revoke must be visible to the auth
	// middleware's very next session check (sessionEpochAdapter reads rwPool).
	userSessionsHandler := v1.NewUserSessionsHandler(gen.New(rwPool), logger).
		WithAudit(auditLogger).
		WithSegmentTokenRevoker(segTokenMgr)
	// Personal API keys. Primary pool for the same reason: a deleted key must
	// fail the middleware's very next lookup (apiKeyAdapter reads rwPool).
	apiKeyHandler := v1.NewAPIKeyHandler(gen.New(rwPool), logger).WithAudit(auditLogger)
	fsHandler := v1.NewFSHandler()
	settingsHandler := v1.NewSettingsHandler(settingsSvc, logger).WithAudit(auditLogger)
	settingsHandler.SetWorkerLister(sessionStore)
	// Effective System knobs (env merged with any stored overrides above) so the
	// System settings page shows running values where no override is set.
	settingsHandler.SetSystemDefaults(systemEffective(cfg))
	// Effective transcode output ceilings, so the Transcode page shows the
	// running caps when the stored TranscodeConfig values are unset (0).
	settingsHandler.SetTranscodeDefaults(transcodeEffective(cfg))
	// Lets the TLS endpoint report the env-file source and block UI uploads.
	settingsHandler.SetTLSEnvConfigured(cfg.TLSEnabled())
	// Identifies the current node + its effective per-node config for Settings ▸ Nodes.
	settingsHandler.SetNodeIdentity(cfg.NodeID, nodeEffective(cfg))
	// Worker-node connection secrets, revealed via step-up reauth (authSvc).
	settingsHandler.SetWorkerCredentials(authSvc, cfg.DatabaseURL, cfg.ValkeyURL, cfg.SecretKey)
	auditHandler := v1.NewAuditHandler(gen.New(roPool), logger)
	streamTracker := streaming.NewValkeyTracker(valkeyClient)
	analyticsHandler := v1.NewAnalyticsHandler(gen.New(roPool), logger)
	hubHandler := v1.NewHubHandler(gen.New(roPool), logger).
		WithLibraryAccess(libSvc).
		WithLibraries(libSvc).
		WithEpisodePoster(gen.New(roPool)).
		WithWatchRows(gen.New(roPool)).
		WithCollections(gen.New(roPool)).
		// Trending is fetched detached from the request with 2 minutes to
		// finish (5 s+ on a busy install), so it reads past the read pool's
		// 30 s statement_timeout (db.LongReads, its own read-only transaction).
		WithTrendingDB(gen.New(db.LongReads(roPool, db.BackgroundReadTimeout)))
	searchHandler := v1.NewSearchHandler(gen.New(roPool), logger).WithLibraryAccess(libSvc).WithEpisodePoster(gen.New(roPool))
	historyHandler := v1.NewHistoryHandler(gen.New(roPool), logger).WithLibraryAccess(libSvc).WithEpisodePoster(gen.New(roPool))
	// Internet streaming limit + extra home networks (Settings ▸ Transcode),
	// read live. Shared by the play decision / transcode start and the Now
	// Playing LAN / remote label so the two can't disagree.
	remotePolicy := remoteStreamPolicyAdapter{svc: settingsSvc}
	// An admin-set per-user concurrent-stream limit counts direct plays as
	// well as transcode sessions; checked by the play decision, transcode
	// start and the direct stream routes.
	streamLimit := v1.NewStreamLimit(streamCapsAdapter{q: gen.New(roPool)}, sessionStore, streamTracker)
	nativeSessionsHandler := v1.NewNativeSessionsHandler(sessionStore, streamTracker, gen.New(roPool), logger).
		WithRemotePolicy(remotePolicy)
	// Stable per-server identifier surfaced on the public capabilities endpoint,
	// UDP discovery, and webhook payloads. Persisted in settings rather than
	// derived from the master SECRET_KEY (the old approach published a bare hash
	// of the secret and re-derived it every boot). resolveMachineID seeds it once.
	machineID := resolveMachineID(ctx, settingsSvc, gen.New(rwPool), cfg.SecretKey, logger)

	// Capabilities — public describing-document for native clients that just
	// found the server via discovery. Reads settings on each call so toggling
	// OIDC in the admin UI takes effect immediately.
	capsProvider := &capabilitiesProvider{
		cfg:                     cfg,
		version:                 version,
		machineID:               machineID,
		settings:                settingsSvc,
		bundledTMDBKey:          defaultTMDBAPIKey != "",
		bundledOpenSubtitlesKey: defaultOpenSubtitlesAPIKey != "",
	}
	// features.upcoming / live_tv_configured follow the arr_services and
	// tuner_devices rows (cached briefly — the endpoint is anonymous).
	capsProvider.setConfigProbes(gen.New(roPool))
	capabilitiesHandler := v1.NewCapabilitiesHandler(capsProvider)

	pluginRegistry := plugin.NewRegistry(gen.New(rwPool))
	pluginDispatcher := plugin.NewNotificationDispatcher(pluginRegistry, logger, auditLogger)
	// Metadata plugins run after the built-in agents on every enrichment;
	// task plugins run from the scheduler (plugin_task, registered below).
	metadataPlugins := plugin.NewMetadataDispatcher(pluginRegistry, logger, auditLogger)
	metaAgent.SetMetadataPlugins(metadataPlugins)
	taskPlugins := plugin.NewTaskDispatcher(pluginRegistry,
		pluginTaskInfo{libs: libSvc, version: version}, logger, auditLogger)
	pluginHandler := v1.NewPluginHandler(pluginRegistry, pluginDispatcher, logger).WithAudit(auditLogger)
	webhookDispatcher := worker.NewWebhookDispatcher(
		gen.New(rwPool),
		mediaSvc,
		encryptor,
		worker.WebhookServerInfo{Title: "OnScreen", MachineID: machineID},
		logger,
	).WithPluginNotifier(pluginDispatcher).WithMetrics(metrics)
	libEnqueuer.webhookDispatcher = webhookDispatcher
	matchAdapter := &matchSearchAdapter{enricher: metaAgent}
	arrAdapter := &arrLibraryAdapter{libSvc: libSvc, scanner: libEnqueuer}
	arrHandler := v1.NewArrHandler(settingsSvc, arrAdapter, logger)
	favoritesHandler := v1.NewFavoritesHandler(gen.New(rwPool), logger).WithLibraryAccess(libSvc)
	favoritesChecker := &favoritesChecker{q: gen.New(roPool)}
	// Media-byte backend (HA roadmap §3). Built from persisted storage settings —
	// defaults to local FS when object storage isn't enabled, so existing installs
	// are unchanged. Wrapped in a Provider so the storage settings endpoint can
	// hot-swap the backend (e.g. enable S3) without a restart.
	initialStore, err := v1.BuildMediaStore(settingsSvc.Storage(ctx))
	if err != nil {
		logger.Warn("media store init from settings failed; using local FS", "err", err)
		initialStore = mediastore.Local{}
	}
	// Where a symbolic link in a library folder may resolve for its artwork
	// and sidecars to be read (see mediastore.WithinRoots).
	if ignored := mediastore.SetLinkRoots(cfg.LibraryLinkRoots); len(ignored) > 0 {
		logger.Warn("LIBRARY_LINK_ROOTS: ignoring entries that are not absolute paths", "entries", ignored)
	}
	// Behind a CDN base, clients stream through the app unless the operator
	// opted in to presigned bucket URLs (see mediastore.ClientPresigns).
	mediaStoreProvider := mediastore.NewProvider(initialStore).WithClientPresignBehindCDN(cfg.S3ClientPresign)
	settingsHandler.SetMediaStoreProvider(mediaStoreProvider)
	settingsHandler.SetStorageLibraryRoots(storageLibraryRootsAdapter{libs: libSvc})
	// Read source artwork through the same backend (resize cache stays local).
	artworkMgr.WithMediaStore(mediaStoreProvider)
	// Scanner reads discovery + stat + hash + ffprobe source through the store too,
	// so object-storage libraries scan (movies/shows/anime fully; types needing
	// embedded-tag/cover reads degrade to online enrichment for remote sources).
	libScanner.WithMediaStore(mediaStoreProvider)
	// NFO files are only written next to media on local disk.
	metaAgent.SetLocalMediaFn(func() bool { return mediastore.IsLocal(mediaStoreProvider) })

	// Podcast RSS subscriptions: feeds download episodes into their podcast
	// library's folder through the media store, rescan that folder when a
	// file lands or goes (taking a deleted one out of the library first), and
	// save the feed's artwork as the show's poster. The scanner names the
	// downloaded files from their feed.
	podcastSvc := podcast.New(ctx, gen.New(rwPool), libSvc, mediaStoreProvider, libEnqueuer, artworkMgr, logger).
		WithLibraryFiles(mediaSvc)
	libScanner.WithPodcastFeeds(podcastSvc)

	// Last playback decision per (user, item), shared by transcode Start and
	// StreamFile (writers) and the progress beacon (reader), so plays from
	// clients that don't report a decision aren't charted as "unknown".
	playDecisions := v1.NewPlayDecisionRecorder(valkeyClient, logger)
	nativeTranscodeHandler := v1.NewNativeTranscodeHandler(sessionStore, segTokenMgr, mediaSvc, cfg, logger).
		WithPlayDecisions(playDecisions).
		WithLibraryAccess(libSvc).
		WithWatchLimit(watchLimitStore).
		WithAudit(auditLogger).
		// Lets a remote worker without shared storage pull the source from this
		// server over HTTP (a per-file stream token in the job's SourceURL).
		WithStreamTokenMaker(tokenMaker).
		// Prefer an object-storage / CDN signed source URL when configured.
		WithMediaStore(mediaStoreProvider).
		// Per-user admin caps (concurrent streams + bitrate + internet bitrate),
		// read at start.
		WithUserCaps(streamCapsAdapter{q: gen.New(roPool)}).
		// Server-wide internet streaming limit for remote clients.
		WithRemotePolicy(remotePolicy).
		WithStreamLimit(streamLimit).
		// ABR rung-child create/restart is exclusive across API replicas:
		// segment requests for one session can land on any instance.
		WithABRLock(valkeyClient)

	// Attach the SECRET_KEY-derived bearer to every API→worker segment/seghead
	// proxy request, matching what each worker's segment server now requires.
	v1.SetWorkerSegToken(transcode.SegmentProxyToken(cfg.SecretKey))

	// ── Trickplay (seekbar thumbnail previews) ───────────────────────────────
	// rootDir holds sprite_NNN.jpg + index.vtt per item, under the writable
	// cache volume (see trickplayRootDir). Regenerable and safe to nuke.
	trickplayRoot := trickplayRootDir(cfg)
	trickplayStore := trickplay.NewStore(rwPool)
	trickplayGen := trickplay.NewWithService(trickplayRoot, trickplayStore, mediaSvc, logger)
	trickplaySvc := trickplay.NewService(trickplayGen, trickplayStore)
	// Automatic generation: ONE bounded background worker shared by the
	// post-scan hook, the admin per-library/per-item endpoints and the
	// nightly trickplay_backfill task — a single ffmpeg sprite job at a
	// time, deduped, and paused while any transcode session is live (see
	// hasLivePlayback — abandoned sessions linger in the store for hours) so
	// sprite extraction never competes with a viewer's stream. Started in
	// the errgroup below so shutdown waits for the in-flight item to be
	// cancelled and its status reset.
	trickplayQueue := trickplay.NewQueue(trickplaySvc, trickplayStore, logger).
		WithBusy(func(ctx context.Context) bool {
			sessions, err := sessionStore.List(ctx)
			return err == nil && hasLivePlayback(sessions, time.Now())
		}, 30*time.Second)
	trickplayPlanner := trickplay.NewPlanner(trickplayQueue, trickplayStore, logger)
	libEnqueuer.trickplay = trickplayPlanner
	trickplayHandler := v1.NewTrickplayHandler(trickplaySvc, mediaSvc, logger).
		WithLibraryAccess(libSvc).
		WithPlanner(trickplayPlanner, libSvc).
		WithAudit(auditLogger)

	// ── External subtitles (OpenSubtitles, etc.) ─────────────────────────────
	// On-disk *.vtt files keyed by file id, plus the OCR working dirs. Roots
	// under the writable cache volume via CacheSubdir (see its doc — this path
	// is exactly where the filepath.Dir misuse silently broke OCR + downloads).
	subtitleCacheRoot := cfg.CacheSubdir("subtitles")
	if cfg.CachePath == "" {
		subtitleCacheRoot = filepath.Join(os.TempDir(), "onscreen-subtitles")
	}
	// Provider is dynamic: it re-reads settings on each call and rebuilds the
	// underlying client when credentials change, so users don't need to restart
	// the server after adding or updating an OpenSubtitles key.
	subtitleProvider := subtitles.NewDynamicProvider(func(ctx context.Context) subtitles.OpenSubtitlesCreds {
		osc := settingsSvc.OpenSubtitles(ctx)
		apiKey := osc.APIKey
		if apiKey == "" {
			// Fall back to OnScreen's bundled application key so an operator who
			// enables subtitle search doesn't also have to register their own
			// key. Enabled stays operator-controlled — the bundled key removes
			// the registration friction, not the opt-in.
			apiKey = defaultOpenSubtitlesAPIKey
		}
		return subtitles.OpenSubtitlesCreds{
			Enabled:  osc.Enabled,
			APIKey:   apiKey,
			Username: osc.Username,
			Password: osc.Password,
		}
	}, "")
	subtitleSvc := subtitles.New(subtitleProvider, gen.New(rwPool), subtitleCacheRoot, logger)
	// A subtitle burn-in shifts by the stream's offset, or its OCR'd text
	// version's: read from the primary, like ServeSubtitle's.
	nativeTranscodeHandler.WithBurnInOffsets(gen.New(rwPool), subtitleSvc)
	// OCR engine wires PGS/VOBSUB → WebVTT via ffmpeg + tesseract. The binaries
	// ship in the runtime image; if they're missing here (dev box without them
	// installed) OCR endpoints return ErrNoOCR — no crash at startup.
	ocrEngine := &ocr.Engine{Logger: logger}
	if err := ocrEngine.Available(); err != nil {
		logger.Warn("ocr disabled — required binaries missing", "err", err)
	} else {
		subtitleSvc.SetOCR(ocrEngine)
		logger.Info("subtitle OCR enabled (ffmpeg + tesseract on PATH)")
	}
	subtitleHandler := v1.NewSubtitleHandler(subtitleSvc, mediaSvc, logger).
		WithLibraryAccess(libSvc).
		// Admin timing offsets for external subtitles and embedded streams.
		WithOffsets(gen.New(rwPool)).
		WithAudit(auditLogger)
	// Automatic subtitle download: admin settings (server-wide + per-library)
	// and the subtitle_auto_download task registered below.
	subtitleAutoHandler := v1.NewSubtitleAutoHandler(settingsSvc, gen.New(rwPool),
		subtitleSvc.Configured, logger).WithAudit(auditLogger)
	subtitleAuto := subtitles.NewAutoDownloader(gen.New(rwPool), subtitleSvc,
		func(ctx context.Context) subtitles.AutoConfig {
			c := settingsSvc.SubtitleAutoDownload(ctx)
			return subtitles.AutoConfig{
				Enabled:         c.Enabled,
				Languages:       subtitles.ParseLanguageList(c.Languages),
				PreferHashMatch: c.PreferHashMatch,
				HearingImpaired: c.HearingImpaired,
			}
		},
		func(ctx context.Context) ([]uuid.UUID, error) {
			libs, err := libSvc.List(ctx)
			if err != nil {
				return nil, err
			}
			ids := make([]uuid.UUID, len(libs))
			for i, l := range libs {
				ids[i] = l.ID
			}
			return ids, nil
		}, logger)

	// People service has to land here (vs the per-handler section
	// below) so the items handler can hook the cast/crew refresher
	// into ApplyMatch's background goroutine. peopleHandler is wired
	// further down with the rest of the v1 handlers.
	peopleQ := &peopleAdapter{q: gen.New(rwPool)}
	peopleAgentFn := func() people.Agent {
		a := agentFn()
		if a == nil {
			return nil
		}
		if pa, ok := a.(people.Agent); ok {
			return pa
		}
		return nil
	}
	peopleSvc := people.New(peopleQ, peopleAgentFn)

	ratingsSvc := ratings.New(gen.New(rwPool))
	itemHandler := v1.NewItemHandler(mediaSvc, watchSvc, sessionStore, metaAgent, matchAdapter, webhookDispatcher, favoritesChecker, streamTracker, logger).
		WithStreamLimit(streamLimit).
		WithDirectPlayGate(v1.NewDirectPlayGate(streamCapsAdapter{q: gen.New(roPool)}, remotePolicy)).
		WithEpisodePoster(gen.New(roPool)).
		WithLibraryAccess(libSvc).
		WithWatchLimit(watchLimitStore).
		// So the progress-beacon "stopped" path retires each deleted session's
		// segment token, the way the Stop route's tearDown does.
		WithSegmentTokenRevoker(segTokenMgr).
		WithPlayDecisions(playDecisions).
		WithMarkers(intromarker.NewStore(rwPool)).
		WithCommercials(commercialMarkerLister{q: gen.New(roPool)}).
		WithExternalSubtitles(subtitleSvc).
		WithSubtitleCache(subtitleCacheRoot).
		// Embedded subtitle streams' admin timing offsets: read from the
		// primary so a change applies on the very next cue fetch.
		WithSubtitleOffsets(gen.New(rwPool)).
		WithSyncBroker(notifBrokerEarly).
		WithAudit(auditLogger).
		WithStreamTokenMaker(tokenMaker).
		WithPosterPicker(metaAgent).
		WithFilePictures(filePictures{libraries: libSvc, scanner: libScanner}).
		WithSubtreeDeleter(&subtreeDeleter{q: gen.New(rwPool)}).
		WithCreditsRefresher(peopleSvc).
		WithDownloadGate(settingsSvc).
		WithRatings(ratingsSvc).
		WithMediaStore(mediaStoreProvider).
		WithFranchise(gen.New(roPool)).
		WithManualCollections(gen.New(roPool)).
		WithExternalRatings(gen.New(roPool)).
		WithEpisodeOrder(mediaSvc).
		WithLabels(gen.New(roPool)).
		// Chapters carry thumb_url once the sprites (and with them the
		// chapter thumbnails) exist.
		WithChapterThumbs(trickplaySvc).
		WithStudios(studioSvc).
		// A metadata edit rewrites the item's NFO in save_nfo libraries.
		WithNFOWriter(metaAgent).
		// PATCH /items/bulk — one transaction on the read-write pool.
		WithBulkEditor(bulkedit.New(rwPool)).
		// A metadata edit drops the hub's cached trending row, which carries
		// titles and was rating-filtered when fetched.
		WithCacheInvalidator(hubHandler)

	photosHandler := v1.NewPhotosHandler(mediaSvc, photoImageSrv, logger).
		WithLibraryAccess(libSvc)
	// Faces, people, memories and photo-library settings (migration 00057).
	photoPeopleHandler := v1.NewPhotoPeopleHandler(gen.New(rwPool), logger).
		WithLibraryAccess(libSvc).WithAudit(auditLogger)

	// A manual "mark watched" also goes to the user's Trakt history.
	watchStateHandler := v1.NewWatchStateHandler(gen.New(rwPool), libSvc, logger).
		WithWatchedHook(scrobbleSvc.OnMarkedWatched)

	booksHandler := v1.NewBookHandler(mediaSvc, logger).
		WithLibraryAccess(libSvc)

	// ── Live TV ──────────────────────────────────────────────────────────────
	// Phase A: tuner abstraction + HDHomeRun and M3U drivers; channels list +
	// now/next display + HLS proxy. DVR scheduling lives in Phase B and slots
	// in here through the same service.
	liveTVRegistry := livetv.NewRegistry()
	liveTVRegistry.Register(livetv.TunerTypeHDHomeRun, livetv.HDHomeRunFactory)
	liveTVRegistry.Register(livetv.TunerTypeM3U, livetv.M3UFactory)

	// Embedded RTMP ingest ("go live"): broadcasters push via OBS/ffmpeg to
	// rtmp://host:1935/live/<key>; each authorized stream key surfaces as a
	// Live TV channel through the same Driver → HLS proxy → player path (and
	// records to the DVR for free). The factory needs the shared server
	// instance; the authorizer needs the service, so the server is started
	// after the service is constructed below.
	var rtmpServer *livetv.RTMPServer
	if cfg.RTMPEnabled {
		rtmpServer = livetv.NewRTMPServer(cfg.RTMPListenAddr, logger)
		liveTVRegistry.Register(livetv.TunerTypeRTMP, livetv.RTMPFactory(rtmpServer))
	}

	liveTVSvc := livetv.NewService(newLiveTVAdapter(gen.New(rwPool), rwPool), liveTVRegistry, logger)

	if rtmpServer != nil {
		rtmpServer.SetAuthorizer(liveTVSvc.AuthorizeRTMPKey)
		if err := rtmpServer.Start(); err != nil {
			// Non-fatal: a port conflict shouldn't take down the whole
			// server. Live TV (tuners, DVR) still works; only push ingest
			// is unavailable.
			logger.Warn("rtmp ingest disabled (listen failed)",
				"addr", cfg.RTMPListenAddr, "err", err)
			rtmpServer = nil
		} else {
			defer rtmpServer.Close()
		}
	}
	// Encoder selection is deferred until after the encoder detection
	// block below — see liveTVProxy/liveTVHandler construction there.
	var liveTVProxy *livetv.HLSProxy
	var liveTVHandler *v1.LiveTVHandler

	// ── Embedded transcode worker ─────────────────────────────────────────────
	// Runs FFmpeg in-process so a separate cmd/worker binary is not required for
	// single-node deployments. Encoder detection is best-effort; falls back to
	// libx264 software encoding if ffmpeg/hardware is unavailable.
	//
	// Priority: fleet config (DB) > DISABLE_EMBEDDED_WORKER env > default enabled.
	fleetCfg := settingsSvc.WorkerFleet(ctx)

	// Always auto-detect hardware for the settings UI encoder dropdown.
	allEncoders, err := transcode.DetectEncoders(ctx, "")
	if err != nil {
		logger.Warn("encoder detection failed, defaulting to software", "err", err)
		allEncoders = []transcode.Encoder{transcode.EncoderSoftware}
	}
	settingsHandler.SetDetectedEncoders(transcode.EncoderEntries(ctx, allEncoders))
	settingsHandler.SetEmbeddedDisabled(cfg.DisableEmbeddedWorker)

	// Pick a Live TV video encoder: first H.264 encoder available,
	// preferring hardware. Broadcast TS is typically MPEG-2 (US OTA) or
	// H.264 (newer); browsers can't play MPEG-2 in HLS, so we always
	// re-encode to H.264. Hardware encoders make this near-free.
	liveTVEncoder := "libx264"
	for _, e := range allEncoders {
		if e == transcode.EncoderNVENC || e == transcode.Encoder("h264_amf") || e == transcode.Encoder("h264_qsv") {
			liveTVEncoder = string(e)
			break
		}
	}
	logger.Info("live tv encoder selected", "encoder", liveTVEncoder)
	liveTVProxy = livetv.NewHLSProxy(livetv.HLSConfig{
		Dir:          cfg.CacheSubdir("livetv"),
		VideoEncoder: liveTVEncoder,
	}, liveTVSvc, logger)
	liveTVHandler = v1.NewLiveTVHandler(liveTVSvc, logger).
		WithStreamProxy(liveTVProxy).
		// Parental watch limits apply to live viewing too — the live tab was
		// the one playback surface entirely outside the policy.
		WithWatchLimit(watchLimitStore)
	if rtmpServer != nil {
		// Enables the broadcast ("go live") admin endpoints: ingest URL +
		// live status for RTMP devices.
		liveTVHandler = liveTVHandler.WithRTMP(rtmpServer, cfg.RTMPPublicHost, cfg.RTMPListenAddr)
	}

	// DVR: matcher + recording worker. Recordings land in
	// {CachePath}/dvr by default — users should point a "dvr" library
	// at that path so the scanner surfaces finalized captures.
	dvrQueries := newDVRAdapter(rwPool, newLiveTVAdapter(gen.New(rwPool), rwPool))
	dvrSvc := livetv.NewDVRService(dvrQueries, liveTVSvc,
		cfg.CacheSubdir("dvr"), logger)
	dvrWorker := livetv.NewDVRWorker(livetv.DVRWorkerConfig{
		RecordDir: cfg.CacheSubdir("dvr"),
		// Every replica runs this worker. A capture claims its recording
		// under this node and heartbeats it; only a recording whose
		// heartbeat goes stale is failed as interrupted.
		NodeID: cfg.NodeID,
	}, dvrQueries, liveTVSvc,
		// Library resolver: find the first enabled library of type 'dvr'.
		func(ctx context.Context) (uuid.UUID, error) {
			libs, err := libSvc.List(ctx)
			if err != nil {
				return uuid.Nil, err
			}
			for _, l := range libs {
				if l.Type == "dvr" {
					return l.ID, nil
				}
			}
			return uuid.Nil, nil
		},
		&dvrMediaCreator{svc: mediaSvc, logger: logger, scan: scanRecording(
			func(ctx context.Context, id uuid.UUID) ([]string, error) {
				lib, err := libSvc.Get(ctx, id)
				if err != nil {
					return nil, err
				}
				return lib.Paths, nil
			}, libEnqueuer.TriggerDirectoryScan)},
		logger)

	// DVR post-processing (remux / transcode / commercials / script). Queued
	// by the worker when a capture completes; the admin settings decide
	// whether there is any work (all off by default). Executables come only
	// from the environment.
	dvrPost := livetv.NewPostProcessor(livetv.PostProcessConfig{
		// Jobs run on the node that captured the recording: RecordDir is
		// this replica's own cache directory.
		NodeID:      cfg.NodeID,
		ScriptPath:  cfg.DVRPostProcessScript,
		ComskipPath: cfg.ComskipPath,
		ComskipINI:  cfg.ComskipINI,
		Settings:    dvrPostProcessSettings(settingsSvc),
		// Same encoder choice as the embedded transcoder: the admin's
		// override (DB, then env) filtered to what was detected, else
		// everything detected. Software is always the last resort.
		Encoders: func() []string {
			override := settingsSvc.TranscodeEncoders(context.Background())
			if override == "" {
				override = cfg.TranscodeEncoders
			}
			if override == "" {
				return transcode.EncoderNames(allEncoders)
			}
			return transcode.EncoderNames(transcode.FilterAvailable(transcode.ParseOverride(override), allEncoders))
		},
	}, newDVRPostProcessAdapter(rwPool), logger)
	dvrWorker.WithPostProcessor(dvrPost)
	go func() { _ = dvrPost.Run(ctx) }()
	settingsHandler.SetDVRSettings(settingsSvc, v1.DVREnvInfo{
		ScriptPath:  cfg.DVRPostProcessScript,
		ComskipPath: cfg.ComskipPath,
		ComskipINI:  cfg.ComskipINI,
	})

	go func() {
		// Run forever; context cancellation on server shutdown stops it.
		_ = dvrWorker.Run(ctx, 5*time.Second)
	}()
	liveTVHandler.WithDVR(dvrSvc).WithPostProcess(dvrPost)

	// Lyrics: tag-sourced at scan time, LRCLIB fallback on first GET.
	lyricsHandler := v1.NewLyricsHandler(
		&lyricsStoreAdapter{q: gen.New(rwPool)},
		&lyricsItemAdapter{svc: mediaSvc},
		lyrics.NewLRCLIBClient(),
		logger,
	).WithLibraryAccess(libSvc)

	// Populate runtime-detected capabilities now that Live TV + encoder
	// detection are both wired. The capabilities handler is published
	// via Handlers struct construction which happens later, but
	// Capabilities() isn't called until the HTTP server starts listening,
	// so setting fields here is safe without locking.
	// Max concurrent transcodes is per-worker; report the embedded
	// worker's cap since it's the only one guaranteed to exist. Remote
	// workers that join later can lift the ceiling — clients shouldn't
	// treat this as a hard wall.
	maxTranscodes := 12
	capsProvider.setRuntimeDetected(
		true, // Live TV is always wired in this build
		0,    // tune count is per-tuner; aggregate not meaningful here
		transcode.EncoderNames(allEncoders),
		maxTranscodes,
	)

	embeddedEnabled := fleetCfg.EmbeddedEnabled && !cfg.DisableEmbeddedWorker
	var embeddedWorker *transcode.Worker
	if embeddedEnabled {
		// Encoder priority: fleet config > DB transcode_encoders > env > auto-detect.
		encoders := configuredEncoders(fleetCfg.EmbeddedEncoder, settingsSvc.TranscodeEncoders(ctx), cfg.TranscodeEncoders, allEncoders)
		logger.Info("transcode encoders", "active", transcode.EncoderNames(encoders), "detected", transcode.EncoderNames(allEncoders))
		// Session cap: admin fleet override (set live + persisted via the UI)
		// wins over the TRANSCODE_MAX_SESSIONS env default.
		embeddedMaxSessions := cfg.TranscodeMaxSessions
		if fleetCfg.EmbeddedMax > 0 {
			embeddedMaxSessions = fleetCfg.EmbeddedMax
		}
		embeddedWorker = transcode.NewWorker(
			transcode.WorkerID(),
			"127.0.0.1:7073",
			sessionStore,
			encoders,
			embeddedMaxSessions,
			transcode.EncoderOpts{
				NVENCPreset:  cfg.TranscodeNVENCPreset,
				NVENCTune:    cfg.TranscodeNVENCTune,
				NVENCRC:      cfg.TranscodeNVENCRC,
				MaxrateRatio: cfg.TranscodeMaxrateRatio,
			},
			logger,
		)

		embeddedWorker.SetNodeID(cfg.NodeID)
		// Hardware-encoder fail-over (TRANSCODE_ENCODER_FAILOVER, default on): on a
		// box with two encode providers (e.g. an NVIDIA dGPU + AMD/Intel iGPU) a job
		// that can't acquire the primary GPU retries on the next provider instead of
		// failing. No-op when the box has a single provider.
		embeddedWorker.SetEncoderFailover(cfg.TranscodeEncoderFailover)
		// Require the SECRET_KEY-derived bearer on the embedded worker's segment
		// server too — it binds loopback, but enforce uniformly with remote workers.
		embeddedWorker.SetSegmentAuthToken(transcode.SegmentProxyToken(cfg.SecretKey))
		// Wire embedded worker into transcode handler so Stop can kill FFmpeg immediately.
		nativeTranscodeHandler.SetSessionKiller(embeddedWorker)
		// Wire into settings so the fleet UI can retune its session cap live.
		settingsHandler.SetEmbeddedWorker(embeddedWorker)
	} else {
		logger.Info("embedded transcode worker disabled — using remote workers only")
	}

	// ── Converted downloads ───────────────────────────────────────────────────
	// Lower-quality download copies (1080p 8 Mbps … 480p 1 Mbps), encoded on
	// this server into CACHE_PATH/downloads with the same encoder choice as the
	// embedded worker (H.264 only; a failing hardware encoder retries on
	// libx264). The worker fleet's job protocol is built around live HLS
	// sessions (segment server, watchdog, playlist handoff), so a one-shot file
	// encode runs here instead — but each conversion holds one of the embedded
	// worker's session slots, so it counts against the same transcode
	// concurrency as playback and the dispatcher steers streams elsewhere.
	downloadRoot := cfg.CacheSubdir("downloads")
	downloadTTL := time.Duration(cfg.DownloadCacheTTLHours) * time.Hour
	downloadEncoder := transcode.BestH264Encoder(configuredEncoders(
		fleetCfg.EmbeddedEncoder, settingsSvc.TranscodeEncoders(ctx), cfg.TranscodeEncoders, allEncoders))
	// Optimized versions (Optimize…) are the same encode, run by the same
	// runner from the same queue, into CACHE_PATH/optimized — the server's
	// writable data volume, not the libraries: those are often mounted
	// read-only, and other media servers scanning the same folders would
	// index the copies. They never expire (see internal/downloads).
	optimizedRoot := cfg.CacheSubdir("optimized")
	downloadRunner := downloads.NewRunner(rwPool, mediaSvc, downloads.RunnerConfig{
		Root:          downloadRoot,
		OptimizedRoot: optimizedRoot,
		MaxConcurrent: cfg.DownloadMaxConversions,
		TTL:           downloadTTL,
		Encoder:       downloadEncoder,
		EncoderOpts: transcode.EncoderOpts{
			NVENCPreset:  cfg.TranscodeNVENCPreset,
			NVENCTune:    cfg.TranscodeNVENCTune,
			NVENCRC:      cfg.TranscodeNVENCRC,
			MaxrateRatio: cfg.TranscodeMaxrateRatio,
		},
		HasZscale: transcode.ProbeFilter(ctx, "zscale"),
	}, logger)
	if embeddedWorker != nil {
		downloadRunner.WithSlots(embeddedWorker)
	}
	downloadSvc := downloads.NewService(rwPool, downloadRoot, downloadTTL).WithRunner(downloadRunner)
	downloadsHandler := v1.NewDownloadsHandler(downloadSvc, mediaSvc, logger).
		WithLibraryAccess(libSvc).
		WithDownloadGate(settingsSvc).
		WithStreamCaps(streamCapsAdapter{q: gen.New(roPool)}, remotePolicy).
		WithWatchLimit(watchLimitStore)
	logger.Info("converted downloads", "encoder", downloadEncoder,
		"max_conversions", cfg.DownloadMaxConversions, "cache", downloadRoot)
	optimizeSvc := downloads.NewOptimizeService(rwPool, mediaSvc, optimizedRoot, logger).WithRunner(downloadRunner)
	optimizeHandler := v1.NewOptimizeHandler(optimizeSvc, logger).WithAudit(auditLogger)
	// Playback: item detail lists the versions and /media/optimized serves
	// them; the play decision hands them to optimized=1 clients; Now
	// Playing names them.
	itemHandler.WithOptimizedVersions(optimizeSvc)
	nativeTranscodeHandler.WithOptimizedVersions(optimizeSvc)
	nativeSessionsHandler.WithOptimizedVersions(optimizeSvc)

	// ── Remote access: automatic router port mapping ─────────────────────────
	// Settings ▸ Remote access, off by default. Only the master instance
	// maps (see the RunIfMaster below), so a cluster opens one port on the
	// router; the status travels through Valkey to whichever node an admin's
	// request lands on.
	remoteAccessStatus := portmap.SharedStatus{KV: valkeyClient}
	portMapper := portmap.New(portmap.Config{ListenAddr: cfg.ListenAddr, Node: cfg.NodeID},
		func(ctx context.Context) portmap.Settings {
			ra, err := settingsSvc.RemoteAccess(ctx)
			return portmap.Settings{Enabled: ra.MapPort, ExternalPort: ra.ExternalPort, Unread: err != nil}
		},
		portmap.LANDiscoverer{Logger: logger}, logger).
		WithPublisher(remoteAccessStatus.Publish)
	remoteAccessHandler := v1.NewRemoteAccessHandler(settingsSvc, portMapper, cfg.ListenAddr,
		cfg.TLSEnabled() || dbTLSConfig != nil, logger).
		WithSharedStatus(remoteAccessStatus).
		WithAudit(auditLogger)

	// ── Linked servers ───────────────────────────────────────────────────────
	var linkedCopied func(library uuid.UUID) // set once the music handler exists
	playbackStops := v1.NewPlaybackStopGuard(valkeyClient, logger)
	ender := streamEnder{tokens: segTokenMgr, sessions: sessionStore, stop: nativeTranscodeHandler, logger: logger}
	nodeHost := func() string { return v1.NodeHost(cfg.NodeAddress, cfg.ListenAddr) }
	linkSources := v1.NewSourceFiles(mediaSvc, mediaStoreProvider, nodeHost, cfg.SecretKey, logger)
	links := buildLinks(ctx, linkDeps{
		converting: convertForLinked(cfg, sessionStore, embeddedWorker, linkSources),
		address: func() string {
			host := nodeHost()
			switch {
			case host == "":
				return ""
			case cfg.TLSEnabled() || dbTLSConfig != nil:
				return "https://" + host
			}
			return "http://" + host
		},
		files: linkshare.Files{Store: mediaStoreProvider, Thumbs: trickplayGen.ItemDir, Write: rwPool,
			Kbps: settingsSvc.OutpostKbps, Text: itemHandler.EmbeddedText},
		watching: watchedElsewhere(streamTracker, playbackStops),
		viewer: func(ctx context.Context) uuid.UUID {
			if c := middleware.ClaimsFromContext(ctx); c != nil {
				return c.UserID
			}
			return uuid.Nil
		},
		thumbs:  trickplayGen.ItemDir,
		history: outpostHistory(rwPool, scrobbleSvc, logger),
		ended:   ender.End,
		cfg:     cfg, settings: settingsSvc, pool: rwPool, kv: valkeyClient, audit: auditLogger, logger: logger,
		artwork: artworkMgr, libraries: libSvc, libList: libList,
		copied:   func(id uuid.UUID) { linkedCopied(id) },
		accounts: outpostAccounts{authSvc, auditLogger},
		pairing:  pairHandler,
	})
	servePlayer, err := links.playLinked(ctx, mediaStoreProvider, sessionStore, embeddedWorker, nativeTranscodeHandler, itemHandler, subtitleHandler, trickplayHandler)
	if err != nil {
		return err
	}
	var outpostHandler *v1.OutpostHandler
	var shelfHandler *v1.ShelfHandler
	var keeper *linkshare.Keeper
	var diary *linkshare.Diary
	if cfg.Outpost {
		var mgr v1.LinkManager
		if links.manager != nil {
			mgr = links.manager
			keeper = linkshare.NewKeeper(links.sync, linkshare.KeeperConfig{Dir: keepDir(cfg), Online: mainOnline(links.manager, links.store.Peers),
				Playing: watched(sessionStore, streamTracker, logger), Busy: links.player.Busy, Piece: links.player.Piece, Thumbs: trickplayGen.ItemDir, Changed: hubHandler.InvalidateItemCaches,
				Secure: cfg.TLSCertFile != "", Addresses: func() []string {
					if cfg.TLSCertFile != "" {
						return nil
					}
					return linkshare.LocalAddress(cfg.ListenAddr)
				}}, logger)
			if err := keeper.Load(ctx); err != nil {
				return err
			}
			diary = linkshare.NewDiary(links.sync, linkshare.DiaryConfig{Online: mainOnline(links.manager, links.store.Peers)}, logger)
			if err := diary.Load(ctx); err != nil {
				return err
			}
			watchLimitStore.WithClock(diary.Now)
			authMiddleware.WithHidden(func() []string {
				if keeper.Offline() {
					return []string{linkshare.LabelAway}
				}
				return nil
			})
			nativeTranscodeHandler.WithConverts(func(f media.File) bool { return keeper.Speed().Converts(f) })
			shelfHandler = v1.NewShelfHandler(keeper, links.store, mgr, mediaSvc, libSvc, logger)
			authSvc.main, authSvc.kept = links.sync, gen.New(rwPool)
			userSvc.main, userSvc.kept = links.sync, gen.New(rwPool)
			pairHandler.OnOutpost(links.sync)
		}
		authSvc.box = box
		authHandler.OnOutpost()
		outpostHandler = v1.NewOutpostHandler(settingsSvc, links.store, mgr, authSvc.UserCount, cfg.AllowPublicSetup, logger)
	}
	libHandler.WithLinked(links.servers.Info)
	itemHandler.WithLinked(links.servers.Info)
	if cfg.Outpost {
		itemHandler.WithMainItem(links.servers.OnMain)
	}
	// Nothing is looked up for a linked title: its details come from its server.
	notLookedUp := func(ctx context.Context, id uuid.UUID) bool {
		linked, err := links.servers.IsLinked(ctx, id)
		return linked || err != nil
	}
	lyricsHandler.WithLinked(notLookedUp)

	// ── Email / SMTP (settings-driven) ───────────────────────────────────────
	// Sender resolves SMTPConfig on every Send so admins can rotate creds and
	// flip Enabled from the UI without a restart. Sender is always non-nil;
	// callers gate flows on emailSender.Enabled(ctx).
	emailSender := email.NewSender(func(ctx context.Context) email.Config {
		c := settingsSvc.SMTP(ctx)
		return email.Config{
			Enabled:  c.Enabled,
			Host:     c.Host,
			Port:     c.Port,
			Username: c.Username,
			Password: c.Password,
			From:     c.From,
		}
	})

	emailHandler := v1.NewEmailHandler(emailSender, logger)

	// ── A user's own stats + the digest email ────────────────────────────────
	// My stats / Year in review read the watch_plays matview per user (read
	// pool). The digest composes from the same queries and sends hourly-checked
	// weekly / monthly emails; posters ride inline, resized by the artwork
	// manager, so no asset URL or token ever goes into an email.
	userStatsSvc := userstats.New(gen.New(roPool))
	userStatsHandler := v1.NewUserStatsHandler(userStatsSvc, logger).WithLibraryAccess(libSvc)
	digestSigner := digest.NewSigner(cfg.SecretKey)
	// Links in emails: the admin's Base URL, else the startup default (which
	// is only right on a single-host setup; the settings page says so).
	digestBaseURL := func(ctx context.Context) string {
		if b := settingsSvc.General(ctx).BaseURL; b != "" {
			return b
		}
		return baseURL
	}
	digestSvc := digest.New(digest.Deps{
		Store:  gen.New(rwPool),
		Access: libSvc,
		Stats:  userStatsSvc,
		Posters: digest.ArtworkPosters{
			ScanPaths: func(ctx context.Context, libraryID uuid.UUID) []string {
				lib, err := libSvc.Get(ctx, libraryID)
				if err != nil {
					return nil
				}
				return lib.Paths
			},
			Exists: func(ctx context.Context, absPath string) bool {
				_, err := mediastore.StatFile(ctx, artworkMgr.Store(), absPath)
				return err == nil
			},
			Resizer: artworkMgr,
		},
		Mailer:   emailSender,
		Signer:   digestSigner,
		Config:   settingsSvc.Digest,
		BaseURL:  digestBaseURL,
		Location: time.Local,
		Logger:   logger,
	})
	digestHandler := v1.NewDigestHandler(gen.New(rwPool), settingsSvc, digestSvc, emailSender, digestSigner,
		func(ctx context.Context) string { return settingsSvc.General(ctx).BaseURL }, logger).
		WithAudit(auditLogger)

	passwordResetDB := &passwordResetAdapter{q: gen.New(rwPool)}
	passwordResetHandler := v1.NewPasswordResetHandler(passwordResetDB, emailSender, baseURL, logger).
		WithSegmentTokenRevoker(segTokenMgr).
		WithAudit(auditLogger)
	inviteDB := &inviteAdapter{q: gen.New(rwPool), reqDefaults: settingsSvc}
	inviteHandler := v1.NewInviteHandler(inviteDB, emailSender, baseURL, logger).WithAudit(auditLogger)

	// ── OIDC + SAML + LDAP (settings-driven, always wired) ────────────────────
	// All three pull config from server_settings on each request, so admins
	// enable and reconfigure them through the UI without a restart.
	// Each JIT-provisioning path seeds new accounts with the admin's media-request
	// auto-approval defaults (Settings ▸ Requests).
	oidcSvc := v1.NewOIDCAuthService(gen.New(rwPool), authSvc.issueTokenPair, logger).
		WithRequestDefaults(settingsSvc)
	oidcAuthHandler := v1.NewOIDCHandler(settingsSvc, oidcSvc, baseURL, logger).WithAudit(auditLogger)
	samlSvc := v1.NewSAMLAuthService(gen.New(rwPool), authSvc.issueTokenPair, logger).
		WithRequestDefaults(settingsSvc)
	// HA-aware SAML request tracker — Valkey-backed so an AuthnRequest
	// minted on one OnScreen instance can be validated by an ACS
	// callback that hits a different instance behind a load balancer.
	// v2.1 Track A item 2. Single-instance dev still works either
	// way; using the Valkey tracker unconditionally keeps the prod
	// shape identical and removes the "works locally, breaks in HA"
	// surprise.
	samlAuthHandler := v1.NewSAMLHandler(settingsSvc, samlSvc, baseURL, logger).
		WithRequestTracker(v1.NewValkeySAMLRequestTracker(valkeyClient)).
		WithAudit(auditLogger)
	ldapSvc := v1.NewLDAPAuthService(settingsSvc, v1.DefaultLDAPDialer{}, gen.New(rwPool), authSvc.issueTokenPair, logger).
		WithThrottle(rateLimiter).
		WithUsernamePepper(secretKey).
		WithRequestDefaults(settingsSvc)
	ldapAuthHandler := v1.NewLDAPHandler(settingsSvc, ldapSvc, logger).WithAudit(auditLogger)

	// ── Notifications ────────────────────────────────────────────────────────
	_ = notifServiceEarly // used by scanEnqueuer above

	// Outbound notification agents (Settings → Notifications): Discord /
	// Telegram / ntfy / Gotify / email. The notification service hands them
	// every event once; scans report new content for the batched message;
	// the scheduler and the fleet monitor (below) report ops failures. Links
	// use the configured public base URL only — none when it isn't set.
	notifyAgents := notifyagents.New(notifyagents.Options{
		DB:        gen.New(rwPool),
		Encrypter: encryptor,
		Email:     emailSender,
		BaseURL:   func(ctx context.Context) string { return settingsSvc.General(ctx).BaseURL },
		Logger:    logger,
	})
	defer notifyAgents.Close()
	notifServiceEarly.SetAgentDispatcher(notifyAgents)
	libEnqueuer.newContent = notifyAgents
	notifyAgentsHandler := v1.NewNotificationAgentHandler(notifyAgents, logger).WithAudit(auditLogger)
	fleetMonitor := notifyagents.NewFleetMonitor(notifyAgents, func(ctx context.Context) (int, error) {
		workers, err := sessionStore.ListWorkers(ctx)
		return len(workers), err
	}, logger).WithClaim(func(ctx context.Context, key string, ttl time.Duration) bool {
		ok, err := valkeyClient.SetNX(ctx, key, "1", ttl)
		return err == nil && ok
	})
	// Read-write pool: mark-read / mark-all-read are UPDATEs, which a real
	// replica behind DATABASE_RO_URL refuses.
	notifHandler := v1.NewNotificationHandler(gen.New(rwPool), notifBrokerEarly, logger).
		WithSessionValidator(authMiddleware) // close open SSE streams once the session is revoked

	// ── Cross-device playback transfer ───────────────────────────────────────
	playbackHandler := v1.NewPlaybackHandler(gen.New(roPool), notifBrokerEarly, logger).WithTransferStore(valkeyClient)

	// ── Now Playing: who/where/why + an admin stop that works for every mode ─
	// The guard is shared by the stop endpoint (writer) and the serving paths
	// (StreamFile, transcode Start, progress beacons) that refuse a stopped
	// (user, item, client) for a short window.
	itemHandler.WithPlaybackStops(playbackStops)
	nativeTranscodeHandler.WithPlaybackStops(playbackStops)
	downloadsHandler.WithPlaybackStops(playbackStops)
	nativeSessionsHandler.
		WithUsers(gen.New(roPool)).
		WithFiles(mediaSvc).
		WithPlayDecisions(playDecisions).
		WithPlaybackStops(playbackStops).
		WithTerminator(nativeTranscodeHandler).
		WithSyncBroker(notifBrokerEarly).
		WithAudit(auditLogger)

	// ── Maintenance (admin one-shot operations) ──────────────────────────────
	maintenanceHandler := v1.NewMaintenanceHandler(libSvc, rwMQ, logger)
	expectedSchemaVersion, err := dbmigrations.Highest()
	if err != nil {
		logger.Error("scan embedded migrations for schema version", "err", err)
		os.Exit(1)
	}
	backupHandler := v1.NewBackupHandler(cfg.DatabaseURL, expectedSchemaVersion, dbmigrations.FS, logger).
		WithAudit(auditLogger).WithReauth(authSvc).WithDownloadTickets(valkeyClient)

	// ── Media-request workflow + arr-services admin ──────────────────────────
	// Requests fan out to the arr instances configured in the arr_services
	// table (multi-instance from day one — separate 4K Radarr alongside the
	// 1080p one, etc.). The TMDB agent is consulted both for the title
	// snapshot at create time and to resolve TVDB ids for Sonarr lookups.
	requestsTMDB := &requestsTMDBAdapter{agentFn: agentFn}
	requestsSvc := requests.NewService(gen.New(rwPool), requestsTMDB, notifServiceEarly, logger).
		WithEncryptor(encryptor).
		WithQuotaDefaults(v1.RequestQuotaDefaults(settingsSvc))
	requestsHandler := v1.NewRequestHandler(requestsSvc, logger).WithAudit(auditLogger)
	arrServicesHandler := v1.NewArrServicesHandler(gen.New(rwPool), logger).
		WithAudit(auditLogger).
		WithEncryptor(encryptor)
	podcastHandler := v1.NewPodcastHandler(podcastSvc, logger).WithAudit(auditLogger)
	// Imports from Plex / Jellyfin / Emby. Imported plays go into their own
	// month partitions, so the retention sweep drops them on time.
	importSvc := serverimport.New(ctx, gen.New(rwPool),
		func(ctx context.Context, month time.Time) error {
			return worker.EnsureWatchEventsPartition(ctx, rwPool, month)
		},
		(&hotRetainMonths{cfg: cfg}).RetainMonths, logger)
	importHandler := v1.NewImportHandler(importSvc, gen.New(rwPool), logger).WithAudit(auditLogger)
	// Discover reuses the same adapter so admins toggling the TMDB key
	// flow through to search results without a server restart.
	discoverHandler := v1.NewDiscoverHandler(gen.New(roPool), requestsTMDB, requestsSvc, logger).
		// Scope the in-library flag to the caller's grants + rating ceiling,
		// so Discover can't answer "does this title exist on the server" for
		// content the caller has no other way to see.
		WithAccess(libSvc).
		// The TMDB catalogue is for picking something to request: an account
		// with requesting switched off gets 403 REQUESTS_DISABLED instead.
		WithRequestGate(requestsSvc).
		// Season-level requests: the season picker and missing_seasons.
		WithSeasons(requestsTMDB, gen.New(roPool))
	// Upcoming calendar: fans out to the same arr_services, filtered per
	// caller by rating ceiling and by the library each *arr folder maps into
	// (non-admins see only entries attributable to a library they can see).
	upcomingHandler := v1.NewUpcomingHandler(gen.New(roPool), libSvc, libSvc, settingsSvc, logger).
		WithEncryptor(encryptor)
	// "Report a problem" + admin Library health / re-grab. A report notifies
	// every admin; closing one notifies the reporter; admin actions are
	// audited; re-grab opens sealed arr_services keys with the encryptor.
	issuesHandler := v1.NewIssueHandler(gen.New(rwPool), libSvc, logger).
		WithNotifier(notifServiceEarly).
		WithAudit(auditLogger).
		WithEncryptor(encryptor)
	// Back-fill the scan enqueuer so post-scan goroutines can settle
	// any media-requests whose download just landed, and let the arr
	// webhook also fire a reconcile on Download events.
	libEnqueuer.requestsSvc = requestsSvc
	arrHandler.WithRequestReconciler(requestsSvc)
	// Grab / import / failure webhooks refresh the affected requests' live
	// download state right away (between arr_request_sync runs).
	arrHandler.WithDownloadSyncer(requestsSvc)

	// Similar artists and instant mixes cache each music library's artist
	// statistics; a finished scan drops that library's copy.
	musicHandler := v1.NewMusicHandler(gen.New(roPool), logger).WithLibraryAccess(libSvc)
	linkedCopied = musicHandler.LibraryScanned
	libEnqueuer.scanned = musicHandler

	// Start watching all libraries that already exist (from a previous run).
	// Deliberately AFTER every late-bound libEnqueuer field (webhookDispatcher,
	// trickplay, newContent, requestsSvc, scanned) is assigned: a watcher's directory
	// scan goroutine reads those fields without a lock, so starting watchers
	// earlier raced those writes (TestLibraryWatchersStartAfterEnqueuerWiring).
	//
	// In the background: adding the watches reads every folder of every
	// library, which took three minutes after a reboot on a large one, and
	// the server isn't listening yet (TestLibraryWatchersDoNotHoldUpStartup).
	// One library after another, to go easy on the disks.
	if existingLibs, err := libSvc.List(ctx); err == nil {
		go func() {
			for _, lib := range existingLibs {
				if !lib.Linked() {
					libEnqueuer.watchLibrary(lib.ID, lib.Paths)
				}
			}
		}()
	} else {
		logger.Warn("could not load libraries for fs watching", "err", err)
	}

	// ── Scheduler (cron-driven admin tasks) ──────────────────────────────────
	// Registry holds handler implementations keyed by task_type. Built-ins
	// are registered here; future plugin-provided handlers register against
	// the same registry.
	schedRegistry := scheduler.NewRegistry()
	schedRegistry.Register("backup_database",
		scheduler.NewBackupHandler(cfg.DatabaseURL).WithAllowedDirs(cfg.BackupAllowedDirs))
	libIDLister := scheduler.LibraryListerFunc(func(ctx context.Context) ([]uuid.UUID, error) {
		libs, err := libSvc.List(ctx)
		if err != nil {
			return nil, err
		}
		ids := make([]uuid.UUID, 0, len(libs))
		for _, l := range libs {
			if !l.Linked() {
				ids = append(ids, l.ID)
			}
		}
		return ids, nil
	})
	schedRegistry.Register("scan_library", scheduler.NewScanHandler(libEnqueuer, libIDLister))
	schedRegistry.Register("ocr_subtitles", scheduler.NewOCRHandler(
		mediaSvc,
		subtitleSvc,
		libIDLister,
		&ocrExistsChecker{q: gen.New(roPool)},
	))
	// EPG refresh: wakes every few minutes and pulls any EPG source
	// whose last_pull_at + refresh_interval_min is in the past.
	schedRegistry.Register("epg_refresh", scheduler.NewEPGRefreshHandler(liveTVSvc))
	// DVR matcher runs every minute, scans enabled schedules against
	// the upcoming EPG window, and upserts scheduled recordings.
	schedRegistry.Register("dvr_match", scheduler.NewDVRMatcherHandler(dvrSvc))
	// Retention purge runs daily off-peak, deletes recordings past
	// their schedule's retention_days window + the files on disk.
	schedRegistry.Register("dvr_retention", scheduler.NewDVRRetentionHandler(dvrSvc))
	// Periodic art-refresh sweep: catches partially-enriched libraries
	// that scanned before the operator added a TMDB key, after the
	// agent recovered from a transient outage, etc. Runs every couple
	// of hours so the recovery window is "by morning" not "operator
	// goes hunting for an admin endpoint". Each poster-less item rests a
	// day after an attempt (the task's retry_after_hours), longest-waiting
	// first, so a large backlog rotates instead of the newest 200 titles
	// being re-run every tick.
	//
	// WithArtVerification adds the dangling-reference sweep: a stored
	// poster_path whose file has since vanished (release upgrade rewrote
	// the folder, operator deleted poster.jpg) 404s on every client until
	// cleared — and neither the missing-art query (poster IS NULL) nor the
	// scanner's enrich gate (poster set ⇒ enriched) can see it. The stat
	// goes through the artwork manager's media store so object-storage
	// installs resolve the same backend the /artwork/* route serves from.
	// It is the store's plain Stat, not StatFile: the sweep also stats the
	// poster's folder, and Local reports a directory as IsDir.
	//
	// Each item's paths resolve against its own library's roots only. The
	// sweep is skipped on object storage: directory keys never exist there,
	// so a missing poster can't be told from an unreachable folder and the
	// walk was one wasted HEAD per stored poster and fanart every run.
	artLibraryRoots := func() map[uuid.UUID][]string {
		libs, err := libList.Libraries(context.WithoutCancel(ctx))
		if err != nil {
			return nil
		}
		m := make(map[uuid.UUID][]string, len(libs))
		for _, lib := range libs {
			m[lib.ID] = lib.Paths
		}
		return m
	}
	schedRegistry.Register("refresh_missing_art",
		scheduler.NewRefreshMissingArtHandler(mediaSvc, metaAgent, logger).
			WithSharedArt(metaAgent).
			WithArtVerification(mediaSvc, artLibraryRoots, func(ctx context.Context, absPath string) (mediastore.FileInfo, error) {
				return artworkMgr.Store().Stat(ctx, absPath)
			}, func() bool { return mediastore.IsLocal(artworkMgr.Store()) }))
	schedRegistry.Register("music_metadata", scheduler.NewMusicMetadataHandler(metaAgent))
	// Deep-decode integrity probe: spot-decodes a few frames at several
	// offsets of each video file with the software decoder and marks the
	// media_files row ok/damaged, so fake/damaged releases (header parses,
	// bitstream doesn't — the "green movie" QA case) get a clear "file is
	// damaged" verdict instead of users retrying an unplayable title.
	// Seeded DISABLED below — opt-in via the Tasks UI, since spot-decoding
	// costs real CPU+I/O per file on large libraries.
	integrityProbe := func(ctx context.Context, path string, durationMS int64) (string, *string, error) {
		rep, err := scanner.CheckIntegrity(ctx, path, durationMS)
		if err != nil {
			return "", nil, err
		}
		return rep.Status, rep.Detail, nil
	}
	schedRegistry.Register("integrity_probe", scheduler.NewIntegrityProbeHandler(mediaSvc, integrityProbe, logger))
	// The same probe, on by default but only for files a failed play flagged
	// (the transcode worker queues them: ffmpeg failed after every retry, or
	// the hardware pipeline put out dead chroma). Run on the master below.
	integritySuspects := scheduler.NewIntegritySuspectDrainer(sessionStore, mediaSvc, integrityProbe, logger)
	// Loudness analysis for music without ReplayGain tags: measures EBU
	// R128 loudness + true peak with ffmpeg and writes ReplayGain 2.0 track
	// and album values, marked 'analyzed' (tag values are never touched).
	// Runs here, not on the transcode fleet. Object-storage sources are
	// read through a short-lived signed URL, like the scanner's ffprobe.
	// Seeded DISABLED below, like the integrity probe.
	schedRegistry.Register("loudness_analysis", scheduler.NewLoudnessAnalysisHandler(
		loudnessStore{q: gen.New(rwPool)},
		func(ctx context.Context, path string) (loudness.Measurement, error) {
			// SourceURL reads the object first and refuses a manifest, which
			// ffmpeg would otherwise follow over the network.
			src, err := mediastore.SourceURL(ctx, mediaStoreProvider, path, time.Hour)
			if err != nil {
				return loudness.Measurement{}, err
			}
			if src == "" {
				src = path
			}
			return loudness.Measure(ctx, src)
		},
		logger))
	// Nightly seek-bar thumbnail backfill for trickplay-enabled libraries:
	// oldest items first within a time budget, through the same single
	// worker slot as post-scan generation (seeded enabled below).
	schedRegistry.Register("trickplay_backfill",
		scheduler.NewTrickplayBackfillHandler(trickplayPlanner, logger))
	// Face detection in photo libraries (opt-in, seeded disabled below):
	// each photo's display file is decoded upright at 1024 px and searched
	// with the pure-Go cascade in internal/faces. Matching is manual.
	if faceDetector, err := faces.New(faces.Options{}); err != nil {
		logger.Warn("face detector unavailable", "err", err)
	} else {
		schedRegistry.Register("face_detection", scheduler.NewFaceDetectionHandler(
			photoFaceStore{q: gen.New(rwPool)},
			func(ctx context.Context, itemID uuid.UUID) ([]faces.Box, error) {
				files, err := mediaSvc.GetFiles(ctx, itemID)
				if err != nil {
					return nil, err
				}
				paths := make([]string, len(files))
				for i, f := range files {
					paths[i] = f.FilePath
				}
				src := scanner.PhotoDisplayPath(paths)
				if src == "" {
					return nil, fmt.Errorf("photo %s has no file", itemID)
				}
				img, err := photoImageSrv.DecodeUpright(ctx, src, 1024)
				if err != nil {
					return nil, err
				}
				return faceDetector.Detect(img)
			},
			logger))
	}
	// Chapter thumbnails for items whose sprites predate them (opt-in, seeded
	// disabled below); new and regenerated sprites get them with the run.
	schedRegistry.Register("chapter_thumbnails",
		scheduler.NewChapterThumbsHandler(trickplaySvc, logger))
	// Converted-download cache: expiry, size limit, orphans (seeded enabled).
	schedRegistry.Register("download_cache_cleanup",
		scheduler.NewDownloadCacheCleanupHandler(
			downloads.NewCleaner(rwPool, downloadRoot, int64(cfg.DownloadCacheMaxGB)<<30, logger).
				WithOptimized(optimizedRoot)))
	// Nightly franchise-collection pass: bounded TMDB-collection backfill for
	// movies enriched before franchise tracking, stale-snapshot refresh, and a
	// DB-only reconcile (seeded enabled below).
	schedRegistry.Register("franchise_collections",
		scheduler.NewFranchiseCollectionsHandler(franchiseSvc, logger))
	// Rebuild the watch_plays materialized view off the request path so the
	// analytics dashboard reads a cheap indexed copy instead of recomputing a
	// full-history lead() window on every load (migration 00004).
	schedRegistry.Register("refresh_watch_plays",
		scheduler.NewRefreshWatchPlaysHandler(rwPool, logger))
	// Live Radarr/Sonarr download state for in-flight media requests, plus
	// the once-per-failure "download failed" notices (seeded every 5 min).
	schedRegistry.Register("arr_request_sync",
		scheduler.NewArrRequestSyncHandler(requestsSvc))
	// Smart (rule-based) collections follow their rules; NFO-imported
	// collections pick up edited movie.nfo files.
	schedRegistry.Register("smart_collections",
		scheduler.NewSmartCollectionsHandler(smartCollections))
	schedRegistry.Register("nfo_collections",
		scheduler.NewNFOCollectionsHandler(nfoCollections))
	// Podcast subscriptions: re-read every feed, download new episodes where
	// auto-download is on, apply retention (seeded hourly).
	schedRegistry.Register("podcast_refresh", scheduler.NewPodcastRefreshHandler(podcastSvc))
	schedRegistry.Register("digest_send", scheduler.NewDigestSendHandler(digestSvc))
	schedRegistry.Register("external_ratings", scheduler.NewExternalRatingsHandler(
		externalratings.New(gen.New(rwPool), settingsSvc, logger)))
	// Missing subtitles for new movies and episodes, from OpenSubtitles, when
	// an admin turned automatic downloads on (seeded every 6 hours).
	schedRegistry.Register("subtitle_auto_download", scheduler.NewSubtitleAutoDownloadHandler(subtitleAuto))
	// Retention: expired sessions, spent/expired password-reset links, old
	// notifications and run history (seeded hourly). Runs here so a
	// server-only install cleans up too; cmd/worker's hourly session purge
	// is the same idempotent delete.
	schedRegistry.Register("retention_purge", scheduler.NewRetentionHandler(settledRetention{gen.New(rwPool), box}))
	// Static-ABR pre-encode (HA roadmap §5). Off by default — wired only when
	// STATIC_ABR_ENABLED is set, since each pass spawns ffmpeg encodes and is
	// really worthwhile only with object storage + a CDN. It pre-encodes the
	// hottest titles' ABR ladders to the media store so their segments serve
	// statically instead of from the live-transcode fleet.
	if cfg.StaticABREnabled {
		staticEnc := preencode.New(mediaStoreProvider, cfg.StaticABRRoot, "ffmpeg", 6 /*seg sec*/, 0 /*no height cap*/, logger)
		staticSvc := staticabr.NewService(
			// A nightly 90-day aggregate: not held to the read pool's 30 s
			// statement_timeout, which is for request reads (db.LongReads).
			staticPopularity{q: gen.New(db.LongReads(roPool, db.BackgroundReadTimeout))},
			staticResolver{media: mediaSvc},
			// The encoder's own checker: same store and STATIC_ABR_ROOT
			// prefix it writes under, so finished ladders are seen.
			staticEnc.Checker(),
			staticEnc,
			3 /*min plays*/, 10 /*titles per run*/, logger,
		)
		schedRegistry.Register("static_abr_preencode", scheduler.NewStaticABRPreencodeHandler(staticSvc))
		// Serve pre-encoded ladders from the store on the playback path.
		nativeTranscodeHandler.WithStaticABR(cfg.StaticABRRoot)
		// Local time (see seedSystemTasks): keep the seeded first fire on the same
		// wall-clock the steady-state scheduler will use.
		if next, err := scheduler.NextRun("17 4 * * *", time.Now()); err == nil {
			if err := gen.New(rwPool).EnsureSystemTask(ctx, gen.EnsureSystemTaskParams{
				Name:      "Static-ABR pre-encode",
				TaskType:  "static_abr_preencode",
				CronExpr:  "17 4 * * *", // daily, off-peak
				Enabled:   true,
				NextRunAt: pgtype.Timestamptz{Time: next, Valid: true},
			}); err != nil {
				logger.WarnContext(ctx, "seed static_abr task", "err", err)
			}
		}
		logger.InfoContext(ctx, "static-ABR pre-encode enabled", "root", cfg.StaticABRRoot)
	}
	// Seed the scheduled_tasks rows our handlers depend on. Idempotent:
	// admin edits to existing rows are preserved (EnsureSystemTask uses
	// WHERE NOT EXISTS on task_type), so this is safe on every boot.
	// Without it, a fresh install has handlers registered in memory but
	// nothing to trigger them — DVR silently stops recording.
	seedSystemTasks(ctx, gen.New(rwPool), logger)
	if cfg.Outpost {
		if err := gen.New(rwPool).DropBackupTask(ctx); err != nil {
			logger.WarnContext(ctx, "outpost: drop the backup task", "err", err)
		}
	}
	// Task-role plugins: one plugin_task row each, created with the plugin;
	// the sync adds rows for plugins registered before v2.7 and drops rows
	// whose plugin is gone.
	schedRegistry.Register(plugin.TaskTypePlugin, scheduler.NewPluginTaskHandler(taskPlugins))
	if err := pluginRegistry.SyncTasks(ctx); err != nil {
		logger.WarnContext(ctx, "sync plugin tasks", "err", err)
	}
	sched := scheduler.New(scheduler.NewPgxQuerier(rwPool), schedRegistry, logger).
		OnResult(func(ctx context.Context, t scheduler.Task, runErr error) {
			notifyAgents.TaskResult(ctx, t.ID, t.Name, t.Type, runErr) // task_failed / backup_failed
		})
	tasksHandler := v1.NewTasksHandler(gen.New(rwPool), schedRegistry, logger)

	// Jobs status feed — drives the frontend "scanning…", "N items
	// missing art", "N items unmatched" banner. Reads from the live
	// scanEnqueuer for in-flight scans and from mediaSvc for the
	// snapshot counts; both are cheap. Mounted at /api/v1/jobs.
	jobsHandler := v1.NewJobsHandler(libEnqueuer, mediaSvc, &jobsLibNamer{libSvc: libSvc}, logger).
		WithLibraryAccess(libSvc) // non-admins see only their own libraries' scans

	// ── People (cast/crew) handler — lazy TMDB fetch on first item-detail
	// view. peopleSvc itself is constructed earlier (above the items
	// handler) so the items handler can wire it as a credits refresher.
	peopleHandler := v1.NewPeopleHandler(peopleSvc, &peopleItemLookup{
		svc:      mediaSvc,
		agentFn:  agentFn,
		enricher: metaAgent,
		linked:   notLookedUp,
		logger:   logger,
	}, logger).WithLibraryAccess(libSvc)
	studioHandler := v1.NewStudioHandler(studioSvc, logger).WithLibraryAccess(libSvc)

	// ── Router ────────────────────────────────────────────────────────────────
	var linkedArt func(ctx context.Context, relPath string) error
	if links.art != nil {
		linkedArt = links.art.Ensure
	}
	var outpostPins *v1.OutpostPinsHandler
	var outpostHome *v1.OutpostHomeHandler
	if links.share != nil && !cfg.Outpost {
		outpostPins = v1.NewOutpostPinsHandler(links.share, gen.New(rwPool).GetCollection, logger)
		if links.manager != nil {
			outpostHome = v1.NewOutpostHomeHandler(links.share, v1.ConnectedFrom(links.manager), logger)
		}
	}
	h := &api.Handlers{
		LinkedArt:       linkedArt,
		Library:         libHandler,
		Webhook:         webhookHandler,
		Auth:            authHandler,
		TOTP:            totpHandler,
		User:            userHandler,
		UserSessions:    userSessionsHandler,
		APIKeys:         apiKeyHandler,
		FS:              fsHandler,
		Settings:        settingsHandler,
		Analytics:       analyticsHandler,
		NativeSessions:  nativeSessionsHandler,
		Hub:             hubHandler,
		Search:          searchHandler,
		History:         historyHandler,
		UserStats:       userStatsHandler,
		Digest:          digestHandler,
		Items:           itemHandler,
		ItemsAdmin:      v1.NewItemBulkAdminHandler(gen.New(rwPool), logger),
		Labels:          v1.NewLabelHandler(gen.New(rwPool), logger).WithAudit(auditLogger).WithCacheInvalidator(hubHandler),
		Music:           musicHandler,
		WatchStatus:     v1.NewWatchStatusHandler(watchStatusSvc, logger).WithItemGate(gen.New(rwPool), libSvc).WithWatchlist(gen.New(rwPool)),
		Audiobook:       v1.NewAudiobookHandler(gen.New(rwPool), libSvc, logger),
		WatchState:      watchStateHandler,
		Photos:          photosHandler,
		Books:           booksHandler,
		ReadingProgress: v1.NewReadingProgressHandler(gen.New(rwPool), libSvc, logger),
		// OPDS catalog for e-reader apps; gated by the same downloads toggle
		// as /media/download, which its acquisition links point at.
		OPDS: v1.NewOPDSHandler(gen.New(roPool), tokenMaker, logger).
			WithLibraryAccess(libSvc).
			WithDownloadGate(settingsSvc).
			WithArtworkStore(artworkMgr.Store),
		UserExport: v1.NewUserExportHandler(gen.New(rwPool), logger).
			WithLibraryAccess(libSvc).
			WithAudit(auditLogger),
		SubtitleAuto:    subtitleAutoHandler,
		Trickplay:       trickplayHandler,
		Subtitles:       subtitleHandler,
		NativeTranscode: nativeTranscodeHandler,
		Collections:     v1.NewCollectionHandler(gen.New(rwPool), logger).WithLibraryAccess(libSvc).WithFranchise(gen.New(rwPool), requestsSvc).WithManual(gen.New(rwPool), smartCollections),
		Playlists:       v1.NewPlaylistHandler(gen.New(rwPool), logger).WithLibraryAccess(libSvc).WithM3U(gen.New(rwPool)),
		PhotoAlbums:     v1.NewPhotoAlbumHandler(gen.New(rwPool), logger).WithLibraryAccess(libSvc),
		PhotoPeople:     photoPeopleHandler,
		LiveTV:          liveTVHandler,
		Lyrics:          lyricsHandler,
		Arr:             arrHandler,
		OIDCAuth:        oidcAuthHandler,
		SAMLAuth:        samlAuthHandler,
		LDAPAuth:        ldapAuthHandler,
		Audit:           auditHandler,
		Email:           emailHandler,
		PasswordReset:   passwordResetHandler,
		Invite:          inviteHandler,
		Notifications:   notifHandler,
		Playback:        playbackHandler,
		Scrobble:        scrobbleHandler,
		WatchLimit:      watchLimitHandler,
		Maintenance:     maintenanceHandler,
		Backup:          backupHandler,
		Tasks:           tasksHandler,
		Jobs:            jobsHandler,
		People:          peopleHandler,
		Studios:         studioHandler,
		Plugins:         pluginHandler,
		Pair:            pairHandler,
		Logs:            v1.NewLogsHandler(logBuffer),
		Debug:           v1.NewDebugHandler(logger).WithExplain(roPool),
		Capabilities:    capabilitiesHandler,
		ArrServices:     arrServicesHandler,
		Podcasts:        podcastHandler,
		Downloads:       downloadsHandler,
		Optimize:        optimizeHandler,
		RemoteAccess:    remoteAccessHandler,
		Links:           links.handler,
		Linked:          links.servers,
		Sources:         linkSources,
		LinkRelay:       links.relay,
		Outpost:         outpostHandler,
		Shelf:           shelfHandler,
		OutpostPins:     outpostPins,
		OutpostHome:     outpostHome,
		Imports:         importHandler,
		Requests:        requestsHandler,
		Discover:        discoverHandler,
		Upcoming:        upcomingHandler,
		Issues:          issuesHandler,
		Favorites:       favoritesHandler,
		StreamTracker:   streamTracker,
		Artwork:         artworkMgr,
		ArtworkRoots:    artworkRootsFn,
		LibraryAccess:   libSvc,
		// Resolves an artwork file's owning content rating so the artwork
		// server can enforce the per-user ceiling (see router.go). Read-only
		// pool. Returns found=false only when the path maps to no item in the
		// library — the route treats that as unrated (rank 4, most
		// restrictive) for a capped caller rather than as permission to serve.
		// A query error is reported the same way, so a database blip cannot
		// silently open the ceiling.
		ArtworkContentRating: func(ctx context.Context, libraryID uuid.UUID, relPath string) (string, bool) {
			rating, err := gen.New(roPool).GetArtworkContentRating(ctx, gen.GetArtworkContentRatingParams{
				LibraryID: libraryID,
				ArtPath:   relPath,
			})
			if err != nil {
				return "", false
			}
			// The query COALESCEs NULL to '', so a row means "known item";
			// '' means "known but unrated", which ranks most-restrictive.
			return rating, true
		},
		// Label half of the artwork gate. A query error refuses, like the
		// rating hook above, so a database blip can't lift a restriction.
		ArtworkLabelsPermitted: func(ctx context.Context, libraryID uuid.UUID, relPath string, labels itemlabel.Filter) bool {
			ok, err := gen.New(roPool).ArtworkLabelsPermitted(ctx, gen.ArtworkLabelsPermittedParams{
				LibraryID:     libraryID,
				ArtPath:       relPath,
				BlockedLabels: labels.BlockedArg(),
				AllowedLabels: labels.AllowedArg(),
			})
			return err == nil && ok
		},
		LabelGate: gen.New(roPool),
		// Closure (not a static bool copy) so the artwork handler picks
		// up admin-UI toggles of public_asset_cache without a restart —
		// system_settings.applyToConfig mutates cfg.PublicAssetCache on
		// every settings save, and this captures cfg by pointer.
		PublicAssetCache:   func() bool { return cfg.PublicAssetCache },
		Logger:             logger,
		Metrics:            metrics,
		Auth_mw:            authMiddleware,
		Impersonate:        &impersonationAdapter{q: gen.New(rwPool)},
		ViewAsAuditor:      &viewAsAuditAdapter{audit: auditLogger},
		RateLimiter:        rateLimiter,
		CORSAllowedOrigins: corsAllowedOrigins,
		DevFrontendURL:     cfg.DevFrontendURL,
		NotificationAgents: notifyAgentsHandler,
	}
	if keeper != nil {
		h.Kept = keeper
	}
	// Fail fast if a security-critical handler was built without its
	// per-library access checker — a nil checker fails open (serves every
	// library), so a forgotten .WithLibraryAccess() wiring must not boot.
	if err := h.ValidateLibraryAccess(); err != nil {
		logger.Error("startup: per-library access wiring check failed", "err", err)
		os.Exit(1)
	}
	// The same for the checks that arrive through optional setters (watch
	// limit, admin stop, stream cap, downloads toggle, restore step-up): a
	// nil one skips its check, so a forgotten setter must not boot either.
	if err := h.ValidateSecurityDeps(); err != nil {
		logger.Error("startup: security dependency wiring check failed", "err", err)
		os.Exit(1)
	}
	// Trusted-proxy allowlist for X-Forwarded-*. A typo must fail startup
	// rather than silently trust nothing (breaking a proxied deployment)
	// or fall back to trusting everything.
	if err := middleware.SetTrustedProxies(cfg.TrustedProxies); err != nil {
		logger.Error("startup: TRUSTED_PROXIES is invalid", "err", err)
		os.Exit(1)
	}
	if !middleware.TrustedProxiesConfigured() {
		logger.Warn("TRUSTED_PROXIES is unset: X-Forwarded-* is accepted from ANY " +
			"loopback or private-range peer. On a LAN install that is every client, " +
			"which lets one forge X-Forwarded-For to rotate its rate-limit key or the " +
			"audit-log IP. Set TRUSTED_PROXIES to your reverse proxy address.")
	}
	router := api.NewRouter(h)

	// ── Health endpoints ──────────────────────────────────────────────────────
	// Migration status fn: checks at startup AND on every /health/ready call,
	// so an operator who runs `docker exec ... goose up` sees the gate clear
	// without a container restart. Failures (e.g. goose_db_version missing on
	// a fresh DB) are reported as "unknown" rather than blocking readiness.
	// Both checks also hand the applied version to the capabilities provider,
	// whose schema-gated flags follow it (a failed check leaves it as it was);
	// followSchemaVersion re-runs migrationStatusFn every minute as well, for
	// deployments whose probes only hit /health/live.
	versionQuerier := &db.PingablePool{Pool: rwPool}
	migrationStatusFn := func() (expected, applied, pending int64, ok bool) {
		ctx, cancel := context.WithTimeout(context.Background(), 750*time.Millisecond)
		defer cancel()
		st, err := observability.CheckMigrations(ctx, versionQuerier, dbmigrations.FS)
		if err != nil {
			return 0, 0, 0, false
		}
		capsProvider.setSchemaVersion(st.Applied)
		return st.Expected, st.Applied, st.Pending, true
	}
	if st, err := observability.CheckMigrations(context.Background(), versionQuerier, dbmigrations.FS); err != nil {
		logger.Warn("could not check migration status at startup", "err", err)
	} else {
		capsProvider.setSchemaVersion(st.Applied)
		if st.Pending > 0 {
			logger.Error("schema is behind code — run `goose up` against the DB before serving traffic",
				"applied", st.Applied, "expected", st.Expected, "pending", st.Pending)
		} else {
			logger.Info("migration status", "applied", st.Applied, "expected", st.Expected)
		}
	}

	liveH, readyH := observability.HealthHandler(
		versionQuerier,
		valkeyClient,
		migrationStatusFn,
		logger,
	)

	mainMux := http.NewServeMux()
	mainMux.Handle("/", router)
	mainMux.HandleFunc("/health/live", liveH)
	mainMux.HandleFunc("/health/ready", readyH)
	// Build provenance — what commit + build time is actually running, plus the
	// Go runtime. Stamped by ldflags (Makefile / Dockerfile build-args); reads
	// "dev"/"unknown" on an un-stamped local build. Lets a deploy be verified
	// with one curl instead of inferring the build from behaviour.
	// The public listener reports only the release version (also on
	// /system/capabilities, which native clients need). The exact build time and
	// Go runtime version — useful to an attacker matching a build to known
	// stdlib advisories — are served on the operator-only metrics port instead.
	mainMux.HandleFunc("/health/version", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{
			"version": version,
		})
	})
	// Multi-site DR surface: this node's site, Postgres role (primary/standby),
	// and replication lag (HA roadmap §6). Read by operators / geo-routing.
	mainMux.HandleFunc("/health/cluster", observability.ClusterStatusHandler(cfg.SiteID, rwPool, logger))

	// ── Metrics server (separate port, ADR) ──────────────────────────────────
	metricsMux := http.NewServeMux()
	metricsMux.Handle("/metrics", observability.MetricsHandler(promReg))
	metricsMux.HandleFunc("/health/live", liveH)
	// Full build identity for operators (loopback/firewalled metrics port).
	metricsMux.HandleFunc("/health/version", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{
			"version":    version,
			"build_time": buildTime,
			"go":         runtime.Version(),
		})
	})

	// pprof handlers — registered on the metrics port (NOT the public
	// API port) so they share the same operator-only attack surface
	// as Prometheus scrapes. Operators expose this port to the
	// monitoring network, never to the internet.
	//
	// Endpoints (under /debug/pprof/):
	//   - heap, allocs       — RSS / allocation profiling
	//   - goroutine          — find leaked goroutines + blocked sites
	//   - profile?seconds=30 — CPU sampling profile
	//   - trace?seconds=5    — execution trace for blocking analysis
	//
	// Registering by hand instead of `_ "net/http/pprof"` so the
	// handlers attach to our metricsMux, not the global DefaultServeMux
	// (which the API server doesn't use either way).
	metricsMux.HandleFunc("/debug/pprof/", httppprof.Index)
	metricsMux.HandleFunc("/debug/pprof/cmdline", httppprof.Cmdline)
	metricsMux.HandleFunc("/debug/pprof/profile", httppprof.Profile)
	metricsMux.HandleFunc("/debug/pprof/symbol", httppprof.Symbol)
	metricsMux.HandleFunc("/debug/pprof/trace", httppprof.Trace)

	// ── Background workers ────────────────────────────────────────────────────
	// Provider so the partition worker reads the live System ▸ Watch
	// History Retention setting on each monthly tick — admin-UI changes
	// take effect without a server restart. See
	// worker.RetainMonthsProvider for the contract.
	partitionWorker := worker.NewPartitionWorker(rwPool, &hotRetainMonths{cfg: cfg}, logger)
	periodicScanWorker := newPeriodicScanWorker(libSvc, libEnqueuer, logger)
	// masterLock ensures only one instance runs singleton workers (partition
	// maintenance, periodic scans). Any instance can take over if the
	// current master crashes — the lock TTL (15 s) bounds the failover window.
	masterLock := worker.NewMasterLock(valkeyClient, uuid.New().String(), logger)

	// ── Servers ───────────────────────────────────────────────────────────────
	apiServer := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           mainMux,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	switch {
	case dbTLSConfig != nil:
		apiServer.TLSConfig = dbTLSConfig
	case cfg.TLSEnabled():
		// Same config as the uploaded-cert path; ListenAndServeTLS adds the
		// env cert files to a clone of it.
		apiServer.TLSConfig = apiTLSConfig()
	}
	metricsServer := &http.Server{
		Addr:         cfg.MetricsAddr,
		Handler:      metricsMux,
		ReadTimeout:  10 * time.Second,
		WriteTimeout: 10 * time.Second,
	}

	// ── Start everything ──────────────────────────────────────────────────────
	g, gCtx := errgroup.WithContext(ctx)

	g.Go(func() error {
		switch {
		case cfg.TLSEnabled():
			// Env file paths win (see loadDBTLSConfig).
			logger.Info("api server listening", "addr", cfg.ListenAddr, "tls", true, "cert", cfg.TLSCertFile)
			if err := apiServer.ListenAndServeTLS(cfg.TLSCertFile, cfg.TLSKeyFile); err != nil && !errors.Is(err, http.ErrServerClosed) {
				return fmt.Errorf("api server (tls): %w", err)
			}
		case apiServer.TLSConfig != nil:
			// UI-managed cert: empty strings make ListenAndServeTLS use the
			// in-memory certificate already on apiServer.TLSConfig.
			logger.Info("api server listening", "addr", cfg.ListenAddr, "tls", true, "cert", "admin-uploaded")
			if err := apiServer.ListenAndServeTLS("", ""); err != nil && !errors.Is(err, http.ErrServerClosed) {
				return fmt.Errorf("api server (tls): %w", err)
			}
		default:
			logger.Info("api server listening", "addr", cfg.ListenAddr, "tls", false)
			if err := apiServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				return fmt.Errorf("api server: %w", err)
			}
		}
		return nil
	})

	g.Go(func() error {
		logger.Info("metrics server listening", "addr", cfg.MetricsAddr)
		if err := metricsServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			return fmt.Errorf("metrics server: %w", err)
		}
		return nil
	})

	g.Go(func() error {
		masterLock.Run(gCtx)
		return nil
	})

	g.Go(func() error {
		masterLock.RunIfMaster(gCtx, partitionWorker.Run)
		return nil
	})

	g.Go(func() error {
		masterLock.RunIfMaster(gCtx, periodicScanWorker.Run)
		return nil
	})

	g.Go(func() error {
		masterLock.RunIfMaster(gCtx, sched.Run)
		return nil
	})

	// Integrity probes for files a failed play flagged.
	g.Go(func() error {
		masterLock.RunIfMaster(gCtx, integritySuspects.Run)
		return nil
	})

	// worker_fleet_down alerts: one node watches the transcode worker registry.
	g.Go(func() error {
		masterLock.RunIfMaster(gCtx, fleetMonitor.Run)
		return nil
	})

	// Remote access port mapping: the master keeps the router's mapping (when
	// the setting is on) and removes it when it stops being master or shuts
	// down.
	g.Go(func() error {
		masterLock.RunIfMaster(gCtx, portMapper.Run)
		return nil
	})

	// Linked servers: the master holds the connections (and the router's
	// mapping for their port), so a cluster is one server to its peers.
	if links.manager != nil {
		g.Go(func() error {
			masterLock.RunIfMaster(gCtx, links.manager.Run)
			return nil
		})
		g.Go(func() error {
			masterLock.RunIfMaster(gCtx, links.relay.Run)
			return nil
		})
		g.Go(func() error {
			masterLock.RunIfMaster(gCtx, links.mapper.Run)
			return nil
		})
		g.Go(func() error {
			masterLock.RunIfMaster(gCtx, links.sync.Run)
			return nil
		})
	}
	g.Go(func() error {
		servePlayer()
		return nil
	})
	if links.extras != nil {
		g.Go(func() error {
			links.extras.Run(gCtx)
			return nil
		})
		g.Go(func() error {
			links.converter.Run(gCtx)
			return nil
		})
	}
	if keeper != nil { // an outpost is one server, not a cluster
		g.Go(func() error {
			keeper.Run(gCtx)
			return nil
		})
		g.Go(func() error {
			measureSpeed(gCtx, keeper, embeddedWorker, logger)
			return nil
		})
		g.Go(func() error {
			diary.Run(gCtx)
			return nil
		})
	}

	// Keeps the schema-gated capability flags current when nothing polls
	// /health/ready. Runs on every instance: each has its own provider.
	g.Go(func() error {
		followSchemaVersion(gCtx, schemaVersionRefreshInterval, migrationStatusFn)
		return nil
	})

	// Trickplay generation worker. Runs on every instance (each drains what
	// its own scans and admin requests queued); returns once the in-flight
	// item has been cancelled and its row reset, before the pools close.
	g.Go(func() error {
		trickplayQueue.Run(gCtx)
		return nil
	})

	g.Go(func() error {
		if err := downloadRunner.Run(gCtx); err != nil {
			logger.Warn("download conversion runner exited", "err", err)
		}
		return nil
	})

	if embeddedWorker != nil {
		g.Go(func() error {
			if err := embeddedWorker.Start(gCtx); err != nil {
				logger.Warn("transcode worker exited", "err", err)
			}
			return nil
		})
	}

	// LAN discovery — UDP listener so native clients (TVs, phones) can
	// auto-discover this server on the local network. Best-effort: if the
	// port is already in use we log and move on rather than failing startup.
	if cfg.DiscoveryEnabled {
		discInfo := func() discovery.ServerInfo {
			return discovery.ServerInfo{
				ServerName: cfg.ServerName,
				MachineID:  machineID,
				Version:    version,
				HTTPURL:    baseURL,
			}
		}
		discListener := discovery.NewListener(cfg.DiscoveryPort, discInfo, logger)
		g.Go(func() error {
			if err := discListener.Run(gCtx); err != nil {
				logger.Warn("discovery listener exited", "err", err)
			}
			return nil
		})
	}

	// Graceful shutdown on context cancellation (SIGTERM/SIGINT).
	g.Go(func() error {
		<-gCtx.Done()
		logger.Info("shutdown signal received")

		shutdownCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()

		if err := apiServer.Shutdown(shutdownCtx); err != nil {
			logger.Error("api server shutdown error", "err", err)
		}
		if err := metricsServer.Shutdown(shutdownCtx); err != nil {
			logger.Error("metrics server shutdown error", "err", err)
		}
		// Stop plugin workers after the HTTP servers so we don't drop
		// in-flight notifications triggered by requests already in progress.
		pluginDispatcher.Close()
		metadataPlugins.Close()
		taskPlugins.Close()
		// Release the subtitle handler's background OCR-sweep goroutine.
		subtitleHandler.Close()
		return nil
	})

	if err := g.Wait(); err != nil && !errors.Is(err, context.Canceled) {
		return err
	}
	logger.Info("server stopped")
	return nil
}

// resolveMachineID returns the server's stable public identifier, persisting it
// in settings on first boot so it is decoupled from the master SECRET_KEY.
//
// The old code derived it as uuid.NewSHA1(NameSpaceDNS, SECRET_KEY) on every
// boot, publishing a bare hash of the secret on the (unauthenticated)
// capabilities endpoint, UDP discovery, and webhook payloads. To avoid breaking
// already-deployed servers (clients, webhook consumers and discovery key off
// the identifier), an EXISTING install — one that already has users — keeps its
// historical derived value; a brand-new install (no users yet) gets a fresh
// random id with no relationship to the secret. After this one-time seed the id
// is read from storage, so a later key rotation no longer changes it.
func resolveMachineID(ctx context.Context, settingsSvc *settings.Service, q *gen.Queries, secretKey string, logger *slog.Logger) string {
	if id := settingsSvc.MachineID(ctx); id != "" {
		return id
	}
	n, err := q.CountUsers(ctx)
	if err != nil {
		// Can't tell fresh-vs-existing. Do NOT guess-and-persist: minting a fresh
		// random id for what is actually an existing install would permanently
		// change the machine identity and break paired clients, webhooks and
		// discovery. Fall back to the legacy derived id for THIS run only
		// (preserves an existing install's identity) and leave settings unwritten
		// so the next healthy boot seeds the correct value.
		logger.Warn("machine_id: count users failed; using legacy derived id for this run without persisting", "err", err)
		return uuid.NewSHA1(uuid.NameSpaceDNS, []byte(secretKey)).String()
	}
	var id string
	if n > 0 {
		// Existing install: preserve identity (paired clients / webhooks / discovery).
		id = uuid.NewSHA1(uuid.NameSpaceDNS, []byte(secretKey)).String()
		logger.Info("machine_id: seeding persisted value from legacy derived id (existing install)")
	} else {
		// Fresh install: random id, no coupling to the secret key.
		id = uuid.NewString()
		logger.Info("machine_id: generated fresh random id (new install)")
	}
	if err := settingsSvc.SetMachineID(ctx, id); err != nil {
		logger.Warn("machine_id: persist failed; using value in-memory for this run", "err", err)
	}
	return id
}

// scanEnqueuer implements library.ScanEnqueuer and scanner.WatchTrigger.
// It manages per-library filesystem watchers and drives the real scanner.
// jobsLibNamer adapts library.Service to the v1.JobsLibraryNamer
// interface so the JobsHandler can decorate in-flight scan UUIDs with
// human-readable library names ("scanning Movies…" beats "scanning
// 5a8ac716-…"). NameOf returns ("", false) when the library can't be
// resolved — JobsHandler treats that as "fall through to the UUID",
// so a transient lookup failure doesn't black out the response.
// hotRetainMonths adapts *config.Config to worker.RetainMonthsProvider so the
// partition worker reads the live System ▸ Watch History Retention value on
// each monthly tick. Mirrors cmd/worker's adapter of the same name — each
// `main` package is separate so the type can't be shared without lifting it
// to a public package, which isn't worth a new internal package for two
// three-line types.
type hotRetainMonths struct {
	cfg *config.Config
}

func (h *hotRetainMonths) RetainMonths() int { return h.cfg.RetainMonths }

type jobsLibNamer struct {
	libSvc *library.Service
}

func (j *jobsLibNamer) NameOf(ctx context.Context, id uuid.UUID) (string, bool) {
	lib, err := j.libSvc.Get(ctx, id)
	if err != nil {
		return "", false
	}
	return lib.Name, true
}

type scanEnqueuer struct {
	scanner           *scanner.Scanner
	libSvc            *library.Service
	db                *gen.Queries // for hub refresh after scan
	logger            *slog.Logger
	serverCtx         context.Context // outlives individual HTTP requests
	webhookDispatcher *worker.WebhookDispatcher
	notifService      *notification.Service
	settingsSvc       *settings.Service
	introDetector     *intromarker.Detector
	// requestsSvc is consulted after every scan to flip approved/downloading
	// requests to available when the matching media_item lands. Optional —
	// nil disables fulfillment polling, matching the pre-Requests behaviour.
	requestsSvc *requests.Service
	// trickplay queues a scanned library's items that still need seek-bar
	// thumbnails (a no-op for libraries with the toggle off). Optional —
	// nil disables automatic generation.
	trickplay trickplayAfterScan
	// newContent hears about libraries a scan added items to, for the
	// notification agents' batched new_content message. Optional.
	newContent interface{ LibraryHasNewContent(libraryID uuid.UUID) }
	// scanned hears about every finished scan (full or directory), to drop
	// read caches built from the library's items (the music handler's artist
	// statistics). Optional.
	scanned interface{ LibraryScanned(libraryID uuid.UUID) }

	watchMu      sync.Mutex
	watchers     map[uuid.UUID]*scanner.Watcher // one watcher per library
	scanInFlight sync.Map                       // uuid.UUID → struct{} — libraries currently scanning
	// detectInFlight collapses concurrent intro-detection runs for the
	// same library. A flapping fsnotify event over a large library
	// can trigger overlapping scan-completes; without this dedup,
	// each one spawns runIntroDetection in a fresh goroutine and the
	// detector ends up fingerprinting the same episodes N times in
	// parallel — burning CPU and writing competing intro_markers
	// rows for the same episode.
	detectInFlight sync.Map // uuid.UUID → struct{}
	// dirScans coalesces directory-scan triggers per library: one runner
	// per library scans the queued directories in batches (see
	// dirScanQueue). A file being copied in (sonarr import) re-fires the
	// debounced fsnotify trigger every window for the duration of the copy,
	// and an arr import posts one folder per album; each trigger used to
	// spawn its own ScanDirectory goroutine, so one folder was parsed by
	// several scans at once (a duplicate-row race on item attach) and every
	// scan ran its own cleanup and dedupe pass.
	dirScans dirScanQueue
	// scanGate bounds how many full library scans run at once (System ▸
	// library scan concurrency). Nil runs every scan at once.
	scanGate *scanGate
}

// InFlightScans returns the set of library IDs currently being scanned.
// Read-side surface for the /api/v1/jobs endpoint so the frontend can
// show a "scanning Movies…" banner without polling any heavier
// progress source. Snapshot semantics: a scan that completes between
// the InFlightScans call and the response is fine, the next poll
// will catch up.
func (e *scanEnqueuer) InFlightScans() []uuid.UUID {
	out := make([]uuid.UUID, 0)
	e.scanInFlight.Range(func(k, _ any) bool {
		if id, ok := k.(uuid.UUID); ok {
			out = append(out, id)
		}
		return true
	})
	return out
}

func (e *scanEnqueuer) EnqueueScan(ctx context.Context, libraryID uuid.UUID) error {
	// Deduplicate: skip if a scan is already running for this library.
	if _, loaded := e.scanInFlight.LoadOrStore(libraryID, struct{}{}); loaded {
		e.logger.Info("scan already in flight, skipping", "library_id", libraryID)
		return nil
	}
	lib, err := e.libSvc.Get(ctx, libraryID)
	if err != nil {
		e.scanInFlight.Delete(libraryID)
		return fmt.Errorf("get library for scan: %w", err)
	}
	if lib.Linked() {
		e.scanInFlight.Delete(libraryID)
		return library.ErrLinked
	}
	e.logger.Info("scan enqueued", "library_id", libraryID, "paths", lib.Paths)
	go func() {
		defer e.scanInFlight.Delete(libraryID)
		if e.scanGate != nil {
			// Wait on the SERVER context: a shutdown drops queued scans, and
			// the periodic scan picks them up after the restart.
			if err := e.scanGate.acquire(e.serverCtx); err != nil {
				e.logger.Info("scan dropped at shutdown before it started", "library_id", libraryID)
				return
			}
			defer e.scanGate.release()
		}
		scanCtx := context.WithoutCancel(e.serverCtx)
		result, err := e.scanner.ScanLibrary(scanCtx, libraryID, lib.Type, lib.Paths)
		if err != nil {
			e.logger.Error("scan failed", "library_id", libraryID, "err", err)
			return
		}
		e.logger.Info("scan finished",
			"library_id", libraryID,
			"found", result.Found,
			"new", result.New,
			"duration_ms", result.Duration.Milliseconds(),
		)
		if e.scanned != nil {
			e.scanned.LibraryScanned(libraryID)
		}
		// Reset the scan interval timer so periodic scans don't re-trigger immediately.
		if err := e.libSvc.MarkScanCompleted(context.WithoutCancel(e.serverCtx), libraryID); err != nil {
			e.logger.Warn("mark scan completed", "library_id", libraryID, "err", err)
		}
		// Ensure the library is being watched after its first scan.
		e.watchLibrary(libraryID, lib.Paths)
		// Dispatch library.scan.complete webhook event.
		if e.webhookDispatcher != nil {
			e.webhookDispatcher.Dispatch("library.scan.complete", uuid.Nil, uuid.Nil)
		}
		// Send in-app notification if new items were found.
		if e.notifService != nil && result.New > 0 {
			e.notifService.NotifyScanComplete(context.WithoutCancel(e.serverCtx), libraryID, lib.Name, result.New)
		}
		if e.newContent != nil && result.New > 0 {
			e.newContent.LibraryHasNewContent(libraryID)
		}
		// Intro/credits detection runs on show + anime libraries, and only
		// when the admin has left detection on auto. Movies are excluded —
		// users typically mark them manually if at all. Anime libraries
		// share the show → season → episode hierarchy and benefit even
		// more from auto-detection (every cour has its own OP/ED, and
		// fansub releases routinely vary intro length by ±2 s).
		if (lib.Type == "show" || lib.Type == "anime") && e.introDetector != nil && e.settingsSvc != nil {
			mode := e.settingsSvc.IntroDetectionMode(context.WithoutCancel(e.serverCtx))
			if mode == settings.IntroDetectionOnScan {
				go e.runIntroDetection(libraryID)
			}
		}
		// Settle any media-requests whose download just landed. Cheap — the
		// reconciler is bounded by active-request count, not library size.
		if e.requestsSvc != nil && result.New > 0 {
			e.requestsSvc.ReconcileFulfillments(context.WithoutCancel(e.serverCtx))
		}
		// Queue seek-bar thumbnails for whatever in the library still lacks
		// them — after every full scan, not just ones that found new files,
		// so items a restart dropped from the in-memory queue catch up.
		e.queueTrickplay(libraryID)
	}()
	return nil
}

// trickplayAfterScan is the post-scan trickplay hook. Satisfied by
// *trickplay.Planner.
type trickplayAfterScan interface {
	AfterScan(ctx context.Context, libraryID uuid.UUID) (int, error)
}

// queueTrickplay hands the library to the trickplay planner. Cheap and
// non-blocking: one candidate query plus an in-memory enqueue; generation
// happens on the planner's single background worker.
func (e *scanEnqueuer) queueTrickplay(libraryID uuid.UUID) {
	if e.trickplay == nil {
		return
	}
	if _, err := e.trickplay.AfterScan(context.WithoutCancel(e.serverCtx), libraryID); err != nil {
		e.logger.Warn("queue trickplay after scan", "library_id", libraryID, "err", err)
	}
}

// runIntroDetection walks every season in a show library and kicks off
// intro + credits detection. Fire-and-forget: errors are logged per-season
// and never block or retry. Called only after a successful scan.
//
// Dedups concurrent calls per library via detectInFlight so a flapping
// scan-complete sequence (fsnotify storm during mass copy, manual
// rescan triggered while auto-scan is still finishing) doesn't stack
// overlapping detection runs on the same library.
func (e *scanEnqueuer) runIntroDetection(libraryID uuid.UUID) {
	if _, loaded := e.detectInFlight.LoadOrStore(libraryID, struct{}{}); loaded {
		e.logger.Info("intro detection already in flight; skipping duplicate run",
			"library_id", libraryID)
		return
	}
	defer e.detectInFlight.Delete(libraryID)

	detectCtx := context.WithoutCancel(e.serverCtx)
	if err := e.introDetector.DetectLibrary(detectCtx, libraryID); err != nil {
		e.logger.Warn("intro detection library",
			"library_id", libraryID, "err", err)
	}
}

// TriggerDirectoryScan implements scanner.WatchTrigger.
// Called by the per-library Watcher when fsnotify detects a change.
func (e *scanEnqueuer) TriggerDirectoryScan(_ context.Context, libraryID uuid.UUID, dirPath string) error {
	if _, err := e.libSvc.Get(e.serverCtx, libraryID); err != nil {
		return fmt.Errorf("get library: %w", err)
	}
	if !e.dirScans.add(libraryID, dirPath) {
		// The library's runner is up; the directory joins its next batch.
		e.logger.Debug("fs change detected, directory queued",
			"library_id", libraryID, "dir", dirPath)
		return nil
	}
	e.logger.Info("fs change detected, scanning directory",
		"library_id", libraryID, "dir", dirPath)
	go e.runDirectoryScans(libraryID)
	return nil
}

// runDirectoryScans is a library's directory-scan runner: it scans the
// queued directories in batches, one scan per batch, until none are left.
func (e *scanEnqueuer) runDirectoryScans(libraryID uuid.UUID) {
	scanCtx := context.WithoutCancel(e.serverCtx)
	for {
		// Let a burst land before taking the batch. At shutdown, drop the
		// queue: the periodic full scan picks the changes up after restart.
		select {
		case <-time.After(dirScanSettle):
		case <-e.serverCtx.Done():
			for e.dirScans.take(libraryID) != nil {
			}
			return
		}
		dirs := e.dirScans.take(libraryID)
		if dirs == nil {
			return
		}
		lib, err := e.libSvc.Get(scanCtx, libraryID)
		if err != nil {
			e.logger.Error("directory scan: get library failed",
				"library_id", libraryID, "dirs", dirs, "err", err)
			continue
		}
		// ScanDirectories walks just these dirs but parses each file
		// against the library's configured scan_paths. Calling ScanLibrary
		// with the dirs as paths confuses parseAudiobookPath /
		// parseMusicPath: they decide which ancestor is the library root
		// from the slice we pass in, so a watcher event on
		// `<lib>/<author>/<book>/` re-classified each file as a "loose at
		// root" file with no author folder above it. Result: a totally
		// different hierarchy than the manual scan, racing to attach files
		// to fresh audiobook rows.
		result, err := e.scanner.ScanDirectories(scanCtx, libraryID, lib.Type, dirs, lib.Paths)
		if err != nil {
			e.logger.Error("directory scan failed",
				"library_id", libraryID, "dirs", dirs, "err", err)
			continue
		}
		if e.scanned != nil {
			e.scanned.LibraryScanned(libraryID)
		}
		if result.New > 0 {
			e.logger.Info("directory scan found new files",
				"library_id", libraryID, "dirs", dirs,
				"new", result.New, "duration_ms", result.Duration.Milliseconds())
			if e.newContent != nil {
				e.newContent.LibraryHasNewContent(libraryID)
			}
			// Settle any media-requests whose download just landed. The arr
			// webhook also fires this directly, but a watcher-driven scan
			// (no webhook) needs its own trigger.
			if e.requestsSvc != nil {
				e.requestsSvc.ReconcileFulfillments(scanCtx)
			}
			e.queueTrickplay(libraryID)
		}
	}
}

// watchLibrary starts a watcher for a library if one isn't already running,
// and returns once every folder in it is watched, which can take minutes.
// Safe to call multiple times for the same library.
func (e *scanEnqueuer) watchLibrary(libraryID uuid.UUID, paths []string) {
	w := e.claimWatcher(libraryID)
	if w == nil {
		return
	}
	go w.Run(e.serverCtx, libraryID)
	if err := w.WatchLibrary(e.serverCtx, paths); err != nil {
		return // shutting down; Run closes the watcher
	}
	e.logger.Info("watching library for changes", "library_id", libraryID, "paths", paths)
}

// claimWatcher registers a new watcher for the library, or returns nil when
// it already has one (or none could be made). Only this step holds watchMu:
// adding the folders under it made a finished scan of one library wait for
// another library's walk.
func (e *scanEnqueuer) claimWatcher(libraryID uuid.UUID) *scanner.Watcher {
	e.watchMu.Lock()
	defer e.watchMu.Unlock()

	if _, exists := e.watchers[libraryID]; exists || e.serverCtx.Err() != nil {
		return nil
	}
	w, err := scanner.NewWatcher(e, e.logger)
	if err != nil {
		e.logger.Warn("failed to create fs watcher", "library_id", libraryID, "err", err)
		return nil
	}
	e.watchers[libraryID] = w
	return w
}

// periodicScanWorker checks every minute for libraries whose scan_interval has
// elapsed and enqueues a fresh scan. This is the fallback for environments
// (e.g. WSL watching a Windows-side drive) where fsnotify events are not
// delivered for changes made outside the Linux filesystem.
type periodicScanWorker struct {
	libSvc *library.Service
	enq    *scanEnqueuer
	logger *slog.Logger
}

func newPeriodicScanWorker(libSvc *library.Service, enq *scanEnqueuer, logger *slog.Logger) *periodicScanWorker {
	return &periodicScanWorker{libSvc: libSvc, enq: enq, logger: logger}
}

func (w *periodicScanWorker) Run(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			w.tick(ctx)
		}
	}
}

func (w *periodicScanWorker) tick(ctx context.Context) {
	libs, err := w.libSvc.ListDueForScan(ctx)
	if err != nil {
		w.logger.Warn("periodic scan: list due libraries", "err", err)
		return
	}
	for _, lib := range libs {
		w.logger.Info("periodic scan: enqueueing", "library_id", lib.ID, "name", lib.Name)
		if err := w.enq.EnqueueScan(ctx, lib.ID); err != nil {
			w.logger.Warn("periodic scan: enqueue failed", "library_id", lib.ID, "err", err)
		}
	}
}
