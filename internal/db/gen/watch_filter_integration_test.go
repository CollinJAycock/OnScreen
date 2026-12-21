//go:build integration

// The library watch filter (?watch=) is computed set-based by
// media_watch_started (00072). These tests pin it to media_watch_bucket,
// the per-item definition it replaces in the listing queries, item by item,
// over every listing query, the count, the letters and the random pick.
//
// Run with: go test -tags 'dev integration' -p 1 -run Integration_WatchFilter ./internal/db/gen/
package gen

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/onscreen/onscreen/internal/testdb"
)

// watchFixture is a show library and a movie library with every shape of
// watch state the buckets distinguish, for one user (and noise from another).
type watchFixture struct {
	user, other     uuid.UUID
	showLib, movLib uuid.UUID
}

func seedWatchFixture(ctx context.Context, t *testing.T, pool *pgxpool.Pool) watchFixture {
	t.Helper()
	var f watchFixture
	must := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	id := func(sql string, args ...any) uuid.UUID {
		t.Helper()
		var v uuid.UUID
		if err := pool.QueryRow(ctx, sql, args...).Scan(&v); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		return v
	}
	f.user = id(`INSERT INTO users (username) VALUES ($1) RETURNING id`, "wf-"+uuid.NewString()[:8])
	f.other = id(`INSERT INTO users (username) VALUES ($1) RETURNING id`, "wf-other-"+uuid.NewString()[:8])
	f.showLib = id(`INSERT INTO libraries (name, type, scan_paths) VALUES ($1, 'show', '{/tmp/wf-tv}') RETURNING id`, "wf-tv-"+uuid.NewString()[:8])
	f.movLib = id(`INSERT INTO libraries (name, type, scan_paths) VALUES ($1, 'movie', '{/tmp/wf-mov}') RETURNING id`, "wf-mov-"+uuid.NewString()[:8])

	n := 0
	item := func(lib uuid.UUID, parent *uuid.UUID, typ, title, rating string) uuid.UUID {
		t.Helper()
		n++
		var p, r any
		if parent != nil {
			p = *parent
		}
		if rating != "" {
			r = rating
		}
		// Sort keys with ties and NULLs, so the position tests see them too.
		var year, rate, taken any
		if n%4 != 0 {
			year = 2000 + n%3
		}
		if n%5 != 0 {
			rate = float64(n%4) * 2.5
		}
		if n%3 != 0 {
			taken = time.Date(2020, 1, 1+n%4, 0, 0, 0, 0, time.UTC)
		}
		// "Title #n" sorts as "title": unique titles, tied sort titles.
		sortTitle, _, _ := strings.Cut(strings.ToLower(title), " #")
		return id(`INSERT INTO media_items (library_id, parent_id, type, title, sort_title, content_rating,
		                                    year, rating, originally_available_at, created_at)
		           VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, timestamptz '2024-01-01' + ($10 % 3) * interval '1 day')
		           RETURNING id`,
			lib, p, typ, title, sortTitle, r, year, rate, taken, n)
	}
	base := time.Now().Add(-2 * time.Hour)
	play := func(user, media uuid.UUID, pos, dur int64, at time.Duration) {
		t.Helper()
		must(`INSERT INTO watch_events (user_id, media_id, event_type, position_ms, duration_ms, client_name, occurred_at)
		      VALUES ($1, $2, 'stop', $3, $4, 'Test', $5)`, user, media, pos, dur, base.Add(at))
	}
	markAs := func(user, media uuid.UUID, state string, at time.Duration) {
		t.Helper()
		must(`INSERT INTO watch_progress (user_id, media_id, mark_state, marked_at) VALUES ($1, $2, $3, $4)
		      ON CONFLICT (user_id, media_id) DO UPDATE SET mark_state = EXCLUDED.mark_state, marked_at = EXCLUDED.marked_at`,
			user, media, state, base.Add(at))
	}
	const ep = int64(1_320_000)
	// show builds a show with one season holding episodes of the given
	// ratings (flat: the episodes hang off the show itself).
	show := func(title string, flat bool, ratings ...string) []uuid.UUID {
		sh := item(f.showLib, nil, "show", title, "TV-14")
		parent := sh
		if !flat {
			parent = item(f.showLib, &sh, "season", title+" S1", "")
		}
		var eps []uuid.UUID
		for i, r := range ratings {
			eps = append(eps, item(f.showLib, &parent, "episode", fmt.Sprintf("%s E%d", title, i+1), r))
		}
		return eps
	}

	all := show("Alpha all marked", false, "TV-14", "TV-MA")
	markAs(f.user, all[0], "watched", 0)
	markAs(f.user, all[1], "watched", 0)

	partial := show("Bravo partial", false, "TV-14", "TV-14")
	play(f.user, partial[0], 600_000, ep, 0)

	show("Charlie fresh", false, "TV-14", "TV-14")

	capped := show("Delta capped", false, "TV-14", "TV-MA") // watched under TV-14, in progress above
	play(f.user, capped[0], ep, ep, 0)

	flat := show("Echo flat", true, "TV-14", "TV-14")
	play(f.user, flat[0], ep, ep, 0)
	play(f.user, flat[1], ep, ep, 0)

	show("Foxtrot empty", false)

	under := show("Golf under the floor", false, "TV-14")
	play(f.user, under[0], 30_000, ep, 0)

	maOnly := show("Hotel MA only", false, "TV-MA", "TV-MA")
	play(f.user, maOnly[0], 600_000, ep, 0)

	gone := show("India deleted episode", false, "TV-14", "TV-14")
	play(f.user, gone[0], ep, ep, 0)
	must(`UPDATE media_items SET deleted_at = now() WHERE id = $1`, gone[0])

	unmarked := show("Juliet unmarked", false, "TV-14")
	play(f.user, unmarked[0], ep, ep, 0)
	markAs(f.user, unmarked[0], "unwatched", time.Minute)

	rewatch := show("Kilo rewatching", false, "TV-14", "TV-14")
	play(f.user, rewatch[0], ep, ep, 0)
	play(f.user, rewatch[0], 300_000, ep, time.Minute)
	play(f.user, rewatch[1], ep, ep, 0)

	noise := show("Lima other user", false, "TV-14")
	play(f.other, noise[0], ep, ep, 0)

	// Movies: leaf rows.
	const film = int64(7_200_000)
	m := func(title, rating string) uuid.UUID { return item(f.movLib, nil, "movie", title, rating) }
	markAs(f.user, m("Mike marked", "PG"), "watched", 0)
	play(f.user, m("November halfway", "PG-13"), 3_000_000, film, 0)
	m("Oscar fresh", "R")
	play(f.user, m("Papa sampled", "PG"), 30_000, film, 0)
	finished := m("Quebec finished then rewatched", "PG")
	play(f.user, finished, film, film, 0)
	play(f.user, finished, 600_000, film, time.Minute)
	unseen := m("Romeo marked unwatched", "R")
	play(f.user, unseen, film, film, 0)
	markAs(f.user, unseen, "unwatched", time.Minute)
	play(f.other, m("Sierra other user", "PG"), film, film, 0)
	gonem := m("Tango deleted", "PG")
	markAs(f.user, gonem, "watched", 0)
	must(`UPDATE media_items SET deleted_at = now() WHERE id = $1`, gonem)
	for i := 0; i < 6; i++ {
		// Title ties and leading non-letters for the letters index.
		m(fmt.Sprintf("%d Uniform #%d", i%2, i), "")
	}

	must(`ANALYZE media_items`)
	must(`ANALYZE watch_progress`)
	return f
}

// watchCase is one library listing the filter is checked against.
type watchCase struct {
	lib      uuid.UUID
	itemType string
	watch    string
	rank     *int32
}

func (c watchCase) String() string {
	r := "none"
	if c.rank != nil {
		r = fmt.Sprint(*c.rank)
	}
	return fmt.Sprintf("%s watch=%s rank=%s", c.itemType, c.watch, r)
}

func watchCases(f watchFixture) []watchCase {
	tv14 := int32(2)
	var out []watchCase
	for _, lt := range []struct {
		lib uuid.UUID
		typ string
	}{{f.showLib, "show"}, {f.showLib, "season"}, {f.showLib, "episode"}, {f.movLib, "movie"}} {
		for _, w := range []string{"unwatched", "in_progress", "watched"} {
			for _, r := range []*int32{nil, &tv14} {
				out = append(out, watchCase{lt.lib, lt.typ, w, r})
			}
		}
	}
	return out
}

// wantWatchSet is the listing's rows by media_watch_bucket, per item.
func wantWatchSet(ctx context.Context, t *testing.T, pool *pgxpool.Pool, f watchFixture, c watchCase) []uuid.UUID {
	t.Helper()
	rows, err := pool.Query(ctx, `
		SELECT id FROM media_items
		WHERE library_id = $1 AND type = $2 AND deleted_at IS NULL
		  AND ($3::int IS NULL OR content_rating_rank(content_rating) <= $3)
		  AND media_watch_bucket($4, id, type, $3::int) = $5
		ORDER BY id`, c.lib, c.itemType, c.rank, f.user, c.watch)
	if err != nil {
		t.Fatal(err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	if err != nil {
		t.Fatal(err)
	}
	return ids
}

func (c watchCase) params(f watchFixture) ListMediaItemsByTitleParams {
	w := c.watch
	return ListMediaItemsByTitleParams{
		LibraryID: c.lib, Type: c.itemType, Limit: 1000, MaxRatingRank: c.rank,
		Watch: &w, WatchUserID: f.user,
	}
}

func listingArgs(p ListMediaItemsByTitleParams) []any {
	return []any{p.LibraryID, p.Type, p.Limit, p.Offset, p.Genre, p.YearMin, p.YearMax, p.RatingMin,
		p.MaxRatingRank, p.BlockedLabels, p.AllowedLabels, p.Watch, p.WatchUserID}
}

// listIDs runs a filtered listing query (by name) and returns its row ids
// in listing order.
func listIDs(ctx context.Context, t *testing.T, pool *pgxpool.Pool, name string, p ListMediaItemsByTitleParams) []uuid.UUID {
	t.Helper()
	rows, err := pool.Query(ctx, listingQueries[name], listingArgs(p)...)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	defer rows.Close()
	var ids []uuid.UUID
	for rows.Next() {
		v, err := rows.Values()
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, uuid.UUID(v[0].([16]byte)))
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return ids
}

func sortedIDs(ids []uuid.UUID) []uuid.UUID {
	out := slices.Clone(ids)
	sort.Slice(out, func(i, j int) bool { return strings.Compare(out[i].String(), out[j].String()) < 0 })
	return out
}

// TestIntegration_WatchFilter_MatchesBucket: every filtered listing, the
// count, the letters and the random pick select exactly the items whose
// media_watch_bucket is the asked-for bucket, for shows, seasons, episodes
// and movies, with and without a rating ceiling.
func TestIntegration_WatchFilter_MatchesBucket(t *testing.T) {
	pool := testdb.New(t)
	ctx := context.Background()
	q := New(pool)
	f := seedWatchFixture(ctx, t, pool)

	nonEmpty := map[string]bool{}
	for _, c := range watchCases(f) {
		want := wantWatchSet(ctx, t, pool, f, c)
		if len(want) > 0 {
			nonEmpty[c.itemType+" "+c.watch] = true
		}
		p := c.params(f)
		for name := range listingQueries {
			if name == "ListMediaItems" {
				continue
			}
			if got := sortedIDs(listIDs(ctx, t, pool, name, p)); !slices.Equal(got, want) {
				t.Errorf("%s %s: got %v, want %v", name, c, got, want)
			}
		}
		n, err := q.CountMediaItemsFiltered(ctx, CountMediaItemsFilteredParams{
			LibraryID: c.lib, Type: c.itemType, MaxRatingRank: c.rank, Watch: p.Watch, WatchUserID: f.user,
		})
		if err != nil || n != int64(len(want)) {
			t.Errorf("CountMediaItemsFiltered %s = %d (err %v), want %d", c, n, err, len(want))
		}
		letters, err := q.ListMediaItemLetters(ctx, ListMediaItemLettersParams{
			LibraryID: c.lib, Type: c.itemType, MaxRatingRank: c.rank, Watch: p.Watch, WatchUserID: f.user,
		})
		if err != nil {
			t.Fatalf("ListMediaItemLetters %s: %v", c, err)
		}
		var lettered int64
		for _, l := range letters {
			lettered += l.Count
		}
		if lettered != int64(len(want)) {
			t.Errorf("ListMediaItemLetters %s counts %d rows, want %d", c, lettered, len(want))
		}
		pick, err := q.PickRandomLibraryItem(ctx, PickRandomLibraryItemParams{
			LibraryID: c.lib, ItemType: c.itemType, MaxRatingRank: c.rank, Watch: p.Watch, WatchUserID: f.user,
		})
		switch {
		case len(want) == 0 && !errors.Is(err, pgx.ErrNoRows):
			t.Errorf("PickRandomLibraryItem %s = %v (err %v), want ErrNoRows", c, pick.ID, err)
		case len(want) > 0 && (err != nil || !slices.Contains(want, pick.ID)):
			t.Errorf("PickRandomLibraryItem %s = %v (err %v), want one of %v", c, pick.ID, err, want)
		}
	}
	// The show and season sets hold only containers of the listed type: an
	// episode is filed under both its season and its show, and counting the
	// other type's containers is work no listed row can use.
	tv14 := int32(2)
	for _, typ := range []string{"show", "season"} {
		for _, rank := range []*int32{nil, &tv14} {
			var listed, stray int
			if err := pool.QueryRow(ctx, `
				SELECT count(*) FILTER (WHERE mi.type = $2), count(*) FILTER (WHERE mi.type IS DISTINCT FROM $2)
				FROM media_watch_started($1, $2, $3) w
				LEFT JOIN media_items mi ON mi.id = w.item_id`, f.user, typ, rank).Scan(&listed, &stray); err != nil {
				t.Fatal(err)
			}
			if listed == 0 || stray != 0 {
				t.Errorf("media_watch_started(%s, ceiling %t): %d %ss, %d of another type; want some and none",
					typ, rank != nil, listed, typ, stray)
			}
		}
	}

	// The fixture is only a test if every bucket of every type has members.
	for _, typ := range []string{"show", "season", "episode", "movie"} {
		for _, w := range []string{"unwatched", "in_progress", "watched"} {
			if !nonEmpty[typ+" "+w] {
				t.Errorf("fixture has no %s in bucket %s", typ, w)
			}
		}
	}
}

// TestIntegration_ListingPlan_WatchFilterHashed: with ?watch= set, the
// listing's watch test is one hashed subplan built once per query, not a
// media_watch_bucket rollup per row; the page and the COUNT alike.
func TestIntegration_ListingPlan_WatchFilterHashed(t *testing.T) {
	pool := testdb.New(t)
	ctx := context.Background()
	f := seedWatchFixture(ctx, t, pool)
	// Enough shows that a per-row plan is a real choice for the planner.
	if _, err := pool.Exec(ctx, `
		WITH sh AS (
			INSERT INTO media_items (library_id, type, title, sort_title)
			SELECT $1, 'show', 'Bulk ' || g, 'bulk ' || lpad(g::text, 4, '0') FROM generate_series(1, 400) g
			RETURNING id)
		INSERT INTO media_items (library_id, parent_id, type, title, sort_title, index)
		SELECT $1, sh.id, 'episode', 'E' || e, 'e' || e, e FROM sh, generate_series(1, 5) e`, f.showLib); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `ANALYZE media_items`); err != nil {
		t.Fatal(err)
	}
	for _, watch := range []string{"unwatched", "watched"} {
		w := watch
		p := ListMediaItemsByTitleParams{LibraryID: f.showLib, Type: "show", Limit: 50, Watch: &w, WatchUserID: f.user}
		count := []any{p.LibraryID, p.Type, p.Genre, p.YearMin, p.YearMax, p.RatingMin, p.MaxRatingRank,
			p.BlockedLabels, p.AllowedLabels, p.Watch, p.WatchUserID}
		for name, plan := range map[string]string{
			"ListMediaItemsByTitle":   explain(ctx, t, pool, listMediaItemsByTitle, listingArgs(p)...),
			"CountMediaItemsFiltered": explain(ctx, t, pool, countMediaItemsFiltered, count...),
			"ListMediaItemLetters":    explain(ctx, t, pool, listMediaItemLetters, count...),
		} {
			if strings.Contains(plan, "media_watch_bucket") || !strings.Contains(plan, "hashed SubPlan") {
				t.Errorf("%s watch=%s: want one hashed subplan, no per-row media_watch_bucket; plan:\n%s", name, watch, plan)
			}
		}
	}
}
