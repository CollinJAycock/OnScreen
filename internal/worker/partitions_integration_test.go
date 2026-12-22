//go:build integration

// Runs the watch-history retention path against the real migrated schema.
// The schema attaches watch_events_default as the DEFAULT partition, which
// is exactly what made the old DETACH ... CONCURRENTLY fail on every run, so
// these tests must use the migrations rather than a hand-built table.
//
// Run with: go test -tags "dev integration" -run Integration ./internal/worker/
package worker

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/onscreen/onscreen/internal/testdb"
)

type fixedRetain int

func (f fixedRetain) RetainMonths() int { return int(f) }

func partitionName(month time.Time) string {
	month = month.UTC()
	return fmt.Sprintf("watch_events_%04d_%02d", month.Year(), month.Month())
}

// attachedPartitions returns the set of partitions currently attached to
// watch_events.
func attachedPartitions(t *testing.T, pool *pgxpool.Pool) map[string]bool {
	t.Helper()
	rows, err := pool.Query(context.Background(), `
		SELECT child.relname
		FROM pg_inherits
		JOIN pg_class child ON inhrelid = child.oid
		JOIN pg_class parent ON inhparent = parent.oid
		WHERE parent.relname = 'watch_events'`)
	if err != nil {
		t.Fatalf("list partitions: %v", err)
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatalf("scan partition: %v", err)
		}
		out[name] = true
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("list partitions: %v", err)
	}
	return out
}

func tableExists(t *testing.T, pool *pgxpool.Pool, name string) bool {
	t.Helper()
	var exists bool
	if err := pool.QueryRow(context.Background(),
		`SELECT to_regclass($1) IS NOT NULL`, name).Scan(&exists); err != nil {
		t.Fatalf("to_regclass(%s): %v", name, err)
	}
	return exists
}

func quietLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func TestIntegration_PartitionRetentionDropsOldPartitions(t *testing.T) {
	pool := testdb.New(t)
	ctx := context.Background()
	now := time.Now().UTC()

	old := time.Date(2020, 1, 15, 0, 0, 0, 0, time.UTC)
	recent := now.AddDate(0, -1, 0)
	for _, m := range []time.Time{old, recent} {
		if err := EnsureWatchEventsPartition(ctx, pool, m); err != nil {
			t.Fatalf("EnsureWatchEventsPartition(%s): %v", m.Format("2006-01"), err)
		}
	}
	if !attachedPartitions(t, pool)["watch_events_default"] {
		t.Fatal("migrated schema has no watch_events_default; the test no longer covers the default-partition case")
	}

	w := NewPartitionWorker(pool, fixedRetain(24), quietLogger())
	if err := w.EnsurePartitions(ctx); err != nil {
		t.Fatalf("EnsurePartitions: %v", err)
	}

	if tableExists(t, pool, partitionName(old)) {
		t.Errorf("%s still exists after retention ran; old partitions are never removed", partitionName(old))
	}
	got := attachedPartitions(t, pool)
	if !got[partitionName(recent)] {
		t.Errorf("%s (inside retention) was removed", partitionName(recent))
	}
	if !got["watch_events_default"] {
		t.Error("watch_events_default was detached")
	}
	for i := range 3 {
		name := partitionName(now.AddDate(0, i, 0))
		if !got[name] {
			t.Errorf("partition %s was not created", name)
		}
	}

	// A second run (or a second process running the same worker) is a
	// no-op rather than an error.
	if err := w.EnsurePartitions(ctx); err != nil {
		t.Fatalf("second EnsurePartitions: %v", err)
	}
}

// A long-running reader on watch_events must not make retention queue an
// ACCESS EXCLUSIVE lock indefinitely (which would stall every heartbeat
// insert behind it); the drop gives up after lock_timeout and retries.
func TestIntegration_PartitionRetentionRetriesOnLockTimeout(t *testing.T) {
	pool := testdb.New(t)
	ctx := context.Background()
	now := time.Now().UTC()

	old := time.Date(2020, 2, 15, 0, 0, 0, 0, time.UTC)
	months := []time.Time{old, now, now.AddDate(0, 1, 0), now.AddDate(0, 2, 0)}
	for _, m := range months {
		if err := EnsureWatchEventsPartition(ctx, pool, m); err != nil {
			t.Fatalf("EnsureWatchEventsPartition(%s): %v", m.Format("2006-01"), err)
		}
	}

	w := NewPartitionWorker(pool, fixedRetain(24), quietLogger())
	w.lockTimeout = 100 * time.Millisecond
	w.retryDelay = 150 * time.Millisecond
	w.dropAttempts = 2

	// Hold a conflicting lock for the whole run: every attempt times out,
	// the run reports the failure and returns promptly.
	holder, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin holder: %v", err)
	}
	if _, err := holder.Exec(ctx, `LOCK TABLE watch_events IN ACCESS SHARE MODE`); err != nil {
		t.Fatalf("lock: %v", err)
	}
	start := time.Now()
	if err := w.EnsurePartitions(ctx); err == nil {
		t.Error("EnsurePartitions succeeded while the parent was locked; expected a lock-timeout error")
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("EnsurePartitions took %s under a held lock; lock_timeout is not applied", took)
	}
	if !tableExists(t, pool, partitionName(old)) {
		t.Fatal("partition dropped while the parent was locked")
	}

	// Release the lock part-way through the retries: the next attempt wins.
	w.dropAttempts = 10
	go func() {
		time.Sleep(300 * time.Millisecond)
		_ = holder.Rollback(context.Background())
	}()
	if err := w.EnsurePartitions(ctx); err != nil {
		t.Fatalf("EnsurePartitions after lock release: %v", err)
	}
	if tableExists(t, pool, partitionName(old)) {
		t.Errorf("%s still exists after the lock was released", partitionName(old))
	}
}
