//go:build integration

package linkshare

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/onscreen/onscreen/internal/db/gen"
	"github.com/onscreen/onscreen/internal/domain/watchlimit"
	"github.com/onscreen/onscreen/internal/link"
)

// diary is an outpost and its main server that exchange what is watched. Everything is
// recorded the way the rest of the server does it.
type diary struct {
	*box
	d     *Diary
	wrong time.Duration // how far the outpost's clock is off
	skew  time.Duration // and its database's from that
	ran   time.Duration // how long it has been running, besides the test
	films map[string]uuid.UUID
	plays []string // what the main server was told, for Trakt and the others
	marks []string
	told  int
}

func newDiary(t *testing.T, films ...string) *diary {
	t.Helper()
	x := &diary{box: newBox(t, "movie", 100*mb), films: map[string]uuid.UUID{}}
	name := func(p *pgxpool.Pool, table string, id uuid.UUID) string {
		return query[string](t, p, `SELECT `+map[string]string{"users": "username", "media_items": "title"}[table]+` FROM `+table+` WHERE id = $1`, id)
	}
	x.wire.share.WithHistory(History{Pool: x.main(),
		Told: func(who uuid.UUID, plays []Play, marks []Mark) {
			x.told++
			for _, p := range plays {
				x.plays = append(x.plays, fmt.Sprintf("%s %s %s/%s %s%s", name(x.main(), "users", who), name(x.main(), "media_items", p.Title), p.Position, p.Duration, ago(p.At),
					map[bool]string{true: " again"}[p.Again]))
			}
			for _, m := range marks {
				x.marks = append(x.marks, fmt.Sprintf("%s %s %s", name(x.main(), "users", who), name(x.main(), "media_items", m.Title), ago(m.At)))
			}
		}})
	for _, f := range films {
		x.films[f] = x.film(f, 1000, "content_rating = 'PG'")
	}
	x.exec(x.a, `CREATE TABLE test_clock (off interval); INSERT INTO test_clock VALUES ('0')`)
	x.exec(x.a, `CREATE OR REPLACE FUNCTION clock_now() RETURNS timestamptz LANGUAGE sql STABLE AS 'SELECT now() + (SELECT off FROM test_clock) + clock_fix()'`)
	x.restart()
	x.follow()
	x.swapAll()
	return x
}

func (x *diary) main() *pgxpool.Pool { return x.rig.b }

// ago says when something was, in whole hours.
func ago(t time.Time) string {
	return fmt.Sprintf("%dh ago", int(time.Since(t).Round(time.Hour).Hours()))
}

// restart is one of the outpost.
func (x *diary) restart() {
	x.t.Helper()
	x.d = NewDiary(x.sync, DiaryConfig{Online: func(context.Context) bool { return x.online },
		now:     func() time.Time { return time.Now().Add(x.wrong) },
		running: func() time.Duration { return time.Since(started) + x.ran }}, x.sync.log)
	if err := x.d.Load(x.t.Context()); err != nil {
		x.t.Fatal(err)
	}
}

// clock sets the outpost's clock wrong.
func (x *diary) clock(off time.Duration) {
	x.t.Helper()
	x.wrong = off
	x.exec(x.a, `UPDATE test_clock SET off = $1`, off+x.skew)
}

// swapAll exchanges all there is.
func (x *diary) swapAll() {
	x.t.Helper()
	if err := x.d.exchange(x.t.Context()); err != nil {
		x.t.Fatal(err)
	}
}

// there is one of the two servers.
type there struct {
	x    *diary
	p    *pgxpool.Pool
	here bool // the outpost
}

func (x *diary) onMain() there { return there{x, x.main(), false} }
func (x *diary) atHome() there { return there{x, x.a, true} }

func (s there) film(title string) uuid.UUID {
	s.x.t.Helper()
	return query[uuid.UUID](s.x.t, s.p, `SELECT id FROM media_items WHERE title = $1 AND deleted_at IS NULL`, title)
}

func (s there) check(err error) {
	s.x.t.Helper()
	if err != nil {
		s.x.t.Fatal(err)
	}
}

// now is its clock, the one that its database has too.
func (s there) now() time.Time {
	s.x.t.Helper()
	now := query[time.Time](s.x.t, s.p, `SELECT clock_timestamp()`)
	if s.here {
		now = now.Add(s.x.wrong + s.x.skew)
	}
	return now
}

// watch is what a player reports: where it is, in percent of an hour.
func (s there) watch(who, title, event string, percent int64) {
	s.x.t.Helper()
	hour, device := int64(3600_000), "TV"
	_, err := gen.New(s.p).InsertWatchEvent(s.x.t.Context(), gen.InsertWatchEventParams{UserID: s.x.people[who], MediaID: s.film(title), EventType: event,
		PositionMs: percent * hour / 100, DurationMs: &hour, ClientName: &device, OccurredAt: pgtype.Timestamptz{Time: s.now(), Valid: true}})
	s.check(err)
}

func (s there) mark(who, title, state string) {
	s.x.t.Helper()
	_, err := gen.New(s.p).MarkWatchStateForTarget(s.x.t.Context(), gen.MarkWatchStateForTargetParams{UserID: s.x.people[who], State: state, TargetType: "movie", TargetID: s.film(title)})
	s.check(err)
}

func (s there) rate(who, title string, score float64) {
	s.x.t.Helper()
	s.check(gen.New(s.p).UpsertUserRating(s.x.t.Context(), gen.UpsertUserRatingParams{UserID: s.x.people[who], MediaItemID: s.film(title), Score: score}))
}

func (s there) unrate(who, title string) {
	s.x.t.Helper()
	s.check(gen.New(s.p).DeleteUserRating(s.x.t.Context(), gen.DeleteUserRatingParams{UserID: s.x.people[who], MediaItemID: s.film(title)}))
}

func (s there) like(who, title string, on bool) {
	s.x.t.Helper()
	if on {
		s.check(gen.New(s.p).AddFavorite(s.x.t.Context(), gen.AddFavoriteParams{UserID: s.x.people[who], MediaID: s.film(title)}))
		return
	}
	s.check(gen.New(s.p).RemoveFavorite(s.x.t.Context(), gen.RemoveFavoriteParams{UserID: s.x.people[who], MediaID: s.film(title)}))
}

func (s there) status(who, title, status string) {
	s.x.t.Helper()
	q := gen.New(s.p)
	if status == "" {
		s.check(q.DeleteUserWatchStatus(s.x.t.Context(), gen.DeleteUserWatchStatusParams{UserID: s.x.people[who], MediaItemID: s.film(title)}))
		return
	}
	_, err := q.UpsertUserWatchStatus(s.x.t.Context(), gen.UpsertUserWatchStatusParams{UserID: s.x.people[who], MediaItemID: s.film(title), Status: status})
	s.check(err)
}

func (s there) dismiss(who, title string) {
	s.x.t.Helper()
	_, err := gen.New(s.p).DismissContinueWatching(s.x.t.Context(), gen.DismissContinueWatchingParams{UserID: s.x.people[who], MediaID: s.film(title)})
	s.check(err)
}

func (s there) list(who, name string, titles ...string) uuid.UUID {
	s.x.t.Helper()
	c, err := gen.New(s.p).CreateCollection(s.x.t.Context(), gen.CreateCollectionParams{UserID: pgtype.UUID{Bytes: s.x.people[who], Valid: true}, Name: name, Type: "playlist"})
	s.check(err)
	for _, t := range titles {
		s.add(c.ID, t)
	}
	return c.ID
}

func (s there) add(list uuid.UUID, title string) {
	s.x.t.Helper()
	if _, err := gen.New(s.p).AddCollectionItem(s.x.t.Context(), gen.AddCollectionItemParams{CollectionID: list, MediaItemID: s.film(title)}); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		s.x.t.Fatal(err)
	}
}

func (s there) remove(list uuid.UUID, title string) {
	s.x.t.Helper()
	s.check(gen.New(s.p).RemoveCollectionItem(s.x.t.Context(), gen.RemoveCollectionItemParams{CollectionID: list, MediaItemID: s.film(title)}))
}

func (s there) order(list uuid.UUID, titles ...string) {
	s.x.t.Helper()
	ids := make([]uuid.UUID, len(titles))
	for i, t := range titles {
		ids[i] = s.film(t)
	}
	s.check(gen.New(s.p).ReorderPlaylistItems(s.x.t.Context(), gen.ReorderPlaylistItemsParams{ItemIds: ids, CollectionID: list}))
}

// has is all that the household has done, with the names of the titles.
func (s there) has() string {
	s.x.t.Helper()
	return query[string](s.x.t, s.p, `SELECT COALESCE(string_agg(line, E'\n' ORDER BY line), '') FROM (
		SELECT concat_ws(' ', u.username, x.what, mi.title, x.how) AS line FROM (
		    SELECT user_id, media_id AS title, 'is' AS what, concat_ws(' ', status, position_ms, resumable, last_client_name, mark_state) AS how FROM user_watch_state
		    UNION ALL SELECT user_id, media_id, 'at', (extract(epoch FROM last_event_at) * 1000)::bigint::text FROM watch_progress WHERE last_event_at IS NOT NULL
		    UNION ALL SELECT user_id, media_id, 'finished', (extract(epoch FROM last_completed_at) * 1000)::bigint::text FROM watch_progress WHERE last_completed_at IS NOT NULL
		    UNION ALL SELECT user_id, media_id, 'played', concat_ws(' ', event_type, position_ms, duration_ms, client_name, (extract(epoch FROM occurred_at) * 1000)::bigint) FROM watch_events WHERE event_type IN ('stop', 'scrobble')
		    UNION ALL SELECT user_id, media_id, 'dismissed', '' FROM continue_watching_dismissals
		    UNION ALL SELECT user_id, media_id, 'likes', '' FROM user_favorites
		    UNION ALL SELECT user_id, media_item_id, 'rates', score::text FROM user_ratings
		    UNION ALL SELECT user_id, media_item_id, 'lists', status FROM user_watch_status
		    UNION ALL SELECT c.user_id, i.media_item_id, 'has on ' || c.name, '' FROM collections c JOIN collection_items i ON i.collection_id = c.id WHERE c.type = 'playlist'
		    UNION ALL SELECT c.user_id, NULL, 'made', concat_ws(' ', c.id, c.type, c.name, c.description, c.rules::text) FROM collections c WHERE c.type IN ('playlist', 'smart_playlist')
		) x JOIN users u ON u.id = x.user_id LEFT JOIN media_items mi ON mi.id = x.title
	) lines`)
}

func (s there) order1(list uuid.UUID) string {
	s.x.t.Helper()
	return query[string](s.x.t, s.p, `SELECT COALESCE(string_agg(mi.title, ' ' ORDER BY i.position, mi.title), '') FROM collection_items i JOIN media_items mi ON mi.id = i.media_item_id WHERE i.collection_id = $1`, list)
}

// same exchanges what is new, and compares the two.
func (x *diary) same(what string, lines ...string) {
	x.t.Helper()
	x.swapAll()
	home, away := x.atHome().has(), x.onMain().has()
	if home != away {
		x.t.Errorf("%s:\nat home:\n%s\non the main server:\n%s", what, home, away)
	}
	for _, l := range lines {
		no := strings.HasPrefix(l, "no ")
		if strings.Contains("\n"+home+"\n", "\n"+strings.TrimPrefix(l, "no ")) == no {
			x.t.Errorf("%s: want %q in\n%s", what, l, home)
		}
	}
}

// What somebody does on one of the two servers is on the other one after they talked.
func TestHistory_BothWays(t *testing.T) {
	t.Parallel()
	x := newDiary(t, "Alien", "Brazil", "Clue", "Dune")
	home, main := x.atHome(), x.onMain()
	for i, s := range []there{home, main} {
		name := []string{"at home", "on the main server"}[i]
		s.watch("anna", "Alien", "play", 30)
		x.same(name+", in the middle", "anna is Alien in_progress 1080000 t TV")
		s.watch("anna", "Alien", "stop", 40)
		s.watch("ben", "Brazil", "stop", 95)
		x.same(name+", stopped and finished", "anna is Alien in_progress 1440000 t TV", "anna played Alien stop 1440000 3600000 TV", "ben is Brazil watched 3420000 f TV", "ben finished Brazil")
		s.mark("ben", "Brazil", "unwatched")
		s.mark("anna", "Clue", "watched")
		s.dismiss("anna", "Alien")
		x.same(name+", marked", "ben is Brazil unwatched 0 f TV unwatched", "anna is Clue watched 0 f watched", "anna dismissed Alien")
		s.rate("kid", "Dune", 7.5)
		s.like("kid", "Dune", true)
		s.status("ben", "Clue", "plan_to_watch")
		x.same(name+", rated, liked and listed", "kid rates Dune 7.5", "kid likes Dune", "ben lists Clue plan_to_watch")
		s.rate("kid", "Dune", 0)
		s.status("ben", "Clue", "dropped")
		x.same(name+", changed", "kid rates Dune 0", "ben lists Clue dropped")
		s.unrate("kid", "Dune")
		s.like("kid", "Dune", false)
		s.status("ben", "Clue", "")
		x.same(name+", taken away", "no kid rates", "no kid likes", "no ben lists")
		s.mark("anna", "Clue", "unwatched")
		s.mark("ben", "Brazil", "watched")
		x.same(name+", the other way round", "ben is Brazil watched 0 f TV watched", "anna is Clue unwatched 0 f unwatched")
	}
	if n := query[int](t, x.main(), `SELECT count(*) FROM watch_events WHERE event_type = 'stop'`); n != 4 {
		t.Errorf("%d times stopped, want 4", n)
	}
	if n := query[int](t, x.a, `SELECT count(*) FROM personal_changes WHERE kind = 'event'`); n != 0 {
		t.Errorf("%d plays are still noted after they were sent", n)
	}
	if ok, err := x.d.s.q.AnyNewChanges(t.Context()); err != nil || ok {
		t.Errorf("there is always something new: %v %v", ok, err)
	}
}

// Playlists, with their order.
func TestHistory_Playlists(t *testing.T) {
	t.Parallel()
	x := newDiary(t, "Alien", "Brazil", "Clue", "Dune")
	home, main := x.atHome(), x.onMain()
	mine := home.list("anna", "Evenings", "Alien", "Brazil")
	theirs := main.list("ben", "Sundays", "Clue")
	x.same("made", "anna has on Evenings Alien", "anna has on Evenings Brazil", "ben has on Sundays Clue")
	// Both add something at the same time, and one takes something away.
	home.add(mine, "Clue")
	main.add(mine, "Dune")
	main.remove(mine, "Alien")
	home.add(theirs, "Alien")
	x.same("both", "anna has on Evenings Clue", "anna has on Evenings Dune", "no anna has on Evenings Alien", "ben has on Sundays Alien")
	home.order(mine, "Dune", "Clue", "Brazil")
	x.same("in another order")
	if a, b := home.order1(mine), main.order1(mine); a != "Dune Clue Brazil" || b != a {
		t.Errorf("the order: %q and %q", a, b)
	}
	_, err := gen.New(x.a).UpdateCollection(t.Context(), gen.UpdateCollectionParams{ID: theirs, Name: "Sunday evenings", Description: ptr("quiet")})
	home.check(err)
	x.same("renamed", "ben has on Sunday evenings Clue", "no ben has on Sundays")
	home.check(gen.New(x.a).DeleteCollection(t.Context(), theirs))
	main.add(theirs, "Brazil") // it isn't there any more when that arrives
	x.same("deleted", "no ben has", "no ben made")
	_, err = gen.New(x.a).CreateCollection(t.Context(), gen.CreateCollectionParams{UserID: pgtype.UUID{Bytes: x.people["kid"], Valid: true}, Name: "Short ones", Type: "smart_playlist",
		Rules: []byte(`{"types":["movie"],"year_max":1990}`)})
	home.check(err)
	x.same("a smart one", "kid made", "anna has on Evenings Dune")
	if n := query[int](t, x.main(), `SELECT count(*) FROM collections WHERE type = 'smart_playlist' AND rules->>'year_max' = '1990'`); n != 1 {
		t.Error("its rules are missing")
	}
	if n := query[int](t, x.a, `SELECT count(*) FROM personal_changes WHERE kind = 'listed' AND own_id = $1`, theirs); n != 0 {
		t.Errorf("%d titles of a deleted playlist are noted", n)
	}
}

// Without a connection both go on. The later one counts, title by title.
func TestHistory_TheLaterOneCounts(t *testing.T) {
	t.Parallel()
	x := newDiary(t, "Alien", "Brazil", "Clue", "Dune")
	home, main := x.atHome(), x.onMain()
	home.watch("anna", "Alien", "stop", 50) // first here, then there
	main.watch("anna", "Alien", "stop", 70)
	main.watch("anna", "Brazil", "stop", 80) // and the other way round
	home.watch("anna", "Brazil", "stop", 20)
	main.watch("ben", "Clue", "stop", 95) // finished there, and begun again here
	home.watch("ben", "Clue", "stop", 10)
	home.mark("ben", "Dune", "watched") // marked here, and later watched a bit there
	main.watch("ben", "Dune", "stop", 30)
	main.mark("kid", "Dune", "watched")
	home.mark("kid", "Dune", "unwatched")
	home.like("kid", "Alien", true)
	main.like("kid", "Alien", true)
	main.like("kid", "Alien", false)
	main.rate("kid", "Clue", 3)
	home.rate("kid", "Clue", 9)
	home.unrate("kid", "Clue")
	main.rate("kid", "Brazil", 3)
	main.unrate("kid", "Brazil")
	home.rate("kid", "Brazil", 9)
	x.same("both went on", "anna is Alien in_progress 2520000", "anna is Brazil in_progress 720000", "ben is Clue watched 360000 t", "ben is Dune watched 1080000 t",
		"kid is Dune unwatched", "no kid likes", "no kid rates Clue", "kid rates Brazil 9")
	before := home.has()
	x.same("nothing new")
	if home.has() != before {
		t.Error("it changes without anything new")
	}
}

// A box that is sure to be connected, but isn't, as right after it lost its power, sends
// what it has as soon as it is. After other errors it takes its time.
func TestHistory_TriesAgain(t *testing.T) {
	t.Parallel()
	x := newDiary(t, "Alien")
	home := x.atHome()
	u := &unreliable{Conn: x.sync.conn}
	x.sync.conn = u
	home.watch("anna", "Alien", "stop", 50)
	x.wire.mu.Lock()
	x.wire.down = true
	x.wire.mu.Unlock()
	for range 3 {
		x.d.tick(t.Context())
	}
	if x.d.compared || !x.d.wait.IsZero() {
		t.Errorf("not connected: compared %v, waits until %v", x.d.compared, x.d.wait)
	}
	x.wire.mu.Lock()
	x.wire.down = false
	x.wire.mu.Unlock()
	u.lose = true
	var waits []time.Duration
	for range 7 {
		x.d.tick(t.Context())
		waits = append(waits, time.Until(x.d.wait).Round(time.Second))
		x.d.wait = time.Time{}
	}
	if got := fmt.Sprint(waits); got != "[10s 20s 40s 1m20s 2m40s 5m0s 5m0s]" {
		t.Errorf("waits %s", got)
	}
	u.lose = false
	x.d.tick(t.Context())
	if got := x.onMain().has(); !strings.Contains(got, "anna is Alien in_progress") || x.d.failed != 0 {
		t.Errorf("once it works again:\n%s", got)
	}
}

// unreliable loses the main server's answers.
type unreliable struct {
	Conn
	lose bool
}

func (u *unreliable) Do(ctx context.Context, id uuid.UUID, method, path string, h http.Header, body io.Reader) (*http.Response, error) {
	res, err := u.Conn.Do(ctx, id, method, path, h, body)
	if err == nil && u.lose && path == pathHistory {
		_ = res.Body.Close()
		return nil, errors.New("the connection broke")
	}
	return res, err
}

// What the main server got, but couldn't say so, is sent again. It counts once: in the
// history, and for Trakt and the others, which only hear of it from the main server.
func TestHistory_SentTwice(t *testing.T) {
	t.Parallel()
	x := newDiary(t, "Alien", "Brazil")
	home := x.atHome()
	u := &unreliable{Conn: x.sync.conn}
	x.sync.conn = u
	home.watch("anna", "Alien", "play", 10)
	home.watch("anna", "Alien", "stop", 95)
	home.mark("ben", "Brazil", "watched")
	u.lose = true
	for range 3 {
		if x.d.exchange(t.Context()) == nil {
			t.Fatal("it doesn't notice that the answer is missing")
		}
	}
	u.lose = false
	x.same("at last", "anna is Alien watched", "ben is Brazil watched")
	if got := strings.Join(x.plays, ", "); got != "anna Alien 57m0s/1h0m0s 0h ago" {
		t.Errorf("played: %s", got)
	}
	if got := strings.Join(x.marks, ", "); got != "ben Brazil 0h ago" {
		t.Errorf("marked: %s", got)
	}
	// What happens on the main server isn't passed on as if it came from an outpost.
	x.onMain().watch("anna", "Brazil", "stop", 95)
	x.onMain().mark("ben", "Alien", "watched")
	x.same("the other way")
	x.same("and again")
	if len(x.plays) != 1 || len(x.marks) != 1 {
		t.Errorf("played %v, marked %v", x.plays, x.marks)
	}
}

// After a power cut without internet, a box can think that it is years ago.
func TestHistory_WrongClock(t *testing.T) {
	t.Parallel()
	for _, skew := range []time.Duration{0, -500 * time.Millisecond, 500 * time.Millisecond} {
		t.Run(skew.String(), func(t *testing.T) { t.Parallel(); wrongClock(t, skew) })
	}
}

func wrongClock(t *testing.T, skew time.Duration) {
	x := newDiary(t, "Alien", "Brazil", "Clue", "Dune")
	x.skew = skew
	x.clock(0)
	home, main := x.atHome(), x.onMain()
	home.watch("anna", "Alien", "stop", 20)
	x.same("before")
	for _, p := range []*pgxpool.Pool{x.a, x.main()} { // that was ten hours ago
		x.exec(p, `UPDATE watch_progress SET last_event_at = last_event_at - interval '10 hours'`)
		x.exec(p, `UPDATE watch_events SET occurred_at = occurred_at - interval '10 hours'`)
		x.exec(p, `UPDATE personal_changes SET changed_at = changed_at - interval '10 hours', seq = 0`)
	}
	x.exec(x.a, `UPDATE outpost_box SET clock_at = now() - interval '10 hours 30 seconds'`)

	// Three hours ago the power came back. Its clock is 400 days behind.
	x.online = false
	const behind = -400 * 24 * time.Hour
	x.clock(behind - 3*time.Hour)
	x.ran = -3 * time.Hour
	x.restart()
	home.watch("anna", "Alien", "stop", 40)
	home.mark("ben", "Brazil", "watched")
	home.rate("ben", "Brazil", 8)
	if got := query[string](t, x.a, `SELECT concat_ws(' ', status, position_ms) FROM user_watch_state WHERE user_id = $1 AND media_id = $2`, x.people["anna"], home.film("Alien")); got != "in_progress 1440000" {
		t.Errorf("without the main server, somebody can't go on where they were: %q", got)
	}
	// An hour later somebody went on, and another one later on the main server.
	x.clock(behind - 2*time.Hour)
	x.ran = -2 * time.Hour
	x.d.lookAtClock(t.Context())
	home.watch("anna", "Alien", "stop", 60)
	x.exec(x.main(), `INSERT INTO watch_events (user_id, media_id, event_type, position_ms, duration_ms, occurred_at) VALUES ($1, $2, 'stop', 1800000, 3600000, now() - interval '150 minutes')`,
		x.people["anna"], x.films["Alien"])
	x.exec(x.main(), `INSERT INTO user_ratings (user_id, media_item_id, score, updated_at) VALUES ($1, $2, 2, now())`, x.people["ben"], x.films["Clue"])

	// Now it is back, and the clock is still wrong.
	x.clock(behind)
	x.ran = 0
	x.online = true
	x.d.lookAtClock(t.Context())
	x.same("with the right times", "anna is Alien in_progress 2160000", "ben is Brazil watched", "ben rates Brazil 8", "ben rates Clue 2")
	slices.Sort(x.plays)
	if got := strings.Join(x.plays, ", "); got != "anna Alien 12m0s/1h0m0s 0h ago, anna Alien 24m0s/1h0m0s 3h ago, anna Alien 36m0s/1h0m0s 2h ago" {
		t.Errorf("played: %s", got)
	}
	if got := strings.Join(x.marks, ", "); got != "ben Brazil 3h ago" {
		t.Errorf("marked: %s", got)
	}
	if off := time.Since(x.d.Now()).Abs(); off > 3*time.Second {
		t.Errorf("its time is off by %s", off)
	}

	// The clock is set, by the internet. Nothing happens to the time.
	x.clock(0)
	x.d.lookAtClock(t.Context())
	if off := time.Since(x.d.Now()).Abs(); off > 3*time.Second {
		t.Errorf("after the clock was set, its time is off by %s", off)
	}
	home.watch("anna", "Dune", "stop", 50)
	main.watch("ben", "Dune", "stop", 50)
	x.same("after the clock was set", "anna is Dune in_progress", "ben is Dune in_progress")
	if got := x.plays[len(x.plays)-1]; got != "anna Dune 30m0s/1h0m0s 0h ago" {
		t.Errorf("played: %s", got)
	}

	// One that is ahead: nothing is later than now on the main server.
	x.online = false
	x.clock(1000 * 24 * time.Hour)
	x.restart()
	home.watch("anna", "Clue", "stop", 50)
	x.online = true
	x.same("a clock that is ahead", "anna is Clue in_progress")
	if got := x.plays[len(x.plays)-1]; got != "anna Clue 30m0s/1h0m0s 0h ago" {
		t.Errorf("played: %s", got)
	}
	time.Sleep(skew.Abs()) // later by both clocks
	main.watch("anna", "Clue", "stop", 70)
	x.same("and later there", "anna is Clue in_progress 2520000")
}

// An outpost speaks for its own household, about titles that they can open, and about
// nobody else's playlists.
func TestHistory_OnlyTheHousehold(t *testing.T) {
	t.Parallel()
	x := newDiary(t, "Alien", "Brazil")
	main := x.onMain()
	secret := x.library(x.main(), "movie")
	x.exec(x.main(), `UPDATE libraries SET is_private = true WHERE id = $1`, secret)
	hidden := x.add(x.main(), secret, "movie", "Hidden", nil, 0, "")
	theirs := query[uuid.UUID](t, x.main(), `INSERT INTO collections (user_id, name, type) VALUES ($1, 'Not yours', 'playlist') RETURNING id`, x.people["stranger"])
	everybodys := query[uuid.UUID](t, x.main(), `INSERT INTO collections (name, type) VALUES ('Everybody''s', 'playlist') RETURNING id`)
	smart := query[uuid.UUID](t, x.main(), `INSERT INTO collections (user_id, name, type, rules) VALUES ($1, 'Smart', 'smart_playlist', '{}') RETURNING id`, x.people["anna"])
	main.like("stranger", "Alien", true)
	dump := func() string {
		return main.has() + query[string](t, x.main(), `SELECT string_agg(concat_ws(' ', c.id, c.user_id, c.name, c.type, i.media_item_id), ',' ORDER BY c.id) FROM collections c LEFT JOIN collection_items i ON i.collection_id = c.id`)
	}
	x.swapAll()
	before := dump()
	now := time.Now().Add(time.Hour)
	anna, film := x.people["anna"], x.films["Alien"]
	past := time.Date(1910, 1, 1, 0, 0, 0, 0, time.UTC)
	for name, c := range map[string]change{
		"somebody who doesn't live there":   {Person: x.people["stranger"], Kind: kindRating, Title: film, what: what{Score: 1}},
		"taking away what a stranger likes": {Person: x.people["stranger"], Kind: kindFavorite, Title: film, Gone: true},
		"nobody":                            {Person: uuid.New(), Kind: kindFavorite, Title: film},
		"a title they can't open":           {Person: anna, Kind: kindFavorite, Title: hidden},
		"a title that isn't there":          {Person: anna, Kind: kindFavorite, Title: uuid.New()},
		"a stranger's playlist":             {Person: anna, Kind: kindList, Own: theirs, what: what{Name: "Mine now"}},
		"deleting a stranger's playlist":    {Person: anna, Kind: kindList, Own: theirs, Gone: true},
		"deleting everybody's playlist":     {Person: anna, Kind: kindList, Own: everybodys, Gone: true},
		"adding to a stranger's playlist":   {Person: anna, Kind: kindListed, Own: theirs, Title: film},
		"adding to everybody's playlist":    {Person: anna, Kind: kindListed, Own: everybodys, Title: film},
		"adding to a smart one":             {Person: anna, Kind: kindListed, Own: smart, Title: film},
		"adding to none":                    {Person: anna, Kind: kindListed, Own: uuid.New(), Title: film},
		"making a smart one an ordinary":    {Person: anna, Kind: kindList, Own: smart, what: what{Name: "Plain"}},
		"no name":                           {Person: anna, Kind: kindList, Own: uuid.New(), what: what{Name: " \n"}},
		"rules that aren't any":             {Person: anna, Kind: kindList, Own: uuid.New(), what: what{Name: "x", Smart: true, Rules: []byte(`[1]`)}},
		"far too many rules":                {Person: anna, Kind: kindList, Own: uuid.New(), what: what{Name: "x", Smart: true, Rules: []byte(`{"a":"` + strings.Repeat("x", maxPlaylistRules) + `"}`)}},
		"eleven of ten":                     {Person: anna, Kind: kindRating, Title: film, what: what{Score: 11}},
		"no status":                         {Person: anna, Kind: kindStatus, Title: film, what: what{Status: "maybe"}},
		"no mark":                           {Person: anna, Kind: kindProgress, Title: film, what: what{Mark: "maybe", Marked: &now}},
		"nothing about how far":             {Person: anna, Kind: kindProgress, Title: film, what: what{Position: 7}},
		"long before there were films":      {Person: anna, Kind: kindProgress, Title: film, what: what{Position: 7, Played: &past}},
		"another event":                     {Person: anna, Kind: kindEvent, Own: uuid.New(), Title: film, what: what{Event: "seek"}},
		"another kind":                      {Person: anna, Kind: "password", Title: film},
	} {
		c.At = now
		var out historyReply
		if _, err := x.sync.ask(t.Context(), x.linkA, http.MethodPost, pathHistory, historyRequest{Changes: []change{c}}, &out, 1<<20); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if got := dump(); got != before {
			t.Errorf("%s is taken over:\n%s\nbefore:\n%s", name, got, before)
			before = got
		}
	}
	// Neither does it hear about them.
	ask := func(req historyRequest) []change {
		t.Helper()
		var out historyReply
		if _, err := x.sync.ask(t.Context(), x.linkA, http.MethodPost, pathHistory, req, &out, 1<<20); err != nil {
			t.Fatal(err)
		}
		return out.Changes
	}
	x.exec(x.main(), `INSERT INTO user_favorites (user_id, media_id) VALUES ($1, $2)`, anna, hidden)
	stranger, from := x.people["stranger"], int64(0)
	for name, cs := range map[string][]change{
		"about a stranger": ask(historyRequest{About: &stranger}),
		"about a title":    ask(historyRequest{Titles: []uuid.UUID{hidden, film}}),
		"about anna":       ask(historyRequest{About: &anna}),
		"what is new":      ask(historyRequest{After: &from}),
	} {
		for _, c := range cs {
			if c.Person == stranger || c.Title == hidden || c.Own == theirs || c.Own == everybodys {
				t.Errorf("%s: %+v", name, c)
			}
		}
	}
	// Later than now is now.
	home := x.atHome()
	x.wrong = 0
	home.rate("anna", "Alien", 4)
	x.exec(x.a, `UPDATE personal_changes SET changed_at = changed_at + interval '3 years'`)
	x.swapAll()
	main.rate("anna", "Alien", 5)
	if late := query[bool](t, x.main(), `SELECT bool_or(changed_at > now() + interval '1 minute') FROM personal_changes`); late {
		t.Error("something is noted that happens in years")
	}
	// Another admin's server can't ask at all.
	x.wire.peer.Kind = "server"
	if _, err := x.sync.ask(t.Context(), x.linkA, http.MethodPost, pathHistory, historyRequest{After: &from}, new(historyReply), 1<<20); err == nil {
		t.Error("a server that is no outpost gets an answer")
	}
}

// What people did with a title is there when it comes, and nothing is taken away because
// a title goes.
func TestHistory_TitlesComeAndGo(t *testing.T) {
	t.Parallel()
	x := newDiary(t, "Alien", "Brazil")
	home, main := x.atHome(), x.onMain()
	home.like("anna", "Alien", true)
	home.watch("anna", "Alien", "stop", 40)
	main.list("anna", "Evenings", "Alien", "Brazil")
	x.same("before")

	x.film("Clue", 1000, "content_rating = 'PG'")
	main.like("anna", "Clue", true)
	main.watch("ben", "Clue", "stop", 60)
	x.swapAll() // it isn't there yet
	x.follow()
	x.same("a new film", "anna likes Clue", "ben is Clue in_progress")

	was := main.has()
	x.exec(x.main(), `UPDATE libraries SET is_private = true`)
	x.exec(x.main(), `DELETE FROM library_access`)
	x.follow()
	x.exec(x.a, `DELETE FROM media_items`) // as after a library was deleted
	x.swapAll()
	if got := main.has(); got != was {
		t.Errorf("with the titles went what people did with them:\n%s\nbefore:\n%s", got, was)
	}
	x.exec(x.main(), `UPDATE libraries SET is_private = false`)
	x.follow()
	x.same("they are back", "anna likes Alien", "anna is Alien in_progress", "anna has on Evenings Brazil", "ben is Clue in_progress")

	// Somebody new has a history already, and somebody who leaves takes nothing along.
	x.exec(x.main(), `INSERT INTO watch_progress (user_id, media_id, position_ms, duration_ms, last_event_at) VALUES ($1, $2, 1800000, 3600000, now())`, x.people["stranger"], x.films["Alien"])
	main.rate("stranger", "Brazil", 6)
	x.exec(x.main(), `INSERT INTO link_accounts (link_id, user_id) VALUES ($1, $2)`, x.linkB, x.people["stranger"])
	x.follow()
	x.same("somebody new", "stranger is Alien in_progress", "stranger rates Brazil 6")
	main.unrate("stranger", "Brazil")
	x.same("they belong to it now", "no stranger rates")
	if err := pgx.BeginFunc(t.Context(), x.main(), func(tx pgx.Tx) error { // as an admin does who changes something else about the household
		if _, err := tx.Exec(t.Context(), `CREATE TEMP TABLE home AS SELECT * FROM link_accounts`); err != nil {
			return err
		}
		_, err := tx.Exec(t.Context(), `WITH gone AS (DELETE FROM link_accounts RETURNING 1) SELECT count(*) FROM gone`)
		if err == nil {
			_, err = tx.Exec(t.Context(), `INSERT INTO link_accounts SELECT * FROM home`)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if n := query[int](t, x.main(), `SELECT count(*) FROM personal_changes WHERE user_id = $1 AND kind = 'rating'`, x.people["stranger"]); n != 1 {
		t.Errorf("after the household was saved again, %d ratings are noted, want 1", n)
	}
	was = main.has()
	x.exec(x.main(), `DELETE FROM link_accounts WHERE user_id = $1`, x.people["stranger"])
	x.follow()
	x.swapAll()
	if got := main.has(); got != was {
		t.Errorf("somebody left, and with them went what they did:\n%s\nbefore:\n%s", got, was)
	}
	x.exec(x.main(), `INSERT INTO users (username) VALUES ('nobody')`)
	x.people["nobody"] = query[uuid.UUID](t, x.main(), `SELECT id FROM users WHERE username = 'nobody'`)
	main.like("nobody", "Alien", true)
	main.watch("nobody", "Alien", "stop", 50)
	if n := query[int](t, x.main(), `SELECT count(*) FROM personal_changes WHERE user_id = $1`, x.people["nobody"]); n != 0 {
		t.Error("what somebody without an outpost does is noted")
	}
}

// A child's time counts on both servers together.
func TestHistory_ViewingTime(t *testing.T) {
	t.Parallel()
	x := newDiary(t, "Alien")
	x.exec(x.main(), `INSERT INTO user_watch_limit (user_id, daily_limit_minutes) VALUES ($1, 60)`, x.people["anna"])
	x.follow()
	used := func(p *pgxpool.Pool, who string) int {
		t.Helper()
		s := watchlimit.NewStore(p).WithClock(x.d.Now)
		n, err := s.TodayUsageSeconds(t.Context(), x.people[who], watchlimit.LocalDay(s.Now(t.Context())))
		if err != nil {
			t.Fatal(err)
		}
		return n / 60
	}
	watched := func(p *pgxpool.Pool, minutes int) {
		t.Helper()
		x.exec(p, `INSERT INTO user_watch_usage (user_id, day, watched_seconds) VALUES ($1, $2, $3 * 60) ON CONFLICT (user_id, day) DO UPDATE SET watched_seconds = $3 * 60`,
			x.people["anna"], watchlimit.LocalDay(x.d.Now()), minutes)
	}
	both := func(what string, want int) {
		t.Helper()
		x.swapAll()
		// The kid's profile has its account's hours, and shares its time.
		for _, who := range []string{"anna", "kid"} {
			if a, b := used(x.a, who), used(x.main(), who); a != want || b != want {
				t.Errorf("%s: %s has watched %d minutes at home and %d on the main server, want %d", what, who, a, b, want)
			}
		}
	}
	watched(x.a, 10)
	both("at home", 10)
	watched(x.main(), 20)
	both("on both", 30)
	watched(x.a, 25)
	both("longer", 45)
	both("nothing new", 45)
	// Another outpost of the same household.
	other := query[uuid.UUID](t, x.main(), `INSERT INTO links (peer_fingerprint, peer_name, kind, status) SELECT decode(repeat('ab', 32), 'hex'), 'Cabin', 'outpost', 'active' RETURNING id`)
	x.exec(x.main(), `INSERT INTO watch_usage_elsewhere (user_id, day, link_id, watched_seconds) VALUES ($1, $2, $3, 300)`, x.people["anna"], watchlimit.LocalDay(time.Now()), other)
	both("in the cabin too", 50)
}

// What somebody does on either side changes what is kept, and the outpost asks about that.
func TestHistory_AsksWhatToKeep(t *testing.T) {
	t.Parallel()
	x := newDiary(t, "Alien", "Brazil")
	home, main := x.atHome(), x.onMain()
	wants := func(what string, want bool) {
		t.Helper()
		x.swapAll()
		if x.d.want != want {
			t.Errorf("%s: a new list is wanted: %v", what, x.d.want)
		}
		x.d.want = false
		x.swapAll() // it comes back from the main server
		if x.d.want {
			t.Errorf("%s: once more, about the same", what)
		}
	}
	home.watch("anna", "Alien", "play", 10)
	wants("in the middle of a film", false)
	home.watch("anna", "Alien", "stop", 95)
	wants("it is over", true)
	home.rate("anna", "Alien", 9)
	main.like("anna", "Alien", true)
	wants("they liked it", false)
	main.status("ben", "Brazil", "plan_to_watch")
	wants("on somebody's watchlist, on the main server", true)
	main.mark("ben", "Alien", "watched")
	wants("a mark on the main server", true)
	home.mark("ben", "Alien", "unwatched")
	wants("a mark at home", true)
}

// Somebody can have two outposts, at home and in a cabin. What they do on one gets to the
// other by way of the main server.
func TestHistory_TwoOutposts(t *testing.T) {
	t.Parallel()
	x := newDiary(t, "Alien", "Brazil")
	home := x.atHome()
	cabin := link.Peer{Kind: link.KindOutpost, Status: link.StatusActive}
	cabin.ID = query[uuid.UUID](t, x.main(), `INSERT INTO links (peer_fingerprint, peer_name, kind, status) SELECT decode(repeat('ab', 32), 'hex'), 'Cabin', 'outpost', 'active' RETURNING id`)
	x.exec(x.main(), `INSERT INTO link_accounts (link_id, user_id) VALUES ($1, $2)`, cabin.ID, x.people["anna"])
	after := int64(0)
	hears := func() []string {
		t.Helper()
		w := &wire{share: x.wire.share, peer: cabin}
		var in historyReply
		s := NewSyncer(x.a, x.sync.links, w, x.sync.libraries, nil, Hooks{}, x.sync.log)
		if _, err := s.ask(t.Context(), cabin.ID, http.MethodPost, pathHistory, historyRequest{After: &after}, &in, 1<<20); err != nil {
			t.Fatal(err)
		}
		after = in.Next
		var out []string
		for _, c := range in.Changes {
			out = append(out, fmt.Sprintf("%s %s %v", query[string](t, x.main(), `SELECT username FROM users WHERE id = $1`, c.Person), c.Kind, c.Gone))
		}
		slices.Sort(out)
		return out
	}
	hears()
	home.watch("anna", "Alien", "stop", 95)
	home.like("anna", "Brazil", true)
	home.like("ben", "Brazil", true) // who has nothing to do with the cabin
	list := home.list("anna", "Evenings", "Alien")
	x.swapAll()
	if got := strings.Join(hears(), ", "); got != "anna event false, anna favorite false, anna list false, anna listed false, anna progress false" {
		t.Errorf("the cabin hears: %s", got)
	}
	home.like("anna", "Brazil", false)
	home.remove(list, "Alien")
	x.swapAll()
	if got := strings.Join(hears(), ", "); got != "anna favorite true, anna list false, anna listed true" { // a title comes with its playlist
		t.Errorf("and later: %s", got)
	}
	x.swapAll()
	if got := hears(); len(got) != 0 {
		t.Errorf("and without anything new: %s", got)
	}
}

// A main server that was restored from a backup gets back what it doesn't know any more:
// also what was sent long ago, and what was done there. It notices however much was done
// since, and tells Trakt and the others only what they haven't heard.
func TestHistory_RestoredFromABackup(t *testing.T) {
	t.Parallel()
	for _, since := range []int{0, 1, 30} {
		t.Run(fmt.Sprint(since), func(t *testing.T) { t.Parallel(); restored(t, since) })
	}
}

func restored(t *testing.T, since int) {
	x := newDiary(t, "Alien", "Brazil", "Clue", "Dune")
	home, main := x.atHome(), x.onMain()
	home.like("anna", "Alien", true)
	x.same("before the backup")
	tables := []string{"personal_changes", "watch_events", "watch_progress", "user_favorites", "user_ratings", "collection_items", "collections"}
	for _, name := range tables {
		x.exec(x.main(), `CREATE TABLE saved_`+name+` AS SELECT * FROM `+name)
	}
	seq := query[int64](t, x.main(), `SELECT last_value FROM personal_changes_seq`)
	told := query[int64](t, x.main(), `SELECT history_told FROM outposts`)

	home.like("anna", "Brazil", true)
	home.mark("ben", "Clue", "watched")
	home.watch("anna", "Clue", "stop", 95)
	list := home.list("anna", "Evenings", "Alien", "Dune")
	main.rate("kid", "Clue", 5)
	main.mark("kid", "Dune", "watched")
	main.watch("ben", "Alien", "stop", 40)
	x.same("after the backup")

	for _, name := range tables {
		x.exec(x.main(), `DELETE FROM `+name)
	}
	for _, name := range []string{"collections", "collection_items", "user_ratings", "user_favorites", "watch_events", "watch_progress", "personal_changes"} {
		x.exec(x.main(), `DELETE FROM `+name) // what the triggers made of the ones before
		x.exec(x.main(), `INSERT INTO `+name+` SELECT * FROM saved_`+name)
	}
	x.exec(x.main(), `SELECT setval('personal_changes_seq', $1)`, seq)
	x.exec(x.main(), `UPDATE outposts SET history_told = $1`, told)
	for i := range since {
		main.rate("anna", "Dune", float64(i%10))
		x.exec(x.main(), `SELECT nextval('personal_changes_seq')`)
	}
	home.watch("ben", "Dune", "stop", 95) // new, and not sent yet
	x.plays, x.marks = nil, nil
	x.same("restored", "anna likes Alien", "anna likes Brazil", "ben is Clue watched", "kid rates Clue 5", "kid is Dune watched", "ben is Alien in_progress",
		"anna is Clue watched", "anna has on Evenings Dune")
	if got := strings.Join(append(x.plays, x.marks...), ", "); got != "ben Dune 57m0s/1h0m0s 0h ago" {
		t.Errorf("told: %s", got)
	}
	if n := query[int](t, x.main(), `SELECT count(*) FROM watch_events WHERE event_type = 'stop'`); n != 3 {
		t.Errorf("%d plays on the main server, want 3", n)
	}
	home.remove(list, "Dune")
	home.watch("anna", "Brazil", "stop", 95)
	x.same("and afterwards", "no anna has on Evenings Dune")
	if got := x.plays[len(x.plays)-1]; got != "anna Brazil 57m0s/1h0m0s 0h ago" {
		t.Errorf("told: %s", got)
	}
}

// A long playlist, made at home and renamed, so that it comes after its titles.
func TestHistory_ALongPlaylist(t *testing.T) {
	t.Parallel()
	x := newDiary(t, "Alien")
	const films = 1300
	x.exec(x.main(), `INSERT INTO media_items (library_id, type, title, sort_title, content_rating) SELECT $1, 'movie', 'Film ' || n, 'Film ' || n, 'PG' FROM generate_series(1, $2::int) n`, x.lib, films)
	x.exec(x.main(), `INSERT INTO media_files (media_item_id, file_path, file_size, duration_ms) SELECT id, '/films/' || id, 1000, 60000 FROM media_items WHERE title LIKE 'Film %'`)
	x.sync.Sync(t.Context())
	x.swapAll()
	for name, s := range map[string]there{"At home": x.atHome(), "On the main server": x.onMain()} {
		id := s.list("anna", name)
		x.exec(s.p, `INSERT INTO collection_items (collection_id, media_item_id, position) SELECT $1, id, row_number() OVER (ORDER BY title) FROM media_items WHERE title LIKE 'Film %'`, id)
		_, err := gen.New(s.p).UpdateCollection(t.Context(), gen.UpdateCollectionParams{ID: id, Name: name + "!"})
		s.check(err)
		x.same(name)
		if n := query[int](t, x.a, `SELECT count(*) FROM collection_items WHERE collection_id = $1`, id); n != films {
			t.Errorf("%s: %d titles, want %d", name, n, films)
		}
	}
}

// What the main server can't take because a title is away right now is sent again when it
// is back, or later.
func TestHistory_AwayForNow(t *testing.T) {
	t.Parallel()
	x := newDiary(t, "Alien", "Brazil", "Clue")
	home, main := x.atHome(), x.onMain()
	parked := func(want int) {
		t.Helper()
		if n := query[int](t, x.a, `SELECT count(*) FROM personal_changes WHERE seq = -1`); n != want {
			t.Errorf("%d changes wait, want %d", n, want)
		}
	}
	// Its files are missing, and the main server has given it up.
	x.exec(x.main(), `UPDATE media_items SET deleted_at = now() WHERE title = 'Alien'`)
	home.like("anna", "Alien", true)
	home.watch("anna", "Alien", "stop", 40)
	home.mark("ben", "Alien", "watched")
	x.swapAll()
	x.exec(x.main(), `UPDATE media_items SET deleted_at = NULL WHERE title = 'Alien'`)
	x.same("it is back", "anna likes Alien", "anna is Alien in_progress", "ben is Alien watched")

	// It has left the outpost's catalog when that wants to tell.
	x.exec(x.main(), `UPDATE media_items SET deleted_at = now() WHERE title = 'Brazil'`)
	home.like("anna", "Brazil", true)
	home.watch("anna", "Brazil", "stop", 40)
	x.sync.Sync(t.Context())
	x.swapAll()
	parked(3)
	if n := x.wire.count(pathHistory); n > 40 {
		t.Errorf("%d requests", n)
	}
	x.swapAll()
	parked(3)
	x.exec(x.main(), `UPDATE media_items SET deleted_at = NULL, updated_at = now() WHERE title = 'Brazil'`)
	x.sync.Sync(t.Context())
	x.swapAll()
	x.same("that one too", "anna likes Brazil", "anna is Brazil in_progress")
	parked(0)

	// Somebody can't open the library for a while, and others still can.
	x.exec(x.main(), `UPDATE libraries SET is_private = true`)
	x.exec(x.main(), `INSERT INTO library_access (library_id, user_id) SELECT id, $1 FROM libraries`, x.people["ben"])
	home.like("anna", "Clue", true)
	home.like("ben", "Clue", true)
	x.swapAll()
	parked(1)
	if got := main.has(); strings.Contains(got, "anna likes Clue") || !strings.Contains(got, "ben likes Clue") {
		t.Errorf("only ben may:\n%s", got)
	}
	x.exec(x.main(), `UPDATE libraries SET is_private = false`)
	x.d.retried = time.Now().Add(-2 * retryEvery) // an hour later
	x.swapAll()
	x.same("an hour later", "anna likes Clue")
	parked(0)
}

// A playlist that was deleted on one side stays so, also when somebody goes on with it on
// the other one.
func TestHistory_DeletedPlaylists(t *testing.T) {
	t.Parallel()
	x := newDiary(t, "Alien", "Brazil")
	rename := func(s there, id uuid.UUID) {
		t.Helper()
		_, err := gen.New(s.p).UpdateCollection(t.Context(), gen.UpdateCollectionParams{ID: id, Name: "Renamed"})
		s.check(err)
		s.add(id, "Brazil")
	}
	for i, s := range []there{x.atHome(), x.onMain()} {
		other := []there{x.onMain(), x.atHome()}[i]
		id := s.list("anna", "Evenings", "Alien")
		x.same("made")
		s.check(gen.New(s.p).DeleteCollection(t.Context(), id))
		rename(other, id) // later
		x.same("deleted, and renamed later elsewhere", "no anna made", "no anna has")
		x.same("and it stays so", "no anna made", "no anna has")
	}
}

// Somebody is taken out of the household and added again before the outpost notices.
func TestHistory_OutAndInAgain(t *testing.T) {
	t.Parallel()
	x := newDiary(t, "Alien", "Brazil")
	main := x.onMain()
	main.like("ben", "Alien", true)
	main.status("ben", "Alien", "plan_to_watch")
	main.rate("ben", "Brazil", 5)
	list := main.list("ben", "Evenings", "Alien")
	x.same("before")
	main.like("ben", "Alien", false)
	x.exec(x.main(), `DELETE FROM link_accounts WHERE user_id = $1`, x.people["ben"])
	main.status("ben", "Alien", "")
	main.unrate("ben", "Brazil")
	main.check(gen.New(x.main()).DeleteCollection(t.Context(), list))
	x.exec(x.main(), `INSERT INTO link_accounts (link_id, user_id) VALUES ($1, $2)`, x.linkB, x.people["ben"])
	x.same("in again", "no ben likes", "no ben lists", "no ben rates", "no ben has", "no ben made")
}

// Nothing stays in the future: not what somebody watched while the clock was being set, and
// not what comes from a clock that was ahead before the last restart.
func TestHistory_NothingInTheFuture(t *testing.T) {
	t.Parallel()
	x := newDiary(t, "Alien", "Brazil")
	home, main := x.atHome(), x.onMain()
	x.online = false
	x.clock(-30 * 24 * time.Hour)
	x.restart()
	home.watch("anna", "Alien", "play", 10)
	x.clock(0) // set by the internet, and nobody has noticed yet
	home.watch("anna", "Alien", "play", 20)
	home.like("anna", "Alien", true)
	x.d.lookAtClock(t.Context())
	x.online = true
	x.same("the clock was set", "anna is Alien in_progress 720000")
	home.watch("anna", "Alien", "stop", 60)
	home.like("anna", "Alien", false)
	x.same("and they went on", "anna is Alien in_progress 2160000", "no anna likes")

	x.online = false
	x.clock(1000 * 24 * time.Hour)
	x.restart()
	home.watch("ben", "Brazil", "stop", 30)
	home.mark("kid", "Brazil", "watched")
	home.rate("kid", "Brazil", 9)
	x.clock(0)
	x.restart()
	x.online = true
	x.same("a clock that was ahead", "ben is Brazil in_progress 1080000", "kid rates Brazil 9")
	main.watch("ben", "Brazil", "stop", 80)
	main.mark("kid", "Brazil", "unwatched")
	main.rate("kid", "Brazil", 4)
	x.same("and later there", "ben is Brazil in_progress 2880000", "kid is Brazil unwatched", "kid rates Brazil 4")
	if late := query[bool](t, x.a, `SELECT EXISTS (SELECT 1 FROM watch_events WHERE occurred_at > now() + interval '1 minute')`); late {
		t.Error("something was played in the future")
	}
}

// One right after the other, on clocks that aren't quite the same: the second one counts,
// and both sides have it.
func TestHistory_RightAfterEachOther(t *testing.T) {
	t.Parallel()
	x := newDiary(t, "Alien")
	home, main := x.atHome(), x.onMain()
	x.clock(-1500 * time.Millisecond)
	for i := range 3 {
		main.rate("kid", "Alien", 3)
		main.mark("ben", "Alien", "watched")
		x.swapAll()
		home.rate("kid", "Alien", 9)
		home.mark("ben", "Alien", "unwatched")
		x.same(fmt.Sprintf("round %d", i), "kid rates Alien 9", "ben is Alien unwatched")
	}
	if off := time.Since(x.d.Now()).Abs(); off > 600*time.Millisecond {
		t.Errorf("its time is still off by %s", off)
	}
}

// Stopped twice, a moment apart: that is one evening. And Trakt is told once about all of
// what somebody did.
func TestHistory_OnePlay(t *testing.T) {
	t.Parallel()
	x := newDiary(t, "Alien", "Brazil", "Clue")
	home := x.atHome()
	home.watch("anna", "Alien", "stop", 40)
	home.watch("anna", "Alien", "stop", 85)
	home.watch("anna", "Alien", "stop", 100)
	home.mark("anna", "Brazil", "watched")
	home.mark("anna", "Clue", "watched")
	x.told = 0
	x.swapAll()
	home.watch("anna", "Alien", "stop", 100)
	x.swapAll()
	want := "anna Alien 24m0s/1h0m0s 0h ago, anna Alien 51m0s/1h0m0s 0h ago, anna Alien 1h0m0s/1h0m0s 0h ago again, anna Alien 1h0m0s/1h0m0s 0h ago again"
	if got := strings.Join(x.plays, ", "); got != want || len(x.marks) != 2 || x.told != 2 {
		t.Errorf("told %d times: %s; %v", x.told, got, x.marks)
	}
}

// A lot at once, and what somebody has done before there was an outpost.
func TestHistory_Much(t *testing.T) {
	t.Parallel()
	x := newDiary(t, "Alien")
	const films = 2600
	x.exec(x.main(), `INSERT INTO media_items (library_id, type, title, sort_title, content_rating) SELECT $1, 'movie', 'Film ' || n, 'Film ' || n, 'PG' FROM generate_series(1, $2::int) n`, x.lib, films)
	x.exec(x.main(), `INSERT INTO media_files (media_item_id, file_path, file_size, duration_ms) SELECT id, '/films/' || id, 1000, 60000 FROM media_items WHERE title LIKE 'Film %'`)
	x.exec(x.main(), `INSERT INTO watch_events (user_id, media_id, event_type, position_ms, duration_ms, occurred_at)
		SELECT $1, id, 'stop', 58000, 60000, now() - (random() * 700) * interval '1 day' FROM media_items WHERE title LIKE 'Film %'`, x.people["anna"])
	x.exec(x.main(), `INSERT INTO user_favorites (user_id, media_id) SELECT u.id, m.id FROM media_items m, users u WHERE m.title LIKE 'Film %' AND u.username IN ('anna', 'ben')`)
	x.sync.Sync(t.Context())
	start := time.Now()
	x.swapAll()
	t.Logf("the first time: %s", time.Since(start))
	for _, table := range []string{"user_favorites", "watch_progress"} {
		if a, b := query[int](t, x.a, `SELECT count(*) FROM `+table), query[int](t, x.main(), `SELECT count(*) FROM `+table); a != b {
			t.Errorf("%s: %d at home, %d on the main server", table, a, b)
		}
	}
	x.exec(x.a, `UPDATE user_watch_status SET status = 'dropped'`)
	x.exec(x.a, `INSERT INTO user_ratings (user_id, media_item_id, score) SELECT $1, id, 7 FROM media_items WHERE title LIKE 'Film %'`, x.people["ben"])
	x.exec(x.a, `DELETE FROM user_favorites WHERE user_id = $1`, x.people["ben"])
	start = time.Now()
	x.swapAll()
	t.Logf("%d ratings and as many favourites gone: %s", films, time.Since(start))
	if n := query[int](t, x.main(), `SELECT count(*) FROM user_ratings WHERE score = 7`); n != films {
		t.Errorf("%d ratings, want %d", n, films)
	}
	if n := query[int](t, x.main(), `SELECT count(*) FROM user_favorites WHERE user_id = $1`, x.people["ben"]); n != 0 {
		t.Errorf("%d favourites that were taken away", n)
	}
	start = time.Now()
	x.swapAll()
	if took := time.Since(start); took > time.Second {
		t.Errorf("nothing new takes %s", took)
	}
	if n := x.wire.count(pathHistory); n > 40 {
		t.Errorf("%d requests", n)
	}
}
