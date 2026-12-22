package observability

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"
)

// Pinger is implemented by anything that can be health-checked with a ping.
type Pinger interface {
	Ping(ctx context.Context) error
}

// MigrationStatusFn returns the current migration gap (expected vs applied).
// Health handler treats Pending > 0 as a degraded state so the container
// shows up unhealthy in Docker / TrueNAS until goose has been run.
type MigrationStatusFn func() (expected, applied, pending int64, ok bool)

// HealthHandler returns handlers for /health/live and /health/ready.
//
//   - /health/live  → 200 if the process is alive (Docker healthcheck)
//   - /health/ready → 200 if DB + Valkey are reachable AND no migrations are pending
//
// /health/ready uses a 1s timeout and never blocks, and reuses its result for
// readyCacheTTL (2 s). Pass a nil migrationStatus
// to skip the migration gate (used by tests / standalone tools).
func HealthHandler(db Pinger, valkey Pinger, migrationStatus MigrationStatusFn, logger *slog.Logger) (live, ready http.HandlerFunc) {
	live = func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	}

	// /health/ready sits on the bare mux, in front of the router's
	// middleware: anonymous and unthrottled. Each check pings Postgres and
	// Valkey and runs migrationStatus (an embedded-FS scan plus a
	// goose_db_version query on the primary pool), so the result is reused
	// for readyCacheTTL, like /health/cluster: a flood costs one round of
	// checks per TTL while probes still see a state at most that old. The
	// lock is held across a refresh so concurrent callers wait for one round
	// instead of each running their own.
	var (
		mu         sync.Mutex
		cachedAt   time.Time
		cachedCode int
		cachedBody []byte
	)
	ready = func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if cachedBody == nil || time.Since(cachedAt) >= readyCacheTTL {
			// Detached from the caller: the result is shared with every
			// prober for the TTL, so one client hanging up mid-check must
			// not publish a spurious "unhealthy" to all of them.
			ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), time.Second)
			cachedCode, cachedBody = readiness(ctx, db, valkey, migrationStatus, logger)
			cancel()
			cachedAt = time.Now()
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(cachedCode)
		_, _ = w.Write(cachedBody)
	}

	return live, ready
}

// readyCacheTTL is how long a /health/ready result is reused.
const readyCacheTTL = 2 * time.Second

// readiness runs the /health/ready checks and returns the status code and
// JSON body to answer with.
func readiness(ctx context.Context, db, valkey Pinger, migrationStatus MigrationStatusFn, logger *slog.Logger) (int, []byte) {
	type check struct {
		name   string
		pinger Pinger
	}
	checks := []check{
		{"postgres", db},
		{"valkey", valkey},
	}

	type result struct {
		Status string            `json:"status"`
		Checks map[string]string `json:"checks"`
	}
	res := result{
		Status: "ok",
		Checks: make(map[string]string, len(checks)+1),
	}
	httpStatus := http.StatusOK

	for _, c := range checks {
		if err := c.pinger.Ping(ctx); err != nil {
			// Report only that the component is unhealthy — never the
			// driver's error text. /health/ready is mounted on the bare
			// ServeMux in front of the chi router, so it is
			// UNAUTHENTICATED, and a pgx dial failure embeds the DSN:
			// host, port, database, and username all leak to anyone who
			// can reach the port. The operator gets the detail from the
			// log line below, which is where it belongs.
			res.Checks[c.name] = "unhealthy"
			res.Status = "degraded"
			httpStatus = http.StatusServiceUnavailable
			logger.Warn("health check failed", "component", c.name, "err", err)
		} else {
			res.Checks[c.name] = "ok"
		}
	}

	if migrationStatus != nil {
		expected, applied, pending, ok := migrationStatus()
		switch {
		case !ok:
			res.Checks["migrations"] = "unknown"
		case pending > 0:
			res.Checks["migrations"] = fmt.Sprintf("pending: applied=%d expected=%d", applied, expected)
			res.Status = "degraded"
			httpStatus = http.StatusServiceUnavailable
		default:
			res.Checks["migrations"] = "ok"
		}
	}

	var body bytes.Buffer
	_ = json.NewEncoder(&body).Encode(res)
	return httpStatus, body.Bytes()
}
