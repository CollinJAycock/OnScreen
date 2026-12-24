//go:build integration

package db

import (
	"bytes"
	"context"
	"log/slog"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pressly/goose/v3"

	"github.com/onscreen/onscreen/internal/db/migrations"
	"github.com/onscreen/onscreen/internal/testdb"
)

// syncBuffer is a bytes.Buffer safe for a logger writing from one goroutine
// while the test reads from another.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// TestMigrationWaits_Integration: a CONCURRENTLY index build held up by an
// older transaction is reported with that transaction's session, by the
// query and by the periodic log line, so an operator can see what an
// AUTO_MIGRATE boot is waiting on.
func TestMigrationWaits_Integration(t *testing.T) {
	pool, dsn := testdb.NewWithDSN(t)
	ctx := context.Background()

	// The older transaction: it holds a lock a CONCURRENTLY build must wait
	// out, as a long write or a pg_dump would.
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var blocker int64
	if err := tx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&blocker); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `LOCK TABLE media_items IN ROW EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}

	sqlDB, app, err := openMigrateDB(dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer sqlDB.Close()
	if app != migrateAppName {
		t.Fatalf("application_name = %q, want %q", app, migrateAppName)
	}
	logs := &syncBuffer{}
	logger := slog.New(slog.NewTextHandler(logs, nil))
	stop := reportMigrationWaits(ctx, sqlDB, app, logger, 20*time.Millisecond)
	defer stop()

	built := make(chan error, 1)
	go func() {
		_, err := sqlDB.ExecContext(ctx, `CREATE INDEX CONCURRENTLY idx_test_migration_wait ON media_items (title)`)
		built <- err
	}()

	var found migrationWait
	deadline := time.Now().Add(15 * time.Second)
	for found.BlockerPID == 0 {
		if time.Now().After(deadline) {
			t.Fatalf("the waiting build was never reported with its blocker %d; logs:\n%s", blocker, logs.String())
		}
		waits, err := migrationWaits(ctx, sqlDB, app)
		if err != nil {
			t.Fatal(err)
		}
		for _, w := range waits {
			// Postgres can name the blocker a moment before the session's
			// wait_event shows: such a sample isn't the wait yet.
			if w.BlockerPID == blocker && w.WaitEvent != "" {
				found = w
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !strings.HasPrefix(found.WaitEvent, "Lock/") || !strings.Contains(found.Statement, "CREATE INDEX CONCURRENTLY") {
		t.Errorf("wait = %+v, want a Lock wait on the CREATE INDEX CONCURRENTLY", found)
	}
	for !strings.Contains(logs.String(), "blocker_pid="+strconv.FormatInt(blocker, 10)) {
		if time.Now().After(deadline) {
			t.Fatalf("no log line names blocker %d; logs:\n%s", blocker, logs.String())
		}
		time.Sleep(20 * time.Millisecond)
	}

	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-built:
		if err != nil {
			t.Fatalf("build after the blocker ended: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the build didn't finish after its blocker ended")
	}
}

// TestMigrate_Integration: Migrate gives an upgrade across 00070 (NO
// TRANSACTION, CONCURRENTLY) the long timeout, replaces an INVALID index a
// cancelled build left behind, and takes a DSN carrying pgxpool's pool_*
// settings, which the server's pools read from the same DATABASE_URL.
func TestMigrate_Integration(t *testing.T) {
	pool, dsn := testdb.NewWithDSN(t)
	ctx := context.Background()

	sqlDB, _, err := openMigrateDB(dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer sqlDB.Close()
	goose.SetBaseFS(migrations.FS)
	if err := goose.SetDialect("postgres"); err != nil {
		t.Fatal(err)
	}
	if err := goose.DownToContext(ctx, sqlDB, ".", 69); err != nil {
		t.Fatalf("down to 69: %v", err)
	}

	// What a cancelled CONCURRENTLY build leaves: an INVALID index under the
	// name 00070 builds. A unique build over duplicate values fails that way.
	if _, err := pool.Exec(ctx, `
		WITH lib AS (INSERT INTO libraries (name, type, scan_paths) VALUES ('mig', 'photo', '{/tmp/mig}') RETURNING id)
		INSERT INTO media_items (library_id, type, title, sort_title)
		SELECT lib.id, 'photo', 'P' || g, 'p' || g FROM lib, generate_series(1, 2) g`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `CREATE UNIQUE INDEX CONCURRENTLY idx_media_items_lib_type_taken_desc ON media_items (type)`); err == nil {
		t.Fatal("unique build over duplicates succeeded; want it to fail and leave an INVALID index")
	}
	valid := func() (exists, ok bool) {
		err := pool.QueryRow(ctx, `
			SELECT i.indisvalid FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid
			WHERE c.relname = 'idx_media_items_lib_type_taken_desc'`).Scan(&ok)
		return err == nil, ok
	}
	if exists, ok := valid(); !exists || ok {
		t.Fatalf("leftover index: exists=%v valid=%v, want an INVALID one", exists, ok)
	}

	logs := &syncBuffer{}
	if err := Migrate(dsn+"&pool_max_conns=4&pool_min_conns=1", migrations.FS, slog.New(slog.NewTextHandler(logs, nil))); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	if exists, ok := valid(); !exists || !ok {
		t.Fatalf("after Migrate: exists=%v valid=%v, want a valid rebuilt index", exists, ok)
	}
	var def string
	if err := pool.QueryRow(ctx, `SELECT pg_get_indexdef('public.idx_media_items_lib_type_taken_desc'::regclass)`).Scan(&def); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(def, "originally_available_at DESC NULLS LAST") {
		t.Errorf("rebuilt index is %q", def)
	}
	out := logs.String()
	// 70 first; later CONCURRENTLY migrations (00075, …) follow it in the list.
	if !regexp.MustCompile(`versions="?\[70( \d+)*\]`).MatchString(out) || !strings.Contains(out, "timeout="+MigrateTimeoutConcurrent.String()) {
		t.Errorf("Migrate didn't announce the CONCURRENTLY migration and its timeout; logs:\n%s", out)
	}

	// Up to date: nothing pending, nothing announced, still fine.
	logs = &syncBuffer{}
	if err := Migrate(dsn, migrations.FS, slog.New(slog.NewTextHandler(logs, nil))); err != nil {
		t.Fatalf("Migrate when up to date: %v", err)
	}
	if strings.Contains(logs.String(), "CONCURRENTLY") {
		t.Errorf("an up-to-date Migrate announced a CONCURRENTLY migration:\n%s", logs.String())
	}
}
