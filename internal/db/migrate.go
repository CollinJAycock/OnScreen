package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"

	"github.com/onscreen/onscreen/internal/db/migrations"
	"github.com/onscreen/onscreen/internal/dbtools"
)

const (
	// MigrateTimeout bounds a run of ordinary migrations: each runs in a
	// transaction and takes seconds, so a run still going after this is
	// stuck (most often on a lock) and failing it beats a boot that hangs.
	MigrateTimeout = 2 * time.Minute

	// MigrateTimeoutConcurrent bounds a run that includes a NO TRANSACTION
	// migration (an index built CONCURRENTLY, 00070). Such a build waits for
	// every transaction older than it to end, a pg_dump or a long refresh on
	// another replica included, and then reads the whole table; neither
	// fits in MigrateTimeout on a large library.
	MigrateTimeoutConcurrent = 15 * time.Minute

	// migrateAppName is the application_name of the migrate connections
	// (unless the DSN sets one), so the wait report can find them.
	migrateAppName = "onscreen-migrate"
)

// migrateWaitReportEvery is how often a running migration reports what it
// is waiting on. A variable so tests can shorten it.
var migrateWaitReportEvery = 30 * time.Second

// Migrate applies every pending migration in fsys (goose's layout: the
// embedded internal/db/migrations FS in production) to the database at dsn.
//
// The run gets MigrateTimeout, or MigrateTimeoutConcurrent when a pending
// migration is NO TRANSACTION. While it runs, every migrateWaitReportEvery a
// statement still going is logged with what it is waiting on: the sessions
// blocking it, with their age and query, so an operator can end the one
// holding up a CONCURRENTLY build instead of watching the boot time out.
//
// A NO TRANSACTION migration that fails partway (a cancelled CONCURRENTLY
// build leaves an INVALID index behind) is not recorded as applied; the next
// run applies it again, and those migrations drop their index before
// building it, so the re-run starts clean.
func Migrate(dsn string, fsys fs.FS, logger *slog.Logger) error {
	db, app, err := openMigrateDB(dsn)
	if err != nil {
		return err
	}
	defer db.Close()

	goose.SetBaseFS(fsys)
	if err := goose.SetDialect("postgres"); err != nil {
		return fmt.Errorf("set dialect: %w", err)
	}

	verCtx, cancel := context.WithTimeout(context.Background(), MigrateTimeout)
	current, err := goose.GetDBVersionContext(verCtx, db)
	cancel()
	if err != nil {
		return fmt.Errorf("read schema version: %w", err)
	}
	noTx, err := migrations.NoTransactionAfter(fsys, current)
	if err != nil {
		return fmt.Errorf("read migrations: %w", err)
	}
	timeout := MigrateTimeout
	if len(noTx) > 0 {
		timeout = MigrateTimeoutConcurrent
		logger.Info("pending migrations build indexes CONCURRENTLY, outside a transaction: "+
			"each waits for every older transaction on the database to finish",
			"versions", noTx, "from_version", current, "timeout", timeout)
	}

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	stop := reportMigrationWaits(ctx, db, app, logger, migrateWaitReportEvery)
	err = goose.UpContext(ctx, db, ".")
	stop()
	if err != nil {
		if len(noTx) > 0 && errors.Is(err, context.DeadlineExceeded) {
			return fmt.Errorf("goose up: no migration finished within %s (a CONCURRENTLY index build "+
				"waits for older transactions; see the waiting-on log lines; the next run rebuilds it): %w", timeout, err)
		}
		return fmt.Errorf("goose up: %w", err)
	}
	return nil
}

// openMigrateDB opens a database/sql handle on dsn for goose (see
// migrateConnConfig).
func openMigrateDB(dsn string) (*sql.DB, string, error) {
	cfg, app, err := migrateConnConfig(dsn)
	if err != nil {
		return nil, "", err
	}
	return stdlib.OpenDB(*cfg), app, nil
}

// migrateConnConfig parses dsn for the migrate connections, tagged with
// migrateAppName unless the DSN names the application itself. pgxpool's own
// pool_* settings (dbtools.IsPoolParam), which the server's pools honour
// from the same DSN, are dropped: through database/sql they would reach
// Postgres as unknown startup parameters and fail the connection.
func migrateConnConfig(dsn string) (*pgx.ConnConfig, string, error) {
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		return nil, "", fmt.Errorf("parse db config: %w", err)
	}
	for k := range cfg.RuntimeParams {
		if dbtools.IsPoolParam(k) {
			delete(cfg.RuntimeParams, k)
		}
	}
	app := cfg.RuntimeParams["application_name"]
	if app == "" {
		app = migrateAppName
		cfg.RuntimeParams["application_name"] = app
	}
	return cfg, app, nil
}

// migrationWait is one running migrate statement and, when something holds
// it up, one session blocking it.
type migrationWait struct {
	PID         int64
	WaitEvent   string // e.g. "Lock/virtualxid": a CONCURRENTLY build waiting for an older transaction
	RunningSecs int64
	Statement   string

	BlockerPID      int64 // 0: nothing blocks it (still working)
	BlockerApp      string
	BlockerUser     string
	BlockerClient   string
	BlockerState    string
	BlockerXactSecs int64
	BlockerQuery    string
}

// migrationWaits lists the active statements of sessions named app (other
// than the one asking), each with the sessions blocking it, one row per
// blocker (or one row with BlockerPID 0).
func migrationWaits(ctx context.Context, db *sql.DB, app string) ([]migrationWait, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT w.pid,
		       COALESCE(w.wait_event_type || '/' || w.wait_event, ''),
		       COALESCE(EXTRACT(EPOCH FROM now() - w.query_start)::bigint, 0),
		       left(COALESCE(w.query, ''), 200),
		       COALESCE(b.pid, 0),
		       COALESCE(b.application_name, ''),
		       COALESCE(b.usename::text, ''),
		       COALESCE(host(b.client_addr), ''),
		       COALESCE(b.state, ''),
		       COALESCE(EXTRACT(EPOCH FROM now() - b.xact_start)::bigint, 0),
		       left(COALESCE(b.query, ''), 200)
		FROM pg_stat_activity w
		LEFT JOIN LATERAL unnest(pg_blocking_pids(w.pid)) AS bp(pid) ON true
		LEFT JOIN pg_stat_activity b ON b.pid = bp.pid
		WHERE w.application_name = $1
		  AND w.pid <> pg_backend_pid()
		  AND w.state = 'active'
		ORDER BY w.pid, b.xact_start NULLS LAST`, app)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []migrationWait
	for rows.Next() {
		var w migrationWait
		if err := rows.Scan(&w.PID, &w.WaitEvent, &w.RunningSecs, &w.Statement,
			&w.BlockerPID, &w.BlockerApp, &w.BlockerUser, &w.BlockerClient, &w.BlockerState,
			&w.BlockerXactSecs, &w.BlockerQuery); err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

// reportMigrationWaits logs, every interval until ctx ends or stop is
// called, what the running migration statements are waiting on.
func reportMigrationWaits(ctx context.Context, db *sql.DB, app string, logger *slog.Logger, interval time.Duration) (stop func()) {
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
			qctx, qcancel := context.WithTimeout(ctx, 10*time.Second)
			waits, err := migrationWaits(qctx, db, app)
			qcancel()
			if err != nil {
				if ctx.Err() == nil {
					logger.Warn("migration: could not read what it is waiting on", "err", err)
				}
				continue
			}
			for _, w := range waits {
				if w.BlockerPID == 0 {
					logger.Info("migration still running", "pid", w.PID, "running_s", w.RunningSecs,
						"wait_event", w.WaitEvent, "statement", w.Statement)
					continue
				}
				logger.Warn("migration waiting on another session; it continues when that "+
					"session's transaction ends (or end it with pg_terminate_backend)",
					"pid", w.PID, "waiting_s", w.RunningSecs, "wait_event", w.WaitEvent, "statement", w.Statement,
					"blocker_pid", w.BlockerPID, "blocker_app", w.BlockerApp, "blocker_user", w.BlockerUser,
					"blocker_client", w.BlockerClient, "blocker_state", w.BlockerState,
					"blocker_xact_s", w.BlockerXactSecs, "blocker_query", w.BlockerQuery)
			}
		}
	}()
	return func() {
		cancel()
		<-done
	}
}
