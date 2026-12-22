//go:build integration

// Directory-scan dedupe reads a scope's duplicate groups through
// idx_media_items_dedupe_norm (00075) instead of normalizing every top-level
// title in the library. In package gen (not gen_test) to EXPLAIN the
// generated query text itself.
//
// Run with: go test -tags 'dev integration' -p 1 -run DedupeNormIndex ./internal/db/gen/
package gen

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/testdb"
)

func TestDedupeNormIndex_ScopedPassUsesIndex_Integration(t *testing.T) {
	pool := testdb.New(t)
	q := New(pool)
	ctx := context.Background()

	lib, err := q.CreateLibrary(ctx, CreateLibraryParams{
		Name: "shows", Type: "show", ScanPaths: []string{"/tmp/shows"},
		Agent: "tmdb", Language: "en", ScanInterval: time.Hour, MetadataRefreshInterval: 24 * time.Hour,
	})
	if err != nil {
		t.Fatal(err)
	}
	// A library big enough that a sequential scan is the expensive choice.
	if _, err := pool.Exec(ctx, `
		INSERT INTO media_items (library_id, type, title, sort_title, genres, tags)
		SELECT $1, 'show', 'Show ' || g, 'show ' || g, '{}', '{}'
		FROM generate_series(1, 5000) g`, lib.ID); err != nil {
		t.Fatal(err)
	}
	var target uuid.UUID
	if err := pool.QueryRow(ctx, `
		INSERT INTO media_items (library_id, type, title, sort_title, genres, tags)
		VALUES ($1, 'show', 'The Office', 'office', '{}', '{}') RETURNING id`, lib.ID).Scan(&target); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `ANALYZE media_items`); err != nil {
		t.Fatal(err)
	}

	rows, err := pool.Query(ctx, "EXPLAIN "+listDuplicateTopLevelItemsIn, []uuid.UUID{target}, "show", lib.ID)
	if err != nil {
		t.Fatal(err)
	}
	var plan strings.Builder
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatal(err)
		}
		fmt.Fprintln(&plan, line)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(plan.String(), "idx_media_items_dedupe_norm") {
		t.Errorf("scoped dedupe does not read through idx_media_items_dedupe_norm:\n%s", plan.String())
	}
}
