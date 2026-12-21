package gen

import (
	"strconv"
	"strings"
	"testing"
)

// TestListingPositionQueries derives every listing's position query (as
// package init does) and checks each counts rows under exactly the
// listing's FROM and WHERE, never numbers the listing with a window, and
// takes the listing's arguments without the page, then the item. A change
// to the generated listing SQL that the derivation can't follow fails
// here, not as a 500 from /items/position. That the count matches the
// listing's order, row for row, is the integration test's job
// (TestIntegration_ListingPosition_MatchesListing).
func TestListingPositionQueries(t *testing.T) {
	if len(listingPositionQueries) != len(listingQueries) {
		t.Fatalf("%d position queries for %d listings", len(listingPositionQueries), len(listingQueries))
	}
	for name, listing := range listingQueries {
		if !strings.HasPrefix(listing, "-- name: "+name+" :many\n") {
			t.Errorf("listingQueries[%q] is not the %s query: %.60q", name, name, listing)
		}
		pq := listingPositionQueries[name]
		if pq.err != nil {
			t.Errorf("%s: %v", name, pq.err)
			continue
		}
		if strings.Contains(pq.sql, " OVER ") || strings.Contains(pq.sql, "LIMIT") || strings.Contains(pq.sql, "ORDER BY") {
			t.Errorf("%s: position query numbers, pages or sorts the listing:\n%s", name, pq.sql)
		}

		// The listing's FROM and WHERE, parameters renumbered past the
		// dropped LIMIT/OFFSET, in the item lookup and each of the four
		// counted parts.
		_, from, _ := strings.Cut(listing, "\nFROM ")
		from, _, _ = strings.Cut(from, "\nORDER BY ")
		from = sqlParam.ReplaceAllStringFunc(from, func(p string) string {
			n, _ := strconv.Atoi(p[1:])
			if n > 4 {
				return "$" + strconv.Itoa(n-2)
			}
			return p
		})
		fromPart, where, _ := strings.Cut(from, "\nWHERE ")
		// The watch filter's started set is built once, in a CTE every part
		// reads, not once per part.
		if calls := watchStartedCall.FindAllString(where, -1); len(calls) > 0 {
			where = strings.ReplaceAll(where, calls[0], positionWatchStarted)
			if !strings.HasPrefix(pq.sql, "WITH "+positionWatchStarted+" AS MATERIALIZED (SELECT * FROM "+calls[0]+")\nSELECT ") ||
				strings.Count(pq.sql, "media_watch_started(") != 1 {
				t.Errorf("%s: want media_watch_started once, in a leading MATERIALIZED CTE:\n%s", name, pq.sql)
			}
		} else if name != "ListMediaItems" {
			t.Errorf("%s: filtered listing has no watch filter", name)
		}
		if n := strings.Count(pq.sql, "FROM "+fromPart+"\nWHERE ("+where+")\n  AND "); n != 5 {
			t.Errorf("%s: listing's FROM and WHERE appear %d times, want 5 (item + 4 parts):\n%s", name, n, pq.sql)
		}

		want := 12
		if name == "ListMediaItems" {
			want = 3
		}
		if !strings.HasSuffix(pq.sql, " = $"+strconv.Itoa(want)+") position_target") {
			t.Errorf("%s: item id is not parameter $%d:\n%s", name, want, pq.sql)
		}
		// Every parameter up to the item's is used (a gap would leave
		// Postgres unable to type it), and none past it.
		used := map[int]bool{}
		for _, m := range sqlParam.FindAllStringSubmatch(pq.sql, -1) {
			n, _ := strconv.Atoi(m[1])
			used[n] = true
		}
		for n := 1; n <= want; n++ {
			if !used[n] {
				t.Errorf("%s: parameter $%d unused", name, n)
			}
		}
		if len(used) != want {
			t.Errorf("%s: %d distinct parameters, want %d", name, len(used), want)
		}

		// The item's keys are the listing's ORDER BY columns, in order.
		_, orderBy, _ := strings.Cut(listing, "\nORDER BY ")
		orderBy, _, _ = strings.Cut(orderBy, "\n")
		keys, err := parseOrderBy(orderBy)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		sel := make([]string, len(keys))
		for i, k := range keys {
			sel[i] = k.expr + " AS k" + strconv.Itoa(i+1)
		}
		if !strings.Contains(pq.sql, "FROM (SELECT "+strings.Join(sel, ", ")+"\nFROM ") {
			t.Errorf("%s: item keys are not ORDER BY %s:\n%s", name, orderBy, pq.sql)
		}
	}
}

func TestParseOrderBy(t *testing.T) {
	keys, err := parseOrderBy("p.sort_title DESC NULLS LAST, p.id, m.year ASC NULLS LAST, created_at DESC, rating ASC NULLS FIRST, m.id")
	if err != nil {
		t.Fatal(err)
	}
	want := []sortKey{
		{"p.sort_title", true, false},
		{"p.id", false, false},
		{"m.year", false, false},
		{"created_at", true, true}, // DESC defaults to NULLS FIRST
		{"rating", false, true},
		{"m.id", false, false},
	}
	if len(keys) != len(want) {
		t.Fatalf("keys = %+v", keys)
	}
	for i := range want {
		if keys[i] != want[i] {
			t.Errorf("key %d = %+v, want %+v", i, keys[i], want[i])
		}
	}
	for _, bad := range []string{
		"lower(title), id",
		"title COLLATE \"C\", id",
		"title USING <, id",
		"title DESC NULLS, id",
		"title ASC DESC, id",
		"title,, id",
	} {
		if keys, err := parseOrderBy(bad); err == nil {
			t.Errorf("parseOrderBy(%q) = %+v, want an error", bad, keys)
		}
	}
}

func TestListingPositionSQL_RefusesUnknownShapes(t *testing.T) {
	for name, sql := range map[string]string{
		"no select":         "WITH x AS (SELECT 1) SELECT id FROM x ORDER BY id\nLIMIT $3 OFFSET $4",
		"not id first":      "SELECT title, id\nFROM media_items\nWHERE library_id = $1 AND type = $2\nORDER BY title, id\nLIMIT $3 OFFSET $4",
		"no order by":       "SELECT id\nFROM media_items\nWHERE library_id = $1 AND type = $2\nLIMIT $3 OFFSET $4",
		"two order bys":     "SELECT id\nFROM (SELECT id FROM media_items\nORDER BY id) x\nWHERE $1 = $2\nORDER BY id\nLIMIT $3 OFFSET $4",
		"other paging":      "SELECT id\nFROM media_items\nWHERE library_id = $1 AND type = $2\nORDER BY id\nLIMIT $4 OFFSET $3",
		"extra param":       "SELECT id\nFROM media_items\nWHERE library_id = $1 AND type = $2 AND year = $5\nORDER BY id\nLIMIT $3 OFFSET $4",
		"order by split":    "SELECT id\nFROM media_items\nWHERE library_id = $1 AND type = $2\nORDER BY sort_title,\n  id\nLIMIT $3 OFFSET $4",
		"no where":          "SELECT id\nFROM media_items\nORDER BY id\nLIMIT $3 OFFSET $4",
		"page param used":   "SELECT id\nFROM media_items\nWHERE library_id = $1 AND type = $2 AND year > $3\nORDER BY id\nLIMIT $3 OFFSET $4",
		"not ending in id":  "SELECT id\nFROM media_items\nWHERE library_id = $1 AND type = $2\nORDER BY sort_title\nLIMIT $3 OFFSET $4",
		"expression key":    "SELECT id\nFROM media_items\nWHERE library_id = $1 AND type = $2\nORDER BY lower(title), id\nLIMIT $3 OFFSET $4",
		"ends in other id":  "SELECT m.id\nFROM media_items m JOIN media_items p ON p.id = m.parent_id\nWHERE m.library_id = $1 AND m.type = $2\nORDER BY m.title, p.id\nLIMIT $3 OFFSET $4",
		"collated key":      "SELECT id\nFROM media_items\nWHERE library_id = $1 AND type = $2\nORDER BY title COLLATE \"C\", id\nLIMIT $3 OFFSET $4",
		"unknown direction": "SELECT id\nFROM media_items\nWHERE library_id = $1 AND type = $2\nORDER BY title USING <, id\nLIMIT $3 OFFSET $4",
	} {
		if got, err := listingPositionSQL(sql, unfilteredListingParams); err == nil {
			t.Errorf("%s: derived %q, want an error", name, got)
		}
	}
}
