// Hand-written: where an item sits in a library listing. sqlc can't share
// one query's ORDER BY with another, and a copied ORDER BY drifts, so the
// position queries are derived at startup from the generated listing
// queries themselves: the same FROM and WHERE, and a "sorts before the
// item" test built key by key from the listing's own ORDER BY.
//
// The position is the number of listed rows that sort before the item.
// Counting them reads the rows up to the item (an index range on the sort's
// index where there is one); numbering the whole listing with row_number()
// read and sorted every row on every call. The listing's total is the Count
// query's (CountMediaItems / CountMediaItemsFiltered), not part of this.
package gen

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/google/uuid"
)

// listingQueries are the listing queries a position can be asked of, by
// query name. ListMediaItems is the unfiltered title listing; the others
// are the filtered listings, one per sort, which share
// ListMediaItemsByTitleParams' parameters.
var listingQueries = map[string]string{
	"ListMediaItems":                  listMediaItems,
	"ListMediaItemsByTitle":           listMediaItemsByTitle,
	"ListMediaItemsByTitleDesc":       listMediaItemsByTitleDesc,
	"ListMediaItemsByYear":            listMediaItemsByYear,
	"ListMediaItemsByYearDesc":        listMediaItemsByYearDesc,
	"ListMediaItemsByRating":          listMediaItemsByRating,
	"ListMediaItemsByRatingAsc":       listMediaItemsByRatingAsc,
	"ListMediaItemsByDateAdded":       listMediaItemsByDateAdded,
	"ListMediaItemsByDateAddedAsc":    listMediaItemsByDateAddedAsc,
	"ListMediaItemsByTakenAt":         listMediaItemsByTakenAt,
	"ListMediaItemsByTakenAtAsc":      listMediaItemsByTakenAtAsc,
	"ListMediaItemsByParentTitle":     listMediaItemsByParentTitle,
	"ListMediaItemsByParentTitleDesc": listMediaItemsByParentTitleDesc,
}

// The parameter count of each listing shape: library, type, limit, offset,
// then (filtered) genre, years, rating, rating ceiling, labels, watch.
const (
	unfilteredListingParams = 4
	filteredListingParams   = 13
)

type positionQuery struct {
	sql string
	err error
}

var listingPositionQueries = func() map[string]positionQuery {
	out := make(map[string]positionQuery, len(listingQueries))
	for name, q := range listingQueries {
		want := filteredListingParams
		if name == "ListMediaItems" {
			want = unfilteredListingParams
		}
		sql, err := listingPositionSQL(q, want)
		if err != nil {
			err = fmt.Errorf("position in %s: %w", name, err)
		}
		out[name] = positionQuery{sql: sql, err: err}
	}
	return out
}()

var sqlParam = regexp.MustCompile(`\$(\d+)`)

// sortKey is one ORDER BY item: the expression, its direction, and where
// its NULLs go (Postgres' default: last ascending, first descending).
type sortKey struct {
	expr       string
	desc       bool
	nullsFirst bool
}

// parseOrderBy splits an ORDER BY list into its keys. Only plain column
// references with ASC/DESC and NULLS FIRST/LAST are accepted: anything else
// (an expression, a COLLATE, a USING) is refused rather than compared in a
// way that might not match the sort.
func parseOrderBy(orderBy string) ([]sortKey, error) {
	var keys []sortKey
	for _, item := range strings.Split(orderBy, ",") {
		f := strings.Fields(item)
		if len(f) == 0 {
			return nil, fmt.Errorf("empty ORDER BY item in %q", orderBy)
		}
		k := sortKey{expr: f[0]}
		if !sortColumn.MatchString(k.expr) {
			return nil, fmt.Errorf("ORDER BY item %q is not a column", strings.TrimSpace(item))
		}
		f = f[1:]
		if len(f) > 0 && (f[0] == "ASC" || f[0] == "DESC") {
			k.desc = f[0] == "DESC"
			f = f[1:]
		}
		k.nullsFirst = k.desc
		if len(f) >= 2 && f[0] == "NULLS" && (f[1] == "FIRST" || f[1] == "LAST") {
			k.nullsFirst = f[1] == "FIRST"
			f = f[2:]
		}
		if len(f) > 0 {
			return nil, fmt.Errorf("ORDER BY item %q: unexpected %q", strings.TrimSpace(item), strings.Join(f, " "))
		}
		keys = append(keys, k)
	}
	return keys, nil
}

var sortColumn = regexp.MustCompile(`^([a-z_][a-z0-9_]*\.)?[a-z_][a-z0-9_]*$`)

// beforeKey is "row's e sorts strictly before the target's t" for one key:
// `e < t` (or >) between two values, plus the NULL that sorts ahead of a
// value. Two NULLs tie. It may be NULL rather than false when e or t is
// NULL, which a WHERE treats as false; nothing negates it.
func (k sortKey) before(t string) string {
	op := "<"
	if k.desc {
		op = ">"
	}
	if k.nullsFirst {
		return fmt.Sprintf("(%s %s %s OR (%s IS NULL AND %s IS NOT NULL))", k.expr, op, t, k.expr, t)
	}
	return fmt.Sprintf("(%s %s %s OR (%s IS NOT NULL AND %s IS NULL))", k.expr, op, t, k.expr, t)
}

// beforeKeys is "the row sorts strictly before the target" over keys,
// lexicographically: strictly before on the first key, or tied on it and
// before on the rest. ts are the target's values, one per key.
func beforeKeys(keys []sortKey, ts []string) string {
	b := keys[0].before(ts[0])
	if len(keys) == 1 {
		return b
	}
	return fmt.Sprintf("(%s OR (%s IS NOT DISTINCT FROM %s AND %s))", b, keys[0].expr, ts[0], beforeKeys(keys[1:], ts[1:]))
}

// listingPositionSQL turns a generated listing query (SELECT … FROM …
// WHERE … ORDER BY … LIMIT $3 OFFSET $4) into one answering how many of
// its rows sort before an item: the item's sort keys are read under the
// listing's filters (no row: the item is not listed), then the rows before
// it are counted under the same filters.
//
// The count is split on the first sort key so each part is an index range
// on that key, not a test of every row in the library: rows strictly
// before the item's value (`key < $v`, or >), rows whose NULL sorts ahead
// of it, and the item's own value (or NULL) with the remaining keys
// deciding. The parts are disjoint, and the target's NULLs switch the
// parts that can't apply off before they read anything.
//
// The page parameters are dropped and the ones after them renumbered down
// by two, so the query takes the listing's arguments without LIMIT and
// OFFSET, then the item's id.
func listingPositionSQL(listing string, wantParams int) (string, error) {
	body := listing
	if strings.HasPrefix(body, "-- name:") {
		_, body, _ = strings.Cut(body, "\n")
	}
	body = strings.TrimSpace(body)
	cols, ok := strings.CutPrefix(body, "SELECT ")
	if !ok {
		return "", fmt.Errorf("does not start with SELECT")
	}
	cols, tail, ok := strings.Cut(cols, "\nFROM ")
	if !ok {
		return "", fmt.Errorf("no FROM line")
	}
	idCol, _, _ := strings.Cut(cols, ",")
	idCol = strings.TrimSpace(idCol)
	if idCol != "id" && !strings.HasSuffix(idCol, ".id") {
		return "", fmt.Errorf("first column is %q, not the item id", idCol)
	}
	if n := strings.Count(tail, "\nORDER BY "); n != 1 {
		return "", fmt.Errorf("%d ORDER BY lines, want 1", n)
	}
	fromWhere, orderBy, _ := strings.Cut(tail, "\nORDER BY ")
	orderBy, page, ok := strings.Cut(orderBy, "\n")
	if !ok || page != "LIMIT $3 OFFSET $4" {
		return "", fmt.Errorf("does not end ORDER BY …, LIMIT $3 OFFSET $4")
	}
	params := 0
	for _, m := range sqlParam.FindAllStringSubmatch(tail, -1) {
		if n, _ := strconv.Atoi(m[1]); n > params {
			params = n
		}
	}
	if params != wantParams {
		return "", fmt.Errorf("takes %d parameters, want %d", params, wantParams)
	}
	if n := strings.Count(fromWhere, "\nWHERE "); n != 1 {
		return "", fmt.Errorf("%d WHERE lines, want 1", n)
	}
	from, where, _ := strings.Cut(fromWhere, "\nWHERE ")
	renumber := func(s string) (string, error) {
		var err error
		out := sqlParam.ReplaceAllStringFunc(s, func(p string) string {
			n, _ := strconv.Atoi(p[1:])
			switch {
			case n == 3 || n == 4:
				err = fmt.Errorf("uses the page parameter %s outside LIMIT/OFFSET", p)
				return p
			case n > 4:
				return "$" + strconv.Itoa(n-2)
			}
			return p
		})
		return out, err
	}
	var err error
	if from, err = renumber(from); err != nil {
		return "", err
	}
	if where, err = renumber(where); err != nil {
		return "", err
	}
	itemParam := params - 2 + 1

	// The watch filter's set of started items (media_watch_started) is the
	// same in every part: build it once, in a CTE the parts read, rather
	// than once per part. MATERIALIZED, so it is computed at most once, and
	// only if a part evaluates the filter (with no watch filter, none does).
	var with string
	if calls := watchStartedCall.FindAllString(from+"\n"+where, -1); len(calls) > 0 {
		for _, c := range calls[1:] {
			if c != calls[0] {
				return "", fmt.Errorf("calls media_watch_started with different arguments: %s, %s", calls[0], c)
			}
		}
		from = strings.ReplaceAll(from, calls[0], positionWatchStarted)
		where = strings.ReplaceAll(where, calls[0], positionWatchStarted)
		with = fmt.Sprintf("WITH %s AS MATERIALIZED (SELECT * FROM %s)\n", positionWatchStarted, calls[0])
	}

	keys, err := parseOrderBy(orderBy)
	if err != nil {
		return "", err
	}
	if last := keys[len(keys)-1]; last.expr != idCol {
		return "", fmt.Errorf("ORDER BY ends with %s, not the item id %s: positions would be ambiguous", last.expr, idCol)
	}

	ts := make([]string, len(keys))
	sel := make([]string, len(keys))
	for i, k := range keys {
		ts[i] = fmt.Sprintf("position_target.k%d", i+1)
		sel[i] = fmt.Sprintf("%s AS k%d", k.expr, i+1)
	}
	listed := func(cond string) string {
		return fmt.Sprintf("SELECT count(*) FROM %s\nWHERE (%s)\n  AND %s", from, where, cond)
	}
	first, t1 := keys[0], ts[0]
	op := "<"
	if first.desc {
		op = ">"
	}
	parts := []string{listed(fmt.Sprintf("%s %s %s", first.expr, op, t1))}
	if first.nullsFirst {
		parts = append(parts, listed(fmt.Sprintf("%s IS NULL AND %s IS NOT NULL", first.expr, t1)))
	} else {
		parts = append(parts, listed(fmt.Sprintf("%s IS NOT NULL AND %s IS NULL", first.expr, t1)))
	}
	if len(keys) > 1 {
		rest := beforeKeys(keys[1:], ts[1:])
		parts = append(parts,
			listed(fmt.Sprintf("%s = %s AND %s", first.expr, t1, rest)),
			listed(fmt.Sprintf("%s IS NULL AND %s IS NULL AND %s", first.expr, t1, rest)))
	}
	return fmt.Sprintf("%sSELECT (%s) AS pos\nFROM (SELECT %s\nFROM %s\nWHERE (%s)\n  AND %s = $%d) position_target",
		with, strings.Join(parts, ")\n + ("), strings.Join(sel, ", "), from, where, idCol, itemParam), nil
}

// watchStartedCall is a call of the watch filter's set-returning function,
// arguments and all (they are parameters and casts, no parentheses).
var watchStartedCall = regexp.MustCompile(`media_watch_started\([^()]*\)`)

// positionWatchStarted names the CTE a position query reads the watch
// filter's started set from.
const positionWatchStarted = "position_watch_started"

func (q *Queries) listingPosition(ctx context.Context, listing string, args ...any) (int64, error) {
	pq, ok := listingPositionQueries[listing]
	if !ok {
		return 0, fmt.Errorf("no listing query %q", listing)
	}
	if pq.err != nil {
		return 0, pq.err
	}
	var pos int64
	err := q.db.QueryRow(ctx, pq.sql, args...).Scan(&pos)
	return pos, err
}

// PositionInListMediaItems is itemID's 0-based row in ListMediaItems for
// the library and type. pgx.ErrNoRows when the item is not in it.
func (q *Queries) PositionInListMediaItems(ctx context.Context, libraryID uuid.UUID, itemType string, itemID uuid.UUID) (int64, error) {
	return q.listingPosition(ctx, "ListMediaItems", libraryID, itemType, itemID)
}

// PositionInFilteredListing is itemID's 0-based row in the filtered listing
// query named listing (one of the ListMediaItemsBy* sorts) under arg's
// filters; arg.Limit and arg.Offset are ignored. pgx.ErrNoRows when the
// item is not in it.
func (q *Queries) PositionInFilteredListing(ctx context.Context, listing string, arg ListMediaItemsByTitleParams, itemID uuid.UUID) (int64, error) {
	if listing == "ListMediaItems" {
		return 0, fmt.Errorf("ListMediaItems is not a filtered listing")
	}
	return q.listingPosition(ctx, listing,
		arg.LibraryID,
		arg.Type,
		arg.Genre,
		arg.YearMin,
		arg.YearMax,
		arg.RatingMin,
		arg.MaxRatingRank,
		arg.BlockedLabels,
		arg.AllowedLabels,
		arg.Watch,
		arg.WatchUserID,
		itemID,
	)
}
