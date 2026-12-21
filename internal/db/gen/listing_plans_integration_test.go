//go:build integration

// Query-plan guards for the library listing queries: the plans a big
// library pays for on every grid page. Package gen (not gen_test) so the
// tests EXPLAIN the generated SQL itself rather than a copy that could drift.
//
// Run with: go test -tags 'dev integration' -p 1 -run Integration_ListingPlan ./internal/db/gen/
package gen

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/onscreen/onscreen/internal/testdb"
)

// explain returns EXPLAIN (COSTS OFF) of sql run with args: the plan the
// server would pick for those parameter values.
func explain(ctx context.Context, t *testing.T, pool *pgxpool.Pool, sql string, args ...any) string {
	t.Helper()
	rows, err := pool.Query(ctx, "EXPLAIN (COSTS OFF) "+sql, args...)
	if err != nil {
		t.Fatalf("EXPLAIN: %v", err)
	}
	lines, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatalf("EXPLAIN rows: %v", err)
	}
	return strings.Join(lines, "\n")
}

// seedPlanLibrary creates a library of n items of itemType, one in seven with
// no originally_available_at and a few deleted, among a second library's
// rows of other types so the listing has a real range to pick from, then
// VACUUM ANALYZEs, as autovacuum would have, so the planner sees the real
// row counts and a visibility map that makes index-only scans index-only.
func seedPlanLibrary(ctx context.Context, t *testing.T, pool *pgxpool.Pool, libType, itemType string, n int) uuid.UUID {
	t.Helper()
	var lib, other uuid.UUID
	if err := pool.QueryRow(ctx, `INSERT INTO libraries (name, type, scan_paths) VALUES ($1, $2, $3) RETURNING id`,
		"plan-"+uuid.NewString()[:8], libType, []string{"/tmp/plan"}).Scan(&lib); err != nil {
		t.Fatalf("library: %v", err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO libraries (name, type, scan_paths) VALUES ($1, 'movie', $2) RETURNING id`,
		"plan-other-"+uuid.NewString()[:8], []string{"/tmp/plan-other"}).Scan(&other); err != nil {
		t.Fatalf("other library: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO media_items (library_id, type, title, sort_title, year, rating,
		                         originally_available_at, created_at, deleted_at)
		SELECT $1, $2, 'Item ' || g, 'item ' || lpad(g::text, 6, '0'), 1990 + g % 30, (g % 100) / 10.0,
		       CASE WHEN g % 7 = 0 THEN NULL ELSE date '2000-01-01' + (g % 5000) END,
		       timestamptz '2024-01-01' + g * interval '1 minute',
		       CASE WHEN g % 50 = 0 THEN now() END
		FROM generate_series(1, $3) g`, lib, itemType, n); err != nil {
		t.Fatalf("seed items: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO media_items (library_id, type, title, sort_title)
		SELECT $1, 'movie', 'Movie ' || g, 'movie ' || g FROM generate_series(1, $2) g`, other, n); err != nil {
		t.Fatalf("seed other items: %v", err)
	}
	if _, err := pool.Exec(ctx, `VACUUM ANALYZE media_items`); err != nil {
		t.Fatalf("vacuum analyze: %v", err)
	}
	return lib
}

// filteredListingArgs are a ListMediaItemsBy* query's arguments, in order,
// for an unfiltered admin listing of lib's itemType rows.
func filteredListingArgs(lib uuid.UUID, itemType string, limit, offset int32) []any {
	return []any{lib, itemType, limit, offset,
		(*string)(nil), (*int32)(nil), (*int32)(nil), pgtype.Numeric{}, (*int32)(nil),
		[]string(nil), []string(nil), (*string)(nil), uuid.New()}
}

// TestIntegration_ListingPlan_TakenAtUsesIndex: the "Date taken" grid (the
// photo and home-video default) reads a page off an index in sort order,
// with no sort of the whole library, in both directions (00070).
func TestIntegration_ListingPlan_TakenAtUsesIndex(t *testing.T) {
	pool := testdb.New(t)
	ctx := context.Background()

	for _, tc := range []struct{ libType, itemType string }{
		{"photo", "photo"},
		{"home_video", "home_video"},
	} {
		lib := seedPlanLibrary(ctx, t, pool, tc.libType, tc.itemType, 20000)
		for _, q := range []struct {
			name, sql, index string
		}{
			{"ListMediaItemsByTakenAt", listMediaItemsByTakenAt, "idx_media_items_lib_type_taken_desc"},
			{"ListMediaItemsByTakenAtAsc", listMediaItemsByTakenAtAsc, "idx_media_items_lib_type_taken_asc"},
		} {
			for _, offset := range []int32{0, 500} {
				plan := explain(ctx, t, pool, q.sql, filteredListingArgs(lib, tc.itemType, 50, offset)...)
				if !strings.Contains(plan, q.index) || strings.Contains(plan, "Sort") {
					t.Errorf("%s %s offset %d: want an ordered read of %s and no Sort; plan:\n%s",
						tc.itemType, q.name, offset, q.index, plan)
				}
			}
		}
	}
}
