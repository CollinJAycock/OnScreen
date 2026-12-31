package linkshare

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Reading and taking over personal changes. Both servers have the same tables, so they do
// it the same way. (Plain SQL, since the statements are put together for each kind.)

// swapTx runs one step of the exchange. Without the compiler of PostgreSQL: it takes a
// second to prepare the long question below, which is answered in a twentieth of that.
func swapTx(ctx context.Context, pool *pgxpool.Pool, f func(tx pgx.Tx) error) error {
	return pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SET LOCAL jit = off`); err != nil {
			return err
		}
		return f(tx)
	})
}

// onlyOne waits until nobody else exchanges changes over a link, for this transaction.
func onlyOne(ctx context.Context, tx pgx.Tx, link uuid.UUID) error {
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('onscreen history ' || $1::text, 0))`, link)
	return err
}

// numberChanges gives every new change a number, and returns the highest one there is.
// Only one at a time hands them out, so that whoever reads up to that number has seen all
// below it. In a transaction of its own, since people who are watching wait for it.
func numberChanges(ctx context.Context, pool *pgxpool.Pool) (last int64, err error) {
	err = swapTx(ctx, pool, func(tx pgx.Tx) error {
		if err := onlyNumberer(ctx, tx); err != nil {
			return err
		}
		last, err = numberNew(ctx, tx)
		return err
	})
	return last, err
}

func onlyNumberer(ctx context.Context, tx pgx.Tx) error {
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('onscreen personal changes'))`)
	return err
}

func numberNew(ctx context.Context, tx pgx.Tx) (int64, error) {
	// One that is being written gets its number next time.
	if _, err := tx.Exec(ctx, `
		WITH new AS MATERIALIZED (
		    SELECT user_id, kind, own_id, title_id FROM personal_changes WHERE seq IS NULL FOR UPDATE SKIP LOCKED
		)
		UPDATE personal_changes c SET seq = nextval('personal_changes_seq')
		FROM new WHERE (c.user_id, c.kind, c.own_id, c.title_id) = (new.user_id, new.kind, new.own_id, new.title_id)`); err != nil {
		return 0, err
	}
	var last int64
	err := tx.QueryRow(ctx, `SELECT CASE WHEN is_called THEN last_value ELSE 0 END FROM personal_changes_seq`).Scan(&last)
	return last, err
}

const nilID = `'00000000-0000-0000-0000-000000000000'::uuid`

// In both, $1 is the link.
//
// changesSince are the changes of $2 with a number above $3 and up to $5, the first $4 of
// them.
const changesSince = `
	SELECT c.user_id, c.kind, c.own_id, c.title_id, c.seq
	FROM personal_changes c WHERE c.seq > $3::bigint AND c.seq <= $5::bigint AND c.user_id = ANY ($2::uuid[])
	ORDER BY c.seq LIMIT $4::int`

// allChanges are the $4 things after the place $5 to $8 that $2 have changed since ever.
// $3 are the titles it is about; NULL: all, but only the latest of what they have played.
// What was taken away is there as long as it is noted. A playlist comes before what is on it.
var allChanges = `
	SELECT k.user_id, k.kind, k.own_id, k.title_id, 0::bigint AS seq FROM (
	    SELECT user_id, 'progress' AS kind, ` + nilID + ` AS own_id, media_id AS title_id FROM watch_progress WHERE user_id = ANY ($2::uuid[]) AND ($3::uuid[] IS NULL OR media_id = ANY ($3::uuid[]))
	    UNION SELECT user_id, 'dismissed', ` + nilID + `, media_id FROM continue_watching_dismissals WHERE user_id = ANY ($2::uuid[]) AND ($3::uuid[] IS NULL OR media_id = ANY ($3::uuid[]))
	    UNION SELECT user_id, 'status', ` + nilID + `, media_item_id FROM user_watch_status WHERE user_id = ANY ($2::uuid[]) AND ($3::uuid[] IS NULL OR media_item_id = ANY ($3::uuid[]))
	    UNION SELECT user_id, 'favorite', ` + nilID + `, media_id FROM user_favorites WHERE user_id = ANY ($2::uuid[]) AND ($3::uuid[] IS NULL OR media_id = ANY ($3::uuid[]))
	    UNION SELECT user_id, 'rating', ` + nilID + `, media_item_id FROM user_ratings WHERE user_id = ANY ($2::uuid[]) AND ($3::uuid[] IS NULL OR media_item_id = ANY ($3::uuid[]))
	    UNION SELECT user_id, 'list', id, ` + nilID + ` FROM collections WHERE user_id = ANY ($2::uuid[]) AND type IN ('playlist', 'smart_playlist') AND $3::uuid[] IS NULL
	    UNION SELECT c.user_id, 'listed', c.id, i.media_item_id FROM collections c JOIN collection_items i ON i.collection_id = c.id
	          WHERE c.user_id = ANY ($2::uuid[]) AND c.type = 'playlist' AND ($3::uuid[] IS NULL OR i.media_item_id = ANY ($3::uuid[]))
	    UNION (SELECT e.user_id, 'event', e.id, e.media_id FROM unnest($2::uuid[]) AS u (id) CROSS JOIN LATERAL (
	               SELECT * FROM watch_events w WHERE w.user_id = u.id AND w.event_type IN ('stop', 'scrobble') AND ($3::uuid[] IS NULL OR w.media_id = ANY ($3::uuid[]))
	               ORDER BY w.occurred_at DESC LIMIT ` + fmt.Sprint(maxEvents) + `) e)
	    UNION SELECT user_id, kind, own_id, title_id FROM personal_changes WHERE user_id = ANY ($2::uuid[]) AND kind <> 'event'
	          AND ($3::uuid[] IS NULL OR title_id = ANY ($3::uuid[]))
	) k
	WHERE (k.kind COLLATE "C", k.own_id, k.title_id, k.user_id) > ($5::text COLLATE "C", $6::uuid, $7::uuid, $8::uuid)
	ORDER BY k.kind COLLATE "C", k.own_id, k.title_id, k.user_id LIMIT $4::int`

// readChanges says what the changes in keys are now. title is how the other side calls a
// title, NULL when it doesn't know it; with is what that needs, a list of WITH queries.
//
// Titles of a playlist come with the playlist, marked as extra: it may be far away in the
// order, and the other side can't store them without it.
//
// The time of an event isn't known from its key alone, so that all of its partitions are
// looked at, by their index.
//
// Drop those that are nothing for the other side only after looking where the page ends.
func readChanges(ctx context.Context, tx pgx.Tx, with, keys, title string, args ...any) ([]change, error) {
	rows, err := tx.Query(ctx, `
		WITH `+with+`asked AS MATERIALIZED (`+keys+`), k AS (
		    SELECT user_id, kind, own_id, title_id, seq, false AS extra FROM asked
		    UNION ALL
		    SELECT DISTINCT a.user_id, 'list', a.own_id, `+nilID+`, a.seq * 0, true FROM asked a
		    WHERE a.kind = 'listed' AND NOT EXISTS (SELECT 1 FROM asked l WHERE l.kind = 'list' AND l.own_id = a.own_id)
		)
		SELECT k.user_id, k.kind, k.own_id, k.title_id, CASE WHEN k.title_id = `+nilID+` THEN k.title_id ELSE `+title+` END, k.seq, k.extra,
		       COALESCE(c.changed_at, v.at), v.at IS NULL, COALESCE(v.value, '{}')
		`+changeValues+`
		ORDER BY k.extra DESC, k.seq, k.kind COLLATE "C", k.own_id, k.title_id, k.user_id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []change
	for rows.Next() {
		var c change
		var theirs pgtype.UUID
		var at pgtype.Timestamptz
		var value []byte
		if err := rows.Scan(&c.Person, &c.Kind, &c.Own, &c.Title, &theirs, &c.nr, &c.extra, &at, &c.Gone, &value); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(value, &c.what); err != nil {
			return nil, err
		}
		c.At, c.theirs, c.unknown = at.Time, theirs.Bytes, !theirs.Valid
		out = append(out, c)
	}
	return out, rows.Err()
}

// changeValues are the values of the changes in k: v.at is NULL for what isn't there.
const changeValues = `
		FROM k
		LEFT JOIN personal_changes c ON (c.user_id, c.kind, c.own_id, c.title_id) = (k.user_id, k.kind, k.own_id, k.title_id)
		LEFT JOIN LATERAL (
		    SELECT GREATEST(p.last_event_at, p.marked_at) AS at, jsonb_build_object('position', p.position_ms, 'duration', COALESCE(p.duration_ms, 0), 'client', COALESCE(p.last_client_name, ''),
		               'played', p.last_event_at, 'finished', p.last_completed_at, 'mark', COALESCE(p.mark_state, ''), 'marked', p.marked_at) AS value
		    FROM watch_progress p WHERE k.kind = 'progress' AND p.user_id = k.user_id AND p.media_id = k.title_id
		    UNION ALL
		    SELECT e.occurred_at, jsonb_build_object('position', e.position_ms, 'duration', COALESCE(e.duration_ms, 0), 'client', COALESCE(e.client_name, ''),
		               'event', e.event_type, 'decision', COALESCE(e.decision, ''))
		    FROM watch_events e WHERE k.kind = 'event' AND e.id = k.own_id AND e.user_id = k.user_id
		    UNION ALL
		    SELECT d.dismissed_at, '{}' FROM continue_watching_dismissals d WHERE k.kind = 'dismissed' AND d.user_id = k.user_id AND d.media_id = k.title_id
		    UNION ALL
		    SELECT s.updated_at, jsonb_build_object('status', s.status) FROM user_watch_status s WHERE k.kind = 'status' AND s.user_id = k.user_id AND s.media_item_id = k.title_id
		    UNION ALL
		    SELECT f.created_at, '{}' FROM user_favorites f WHERE k.kind = 'favorite' AND f.user_id = k.user_id AND f.media_id = k.title_id
		    UNION ALL
		    SELECT r.updated_at, jsonb_build_object('score', r.score) FROM user_ratings r WHERE k.kind = 'rating' AND r.user_id = k.user_id AND r.media_item_id = k.title_id
		    UNION ALL
		    SELECT l.updated_at, jsonb_build_object('name', l.name, 'about', COALESCE(l.description, ''), 'smart', l.type = 'smart_playlist', 'created', l.created_at)
		               || CASE WHEN jsonb_typeof(l.rules) = 'object' THEN jsonb_build_object('rules', l.rules) ELSE '{}' END
		    FROM collections l WHERE k.kind = 'list' AND l.id = k.own_id AND l.user_id = k.user_id AND l.type IN ('playlist', 'smart_playlist')
		    UNION ALL
		    SELECT i.added_at, jsonb_build_object('place', i.position, 'created', i.added_at)
		    FROM collection_items i JOIN collections l ON l.id = i.collection_id WHERE k.kind = 'listed' AND l.id = k.own_id AND l.user_id = k.user_id AND l.type = 'playlist' AND i.media_item_id = k.title_id
		) v ON true`

// wasAsked is how many of the changes that were read were asked for, and the last of them.
func wasAsked(cs []change) (n int, last change) {
	for _, c := range cs {
		if !c.extra {
			n, last = n+1, c
		}
	}
	return n, last
}

// nothing: neither side learns of titles that the other one doesn't have. And an event that
// isn't there any more is too old to be of interest.
func (c change) nothing() bool {
	return c.unknown || c.Gone && (c.Kind == kindEvent || c.Kind == kindProgress || c.Kind == kindDismissed)
}

func (c change) place() *place { return &place{c.Kind, c.Own, c.Title, c.Person} }

// taken is what somebody else's changes were new about.
type taken struct {
	plays []playedThere
	marks []markedThere
	// matters: something else is to be kept on an outpost because of it.
	matters bool
}

type playedThere struct {
	person, title      uuid.UUID
	position, duration int64
	at                 time.Time
	again              bool // they had finished it a moment before
}

type markedThere struct {
	person, title uuid.UUID
	at            time.Time
}

// incoming makes a table of $1.
const incoming = `WITH i AS MATERIALIZED (
	SELECT person, COALESCE(own, ` + nilID + `) AS own, COALESCE(title, ` + nilID + `) AS title, at, COALESCE("position", 0) AS "position", NULLIF(duration, 0) AS duration,
	       NULLIF(client, '') AS client, played, finished, NULLIF(mark, '') AS mark, marked, event, NULLIF(decision, '') AS decision, status, COALESCE(score, 0) AS score,
	       name, NULLIF(about, '') AS about, COALESCE(smart, false) AS smart, rules, COALESCE(created, at) AS created, COALESCE(place, 0) AS place
	FROM jsonb_to_recordset($1::jsonb) AS t (person uuid, own uuid, title uuid, at timestamptz, "position" bigint, duration bigint, client text, played timestamptz,
	       finished timestamptz, mark text, marked timestamptz, event text, decision text, status text, score float8, name text, about text, smart boolean, rules jsonb,
	       created timestamptz, place int)
	ORDER BY person, title, own
) `

// registers are the kinds of which the latest one counts as a whole: where they are, how
// to store them, and how to take them away.
var registers = []struct{ kind, have, put, drop string }{
	{kindDismissed,
		`SELECT d.user_id, ` + nilID + ` AS own, d.media_id AS title, d.dismissed_at AS at FROM continue_watching_dismissals d JOIN i ON i.person = d.user_id AND i.title = d.media_id`,
		`INSERT INTO continue_watching_dismissals (user_id, media_id, dismissed_at) SELECT person, title, at FROM i
		 ON CONFLICT (user_id, media_id) DO UPDATE SET dismissed_at = EXCLUDED.dismissed_at`, ``},
	{kindStatus,
		`SELECT s.user_id, ` + nilID + ` AS own, s.media_item_id AS title, s.updated_at AS at FROM user_watch_status s JOIN i ON i.person = s.user_id AND i.title = s.media_item_id`,
		`INSERT INTO user_watch_status (user_id, media_item_id, status, created_at, updated_at) SELECT person, title, status, at, at FROM i
		 ON CONFLICT (user_id, media_item_id) DO UPDATE SET status = EXCLUDED.status, updated_at = EXCLUDED.updated_at`,
		`DELETE FROM user_watch_status s USING i WHERE i.person = s.user_id AND i.title = s.media_item_id`},
	{kindFavorite,
		`SELECT f.user_id, ` + nilID + ` AS own, f.media_id AS title, f.created_at AS at FROM user_favorites f JOIN i ON i.person = f.user_id AND i.title = f.media_id`,
		`INSERT INTO user_favorites (user_id, media_id, created_at) SELECT person, title, at FROM i ON CONFLICT DO NOTHING`,
		`DELETE FROM user_favorites f USING i WHERE i.person = f.user_id AND i.title = f.media_id`},
	{kindRating,
		`SELECT r.user_id, ` + nilID + ` AS own, r.media_item_id AS title, r.updated_at AS at FROM user_ratings r JOIN i ON i.person = r.user_id AND i.title = r.media_item_id`,
		`INSERT INTO user_ratings (user_id, media_item_id, score, created_at, updated_at) SELECT person, title, score, at, at FROM i
		 ON CONFLICT (user_id, media_item_id) DO UPDATE SET score = EXCLUDED.score, updated_at = EXCLUDED.updated_at`,
		`DELETE FROM user_ratings r USING i WHERE i.person = r.user_id AND i.title = r.media_item_id`},
	{kindList,
		`SELECT l.user_id, l.id AS own, ` + nilID + ` AS title, l.updated_at AS at FROM collections l JOIN i ON i.own = l.id AND i.person = l.user_id`,
		`INSERT INTO collections (id, user_id, name, description, type, rules, created_at, updated_at)
		 SELECT own, person, name, about, CASE WHEN smart THEN 'smart_playlist' ELSE 'playlist' END, rules, created, at FROM i
		 ON CONFLICT (id) DO UPDATE SET name = EXCLUDED.name, description = EXCLUDED.description, rules = EXCLUDED.rules, updated_at = EXCLUDED.updated_at
		 WHERE collections.user_id = EXCLUDED.user_id AND collections.type = EXCLUDED.type`,
		`DELETE FROM collections l USING i WHERE i.own = l.id AND i.person = l.user_id AND l.type IN ('playlist', 'smart_playlist')`},
	{kindListed,
		`SELECT l.user_id, l.id AS own, x.media_item_id AS title, x.added_at AS at FROM collection_items x JOIN i ON i.own = x.collection_id AND i.title = x.media_item_id
		 JOIN collections l ON l.id = x.collection_id AND l.user_id = i.person`,
		`INSERT INTO collection_items (collection_id, media_item_id, position, added_at) SELECT own, title, place, created FROM i
		 ON CONFLICT (collection_id, media_item_id) DO UPDATE SET position = EXCLUDED.position`,
		`DELETE FROM collection_items x USING i WHERE i.own = x.collection_id AND i.title = x.media_item_id`},
}

// takeOver stores what the other side says, as far as it is newer than what is here. The
// people, the titles and what the changes say were checked. on: they are to be passed on,
// to other outposts.
//
// Applying the same twice, or in another order, comes to the same.
func takeOver(ctx context.Context, tx pgx.Tx, in []change, on bool) (taken, error) {
	var out taken
	if len(in) == 0 {
		return out, nil
	}
	// So that the triggers don't note them as made here and now.
	if _, err := tx.Exec(ctx, `SELECT set_config('onscreen.taking_over', 'on', true)`); err != nil {
		return out, err
	}
	kinds := map[string][]change{}
	for _, c := range in {
		kinds[c.Kind] = append(kinds[c.Kind], c)
	}
	if err := takeProgress(ctx, tx, kinds[kindProgress], on, &out); err != nil {
		return out, fmt.Errorf("take over how far somebody is: %w", err)
	}
	if err := takeEvents(ctx, tx, kinds[kindEvent], on, &out); err != nil {
		return out, fmt.Errorf("take over what was played: %w", err)
	}
	for _, r := range registers {
		cs := kinds[r.kind]
		var err error
		if r.kind == kindList || r.kind == kindListed {
			if cs, err = ownLists(ctx, tx, cs, r.kind); err != nil {
				return out, err
			}
		}
		if len(cs) == 0 {
			continue
		}
		won, err := newer(ctx, tx, cs, r.kind, r.have, on)
		if err != nil {
			return out, fmt.Errorf("compare %s: %w", r.kind, err)
		}
		out.matters = out.matters || slices.ContainsFunc(won, change.matters)
		gone := func(c change) bool { return c.Gone }
		put, drop := slices.DeleteFunc(slices.Clone(won), gone), slices.DeleteFunc(slices.Clone(won), func(c change) bool { return !gone(c) })
		for _, do := range []struct {
			sql string
			cs  []change
		}{{r.put, put}, {r.drop, drop}} {
			if len(do.cs) == 0 || do.sql == "" {
				continue
			}
			if _, err := tx.Exec(ctx, incoming+do.sql, asJSON(do.cs)); err != nil {
				return out, fmt.Errorf("take over %s: %w", r.kind, err)
			}
		}
	}
	_, err := tx.Exec(ctx, `SELECT set_config('onscreen.taking_over', '', true)`)
	return out, err
}

func asJSON(cs []change) string {
	b, _ := json.Marshal(cs) // only strings, numbers and times
	return string(b)
}

// ownLists leaves out playlists that belong to somebody else, or aren't here. One that was
// deleted stays so, on both sides, whatever somebody did with it elsewhere: what was on it
// isn't there any more.
func ownLists(ctx context.Context, tx pgx.Tx, cs []change, kind string) ([]change, error) {
	if len(cs) == 0 {
		return nil, nil
	}
	ids, owners := make([]uuid.UUID, len(cs)), make([]uuid.UUID, len(cs))
	for i, c := range cs {
		ids[i], owners[i] = c.Own, c.Person
	}
	rows, err := tx.Query(ctx, `
		SELECT x.id, l.user_id, COALESCE(l.type, ''), c.changed_at FROM (SELECT DISTINCT unnest($1::uuid[]) AS id) x
		LEFT JOIN collections l ON l.id = x.id
		LEFT JOIN personal_changes c ON c.kind = 'list' AND c.own_id = x.id AND c.user_id = ANY ($2::uuid[]) AND (l.user_id IS NULL OR l.user_id = c.user_id)
		WHERE l.id IS NOT NULL OR c.own_id IS NOT NULL`, ids, owners)
	if err != nil {
		return nil, err
	}
	type list struct {
		owner pgtype.UUID
		kind  string // "": deleted
		noted pgtype.Timestamptz
	}
	have := map[uuid.UUID]list{}
	var id uuid.UUID
	var l list
	if _, err := pgx.ForEachRow(rows, []any{&id, &l.owner, &l.kind, &l.noted}, func() error { have[id] = l; return nil }); err != nil {
		return nil, err
	}
	for i, c := range cs { // so that it counts as the later one
		if l := have[c.Own]; kind == kindList && c.Gone && l.kind != "" && l.noted.Valid && !c.At.After(l.noted.Time) {
			cs[i].At = l.noted.Time.Add(time.Microsecond)
		}
	}
	return slices.DeleteFunc(cs, func(c change) bool {
		l, known := have[c.Own]
		here := l.kind != ""
		if here && (!l.owner.Valid || uuid.UUID(l.owner.Bytes) != c.Person) || known && !here && !c.Gone {
			return true
		}
		if kind == kindListed {
			return l.kind != "playlist"
		}
		return here && !c.Gone && l.kind != map[bool]string{false: "playlist", true: "smart_playlist"}[c.Smart]
	}), nil
}

// newer returns the changes that are later than what is here, and notes their times.
func newer(ctx context.Context, tx pgx.Tx, cs []change, kind, have string, on bool) ([]change, error) {
	js := asJSON(cs)
	// What was there before anybody noted anything has the time it says itself. Waits for
	// whoever is changing one of them.
	if _, err := tx.Exec(ctx, incoming+`, have AS MATERIALIZED (`+have+` FOR UPDATE)
		INSERT INTO personal_changes (user_id, kind, own_id, title_id, changed_at, seq) SELECT user_id, $2, own, title, at, 0 FROM have ON CONFLICT DO NOTHING`, js, kind); err != nil {
		return nil, err
	}
	rows, err := tx.Query(ctx, incoming+`
		INSERT INTO personal_changes AS c (user_id, kind, own_id, title_id, changed_at, seq)
		SELECT person, $2, own, title, at, CASE WHEN $3 THEN NULL ELSE 0 END FROM i
		ON CONFLICT (user_id, kind, own_id, title_id) DO UPDATE SET changed_at = EXCLUDED.changed_at, seq = EXCLUDED.seq
		WHERE c.changed_at < EXCLUDED.changed_at
		RETURNING user_id, own_id, title_id`, js, kind, on)
	if err != nil {
		return nil, err
	}
	won := map[changeKey]bool{}
	k := changeKey{kind: kind}
	if _, err := pgx.ForEachRow(rows, []any{&k.person, &k.own, &k.title}, func() error { won[k] = true; return nil }); err != nil {
		return nil, err
	}
	return slices.DeleteFunc(cs, func(c change) bool { return !won[c.key()] }), nil
}

// takeProgress puts how far somebody is together from both sides: the position is the one
// of whoever played it last, and a mark the last one made.
func takeProgress(ctx context.Context, tx pgx.Tx, cs []change, on bool, out *taken) error {
	if len(cs) == 0 {
		return nil
	}
	js := asJSON(cs)
	rows, err := tx.Query(ctx, incoming+`SELECT p.user_id, p.media_id, p.marked_at FROM watch_progress p JOIN i ON i.person = p.user_id AND i.title = p.media_id ORDER BY 1, 2 FOR UPDATE OF p`, js)
	if err != nil {
		return err
	}
	before := map[changeKey]pgtype.Timestamptz{}
	k := changeKey{kind: kindProgress}
	var mark pgtype.Timestamptz
	if _, err := pgx.ForEachRow(rows, []any{&k.person, &k.title, &mark}, func() error { before[k] = mark; return nil }); err != nil {
		return err
	}
	const later = `(EXCLUDED.last_event_at IS NOT NULL AND (p.last_event_at IS NULL OR EXCLUDED.last_event_at > p.last_event_at))`
	const markedLater = `(EXCLUDED.marked_at IS NOT NULL AND (p.marked_at IS NULL OR EXCLUDED.marked_at > p.marked_at))`
	rows, err = tx.Query(ctx, incoming+`
		INSERT INTO watch_progress AS p (user_id, media_id, position_ms, duration_ms, last_event_at, last_client_name, last_completed_at, mark_state, marked_at)
		SELECT person, title, "position", duration, played, client, finished, mark, marked FROM i
		ON CONFLICT (user_id, media_id) DO UPDATE SET
		    position_ms       = CASE WHEN `+later+` THEN EXCLUDED.position_ms ELSE p.position_ms END,
		    duration_ms       = CASE WHEN `+later+` THEN COALESCE(EXCLUDED.duration_ms, p.duration_ms) ELSE COALESCE(p.duration_ms, EXCLUDED.duration_ms) END,
		    last_client_id    = CASE WHEN `+later+` THEN NULL ELSE p.last_client_id END,
		    last_client_name  = CASE WHEN `+later+` THEN EXCLUDED.last_client_name ELSE p.last_client_name END,
		    last_event_at     = GREATEST(p.last_event_at, EXCLUDED.last_event_at),
		    last_completed_at = GREATEST(p.last_completed_at, EXCLUDED.last_completed_at),
		    mark_state        = CASE WHEN `+markedLater+` THEN EXCLUDED.mark_state ELSE p.mark_state END,
		    marked_at         = GREATEST(p.marked_at, EXCLUDED.marked_at)
		WHERE `+later+` OR `+markedLater+`
		   OR (EXCLUDED.last_completed_at IS NOT NULL AND (p.last_completed_at IS NULL OR EXCLUDED.last_completed_at > p.last_completed_at))
		RETURNING user_id, media_id, mark_state, marked_at`, js)
	if err != nil {
		return err
	}
	var changed []change
	var state *string
	if _, err := pgx.ForEachRow(rows, []any{&k.person, &k.title, &state, &mark}, func() error {
		changed = append(changed, change{Person: k.person, Title: k.title})
		if deref(state) == "watched" && mark.Valid && !before[k].Time.Equal(mark.Time) {
			out.marks = append(out.marks, markedThere{k.person, k.title, mark.Time})
		}
		out.matters = out.matters || mark.Valid && !before[k].Time.Equal(mark.Time)
		return nil
	}); err != nil {
		return err
	}
	if !on || len(changed) == 0 {
		return nil
	}
	_, err = tx.Exec(ctx, incoming+`
		INSERT INTO personal_changes AS c (user_id, kind, title_id, changed_at) SELECT person, 'progress', title, now() FROM i
		ON CONFLICT (user_id, kind, own_id, title_id) DO UPDATE SET changed_at = GREATEST(c.changed_at, EXCLUDED.changed_at), seq = NULL`, asJSON(changed))
	return err
}

// takeEvents adds what somebody played. One that is here already isn't added again.
func takeEvents(ctx context.Context, tx pgx.Tx, cs []change, on bool, out *taken) error {
	if len(cs) == 0 {
		return nil
	}
	rows, err := tx.Query(ctx, incoming+`
		INSERT INTO watch_events (id, user_id, media_id, event_type, position_ms, duration_ms, client_name, decision, occurred_at)
		SELECT own, person, title, event, "position", duration, client, decision, at FROM i
		WHERE NOT EXISTS (SELECT 1 FROM watch_events e WHERE e.id = i.own)
		RETURNING id`, asJSON(cs))
	if err != nil {
		return err
	}
	added, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	if err != nil {
		return err
	}
	fresh := slices.DeleteFunc(slices.Clone(cs), func(c change) bool { return !slices.Contains(added, c.Own) })
	out.matters = out.matters || len(fresh) > 0
	rows, err = tx.Query(ctx, incoming+`
		SELECT own FROM i WHERE event = 'stop' AND EXISTS (
		    SELECT 1 FROM watch_events e WHERE e.user_id = i.person AND e.media_id = i.title AND e.event_type IN ('stop', 'scrobble') AND e.id <> i.own
		       AND e.occurred_at <= i.at AND e.occurred_at > i.at - interval '30 minutes' AND e.position_ms >= 0.8 * e.duration_ms)`, asJSON(fresh))
	if err != nil {
		return err
	}
	again, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	if err != nil {
		return err
	}
	for _, c := range fresh {
		if c.Event == "stop" {
			out.plays = append(out.plays, playedThere{c.Person, c.Title, c.Position, c.Duration, c.At, slices.Contains(again, c.Own)})
		}
	}
	if !on || len(fresh) == 0 {
		return nil
	}
	_, err = tx.Exec(ctx, incoming+`INSERT INTO personal_changes (user_id, kind, own_id, title_id, changed_at) SELECT person, 'event', own, title, at FROM i ON CONFLICT DO NOTHING`, asJSON(fresh))
	return err
}

// ── Viewing time ─────────────────────────────────────────────────────────────

// usedDays is how far back time is exchanged: limits are for a day.
const usedDays = 3

// usedHere is how long people have watched on this server lately; with except, also on all
// others but that one.
func usedHere(ctx context.Context, tx pgx.Tx, people []uuid.UUID, except *uuid.UUID) ([]usedTime, error) {
	sql := []string{`SELECT user_id, day, watched_seconds FROM user_watch_usage`}
	args := []any{people, usedDays}
	if except != nil {
		sql = append(sql, `SELECT user_id, day, watched_seconds FROM watch_usage_elsewhere WHERE link_id <> $3`)
		args = append(args, *except)
	}
	rows, err := tx.Query(ctx, `SELECT u.user_id, u.day::text, LEAST(sum(u.watched_seconds), 86400)::int FROM (`+strings.Join(sql, " UNION ALL ")+`) u
		WHERE u.user_id = ANY ($1) AND u.day > (clock_now() - make_interval(days => $2))::date GROUP BY 1, 2 HAVING sum(u.watched_seconds) > 0 ORDER BY 1, 2`, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[usedTime])
}

// takeUsed notes how long people have watched at the other end of a link. A day's time only
// grows, so that nothing old can shorten it.
func takeUsed(ctx context.Context, tx pgx.Tx, link uuid.UUID, people []uuid.UUID, in []usedTime) error {
	for _, u := range first(in, usedDays*maxPeople) {
		day, err := time.Parse(time.DateOnly, u.Day)
		if err != nil || !slices.Contains(people, u.Person) || u.Seconds <= 0 {
			continue
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO watch_usage_elsewhere AS w (user_id, day, link_id, watched_seconds)
			SELECT $1, $2, $3, $4 WHERE $2::date BETWEEN (clock_now() - interval '7 days')::date AND (clock_now() + interval '1 day')::date
			ON CONFLICT (user_id, day, link_id) DO UPDATE SET watched_seconds = GREATEST(w.watched_seconds, EXCLUDED.watched_seconds)`,
			u.Person, day, link, min(u.Seconds, 86400)); err != nil {
			return err
		}
	}
	_, err := tx.Exec(ctx, `DELETE FROM watch_usage_elsewhere WHERE day < (clock_now() - interval '7 days')::date`)
	return err
}
