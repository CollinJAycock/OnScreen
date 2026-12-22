//go:build integration

package migrations_test

import (
	"context"
	"strings"
	"testing"

	"github.com/pressly/goose/v3"

	_ "github.com/jackc/pgx/v5/stdlib"

	"github.com/onscreen/onscreen/internal/db/migrations"
	"github.com/onscreen/onscreen/internal/testdb"
)

// TestTakenAtIndexes_DownUp_Integration: 00070 builds its indexes
// CONCURRENTLY outside a transaction. Both come up valid, Down drops them,
// and Up after Down rebuilds them (the DROP ... IF EXISTS before each CREATE
// is what lets a re-run over an interrupted build succeed).
//
// Run with: go test -tags 'dev integration' -p 1 -run TakenAtIndexes ./internal/db/migrations/
func TestTakenAtIndexes_DownUp_Integration(t *testing.T) {
	pool, dsn := testdb.NewWithDSN(t)
	ctx := context.Background()
	indexes := []string{"idx_media_items_lib_type_taken_desc", "idx_media_items_lib_type_taken_asc"}

	valid := func(name string) (exists, ok bool) {
		t.Helper()
		err := pool.QueryRow(ctx, `
			SELECT i.indisvalid FROM pg_index i
			JOIN pg_class c ON c.oid = i.indexrelid
			WHERE c.relname = $1`, name).Scan(&ok)
		if err != nil {
			return false, false
		}
		return true, ok
	}
	for _, name := range indexes {
		if exists, ok := valid(name); !exists || !ok {
			t.Fatalf("%s after Up: exists=%v valid=%v", name, exists, ok)
		}
	}

	db, err := goose.OpenDBWithDriver("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	goose.SetBaseFS(migrations.FS)
	if err := goose.SetDialect("postgres"); err != nil {
		t.Fatal(err)
	}
	if err := goose.DownToContext(ctx, db, ".", 69); err != nil {
		t.Fatalf("down to 69: %v", err)
	}
	for _, name := range indexes {
		if exists, _ := valid(name); exists {
			t.Fatalf("%s still there after Down", name)
		}
	}
	// A leftover from an interrupted build: Up must replace it, not skip it.
	if _, err := pool.Exec(ctx, `CREATE INDEX idx_media_items_lib_type_taken_desc ON media_items (id)`); err != nil {
		t.Fatal(err)
	}
	if err := goose.UpContext(ctx, db, "."); err != nil {
		t.Fatalf("up: %v", err)
	}
	for _, name := range indexes {
		if exists, ok := valid(name); !exists || !ok {
			t.Fatalf("%s after Down/Up: exists=%v valid=%v", name, exists, ok)
		}
	}
	var def string
	if err := pool.QueryRow(ctx, `SELECT pg_get_indexdef('public.idx_media_items_lib_type_taken_desc'::regclass)`).Scan(&def); err != nil {
		t.Fatal(err)
	}
	const want = "(library_id, type, originally_available_at DESC NULLS LAST, created_at DESC, id)"
	if !strings.Contains(def, want) {
		t.Fatalf("rebuilt index is %q, want key %s", def, want)
	}
}
