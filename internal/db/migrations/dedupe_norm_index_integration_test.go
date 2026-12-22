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

// TestDedupeNormIndex_DownUp_Integration: 00075 builds
// idx_media_items_dedupe_norm CONCURRENTLY outside a transaction. It comes up
// valid, Down drops it, and Up after Down rebuilds it over an invalid
// leftover of the same name.
//
// Run with: go test -tags 'dev integration' -p 1 -run DedupeNormIndex ./internal/db/migrations/
func TestDedupeNormIndex_DownUp_Integration(t *testing.T) {
	pool, dsn := testdb.NewWithDSN(t)
	ctx := context.Background()
	const name = "idx_media_items_dedupe_norm"

	valid := func() (exists, ok bool) {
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
	if exists, ok := valid(); !exists || !ok {
		t.Fatalf("after Up: exists=%v valid=%v", exists, ok)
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
	if err := goose.DownToContext(ctx, db, ".", 74); err != nil {
		t.Fatalf("down to 74: %v", err)
	}
	if exists, _ := valid(); exists {
		t.Fatal("index still there after Down")
	}
	// A leftover from an interrupted build: Up must replace it, not skip it.
	if _, err := pool.Exec(ctx, `CREATE INDEX `+name+` ON media_items (id)`); err != nil {
		t.Fatal(err)
	}
	if err := goose.UpContext(ctx, db, "."); err != nil {
		t.Fatalf("up: %v", err)
	}
	if exists, ok := valid(); !exists || !ok {
		t.Fatalf("after Down/Up: exists=%v valid=%v", exists, ok)
	}
	var def string
	if err := pool.QueryRow(ctx, `SELECT pg_get_indexdef('public.`+name+`'::regclass)`).Scan(&def); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"normalize_dedupe_title(title)", "WHERE ((parent_id IS NULL) AND (deleted_at IS NULL))"} {
		if !strings.Contains(def, want) {
			t.Errorf("index definition %q lacks %q", def, want)
		}
	}
}
