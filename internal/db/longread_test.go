package db

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/onscreen/onscreen/internal/db/gen"
)

// A LongReader stands in for the pool under gen.New.
var _ gen.DBTX = (*LongReader)(nil)

// fakeLongTx records what a LongReader does with its transaction.
type fakeLongTx struct {
	pgx.Tx
	execs     []string
	queries   []string
	rollbacks int
	execErr   map[string]error
	rows      *fakeLongRows
}

func (f *fakeLongTx) Exec(_ context.Context, sql string, _ ...any) (pgconn.CommandTag, error) {
	f.execs = append(f.execs, sql)
	return pgconn.CommandTag{}, f.execErr[sql]
}

func (f *fakeLongTx) Query(_ context.Context, sql string, _ ...any) (pgx.Rows, error) {
	f.queries = append(f.queries, sql)
	return f.rows, nil
}

func (f *fakeLongTx) QueryRow(_ context.Context, sql string, _ ...any) pgx.Row {
	f.queries = append(f.queries, sql)
	return fakeLongRow{}
}

func (f *fakeLongTx) Rollback(context.Context) error {
	f.rollbacks++
	return nil
}

type fakeLongRows struct {
	pgx.Rows
	left int
}

func (r *fakeLongRows) Next() bool {
	if r.left == 0 {
		return false
	}
	r.left--
	return true
}

func (r *fakeLongRows) Close() {}

type fakeLongRow struct{}

func (fakeLongRow) Scan(...any) error { return nil }

type fakeBeginner struct {
	tx   *fakeLongTx
	opts []pgx.TxOptions
	err  error
}

func (b *fakeBeginner) BeginTx(_ context.Context, opts pgx.TxOptions) (pgx.Tx, error) {
	b.opts = append(b.opts, opts)
	if b.err != nil {
		return nil, b.err
	}
	return b.tx, nil
}

func newFakeLongReader(budget time.Duration) (*LongReader, *fakeBeginner) {
	b := &fakeBeginner{tx: &fakeLongTx{rows: &fakeLongRows{left: 2}}}
	return &LongReader{pool: b, budget: budget}, b
}

// Each query runs in a READ ONLY transaction that first raises
// statement_timeout to the reader's budget, and the transaction stays open
// until the rows are done with.
func TestLongReader_QueryRunsInReadOnlyTxWithBudget(t *testing.T) {
	r, b := newFakeLongReader(2 * time.Minute)
	rows, err := r.Query(context.Background(), "SELECT 1")
	if err != nil {
		t.Fatal(err)
	}
	if len(b.opts) != 1 || b.opts[0].AccessMode != pgx.ReadOnly {
		t.Fatalf("BeginTx options = %+v, want one READ ONLY transaction", b.opts)
	}
	if len(b.tx.execs) != 1 || b.tx.execs[0] != "SET LOCAL statement_timeout = 120000" {
		t.Fatalf("statements before the query = %q, want the SET LOCAL of the 2-minute budget", b.tx.execs)
	}
	if len(b.tx.queries) != 1 || b.tx.queries[0] != "SELECT 1" {
		t.Fatalf("queries = %q", b.tx.queries)
	}
	if b.tx.rollbacks != 0 {
		t.Fatal("transaction ended before the rows were read")
	}
	for rows.Next() {
	}
	if b.tx.rollbacks != 1 {
		t.Fatalf("rollbacks after Next ran out = %d, want 1", b.tx.rollbacks)
	}
	rows.Close() // sqlc defers Close after reading to the end
	rows.Close()
	if b.tx.rollbacks != 1 {
		t.Fatalf("rollbacks after Close = %d, want still 1", b.tx.rollbacks)
	}
}

func TestLongReader_CloseEndsTx(t *testing.T) {
	r, b := newFakeLongReader(time.Minute)
	rows, err := r.Query(context.Background(), "SELECT 1")
	if err != nil {
		t.Fatal(err)
	}
	rows.Next() // stop early
	rows.Close()
	if b.tx.rollbacks != 1 {
		t.Fatalf("rollbacks after an early Close = %d, want 1", b.tx.rollbacks)
	}
}

func TestLongReader_QueryRowAndExecEndTx(t *testing.T) {
	r, b := newFakeLongReader(time.Minute)
	row := r.QueryRow(context.Background(), "SELECT 1")
	if b.tx.rollbacks != 0 {
		t.Fatal("QueryRow ended the transaction before Scan")
	}
	if err := row.Scan(); err != nil {
		t.Fatal(err)
	}
	if b.tx.rollbacks != 1 {
		t.Fatalf("rollbacks after Scan = %d, want 1", b.tx.rollbacks)
	}
	if _, err := r.Exec(context.Background(), "SELECT 1"); err != nil {
		t.Fatal(err)
	}
	if b.tx.rollbacks != 2 {
		t.Fatalf("rollbacks after Exec = %d, want 2", b.tx.rollbacks)
	}
	if n := len(b.opts); n != 2 {
		t.Fatalf("transactions begun = %d, want one per query (2)", n)
	}
}

// If the budget can't be set the query doesn't run under the pool's limit
// instead: the error comes back and the transaction ends.
func TestLongReader_SetFailureFailsTheQuery(t *testing.T) {
	r, b := newFakeLongReader(time.Minute)
	boom := errors.New("boom")
	b.tx.execErr = map[string]error{"SET LOCAL statement_timeout = 60000": boom}
	rows, err := r.Query(context.Background(), "SELECT 1")
	if err == nil {
		rows.Close()
	}
	if !errors.Is(err, boom) {
		t.Fatalf("Query err = %v, want the SET failure", err)
	}
	if err := r.QueryRow(context.Background(), "SELECT 1").Scan(); !errors.Is(err, boom) {
		t.Fatalf("QueryRow err = %v, want the SET failure", err)
	}
	if len(b.tx.queries) != 0 {
		t.Fatalf("queries ran without their budget: %q", b.tx.queries)
	}
	if b.tx.rollbacks != 2 {
		t.Fatalf("rollbacks = %d, want 2", b.tx.rollbacks)
	}

	b.err = errors.New("no connection")
	if _, err := r.Exec(context.Background(), "SELECT 1"); !errors.Is(err, b.err) {
		t.Fatalf("Exec err = %v, want the BeginTx failure", err)
	}
}

func TestLongReader_Timeout(t *testing.T) {
	r := &LongReader{budget: 2 * time.Minute}
	if got := r.timeout(context.Background()); got != 2*time.Minute {
		t.Errorf("no deadline: timeout %v, want the 2m budget", got)
	}
	if got := (&LongReader{}).timeout(context.Background()); got != BackgroundReadTimeout {
		t.Errorf("no budget, no deadline: timeout %v, want BackgroundReadTimeout", got)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if got := r.timeout(ctx); got > 10*time.Second || got < 9*time.Second {
		t.Errorf("10s deadline: timeout %v, want what is left of it", got)
	}
	ctx, cancel = context.WithTimeout(context.Background(), time.Hour)
	defer cancel()
	if got := r.timeout(ctx); got != 2*time.Minute {
		t.Errorf("deadline past the budget: timeout %v, want the 2m budget", got)
	}
	ctx, cancel = context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	if got := r.timeout(ctx); got != time.Millisecond {
		t.Errorf("expired deadline: timeout %v, want 1ms (0 would mean no limit)", got)
	}
}
