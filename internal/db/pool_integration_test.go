//go:build integration

package db

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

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
