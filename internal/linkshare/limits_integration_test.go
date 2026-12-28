//go:build integration

package linkshare

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/onscreen/onscreen/internal/db/gen"
	"github.com/onscreen/onscreen/internal/link"
)

// Sync makes a whole pass and waits for it.
func (s *Syncer) Sync(ctx context.Context) {
	s.start(ctx, map[uuid.UUID]bool{everyLink: true})
	s.passes.Wait()
}

func (d deleter) Purge(ctx context.Context, id uuid.UUID) error {
	_, err := d.pool.Exec(ctx, `DELETE FROM media_items WHERE library_id = $1`, id)
	return err
}

func (r *rig) ask(ids string) []item {
	r.t.Helper()
	res, err := r.wire.Do(r.t.Context(), r.linkA, http.MethodPost, pathItems, nil, strings.NewReader(ids))
	if err != nil {
		r.t.Fatal(err)
	}
	defer res.Body.Close()
	var got itemsReply
	if err := json.NewDecoder(res.Body).Decode(&got); err != nil {
		r.t.Fatal(err)
	}
	return got.Items
}

func TestNoIdsIsNothing(t *testing.T) {
	r := newRig(t, "movie")
	id := r.add(r.b, r.lib, "movie", "Heat", nil, 0, "")
	for _, ask := range []string{`{}`, `{"ids":null}`, `{"ids":[]}`} {
		if got := r.ask(ask); len(got) != 0 {
			t.Errorf("%s returned %d titles", ask, len(got))
		}
	}
	if got := r.ask(`{"ids":["` + id.String() + `"]}`); len(got) != 1 {
		t.Errorf("one id returned %d titles", len(got))
	}
}

// What belongs to a title that is held back is held back too, whatever its own
// rating, and isn't mentioned.
func TestHeldBackWithEverythingInIt(t *testing.T) {
	r := newRig(t, "show")
	show := r.add(r.b, r.lib, "show", "Unrated show", nil, 0, "")
	season := r.add(r.b, r.lib, "season", "S1", &show, 1, "")
	r.add(r.b, r.lib, "episode", "Rated episode", &season, 1, `content_rating = 'TV-G'`)
	fine := r.add(r.b, r.lib, "show", "Rated show", nil, 0, `content_rating = 'TV-G'`)
	s1 := r.add(r.b, r.lib, "season", "Unrated season", &fine, 1, "")
	r.add(r.b, r.lib, "episode", "Unrated episode", &s1, 1, "")
	r.exec(r.b, `UPDATE link_shares SET max_rating = 'TV-PG'`)
	r.adopt()
	r.want("Rated show, Unrated episode, Unrated season")

	music := r.library(r.b, "music")
	band := r.add(r.b, music, "artist", "Band", nil, 0, "")
	guest := r.add(r.b, music, "artist", "Guest", nil, 0, `labels = '{secret}'`)
	track := r.add(r.b, music, "track", "Song", &band, 1, "")
	r.exec(r.b, `INSERT INTO track_artists (track_id, artist_id, role, position) VALUES ($1, $2, 'artist', 0), ($1, $3, 'featured', 1)`, track, band, guest)
	r.share(`blocked_labels = '{secret}'`)
	got := r.ask(`{"ids":["` + track.String() + `"]}`)
	if len(got) != 1 || len(got[0].Artists) != 1 || got[0].Artists[0].Artist != band {
		t.Errorf("got %+v, want only the band", got)
	}
}

// A guess at a path can't be checked against the hash.
func TestHashesAreKeyed(t *testing.T) {
	r := newRig(t, "movie")
	r.add(r.b, r.lib, "movie", "Heat", nil, 0, "")
	hash := func(secret string) int64 {
		s := NewShare(r.b, nil, nil, nil, []byte(secret), r.sync.log)
		rows, err := s.q.ListSharedItems(t.Context(), gen.ListSharedItemsParams{Salt: s.salt, LinkID: r.linkB})
		if err != nil || len(rows) != 1 {
			t.Fatalf("%v, %v", rows, err)
		}
		return rows[0].Hash
	}
	if hash("one") != hash("one") || hash("one") == hash("two") {
		t.Error("the hash doesn't depend on the server's secret, and only on that")
	}
}

func TestRepliesTooBig(t *testing.T) {
	r := newRig(t, "movie")
	var names []string
	for i := range 40 {
		names = append(names, fmt.Sprintf("Film %02d", i))
		r.add(r.b, r.lib, "movie", names[i], nil, 0, "")
	}
	lib := r.adopt()
	count := func(b []byte) int {
		var got itemsReply
		_ = json.Unmarshal(b, &got)
		return len(got.Items)
	}
	// Small enough only ten at a time: they come in smaller parts.
	r.wire.edit = func(path string, body []byte) []byte {
		if path == pathItems && count(body) > 10 {
			return append(body, bytes.Repeat([]byte(" "), maxPage)...)
		}
		return body
	}
	r.want(strings.Join(names, ", "))

	// A few bytes each, but a lot of memory: never read.
	for i, bomb := range []string{
		`{"items":[{}` + strings.Repeat(`,{}`, maxValues) + `]}`,
		`{"items":[{"files":[{"audio":[0` + strings.Repeat(`,0`, 3_900_000) + `]}]}]}`,
		`{"items":[null` + strings.Repeat(`,null`, maxValues) + `]}`,
	} {
		r.wire.edit = func(path string, body []byte) []byte {
			if path == pathItems {
				return []byte(bomb)
			}
			return body
		}
		r.exec(r.b, `UPDATE media_items SET summary = $1, updated_at = now()`, fmt.Sprint(i))
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		r.want(strings.Join(names, ", "))
		runtime.ReadMemStats(&after)
		// 79 requests: the page, its halves, and so on down to one title.
		if each := (after.TotalAlloc - before.TotalAlloc) / 79; each > 8*maxPage {
			t.Errorf("reply %d took %d MB", i, each>>20)
		}
	}
	r.wire.edit = nil

	// All of it together is over the limit.
	r.exec(r.a, `UPDATE link_items SET bytes = 2000000000 WHERE item_id IN (SELECT item_id FROM link_items ORDER BY item_id LIMIT 2)`)
	r.want(strings.Join(names, ", ")) // the ones with a new summary replace what they took
	r.exec(r.a, `UPDATE link_items SET bytes = 2000000000 WHERE item_id IN (SELECT item_id FROM link_items ORDER BY item_id LIMIT 2)`)
	r.add(r.b, r.lib, "movie", "One more", nil, 0, "")
	r.want(strings.Join(names, ", "))
	if s := query[string](t, r.a, `SELECT link_state FROM libraries WHERE id = $1`, lib); s != StateFailed {
		t.Errorf("state = %q, want failed", s)
	}
}

// Scores, people and studios that come with linked titles don't change what
// this server knows, and go when the library goes.
func TestSharedTables(t *testing.T) {
	r := newRig(t, "movie")
	heat := r.add(r.b, r.lib, "movie", "Heat", nil, 0, `imdb_id = 'tt0113277'`)
	r.exec(r.b, `INSERT INTO external_ratings (imdb_id, imdb_rating, imdb_votes, metacritic, found) VALUES ('tt0113277', 0.1, 5, 7, true)`)
	r.exec(r.b, `WITH p AS (INSERT INTO people (tmdb_id, name) VALUES (1158, 'Wrong'), (1159, 'Only there') RETURNING id)
		INSERT INTO media_credits (media_item_id, person_id, role, job, ord) SELECT $1, id, 'cast', '', 0 FROM p`, heat)
	r.exec(r.b, `WITH s AS (INSERT INTO studios (name, kind) VALUES ('Theirs', 'studio') RETURNING id)
		INSERT INTO media_item_studios (media_item_id, studio_id, position) SELECT $1, id, 0 FROM s`, heat)
	mine := r.library(r.a, "movie")
	own := r.add(r.a, mine, "movie", "Mine", nil, 0, "")
	r.exec(r.a, `WITH p AS (INSERT INTO people (tmdb_id, name) VALUES (1158, 'Al Pacino') RETURNING id)
		INSERT INTO media_credits (media_item_id, person_id, role, job, ord) SELECT $1, id, 'cast', '', 0 FROM p`, own)
	r.adopt()
	r.want("Heat")

	q := gen.New(r.a)
	id := query[uuid.UUID](t, r.a, `SELECT id FROM media_items WHERE title = 'Heat'`)
	if s, err := q.GetLinkedScores(t.Context(), id); err != nil || s.ImdbRating == nil || *s.ImdbRating != 0.1 || *s.Metacritic != 7 || s.RottenTomatoes != nil {
		t.Errorf("scores = %+v, %v", s, err)
	}
	if n := query[int](t, r.a, `SELECT count(*) FROM external_ratings`); n != 0 {
		t.Error("the other server wrote to this one's scores")
	}
	people := func() string {
		return query[string](t, r.a, `SELECT COALESCE(string_agg(name, ', ' ORDER BY name), '') FROM people`)
	}
	if got := people(); got != "Al Pacino, Only there" {
		t.Errorf("people: %s", got)
	}

	// Unlinked. The removal is cut short, taken up again, and leaves nothing.
	r.exec(r.a, `DELETE FROM links`)
	r.sync.Sync(t.Context())
	left := func() int { return query[int](t, r.a, `SELECT count(*) FROM media_items WHERE title = 'Heat'`) }
	r.sync.Sync(t.Context())
	if left() != 1 {
		t.Fatal("a removal that may still be running was taken over")
	}
	r.exec(r.a, `UPDATE libraries SET deleted_at = now() - interval '2 hours' WHERE link_id IS NOT NULL`)
	r.exec(r.a, `UPDATE people SET updated_at = now() - interval '2 hours'`)
	r.exec(r.a, `UPDATE studios SET created_at = now() - interval '2 hours'`)
	r.sync.Sync(t.Context())
	if left() != 0 {
		t.Error("an interrupted removal wasn't finished")
	}
	r.sync.Sync(t.Context())
	if got := people() + "|" + query[string](t, r.a, `SELECT COALESCE(string_agg(name, ''), '') FROM studios`); got != "Al Pacino|" {
		t.Errorf("left behind: %s", got)
	}
	if s := query[string](t, r.a, `SELECT link_state FROM libraries WHERE link_id IS NOT NULL`); s != stateRemoved {
		t.Errorf("state = %q", s)
	}

	// Linked again, with the same key and so the same ids.
	r.linkA = query[uuid.UUID](t, r.a, `INSERT INTO links (peer_fingerprint, peer_name, status) VALUES ($1, 'Kim', 'active') RETURNING id`, r.fp[:])
	r.adopt()
	r.want("Heat")
}

func TestPicturesGoWithTheLibrary(t *testing.T) {
	r := newRig(t, "movie")
	r.add(r.b, r.lib, "movie", "Heat", nil, 0, "")
	lib := r.adopt()
	r.want("Heat")
	dir := filepath.Join(r.art.Dir(), artFolder, lib.String())
	if err := os.MkdirAll(filepath.Join(dir, uuid.NewString()), 0o755); err != nil {
		t.Fatal(err)
	}
	r.sync.Sync(t.Context())
	if _, err := os.Stat(dir); err != nil {
		t.Error("pictures of a library that's here were removed")
	}
	r.exec(r.a, `UPDATE libraries SET deleted_at = now() WHERE id = $1`, lib) // by an admin
	r.sync.Sync(t.Context())
	if _, err := os.Stat(dir); err == nil {
		t.Error("the pictures are still there")
	}
}

// stuck is a connection on which one server never answers.
type stuck struct {
	Conn
	link uuid.UUID
}

func (c stuck) Do(ctx context.Context, id uuid.UUID, method, path string, h http.Header, body io.Reader) (*http.Response, error) {
	if id == c.link {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return c.Conn.Do(ctx, id, method, path, h, body)
}

func TestOneSlowServerDoesntHoldUpTheOthers(t *testing.T) {
	r := newRig(t, "movie")
	r.add(r.b, r.lib, "movie", "Heat", nil, 0, "")
	slow := query[uuid.UUID](t, r.a, `INSERT INTO links (peer_fingerprint, peer_name, status) VALUES ($1, 'Slow', 'active') RETURNING id`, bytes.Repeat([]byte{8}, 32))
	r.exec(r.a, `INSERT INTO libraries (name, type, scan_paths, is_private, link_id, link_library_id) VALUES ('Ended', 'movie', '{}', true, gen_random_uuid(), gen_random_uuid())`)
	r.adopt()

	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	r.sync.conn = stuck{r.wire, slow}
	done := make(chan struct{})
	go func() { r.sync.Run(ctx); close(done) }()
	deadline := time.Now().Add(20 * time.Second)
	for r.titles() != "Heat" || query[int](t, r.a, `SELECT count(*) FROM libraries WHERE name = 'Ended' AND deleted_at IS NULL`) != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("titles %q while another server is stuck", r.titles())
		}
		time.Sleep(50 * time.Millisecond)
	}
	// And a change there is noticed while the other is still stuck.
	r.add(r.b, r.lib, "movie", "Ronin", nil, 0, "")
	r.sync.Told(r.linkA)
	for r.titles() != "Heat, Ronin" {
		if time.Now().After(deadline) {
			t.Fatalf("titles %q after a change", r.titles())
		}
		time.Sleep(50 * time.Millisecond)
	}
	stop()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Error("Run didn't stop")
	}
}

func TestLibraryOfAServerThatIsntDueIsStillNew(t *testing.T) {
	r := newRig(t, "movie")
	r.add(r.b, r.lib, "movie", "Heat", nil, 0, "")
	lib := r.adopt()
	r.sync.passes.Wait()
	clear(r.sync.tags)
	r.sync.start(t.Context(), map[uuid.UUID]bool{uuid.New(): true}) // some other link
	r.sync.passes.Wait()
	if r.sync.tried(lib) {
		t.Error("nothing was asked for, but it won't be looked at soon")
	}
}

func TestTold(t *testing.T) {
	s := NewSyncer(nil, nil, nil, nil, nil, Hooks{}, nil)
	id := uuid.New()
	took := func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		was := s.due[id]
		clear(s.due)
		return was
	}
	n := 0
	for range 50 {
		s.Told(id)
		if took() {
			n++
		}
	}
	if n != 10 {
		t.Errorf("%d passes in a row, want 10", n)
	}
	if !s.told[id].waiting {
		t.Error("the last one was forgotten, not put off")
	}
}

func TestPassIsRepeatedNotDoubled(t *testing.T) {
	s := NewSyncer(nil, nil, nil, nil, nil, Hooks{}, nil)
	id, release, runs := uuid.New(), make(chan struct{}), 0
	s.pass(id, func() { runs++; <-release })
	s.pass(id, func() { runs++ })
	s.pass(id, func() { runs++ })
	close(release)
	s.passes.Wait()
	if runs != 1 || !s.due[id] || len(s.busy) != 0 {
		t.Errorf("runs = %d, due again = %v, busy = %v", runs, s.due[id], s.busy)
	}
}

// Requests for a season aren't fulfilled by a linked server's episodes, but
// someone who can see them is told they're here.
func TestLinkedSeasonsDontFulfilRequests(t *testing.T) {
	r := newRig(t, "show")
	show := r.add(r.b, r.lib, "show", "Dark", nil, 0, `tmdb_id = 70523`)
	season := r.add(r.b, r.lib, "season", "S2", &show, 2, "")
	r.add(r.b, r.lib, "episode", "E1", &season, 1, "")
	lib := r.adopt()
	r.want("Dark, E1, S2")
	count := func(p *pgxpool.Pool, libs []uuid.UUID) int {
		rows, err := gen.New(p).ListOwnedEpisodeCountsByShowTMDB(t.Context(), gen.ListOwnedEpisodeCountsByShowTMDBParams{TmdbIds: []int32{70523}, LibraryIds: libs})
		if err != nil {
			t.Fatal(err)
		}
		return len(rows)
	}
	if count(r.b, nil) != 1 || count(r.a, nil) != 0 || count(r.a, []uuid.UUID{lib}) != 1 {
		t.Errorf("owner %d, here %d, for someone with access %d", count(r.b, nil), count(r.a, nil), count(r.a, []uuid.UUID{lib}))
	}
}

var _ Links = (*link.PGStore)(nil)
