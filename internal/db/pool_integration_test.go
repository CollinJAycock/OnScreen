//go:build integration

package db

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/onscreen/onscreen/internal/db/gen"
	"github.com/onscreen/onscreen/internal/testdb"
)

// TestStatementTimeout_Integration: a pool built with WithStatementTimeout
// cancels a runaway statement on every connection it opens, and a pool built
// without it (the read-write pool) keeps Postgres's default of no limit.
func TestStatementTimeout_Integration(t *testing.T) {
	_, dsn := testdb.NewWithDSN(t)
	ctx := context.Background()

	ro, err := NewPool(ctx, dsn, WithStatementTimeout(200*time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	var setting string
	if err := ro.QueryRow(ctx, "SHOW statement_timeout").Scan(&setting); err != nil {
		t.Fatal(err)
	}
	if setting != "200ms" {
		t.Errorf("read pool statement_timeout = %q, want 200ms", setting)
	}
	_, err = ro.Exec(ctx, "SELECT pg_sleep(2)")
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "57014" { // query_canceled
		t.Errorf("slow read on the read pool = %v, want SQLSTATE 57014 (statement timeout)", err)
	}

	rw, err := NewPool(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer rw.Close()
	if err := rw.QueryRow(ctx, "SHOW statement_timeout").Scan(&setting); err != nil {
		t.Fatal(err)
	}
	if setting != "0" {
		t.Errorf("read-write pool statement_timeout = %q, want 0 (no limit)", setting)
	}
}

// TestLongReads_Integration: a background read through LongReads outlasts
// the read pool's statement_timeout (the hub's trending fetch has 2 minutes,
// the pool 30 s), stays read-only, and hands the connection back with the
// pool's own limit.
func TestLongReads_Integration(t *testing.T) {
	_, dsn := testdb.NewWithDSN(t)
	ctx := context.Background()

	// One connection, so every statement below shares it.
	sep := "?"
	if strings.Contains(dsn, "?") {
		sep = "&"
	}
	ro, err := NewPool(ctx, dsn+sep+"pool_max_conns=1", WithStatementTimeout(200*time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()

	// The pool alone cancels the slow read: the failure LongReads is for.
	_, err = ro.Exec(ctx, "SELECT pg_sleep(0.5)")
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "57014" {
		t.Fatalf("slow read on the bare read pool = %v, want SQLSTATE 57014", err)
	}

	long := LongReads(ro, 5*time.Second)
	if _, err := long.Exec(ctx, "SELECT pg_sleep(0.5)"); err != nil {
		t.Fatalf("Exec through LongReads: %v", err)
	}
	var timeout, readOnly string
	if err := long.QueryRow(ctx,
		"SELECT current_setting('statement_timeout'), current_setting('transaction_read_only') FROM pg_sleep(0.5)",
	).Scan(&timeout, &readOnly); err != nil {
		t.Fatalf("QueryRow through LongReads: %v", err)
	}
	if timeout != "5s" || readOnly != "on" {
		t.Errorf("inside LongReads: statement_timeout %q, read only %q; want 5s, on", timeout, readOnly)
	}
	rows, err := long.Query(ctx, "SELECT g FROM generate_series(1, 3) g, pg_sleep(0.5)")
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for rows.Next() {
		n++
	}
	rows.Close()
	if err := rows.Err(); err != nil || n != 3 {
		t.Fatalf("Query through LongReads: %d rows, err %v; want 3 rows", n, err)
	}

	// The sqlc surface works through it.
	if _, err := gen.New(long).GetTopPlayed(ctx, 90); err != nil {
		t.Fatalf("GetTopPlayed through LongReads: %v", err)
	}

	// A write is refused.
	_, err = long.Exec(ctx, "CREATE TABLE long_reads_probe (x int)")
	if !errors.As(err, &pgErr) || pgErr.Code != "25006" { // read_only_sql_transaction
		t.Errorf("write through LongReads = %v, want SQLSTATE 25006", err)
	}

	// SET LOCAL ended with each transaction: the connection is back on the
	// pool's 200 ms.
	var setting string
	if err := ro.QueryRow(ctx, "SHOW statement_timeout").Scan(&setting); err != nil {
		t.Fatal(err)
	}
	if setting != "200ms" {
		t.Errorf("read pool statement_timeout after LongReads = %q, want 200ms", setting)
	}

	// A context deadline shorter than the budget wins.
	dctx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := long.Exec(dctx, "SELECT pg_sleep(3)"); err == nil {
		t.Error("a 3 s read under a 300 ms deadline succeeded")
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Errorf("deadline-bound read took %v, want it cut off near 300ms", took)
	}
}
