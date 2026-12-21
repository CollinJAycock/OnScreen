// Package worker contains background workers that run alongside the API server
// and the standalone worker process.
package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// validPartitionName matches partition table names like watch_events_2026_03.
var validPartitionName = regexp.MustCompile(`^watch_events_\d{4}_\d{2}$`)

// RetainMonthsProvider returns the current watch-events retention horizon.
// Read every tick rather than captured at construction so an admin-UI toggle
// of System ▸ Watch History Retention (months) takes effect on the next
// monthly run without a server restart. Matches the GracePeriodProvider
// pattern in missing_files.go.
type RetainMonthsProvider interface {
	RetainMonths() int
}

// PartitionWorker ensures watch_events has partitions for the current and next
// 2 months, and drops partitions older than the retention horizon (ADR-002).
// No pg_partman extension required — keeps deployment dependencies minimal.
type PartitionWorker struct {
	pool   *pgxpool.Pool
	retain RetainMonthsProvider
	logger *slog.Logger

	// Dropping a partition takes ACCESS EXCLUSIVE on watch_events. While
	// it waits for that lock every new reader and writer of watch_events
	// queues behind it, so each attempt gives up after lockTimeout and the
	// drop is retried dropAttempts times, retryDelay apart.
	lockTimeout  time.Duration
	retryDelay   time.Duration
	dropAttempts int
}

// NewPartitionWorker creates a PartitionWorker that reads the retention horizon
// live from the provider on every run.
func NewPartitionWorker(pool *pgxpool.Pool, retain RetainMonthsProvider, logger *slog.Logger) *PartitionWorker {
	return &PartitionWorker{
		pool:         pool,
		retain:       retain,
		logger:       logger,
		lockTimeout:  2 * time.Second,
		retryDelay:   10 * time.Second,
		dropAttempts: 6,
	}
}

// Run calls EnsurePartitions on startup, then re-runs on the 1st of each month.
// Stops when ctx is cancelled.
func (w *PartitionWorker) Run(ctx context.Context) {
	// Run immediately on startup.
	if err := w.EnsurePartitions(ctx); err != nil {
		w.logger.ErrorContext(ctx, "partition worker: initial run failed", "err", err)
	}

	// Tick at the start of each new month.
	for {
		next := nextMonthStart()
		timer := time.NewTimer(time.Until(next))
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
			if err := w.EnsurePartitions(ctx); err != nil {
				w.logger.ErrorContext(ctx, "partition worker: monthly run failed", "err", err)
			}
		}
	}
}

// EnsurePartitions creates partitions for the current month + 2 future months
// and drops partitions older than the retention horizon. This function is
// idempotent. RetainMonths() is read fresh on each call so an admin-UI bump
// of System ▸ Watch History Retention takes effect on the next monthly run.
func (w *PartitionWorker) EnsurePartitions(ctx context.Context) error {
	now := time.Now().UTC()
	retainMonths := w.retain.RetainMonths()

	// Create current + 2 future months.
	for i := range 3 {
		month := now.AddDate(0, i, 0)
		if err := w.createPartition(ctx, month); err != nil {
			return fmt.Errorf("create partition for %s: %w", month.Format("2006-01"), err)
		}
	}

	// Drop old partitions beyond the retention horizon.
	cutoff := now.AddDate(0, -retainMonths, 0)
	if err := w.dropOldPartitions(ctx, cutoff); err != nil {
		return fmt.Errorf("drop old partitions: %w", err)
	}

	w.logger.InfoContext(ctx, "partition worker: partitions ensured",
		"retain_months", retainMonths)
	return nil
}

func (w *PartitionWorker) createPartition(ctx context.Context, month time.Time) error {
	if err := EnsureWatchEventsPartition(ctx, w.pool, month); err != nil {
		return err
	}
	w.logger.DebugContext(ctx, "partition ensured", "month", month.Format("2006-01"))
	return nil
}

// EnsureWatchEventsPartition creates the watch_events partition for month's
// calendar month (UTC) if it doesn't exist. Idempotent. Used by the monthly
// run and by imports that backfill past months: rows for a month with no
// partition land in the default partition, which retention never detaches.
func EnsureWatchEventsPartition(ctx context.Context, pool *pgxpool.Pool, month time.Time) error {
	month = month.UTC()
	start := time.Date(month.Year(), month.Month(), 1, 0, 0, 0, 0, time.UTC)
	end := start.AddDate(0, 1, 0)

	tableName := fmt.Sprintf("watch_events_%04d_%02d", start.Year(), start.Month())
	if !validPartitionName.MatchString(tableName) {
		return fmt.Errorf("invalid partition table name: %s", tableName)
	}
	query := fmt.Sprintf(`
		CREATE TABLE IF NOT EXISTS %s PARTITION OF watch_events
		FOR VALUES FROM ('%s') TO ('%s')`,
		tableName,
		start.Format("2006-01-02"),
		end.Format("2006-01-02"),
	)

	qCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	_, err := pool.Exec(qCtx, query)
	return err
}

// dropOldPartitions drops the monthly partitions that end before cutoff's
// month.
//
// DETACH PARTITION ... CONCURRENTLY can't be used here: PostgreSQL refuses it
// while a DEFAULT partition exists, and watch_events_default always does. A
// plain DROP of the partition removes it from watch_events and reclaims the
// storage in one statement; it needs a brief ACCESS EXCLUSIVE lock on the
// parent, so each attempt runs under lock_timeout (a long reader makes the
// attempt give up instead of stalling every heartbeat insert behind the
// queued lock) and is retried a few times. DROP ... IF EXISTS keeps a second
// runner (the standalone worker, another replica) harmless.
func (w *PartitionWorker) dropOldPartitions(ctx context.Context, cutoff time.Time) error {
	qCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	rows, err := w.pool.Query(qCtx, `
		SELECT inhrelid::regclass::text
		FROM pg_inherits
		JOIN pg_class child ON inhrelid = child.oid
		JOIN pg_class parent ON inhparent = parent.oid
		WHERE parent.relname = 'watch_events'
		  AND child.relname < $1`,
		fmt.Sprintf("watch_events_%04d_%02d", cutoff.Year(), cutoff.Month()),
	)
	if err != nil {
		return fmt.Errorf("list old partitions: %w", err)
	}
	defer rows.Close()

	var tables []string
	for rows.Next() {
		var t string
		if err := rows.Scan(&t); err != nil {
			return err
		}
		tables = append(tables, t)
	}
	if err := rows.Err(); err != nil {
		return err
	}

	var errs []error
	for _, table := range tables {
		if !validPartitionName.MatchString(table) {
			w.logger.WarnContext(ctx, "skipping partition with invalid name", "table", table)
			continue
		}
		if err := w.dropPartition(ctx, table); err != nil {
			w.logger.WarnContext(ctx, "failed to drop old partition",
				"table", table, "err", err)
			errs = append(errs, fmt.Errorf("%s: %w", table, err))
			continue
		}
		w.logger.InfoContext(ctx, "old partition dropped", "table", table)
	}
	return errors.Join(errs...)
}

// dropPartition drops one partition, retrying when the parent lock can't be
// taken within lockTimeout.
func (w *PartitionWorker) dropPartition(ctx context.Context, table string) error {
	attempts := max(w.dropAttempts, 1)
	var err error
	for attempt := 1; attempt <= attempts; attempt++ {
		if err = w.dropPartitionOnce(ctx, table); err == nil || !isLockNotAvailable(err) {
			return err
		}
		if attempt == attempts {
			break
		}
		w.logger.DebugContext(ctx, "partition drop: parent table busy, retrying",
			"table", table, "attempt", attempt)
		t := time.NewTimer(w.retryDelay)
		select {
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		case <-t.C:
		}
	}
	return err
}

func (w *PartitionWorker) dropPartitionOnce(ctx context.Context, table string) error {
	dropCtx, cancel := context.WithTimeout(ctx, w.lockTimeout+10*time.Second)
	defer cancel()

	tx, err := w.pool.Begin(dropCtx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(dropCtx)) }()

	// SET LOCAL takes no bind parameters; the value is a formatted integer.
	if _, err := tx.Exec(dropCtx,
		fmt.Sprintf("SET LOCAL lock_timeout = %d", max(w.lockTimeout.Milliseconds(), 1))); err != nil {
		return err
	}
	if _, err := tx.Exec(dropCtx, fmt.Sprintf("DROP TABLE IF EXISTS %s", table)); err != nil {
		return err
	}
	return tx.Commit(dropCtx)
}

// isLockNotAvailable reports whether err is PostgreSQL's lock_timeout
// failure (SQLSTATE 55P03).
func isLockNotAvailable(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "55P03"
}

func nextMonthStart() time.Time {
	now := time.Now().UTC()
	first := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	return first.AddDate(0, 1, 0)
}
