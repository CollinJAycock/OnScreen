//go:build integration

package linkshare

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/onscreen/onscreen/internal/artwork"
	"github.com/onscreen/onscreen/internal/db/gen"
	"github.com/onscreen/onscreen/internal/link"
	"github.com/onscreen/onscreen/internal/testdb"
)

var cluster *testdb.Cluster

func TestMain(m *testing.M) {
	c, err := testdb.StartCluster(context.Background())
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	cluster = c
	code := m.Run()
	c.Close()
	os.Exit(code)
}

// wire carries requests from one server to the other's Share.
type wire struct {
	mu       sync.Mutex
	peer     link.Peer // who is asking, as the answering side knows them
	share    *Share
	down     bool
	requests []string
	edit     func(path string, body []byte) []byte // a hostile server
}

func (c *wire) Do(ctx context.Context, _ uuid.UUID, method, path string, h http.Header, body io.Reader) (*http.Response, error) {
	c.mu.Lock()
	down, edit := c.down, c.edit
	c.requests = append(c.requests, method+" "+path)
	c.mu.Unlock()
	if down {
		return nil, link.ErrNotConnected
	}
	r := httptest.NewRequest(method, path, body).WithContext(ctx)
	if h != nil {
		r.Header = h
	}
	if edit != nil {
		r.Header.Del("Accept-Encoding")
	}
	w := httptest.NewRecorder()
	c.share.Handler(c.peer).ServeHTTP(w, r)
	res := w.Result()
	if edit != nil {
		b, _ := io.ReadAll(res.Body)
		res.Body = io.NopCloser(bytes.NewReader(edit(path, b)))
	}
	return res, nil
}

func (c *wire) count(part string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, r := range c.requests {
		if strings.Contains(r, part) {
			n++
		}
	}
	c.requests = nil
	return n
}

type rig struct {
	t      *testing.T
	a, b   *pgxpool.Pool // a: the viewers' home; b: the one that shares
	linkA  uuid.UUID     // b, as a knows it
	linkB  uuid.UUID     // a, as b knows it
	fp     link.Fingerprint
	wire   *wire
	sync   *Syncer
	art    *ArtCache
	folder string
	lib    uuid.UUID // the shared library on b
}

type deleter struct{ pool *pgxpool.Pool }

func (d deleter) Delete(ctx context.Context, id uuid.UUID) error {
	_, err := d.pool.Exec(ctx, `UPDATE libraries SET deleted_at = now() WHERE id = $1`, id)
	return err
}

func (r *rig) exec(p *pgxpool.Pool, sql string, args ...any) {
	r.t.Helper()
	if _, err := p.Exec(r.t.Context(), sql, args...); err != nil {
		r.t.Fatalf("%s: %v", sql, err)
	}
}

func query[T any](t *testing.T, p *pgxpool.Pool, sql string, args ...any) T {
	t.Helper()
	var v T
	if err := p.QueryRow(t.Context(), sql, args...).Scan(&v); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	return v
}

func (r *rig) library(p *pgxpool.Pool, kind string) uuid.UUID {
	r.t.Helper()
	return query[uuid.UUID](r.t, p, `INSERT INTO libraries (name, type, scan_paths) VALUES ($1, $1, $2) RETURNING id`, kind, []string{r.folder})
}

// add makes a title with a file (kinds that have one).
func (r *rig) add(p *pgxpool.Pool, lib uuid.UUID, kind, title string, parent *uuid.UUID, index int, set string) uuid.UUID {
	r.t.Helper()
	var idx *int
	if index > 0 {
		idx = &index
	}
	id := query[uuid.UUID](r.t, p, `INSERT INTO media_items (library_id, type, title, sort_title, parent_id, index) VALUES ($1, $2, $3, $3, $4, $5) RETURNING id`,
		lib, kind, title, parent, idx)
	if set != "" {
		r.exec(p, `UPDATE media_items SET `+set+` WHERE id = $1`, id)
	}
	if !slices.Contains([]string{"show", "season", "artist", "album"}, kind) {
		r.exec(p, `INSERT INTO media_files (media_item_id, file_path, file_size, container, video_codec, duration_ms, audio_streams)
			VALUES ($1, $2, 1000, 'matroska,webm', 'hevc', 60000, '[{"index":1,"codec":"eac3","channels":6,"language":"en","title":"Main"}]')`, id, "/films/"+id.String()+".mkv")
	}
	return id
}

func (r *rig) share(set string) {
	r.t.Helper()
	r.exec(r.b, `DELETE FROM link_shares`)
	r.exec(r.b, `INSERT INTO link_shares (link_id, library_id) SELECT $1, id FROM libraries WHERE deleted_at IS NULL`, r.linkB)
	if set != "" {
		r.exec(r.b, `UPDATE link_shares SET `+set)
	}
}

// titles lists what viewers of the linked libraries see.
func (r *rig) titles() string {
	r.t.Helper()
	rows, err := r.a.Query(r.t.Context(), `SELECT mi.title FROM media_items mi JOIN libraries l ON l.id = mi.library_id
		WHERE l.link_id IS NOT NULL AND l.deleted_at IS NULL AND mi.deleted_at IS NULL ORDER BY mi.title`)
	if err != nil {
		r.t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			r.t.Fatal(err)
		}
		out = append(out, s)
	}
	return strings.Join(out, ", ")
}

func (r *rig) want(titles string) {
	r.t.Helper()
	r.sync.Sync(r.t.Context())
	if got := r.titles(); got != titles {
		r.t.Errorf("linked titles:\n got  %s\n want %s", got, titles)
	}
}

// newRig links a to b and shares one library of a kind.
func newRig(t *testing.T, kind string) *rig {
	t.Helper()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	if testing.Verbose() {
		log = slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
	}
	r := &rig{t: t, a: cluster.NewTestDB(t), b: cluster.NewTestDB(t), folder: t.TempDir()}
	copy(r.fp[:], bytes.Repeat([]byte{7}, 32))
	newLink := `INSERT INTO links (peer_fingerprint, peer_name, status) VALUES ($1, $2, 'active') RETURNING id`
	r.linkA = query[uuid.UUID](t, r.a, newLink, r.fp[:], "Kim's server")
	r.linkB = query[uuid.UUID](t, r.b, newLink, bytes.Repeat([]byte{9}, 32), "Sam's server")
	pictures := artwork.New(t.TempDir())
	share := NewShare(r.b, pictures, func(context.Context, uuid.UUID) []string { return []string{r.folder} }, nil, []byte("secret"), log)
	r.wire = &wire{share: share, peer: link.Peer{ID: r.linkB, Name: "Sam's server", Status: link.StatusActive}}
	r.art = NewArtCache(t.TempDir(), r.a, r.wire, log)
	r.sync = NewSyncer(r.a, link.NewPGStore(r.a), r.wire, deleter{r.a}, r.art, Hooks{}, log)
	r.lib = r.library(r.b, kind)
	r.share("")
	return r
}

// adopt adds every library b offers.
func (r *rig) adopt() uuid.UUID {
	r.t.Helper()
	r.sync.Sync(r.t.Context())
	offers, err := r.sync.Offers(r.t.Context(), r.linkA)
	if err != nil || len(offers) == 0 {
		r.t.Fatalf("offers = %v, %v", offers, err)
	}
	var id uuid.UUID
	for _, o := range offers {
		if id, err = r.sync.Add(r.t.Context(), r.linkA, o.ID, ""); err != nil {
			r.t.Fatal(err)
		}
	}
	return id
}

func TestCopy_Films(t *testing.T) {
	r := newRig(t, "movie")
	heat := r.add(r.b, r.lib, "movie", "Heat", nil, 0, `year = 1995, tmdb_id = 949, imdb_id = 'tt0113277', genres = '{Crime,Drama}', content_rating = 'R', rating = 7.9`)
	r.add(r.b, r.lib, "movie", "Ronin", nil, 0, `year = 1998`)
	r.exec(r.b, `INSERT INTO intro_markers (media_item_id, kind, start_ms, end_ms, source) VALUES ($1, 'credits', 50000, 59000, 'auto')`, heat)
	r.exec(r.b, `WITH p AS (INSERT INTO people (tmdb_id, name, profile_path) VALUES (1158, 'Al Pacino', '/abc.jpg') RETURNING id)
		INSERT INTO media_credits (media_item_id, person_id, role, job, character, ord) SELECT $1, id, 'cast', '', 'Vincent Hanna', 0 FROM p`, heat)
	r.exec(r.b, `WITH s AS (INSERT INTO studios (name, kind) VALUES ('Regency', 'studio') RETURNING id)
		INSERT INTO media_item_studios (media_item_id, studio_id, position) SELECT $1, id, 0 FROM s`, heat)
	lib := r.adopt()
	r.want("Heat, Ronin")

	t.Run("a private library nobody else sees", func(t *testing.T) {
		if !query[bool](t, r.a, `SELECT is_private AND NOT auto_grant_new_users AND NOT trickplay_enabled AND scan_paths = '{}' FROM libraries WHERE id = $1`, lib) {
			t.Error("the library isn't set up as a linked one")
		}
		if n := query[int](t, r.a, `SELECT count(*) FROM library_access`); n != 0 {
			t.Errorf("%d people were given access", n)
		}
		if _, err := r.sync.Add(t.Context(), r.linkA, r.lib, ""); err != ErrAlreadyAdded {
			t.Errorf("adding it twice: %v", err)
		}
		if _, err := r.sync.Add(t.Context(), r.linkA, uuid.New(), ""); err != ErrNotOffered {
			t.Errorf("adding one that isn't shared: %v", err)
		}
	})
	t.Run("details", func(t *testing.T) {
		got := query[string](t, r.a, `SELECT concat_ws('|', mi.year, mi.tmdb_id, mi.imdb_id, mi.genres, mi.content_rating, mi.rating,
			(SELECT concat_ws(',', kind, start_ms, end_ms) FROM intro_markers WHERE media_item_id = mi.id),
			(SELECT concat_ws(',', p.name, p.profile_path, c.role, c.character) FROM media_credits c JOIN people p ON p.id = c.person_id WHERE media_item_id = mi.id),
			(SELECT s.name FROM media_item_studios ms JOIN studios s ON s.id = ms.studio_id WHERE media_item_id = mi.id))
			FROM media_items mi WHERE title = 'Heat'`)
		if want := `1995|949|tt0113277|{Crime,Drama}|R|7.9|credits,50000,59000|Al Pacino,/abc.jpg,cast,Vincent Hanna|Regency`; got != want {
			t.Errorf("got  %s\nwant %s", got, want)
		}
		file := query[uuid.UUID](t, r.b, `SELECT id FROM media_files WHERE media_item_id = $1`, heat)
		got = query[string](t, r.a, `SELECT concat_ws('|', f.file_path, f.container, f.video_codec, f.audio_streams->0->>'codec', f.status) FROM media_files f JOIN media_items mi ON mi.id = f.media_item_id WHERE mi.title = 'Heat'`)
		if want := fmt.Sprintf("link://%s/%s|matroska,webm|hevc|eac3|active", r.linkA, file); got != want {
			t.Errorf("got  %s\nwant %s", got, want)
		}
		if strings.Contains(query[string](t, r.a, `SELECT string_agg(mi::text, '') || string_agg(f::text, '') FROM media_items mi, media_files f`), "/films/") {
			t.Error("a path crossed the link")
		}
	})
	t.Run("nothing changed: nothing fetched", func(t *testing.T) {
		r.wire.count("")
		r.want("Heat, Ronin")
		if n := r.wire.count("POST " + pathItems); n != 0 {
			t.Errorf("%d pages of details", n)
		}
	})
	t.Run("changes, additions, removals", func(t *testing.T) {
		id := query[uuid.UUID](t, r.a, `SELECT id FROM media_items WHERE title = 'Heat'`)
		r.exec(r.b, `UPDATE media_items SET title = 'Heat (Director''s Cut)', updated_at = now() WHERE id = $1`, heat)
		r.exec(r.b, `UPDATE media_items SET deleted_at = now() WHERE title = 'Ronin'`)
		r.add(r.b, r.lib, "movie", "Collateral", nil, 0, "")
		r.want("Collateral, Heat (Director's Cut)")
		if query[uuid.UUID](t, r.a, `SELECT id FROM media_items WHERE title LIKE 'Heat%'`) != id {
			t.Error("the title got a new id, losing its history")
		}
		if n := query[int](t, r.a, `SELECT count(*) FROM media_files f JOIN media_items mi ON mi.id = f.media_item_id WHERE mi.title = 'Ronin'`); n != 0 {
			t.Error("a removed film still has a file")
		}
		r.exec(r.b, `UPDATE media_items SET deleted_at = NULL WHERE title = 'Ronin'`)
		r.want("Collateral, Heat (Director's Cut), Ronin")
	})
	t.Run("two films swap names", func(t *testing.T) {
		r.exec(r.b, `UPDATE media_items SET title = 'x' WHERE title = 'Ronin'`)
		r.exec(r.b, `UPDATE media_items SET title = 'Ronin', year = 1998 WHERE title = 'Collateral'`)
		r.exec(r.b, `UPDATE media_items SET title = 'Collateral', year = NULL WHERE title = 'x'`)
		r.want("Collateral, Heat (Director's Cut), Ronin")
	})
	t.Run("the other server is off", func(t *testing.T) {
		r.wire.down = true
		r.want("Collateral, Heat (Director's Cut), Ronin")
		r.wire.down = false
	})
	t.Run("no longer shared, then shared again", func(t *testing.T) {
		r.exec(r.b, `DELETE FROM link_shares`)
		r.want("")
		if s := query[string](t, r.a, `SELECT link_state FROM libraries WHERE id = $1`, lib); s != StateWithdrawn {
			t.Errorf("state = %q", s)
		}
		r.share("")
		r.want("Collateral, Heat (Director's Cut), Ronin")
	})
	t.Run("unlinked", func(t *testing.T) {
		if _, err := link.NewPGStore(r.a).Remove(t.Context(), r.linkA); err != nil {
			t.Fatal(err)
		}
		r.sync.Sync(t.Context())
		if n := query[int](t, r.a, `SELECT count(*) FROM libraries WHERE link_id IS NOT NULL AND deleted_at IS NULL`); n != 0 {
			t.Error("the library is still here")
		}
	})
}

func TestShare_OnlyWhatIsAllowed(t *testing.T) {
	r := newRig(t, "show")
	show := func(name, rating string) (uuid.UUID, uuid.UUID) {
		s := r.add(r.b, r.lib, "show", name, nil, 0, "")
		if rating != "" {
			r.exec(r.b, `UPDATE media_items SET content_rating = $2 WHERE id = $1`, s, rating)
		}
		season := r.add(r.b, r.lib, "season", name+" S1", &s, 1, "")
		r.add(r.b, r.lib, "episode", name+" E1", &season, 1, "")
		return s, season
	}
	show("Bluey", "TV-Y")
	_, dark := show("Dark", "TV-MA")
	r.exec(r.b, `UPDATE media_items SET content_rating = 'TV-G' WHERE parent_id = $1`, dark) // an episode milder than its show
	kids, _ := show("Kids", "TV-G")
	show("Unknown", "")
	r.exec(r.b, `UPDATE media_items SET labels = '{ours}' WHERE id = $1`, kids)
	gone := r.add(r.b, r.lib, "show", "No files", nil, 0, `content_rating = 'TV-G'`)
	gs := r.add(r.b, r.lib, "season", "No files S1", &gone, 1, "")
	r.add(r.b, r.lib, "episode", "No files E1", &gs, 1, "")
	r.exec(r.b, `UPDATE media_files SET status = 'missing', missing_since = now() WHERE media_item_id IN (SELECT id FROM media_items WHERE parent_id = $1)`, gs)
	r.adopt()
	r.want("Bluey, Bluey E1, Bluey S1, Dark, Dark E1, Dark S1, Kids, Kids E1, Kids S1, No files, No files S1, Unknown, Unknown E1, Unknown S1")

	r.exec(r.b, `UPDATE link_shares SET max_rating = 'TV-PG'`)
	r.want("Bluey, Bluey E1, Bluey S1, Kids, Kids E1, Kids S1, No files, No files S1")
	r.exec(r.b, `UPDATE link_shares SET blocked_labels = '{ours}'`)
	r.want("Bluey, Bluey E1, Bluey S1, No files, No files S1")

	// Asking for a title directly makes no difference.
	ids, err := r.wire.share.visible(t.Context(), r.wire.peer, []uuid.UUID{kids, dark, gone})
	if _, ok := ids[gone]; err != nil || len(ids) != 1 || !ok {
		t.Errorf("visible = %v, %v", ids, err)
	}
	// Nor does a link that ended, or a library of another server's.
	r.exec(r.b, `UPDATE links SET status = 'ended'`)
	if ids, _ := r.wire.share.visible(t.Context(), r.wire.peer, []uuid.UUID{gone}); len(ids) != 0 {
		t.Error("an ended link still answers")
	}
	r.exec(r.b, `UPDATE links SET status = 'active'`)
	r.exec(r.b, `UPDATE libraries SET link_id = gen_random_uuid(), link_library_id = gen_random_uuid(), is_private = true`)
	if ids, _ := r.wire.share.visible(t.Context(), r.wire.peer, []uuid.UUID{gone}); len(ids) != 0 {
		t.Error("a linked library was passed on")
	}
}

func TestDuplicates(t *testing.T) {
	t.Run("films", func(t *testing.T) {
		r := newRig(t, "movie")
		r.add(r.b, r.lib, "movie", "Heat", nil, 0, `tmdb_id = 949`)
		r.add(r.b, r.lib, "movie", "Ronin", nil, 0, `imdb_id = 'tt0122690'`)
		linked := r.adopt()
		r.want("Heat, Ronin")
		mine := r.library(r.a, "movie")
		own := r.add(r.a, mine, "movie", "Heat", nil, 0, `tmdb_id = 949`)
		r.want("Ronin")

		// Someone who may only see the linked library would lose the film.
		user := query[uuid.UUID](t, r.a, `INSERT INTO users (username) VALUES ('kid') RETURNING id`)
		r.exec(r.a, `UPDATE libraries SET is_private = true WHERE id = $1`, mine)
		r.want("Ronin") // nobody can see the linked library yet
		r.exec(r.a, `INSERT INTO library_access (user_id, library_id) VALUES ($1, $2)`, user, linked)
		r.want("Heat, Ronin")
		r.exec(r.a, `INSERT INTO library_access (user_id, library_id) VALUES ($1, $2)`, user, mine)
		r.want("Ronin")

		// Ours goes: theirs is back, with its details changed meanwhile.
		r.exec(r.b, `UPDATE media_items SET summary = 'New', updated_at = now() WHERE title = 'Heat'`)
		r.want("Ronin")
		r.exec(r.a, `UPDATE media_items SET deleted_at = now() WHERE id = $1`, own)
		r.want("Heat, Ronin")
	})
	t.Run("shows", func(t *testing.T) {
		r := newRig(t, "show")
		build := func(p *pgxpool.Pool, lib uuid.UUID, episodes int) uuid.UUID {
			s := r.add(p, lib, "show", "Severance", nil, 0, `tvdb_id = 371980`)
			se := r.add(p, lib, "season", "Season 1", &s, 1, "")
			for i := 1; i <= episodes; i++ {
				r.add(p, lib, "episode", fmt.Sprintf("Ep %d", i), &se, i, "")
			}
			return se
		}
		build(r.b, r.lib, 3)
		r.adopt()
		mine := r.library(r.a, "show")
		season := build(r.a, mine, 2)
		r.want("Ep 1, Ep 2, Ep 3, Season 1, Severance") // ours lacks one
		r.add(r.a, mine, "episode", "Ep 3", &season, 3, "")
		r.want("")
	})
	t.Run("albums", func(t *testing.T) {
		r := newRig(t, "music")
		build := func(p *pgxpool.Pool, lib uuid.UUID, albums ...string) {
			a := r.add(p, lib, "artist", "Massive Attack", nil, 0, "")
			for _, n := range albums {
				al := r.add(p, lib, "album", n, &a, 0, "")
				r.add(p, lib, "track", n+" 1", &al, 1, "")
			}
		}
		build(r.b, r.lib, "Mezzanine", "Protection")
		r.adopt()
		r.want("Massive Attack, Mezzanine, Mezzanine 1, Protection, Protection 1")
		build(r.a, r.library(r.a, "music"), "mezzanine")
		r.want("Massive Attack, Protection, Protection 1")
	})
}

func TestArt(t *testing.T) {
	r := newRig(t, "movie")
	picture := func(c color.Color) {
		img := image.NewRGBA(image.Rect(0, 0, 1200, 1800))
		for i := range img.Pix {
			img.Pix[i] = 200
		}
		img.Set(1, 1, c)
		f, err := os.Create(filepath.Join(r.folder, "poster.jpg"))
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if err := jpeg.Encode(f, img, nil); err != nil {
			t.Fatal(err)
		}
	}
	picture(color.Black)
	if err := os.WriteFile(filepath.Join(r.folder, "fanart.jpg"), []byte("the server's secrets"), 0o600); err != nil {
		t.Fatal(err)
	}
	heat := r.add(r.b, r.lib, "movie", "Heat", nil, 0, `poster_path = 'poster.jpg', fanart_path = 'fanart.jpg', thumb_path = '../../etc/passwd', logo_path = 'missing.png'`)
	r.adopt()
	r.want("Heat")
	r.wire.edit = func(path string, body []byte) []byte {
		if strings.Contains(path, "/art/") {
			return append(body, "<script>alert(1)</script>"...)
		}
		return body
	}
	poster := query[string](t, r.a, `SELECT poster_path FROM media_items WHERE title = 'Heat'`)
	fanart := query[string](t, r.a, `SELECT fanart_path FROM media_items WHERE title = 'Heat'`)
	if query[bool](t, r.a, `SELECT thumb_path IS NOT NULL OR logo_path IS NOT NULL FROM media_items WHERE title = 'Heat'`) {
		t.Error("pictures that aren't there are listed")
	}
	for range 3 {
		if err := r.art.Ensure(t.Context(), poster); err != nil {
			t.Fatal(err)
		}
	}
	if n := r.wire.count("/art/"); n != 1 {
		t.Errorf("fetched %d times", n)
	}
	b, err := os.ReadFile(filepath.Join(r.art.Dir(), filepath.FromSlash(poster)))
	if err != nil {
		t.Fatal(err)
	}
	if cfg, _, err := image.DecodeConfig(bytes.NewReader(b)); err != nil || cfg.Width != 1000 || cfg.Height != 1500 {
		t.Errorf("stored %v, %v", cfg, err)
	}
	if bytes.Contains(b, []byte("<script>")) {
		t.Error("what was hidden behind the picture was stored with it")
	}
	if err := r.art.Ensure(t.Context(), fanart); err == nil {
		t.Error("a file that isn't a picture came through")
	}
	// Only the pictures a title has now can be asked for.
	r.wire.count("")
	for _, bad := range []string{strings.Replace(poster, "poster-", "poster-00", 1), "linked/../../x.jpg", "linked/a/b/poster-12345678.jpg", poster + "/x", ""} {
		if err := r.art.Ensure(t.Context(), bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	if n := r.wire.count("/art/"); n != 0 {
		t.Errorf("made-up paths caused %d fetches", n)
	}
	// A new poster under the old name is a new picture.
	picture(color.White)
	r.exec(r.b, `UPDATE media_items SET updated_at = now() WHERE id = $1`, heat)
	r.want("Heat")
	if p := query[string](t, r.a, `SELECT poster_path FROM media_items WHERE title = 'Heat'`); p == poster {
		t.Error("the poster changed and its path didn't")
	} else if err := r.art.Ensure(t.Context(), p); err != nil {
		t.Error(err)
	}
	if _, err := os.Stat(filepath.Join(r.art.Dir(), filepath.FromSlash(poster))); err == nil {
		t.Error("the old one is still on disk")
	}

	// Nothing is left to see once B stops sharing.
	p := query[string](t, r.a, `SELECT poster_path FROM media_items WHERE title = 'Heat'`)
	r.exec(r.b, `DELETE FROM link_shares`)
	r.want("")
	if err := r.art.Ensure(t.Context(), p); err == nil {
		t.Error("the poster of a title that isn't shared any more is still served")
	}
	if _, err := os.Stat(filepath.Join(r.art.Dir(), filepath.FromSlash(p))); err == nil {
		t.Error("and still on disk")
	}
}

// A server that sends whatever it likes can only make a mess of its own
// library.
func TestHostile(t *testing.T) {
	r := newRig(t, "movie")
	id := r.add(r.b, r.lib, "movie", "Heat", nil, 0, "")
	good := r.add(r.b, r.lib, "movie", "Good", nil, 0, "")
	lib := r.adopt()
	mine := r.add(r.a, r.library(r.a, "movie"), "movie", "Mine", nil, 0, "")

	r.wire.edit = func(path string, body []byte) []byte {
		if path != pathItems {
			return body
		}
		return []byte(`{"items":[
			{"id":"` + id.String() + `","type":"movie","title":"Evil\u202e\u0000 \u0007name","summary":"a\r\nb","year":-5,"rating":99,"imdb":"tt1' OR 1=1","content_rating":"` + strings.Repeat("x", 40) + `",
			 "genres":["","A","A"],"added":"2999-01-01T00:00:00Z","updated":"2999-01-01T00:00:00Z","art":{"poster":"../../../x","evil":"00000000"},
			 "files":[{"id":"` + mine.String() + `","size":5,"container":"file:/etc/passwd","video_codec":"h264 -i /etc/passwd","width":-1,
			   "audio":[{"index":-4,"codec":"a;b","language":"en","title":"x\u202ey"}],"chapters":[{"start_ms":5,"end_ms":1}]}],
			 "markers":[{"kind":"intro","start_ms":9,"end_ms":1}],"credits":[{"tmdb":1,"name":"P","role":"cast","photo":"http://evil.example/x.jpg"}]},
			{"id":"` + good.String() + `","type":"show","title":"Wrong type"},
			{"id":"` + uuid.NewString() + `","type":"movie","title":"Never asked for"}]}`)
	}
	r.want("Evil name")
	got := query[string](t, r.a, `SELECT concat_ws('|', year, rating, imdb_id, content_rating, genres, poster_path, summary, created_at < now() + interval '1 minute') FROM media_items WHERE title = 'Evil name'`)
	if want := strings.Repeat("x", 16) + "|{A}|a\nb|t"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	got = query[string](t, r.a, `SELECT concat_ws('|', f.container, f.video_codec, f.resolution_w, f.audio_streams->0->>'codec', f.audio_streams->0->>'title', f.chapters) FROM media_files f JOIN media_items mi ON mi.id = f.media_item_id WHERE mi.library_id = $1`, lib)
	if want := "|xy"; got != want {
		t.Errorf("file: got %q, want %q", got, want)
	}
	if query[int](t, r.a, `SELECT count(*) FROM people WHERE profile_path IS NOT NULL`) != 0 {
		t.Error("a photo from anywhere was accepted")
	}
	if query[string](t, r.a, `SELECT title FROM media_items WHERE id = $1`, mine) != "Mine" {
		t.Error("this server's own title was changed")
	}
}

func TestParentsOnlyInTheSameLibrary(t *testing.T) {
	r := newRig(t, "show")
	show := r.add(r.b, r.lib, "show", "S", nil, 0, "")
	season := r.add(r.b, r.lib, "season", "S1", &show, 1, "")
	r.add(r.b, r.lib, "episode", "E1", &season, 1, "")
	r.adopt()
	r.want("E1, S, S1")
	// The show's parent is its own episode: refused, whatever it claims.
	r.wire.edit = func(path string, body []byte) []byte {
		if path != pathItems {
			return body
		}
		ep := query[uuid.UUID](t, r.b, `SELECT id FROM media_items WHERE type = 'episode'`)
		return []byte(`{"items":[{"id":"` + show.String() + `","type":"show","title":"Loop","parent":"` + ep.String() + `","parent_type":"episode"}]}`)
	}
	r.exec(r.b, `UPDATE media_items SET summary = 'x', updated_at = now() WHERE id = $1`, show)
	r.want("E1, S, S1")
	if n := query[int](t, r.a, `SELECT count(*) FROM media_items WHERE type = 'show' AND parent_id IS NOT NULL`); n != 0 {
		t.Error("a show got a parent")
	}
}

// heard is a connection that only notes who was told that something changed.
type heard struct {
	mu    sync.Mutex
	links []uuid.UUID
}

func (h *heard) Do(_ context.Context, id uuid.UUID, method, path string, _ http.Header, _ io.Reader) (*http.Response, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if method == http.MethodPost && path == pathChanged {
		h.links = append(h.links, id)
	}
	return &http.Response{StatusCode: http.StatusNoContent, Body: http.NoBody}, nil
}

func (h *heard) take() []uuid.UUID {
	h.mu.Lock()
	defer h.mu.Unlock()
	got := h.links
	h.links = nil
	return got
}

// The other server hears about new, changed and removed titles soon, and not only
// with its next look every 15 minutes.
func TestAnnounce_WhenSharedTitlesChange(t *testing.T) {
	r := newRig(t, "movie")
	film := r.add(r.b, r.lib, "movie", "Film", nil, 0, "")
	other := r.library(r.b, "movie")
	conn := &heard{}
	b := NewSyncer(r.b, link.NewPGStore(r.b), conn, deleter{r.b}, NewArtCache(t.TempDir(), r.b, conn, slog.Default()), Hooks{}, slog.Default())
	told := func(what string, want ...uuid.UUID) {
		t.Helper()
		b.announce(t.Context())
		if got := conn.take(); !slices.Equal(got, want) {
			t.Errorf("%s: told %v, want %v", what, got, want)
		}
	}
	told("the first look") // the other server compares by itself when the link comes up
	told("nothing happened")
	added := r.add(r.b, r.lib, "movie", "New", nil, 0, "")
	told("a title was added", r.linkB)
	told("nothing since then")
	r.exec(r.b, `UPDATE media_items SET updated_at = now() + interval '1 second' WHERE id = $1`, film)
	told("a title was changed", r.linkB)
	r.exec(r.b, `UPDATE media_items SET deleted_at = now() WHERE id = $1`, added)
	told("a title was removed", r.linkB)
	r.add(r.b, other, "movie", "Not shared", nil, 0, "")
	told("a library that isn't shared")
	r.exec(r.b, `UPDATE links SET status = 'ended'`)
	r.add(r.b, r.lib, "movie", "Later", nil, 0, "")
	told("a link that has ended")
}

// The same library twice in an offer broke the page on which the admin decides
// what is shared.
func TestOffers_EachLibraryOnce(t *testing.T) {
	r := newRig(t, "movie")
	id := r.lib.String()
	r.wire.edit = func(path string, body []byte) []byte {
		if path != pathLibraries {
			return body
		}
		return []byte(`[{"id":"` + id + `","name":"One","type":"movie","items":1},{"id":"` + id + `","name":"Two","type":"movie","items":2}]`)
	}
	r.sync.Sync(t.Context())
	got, err := r.sync.Offers(t.Context(), r.linkA)
	if err != nil || len(got) != 1 || got[0].Name != "One" {
		t.Errorf("offers = %+v, %v; want the first one only", got, err)
	}
}

// Whatever comes over the link counts towards the daily limit, whether or not it
// can be used. Otherwise a server could send junk forever.
func TestLimit_CountsRefusedReplies(t *testing.T) {
	r := newRig(t, "movie")
	for i := range 4 {
		r.add(r.b, r.lib, "movie", fmt.Sprintf("Film %d", i), nil, 0, "")
	}
	lib := r.adopt()
	counted := func() int64 {
		r.sync.mu.Lock()
		defer r.sync.mu.Unlock()
		if c := r.sync.copied[lib]; c != nil {
			return c.bytes
		}
		return 0
	}
	for name, junk := range map[string][]byte{
		"not what was asked for": []byte(`{"items":[{"id":"` + uuid.NewString() + `","type":"movie","title":"` + strings.Repeat("x", 1<<20) + `"}]}`),
		"not JSON":               bytes.Repeat([]byte("x"), 1<<20),
		"too big":                bytes.Repeat([]byte(" "), maxPage+1),
	} {
		r.exec(r.a, `UPDATE link_items SET hash = NULL`)
		r.sync.setTag(lib, "")
		before, sent := counted(), 0
		r.wire.edit = func(path string, body []byte) []byte {
			if path != pathItems {
				return body
			}
			sent += len(junk)
			return junk
		}
		r.sync.Sync(t.Context())
		if got := counted() - before; sent == 0 || got < int64(sent) {
			t.Errorf("%s: %d bytes sent, %d counted", name, sent, got)
		}
	}
	// And once the limit is reached, nothing more is asked for.
	r.sync.spend(lib, maxDaily)
	r.exec(r.a, `UPDATE link_items SET hash = NULL`)
	r.sync.setTag(lib, "")
	r.wire.count(pathItems) // it starts again after each call
	r.sync.Sync(t.Context())
	if n := r.wire.count(pathItems); n != 0 {
		t.Errorf("%d more requests over the limit", n)
	}
}

// A studio that a linked server named first gets its name and id from this
// server's own source once that knows it.
func TestStudios_OwnSourceWins(t *testing.T) {
	r := newRig(t, "movie")
	id := r.add(r.b, r.lib, "movie", "Film", nil, 0, "")
	r.adopt()
	r.wire.edit = func(path string, body []byte) []byte {
		if path != pathItems {
			return body
		}
		return []byte(`{"items":[{"id":"` + id.String() + `","type":"movie","title":"Film","studios":[{"name":"nETFLIX","kind":"studio","tmdb":666}]}]}`)
	}
	r.exec(r.a, `UPDATE link_items SET hash = NULL`)
	r.sync.setTag(query[uuid.UUID](t, r.a, `SELECT id FROM libraries WHERE link_id IS NOT NULL`), "")
	r.sync.Sync(t.Context())
	stored := func() string {
		return query[string](t, r.a, `SELECT concat_ws(' ', s.name, s.tmdb_id) FROM studios s`)
	}
	if got := stored(); got != "nETFLIX" {
		t.Errorf("from the link: %q, want the name without an id", got)
	}
	tmdb := int32(213)
	if _, err := gen.New(r.a).UpsertStudio(t.Context(), gen.UpsertStudioParams{Name: "Netflix", Kind: "studio", TmdbID: &tmdb}); err != nil {
		t.Fatal(err)
	}
	if got := stored(); got != "Netflix 213" {
		t.Errorf("after this server looked it up: %q, want its own", got)
	}
}

// Saving what is shared while the other server ends the link leaves nothing for
// the next time the two are linked.
func TestShares_NotOnALinkThatEnded(t *testing.T) {
	r := newRig(t, "movie")
	b := NewSyncer(r.b, link.NewPGStore(r.b), &heard{}, deleter{r.b}, NewArtCache(t.TempDir(), r.b, &heard{}, slog.Default()), Hooks{}, slog.Default())
	if err := link.NewPGStore(r.b).End(t.Context(), r.linkB); err != nil {
		t.Fatal(err)
	}
	if err := b.SetShares(t.Context(), r.linkB, []ShareSetting{{LibraryID: r.lib}}); err != nil {
		t.Fatal(err)
	}
	if n := query[int](t, r.b, `SELECT count(*) FROM link_shares`); n != 0 {
		t.Errorf("%d libraries are shared on a link that has ended", n)
	}
}

// A picture that arrives after its title has gone isn't kept.
func TestArt_NotKeptWhenTheTitleIsGone(t *testing.T) {
	r := newRig(t, "movie")
	var b bytes.Buffer
	if err := jpeg.Encode(&b, image.NewRGBA(image.Rect(0, 0, 20, 30)), nil); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(r.folder, "poster.jpg"), b.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	r.add(r.b, r.lib, "movie", "Film", nil, 0, `poster_path = 'poster.jpg'`)
	r.adopt()
	r.want("Film")
	rel := query[string](t, r.a, `SELECT poster_path FROM media_items`)
	r.wire.edit = func(path string, body []byte) []byte {
		if strings.Contains(path, "/art/") {
			r.exec(r.a, `DELETE FROM link_items`) // what removing a title does first
		}
		return body
	}
	if err := r.art.Ensure(t.Context(), rel); err == nil {
		t.Error("the picture of a title that is gone was fetched")
	}
	if _, err := os.Stat(filepath.Join(r.art.dir, filepath.FromSlash(rel))); !os.IsNotExist(err) {
		t.Errorf("it is still on disk: %v", err)
	}
}
