//go:build integration

// /items/position counts the rows that sort before an item instead of
// numbering the whole listing. The count is built key by key from each
// listing's ORDER BY (listing_position.go); these tests hold it to the
// listing itself, row for row, for every sort, and check its plan reads an
// index range rather than sorting the library.
//
// Run with: go test -tags 'dev integration' -p 1 -run Integration_ListingPosition ./internal/db/gen/
package gen

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// TestIntegration_ListingPosition_MatchesListing: for every listing query,
// every listed type of the fixture (ties, NULL years, ratings, dates and
// parents, mixed ASC/DESC keys) and a spread of filters, each listed item's
// position is its row in the listing; an item the listing leaves out is
// ErrNoRows.
func TestIntegration_ListingPosition_MatchesListing(t *testing.T) {
	// Its own small database, not the plan one: with only the fixture in
	// the table, Postgres settles on a generic plan for each position query
	// after five runs, and the thousands of calls here take a third of the
	// time they take re-planned against the big plan libraries.
	pool := newClusterDB(t)
	ctx := context.Background()
	q := New(pool)
	f := seedWatchFixture(ctx, t, pool)

	type listed struct {
		lib uuid.UUID
		typ string
	}
	types := []listed{{f.showLib, "show"}, {f.showLib, "season"}, {f.showLib, "episode"}, {f.movLib, "movie"}}
	str := func(s string) *string { return &s }
	tv14 := int32(2)
	filters := []struct {
		name  string
		apply func(*ListMediaItemsByTitleParams)
	}{
		{"none", func(*ListMediaItemsByTitleParams) {}},
		{"unwatched", func(p *ListMediaItemsByTitleParams) { p.Watch = str("unwatched") }},
		{"in_progress", func(p *ListMediaItemsByTitleParams) { p.Watch = str("in_progress") }},
		{"TV-14 ceiling", func(p *ListMediaItemsByTitleParams) { p.MaxRatingRank = &tv14 }},
		{"year 2001+", func(p *ListMediaItemsByTitleParams) { y := int32(2001); p.YearMin = &y }},
	}

	checked := 0
	for _, lt := range types {
		// Every item of the library, to probe the ones a listing leaves out.
		var everything []uuid.UUID
		rows, err := pool.Query(ctx, `SELECT id FROM media_items WHERE library_id = $1`, lt.lib)
		if err != nil {
			t.Fatal(err)
		}
		if everything, err = pgx.CollectRows(rows, pgx.RowTo[uuid.UUID]); err != nil {
			t.Fatal(err)
		}

		// The unfiltered title listing.
		plain, err := q.ListMediaItems(ctx, ListMediaItemsParams{LibraryID: lt.lib, Type: lt.typ, Limit: 1000})
		if err != nil {
			t.Fatal(err)
		}
		in := map[uuid.UUID]bool{}
		for i, it := range plain {
			in[it.ID] = true
			pos, err := q.PositionInListMediaItems(ctx, lt.lib, lt.typ, it.ID)
			if err != nil || pos != int64(i) {
				t.Errorf("ListMediaItems %s: %s at %d, position %d (err %v)", lt.typ, it.Title, i, pos, err)
			}
			checked++
		}
		for _, id := range everything {
			if in[id] {
				continue
			}
			if pos, err := q.PositionInListMediaItems(ctx, lt.lib, lt.typ, id); !errors.Is(err, pgx.ErrNoRows) {
				t.Errorf("ListMediaItems %s: unlisted %s has position %d (err %v), want ErrNoRows", lt.typ, id, pos, err)
			}
		}

		for name := range listingQueries {
			if name == "ListMediaItems" {
				continue
			}
			for _, fl := range filters {
				p := ListMediaItemsByTitleParams{LibraryID: lt.lib, Type: lt.typ, Limit: 1000, WatchUserID: f.user}
				fl.apply(&p)
				ids := listIDs(ctx, t, pool, name, p)
				in := map[uuid.UUID]bool{}
				for i, id := range ids {
					in[id] = true
					pos, err := q.PositionInFilteredListing(ctx, name, p, id)
					if err != nil || pos != int64(i) {
						t.Errorf("%s %s [%s]: row %d has position %d (err %v)", name, lt.typ, fl.name, i, pos, err)
					}
					checked++
				}
				for _, id := range everything {
					if in[id] {
						continue
					}
					if pos, err := q.PositionInFilteredListing(ctx, name, p, id); !errors.Is(err, pgx.ErrNoRows) {
						t.Errorf("%s %s [%s]: unlisted %s has position %d (err %v), want ErrNoRows", name, lt.typ, fl.name, id, pos, err)
					}
				}
			}
		}
	}
	if checked < 1000 {
		t.Errorf("only %d positions checked; the fixture is too small to mean much", checked)
	}
}

// TestIntegration_ListingPlan_PositionReadsARange: the position of an item
// deep in a big photo library's "Date taken" listing, and in a title
// listing, is counted off the sort's index with no window over, and no sort
// of, the whole library.
func TestIntegration_ListingPlan_PositionReadsARange(t *testing.T) {
	f := sharedPlanDB(t)
	pool := f.pool
	ctx := context.Background()
	lib := f.photos

	var mid uuid.UUID
	if err := pool.QueryRow(ctx, `SELECT id FROM media_items WHERE library_id = $1 AND type = 'photo'
		AND deleted_at IS NULL AND originally_available_at IS NOT NULL ORDER BY id LIMIT 1 OFFSET $2`,
		lib, planLibrarySize*9/20).Scan(&mid); err != nil {
		t.Fatal(err)
	}
	args := func(name string) []any {
		if name == "ListMediaItems" {
			return []any{lib, "photo", mid}
		}
		a := filteredListingArgs(lib, "photo", 0, 0)
		a = append(a[:2], a[4:]...) // no LIMIT / OFFSET
		return append(a, mid)
	}
	// A count reads its range in either direction, so either taken_at index
	// serves both taken_at listings.
	for name, index := range map[string]string{
		"ListMediaItemsByTakenAt":    "idx_media_items_lib_type_taken_",
		"ListMediaItemsByTakenAtAsc": "idx_media_items_lib_type_taken_",
		"ListMediaItemsByTitle":      "idx_media_items_lib_type_title",
		"ListMediaItems":             "idx_media_items_lib_type_title",
	} {
		plan := explain(ctx, t, pool, listingPositionQueries[name].sql, args(name)...)
		// The watch filter's CTE shows in the plan though nothing reads it
		// here (no ?watch=); its tiny watch_progress may well be a seq scan.
		if strings.Contains(plan, "WindowAgg") || strings.Contains(plan, "Sort") || strings.Contains(plan, "Seq Scan on media_items") ||
			!strings.Contains(plan, "Index Only Scan using "+index) {
			t.Errorf("%s: want counts off %s*, no window, no sort, no seq scan; plan:\n%s", name, index, plan)
		}
		var pos int64
		if err := pool.QueryRow(ctx, listingPositionQueries[name].sql, args(name)...).Scan(&pos); err != nil || pos <= 0 {
			t.Errorf("%s: position %d (err %v)", name, pos, err)
		}
	}
}
