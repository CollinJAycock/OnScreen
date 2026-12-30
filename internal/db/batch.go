package db

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// BatchQueue is a gen.DBTX whose Exec queues the statement on a pgx.Batch
// instead of running it, so a generated :exec query can be batched without
// copying its SQL out of the gen package. Queries are not supported.
type BatchQueue struct{ Batch *pgx.Batch }

var errBatchQueueExecOnly = errors.New("db.BatchQueue: only :exec queries can be queued")

// Exec queues the statement.
func (q BatchQueue) Exec(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	q.Batch.Queue(sql, args...)
	return pgconn.CommandTag{}, nil
}

// Query fails: a queued statement has no result yet.
func (BatchQueue) Query(context.Context, string, ...any) (pgx.Rows, error) {
	return nil, errBatchQueueExecOnly
}

// QueryRow fails: a queued statement has no result yet.
func (BatchQueue) QueryRow(context.Context, string, ...any) pgx.Row { return batchQueueRow{} }

type batchQueueRow struct{}

func (batchQueueRow) Scan(...any) error { return errBatchQueueExecOnly }
