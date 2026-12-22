package db

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// BackgroundReadTimeout is the statement_timeout LongReads gives a query
// whose context carries no deadline of its own (a scheduler task): far above
// ReadStatementTimeout, since no request waits on it, but still a bound, so
// one stuck aggregate can't hold a read connection for ever.
const BackgroundReadTimeout = 10 * time.Minute

// longReadEndTimeout bounds the ROLLBACK that ends each LongReader
// transaction.
const longReadEndTimeout = 5 * time.Second

// txBeginner is the part of *pgxpool.Pool a LongReader uses.
type txBeginner interface {
	BeginTx(ctx context.Context, opts pgx.TxOptions) (pgx.Tx, error)
}

// LongReader is a query surface (it satisfies gen.DBTX) for background reads
// on the read pool that have a longer time budget than the pool's
// statement_timeout. Build it with LongReads.
type LongReader struct {
	pool   txBeginner
	budget time.Duration
}

// LongReads returns a LongReader on pool; wrap it with gen.New. It is for
// background reads that run detached from any request with a budget of their
// own: the hub's trending fetch (2 minutes) and the static-ABR popularity
// pass. On the read pool, whose statement_timeout is ReadStatementTimeout,
// those were cancelled at 30 s, so a trending query that had grown past that
// never succeeded again.
//
// Each query runs in its own READ ONLY transaction that first sets
// statement_timeout, with SET LOCAL, to budget (BackgroundReadTimeout if
// budget is not positive) or to what is left of the context's deadline when
// that is sooner. SET LOCAL ends with the transaction, so the connection goes
// back to the pool with the pool's own limit, and it works through pgBouncer
// in session and transaction mode alike. It also overrides a
// statement_timeout set in DATABASE_RO_URL: that one is for request reads.
// READ ONLY refuses a write (SQLSTATE 25006) even when the read pool is the
// primary.
func LongReads(pool *pgxpool.Pool, budget time.Duration) *LongReader {
	return &LongReader{pool: pool, budget: budget}
}

// timeout is the statement_timeout for a query run under ctx.
func (r *LongReader) timeout(ctx context.Context) time.Duration {
	d := r.budget
	if d <= 0 {
		d = BackgroundReadTimeout
	}
	if dl, ok := ctx.Deadline(); ok {
		d = min(d, time.Until(dl))
	}
	// statement_timeout = 0 would mean no limit: an expired context gets the
	// smallest real one (the query fails on the context anyway).
	return max(d, time.Millisecond)
}

// begin opens the read-only transaction and sets its statement_timeout.
func (r *LongReader) begin(ctx context.Context) (pgx.Tx, error) {
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, err
	}
	ms := (r.timeout(ctx) + time.Millisecond - 1) / time.Millisecond
	if _, err := tx.Exec(ctx, fmt.Sprintf("SET LOCAL statement_timeout = %d", ms)); err != nil {
		endLongRead(ctx, tx)
		return nil, fmt.Errorf("set statement_timeout: %w", err)
	}
	return tx, nil
}

// endLongRead rolls tx back: it only read, so nothing is lost, and unlike
// COMMIT a rollback can't fail on what the reads did. Detached from ctx, so a
// caller that gave up still hands the pool a clean connection (pgx drops the
// connection if the rollback fails).
func endLongRead(ctx context.Context, tx pgx.Tx) {
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), longReadEndTimeout)
	defer cancel()
	_ = tx.Rollback(rctx)
}

// Exec runs sql in its own read-only transaction.
func (r *LongReader) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	tx, err := r.begin(ctx)
	if err != nil {
		return pgconn.CommandTag{}, err
	}
	defer endLongRead(ctx, tx)
	return tx.Exec(ctx, sql, args...)
}

// Query runs sql in its own read-only transaction, which ends when the rows
// are closed or read to the end.
func (r *LongReader) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	tx, err := r.begin(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := tx.Query(ctx, sql, args...)
	if err != nil {
		endLongRead(ctx, tx)
		return nil, err
	}
	return &longReadRows{Rows: rows, end: func() { endLongRead(ctx, tx) }}, nil
}

// QueryRow runs sql in its own read-only transaction, which ends with Scan.
func (r *LongReader) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	tx, err := r.begin(ctx)
	if err != nil {
		return longReadErrRow{err: err}
	}
	return &longReadRow{row: tx.QueryRow(ctx, sql, args...), end: func() { endLongRead(ctx, tx) }}
}

// longReadRows ends the transaction once the rows are done with: on Close,
// or when Next runs out (pgx closes the rows itself then, and a caller may
// stop there).
type longReadRows struct {
	pgx.Rows
	end  func()
	once sync.Once
}

func (r *longReadRows) Next() bool {
	if r.Rows.Next() {
		return true
	}
	r.once.Do(r.end)
	return false
}

func (r *longReadRows) Close() {
	r.Rows.Close()
	r.once.Do(r.end)
}

type longReadRow struct {
	row pgx.Row
	end func()
}

func (r *longReadRow) Scan(dest ...any) error {
	defer r.end()
	return r.row.Scan(dest...)
}

type longReadErrRow struct{ err error }

func (r longReadErrRow) Scan(...any) error { return r.err }
