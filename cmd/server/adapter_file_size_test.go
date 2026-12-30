package main

import (
	"context"
	"regexp"
	"strconv"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/onscreen/onscreen/internal/db/gen"
	"github.com/onscreen/onscreen/internal/domain/media"
)

// execRecorder is the database under gen.New; it keeps the last statement.
type execRecorder struct {
	gen.DBTX
	sql  string
	args []any
}

func (r *execRecorder) Exec(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	r.sql, r.args = sql, args
	return pgconn.CommandTag{}, nil
}

// assigned returns the value the statement stores in column.
func (r *execRecorder) assigned(t *testing.T, column string) any {
	t.Helper()
	m := regexp.MustCompile(`\b` + column + `\s*=\s*\$(\d+)`).FindStringSubmatch(r.sql)
	if m == nil {
		t.Fatalf("the statement doesn't store %s:\n%s", column, r.sql)
	}
	n, err := strconv.Atoi(m[1])
	if err != nil || n > len(r.args) {
		t.Fatalf("%s = $%s with %d arguments", column, m[1], len(r.args))
	}
	return r.args[n-1]
}

// The size a scan reads has to reach the row. The update of a known file left
// it out, so a file replaced under its path kept its old size for good.
func TestMediaAdapter_FileUpdatesStoreSize(t *testing.T) {
	ctx, hash := context.Background(), "hash of the new file"
	db := &execRecorder{}
	a := &mediaAdapter{q: gen.New(db)}

	if err := a.UpdateMediaFileTechnicalMetadata(ctx, uuid.New(), media.CreateFileParams{FileSize: 200, FileHash: &hash}); err != nil {
		t.Fatal(err)
	}
	if got := db.assigned(t, "file_size"); got != int64(200) {
		t.Errorf("file_size = %v, want 200", got)
	}
	if got, _ := db.assigned(t, "file_hash").(*string); got == nil || *got != hash {
		t.Errorf("file_hash = %v, want the new file's", got)
	}

	if err := a.UpdateMediaFileSize(ctx, uuid.New(), 300); err != nil {
		t.Fatal(err)
	}
	if got := db.assigned(t, "file_size"); got != int64(300) {
		t.Errorf("corrected file_size = %v, want 300", got)
	}
}
