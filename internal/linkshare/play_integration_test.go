//go:build integration

package linkshare

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/link"
	"github.com/onscreen/onscreen/internal/mediastore"
)

// cinema is an outpost, or another admin's server, that plays from the other one.
type cinema struct {
	*box
	p     *Player
	store *mediastore.Provider
	loose *loose

	mu      sync.Mutex
	playing map[string]bool // what the main server shows as playing
	stopped map[uuid.UUID]bool
}

// loose is a connection that breaks.
type loose struct {
	Conn
	mu     sync.Mutex
	after  int  // bytes after which it breaks; 0: it doesn't
	silent bool // it says nothing then, until somebody looks
	down   bool
	looked int
	hung   []chan struct{}
}

func (l *loose) Do(ctx context.Context, id uuid.UUID, method, path string, h http.Header, body io.Reader) (*http.Response, error) {
	l.mu.Lock()
	down, after, silent := l.down, l.after, l.silent
	l.mu.Unlock()
	if down {
		return nil, link.ErrNotConnected
	}
	res, err := l.Conn.Do(ctx, id, method, path, h, body)
	if err != nil || after == 0 || method == http.MethodHead {
		return res, err
	}
	hung := make(chan struct{})
	l.mu.Lock()
	l.hung = append(l.hung, hung)
	l.mu.Unlock()
	res.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(io.LimitReader(res.Body, int64(after)), readerFunc(func([]byte) (int, error) {
		if silent {
			select {
			case <-hung:
			case <-ctx.Done():
			}
		}
		return 0, errors.New("the connection broke")
	})), res.Body}
	return res, nil
}

func (l *loose) Check(context.Context, uuid.UUID) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.looked++
	l.silent = false
	for _, h := range l.hung {
		close(h)
	}
	l.hung = nil
}

func newCinema(t *testing.T, kind string) *cinema {
	t.Helper()
	c := &cinema{box: newBox(t, "movie", 100*mb), playing: map[string]bool{}, stopped: map[uuid.UUID]bool{}}
	if kind != link.KindOutpost { // another admin's server
		c.exec(c.rig.b, `UPDATE links SET kind = 'server'`)
		c.exec(c.rig.a, `UPDATE links SET kind = 'server'`)
		c.wire.peer.Kind = kind
		c.share("")
	}
	c.wire.share.WithWatching(Watching{
		Playing: func(_ link.Peer, viewer, item, _ uuid.UUID, _ string) {
			c.mu.Lock()
			defer c.mu.Unlock()
			c.playing[viewer.String()+" "+item.String()] = true
		},
		Stopped: func(_ context.Context, _ link.Peer, viewer, _ uuid.UUID) bool {
			c.mu.Lock()
			defer c.mu.Unlock()
			return c.stopped[viewer]
		},
	})
	c.loose = &loose{Conn: c.sync.conn}
	var secret []byte
	if kind != link.KindOutpost {
		secret = []byte("a secret of this server")
	}
	c.p = NewPlayer(c.loose, nil, secret, c.sync.log)
	serve, err := c.p.Listen(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	go serve()
	c.store = mediastore.NewProvider(nil).WithRemote(c.p)
	return c
}

// key is a film's path on the side that plays it.
func (c *cinema) key(film uuid.UUID) string {
	c.t.Helper()
	return "link://" + c.linkA.String() + "/" + query[uuid.UUID](c.t, c.rig.b, `SELECT id FROM media_files WHERE media_item_id = $1`, film).String()
}

func (c *cinema) original(film uuid.UUID) []byte {
	c.t.Helper()
	b, err := os.ReadFile(query[string](c.t, c.rig.b, `SELECT file_path FROM media_files WHERE media_item_id = $1`, film))
	if err != nil {
		c.t.Fatal(err)
	}
	return b
}

func (c *cinema) as(who string) context.Context { return WithViewer(c.t.Context(), c.people[who]) }

// Somebody plays a film that is on the other server: every byte is the same, wherever they
// seek, and whatever happens to the connection.
func TestPlay_OverABrokenLink(t *testing.T) {
	t.Parallel()
	c := newCinema(t, link.KindOutpost)
	film := c.film("Alien", 3*mb, "")
	want := c.original(film)
	for name, set := range map[string]func(){
		"a good connection":            func() { c.loose.after = 0 },
		"one that breaks all the time": func() { c.loose.after = 300_000 },
		"one that dies in silence":     func() { c.loose.after, c.loose.silent = 2*mb, true },
	} {
		c.loose.mu.Lock()
		set()
		c.loose.looked = 0
		c.loose.mu.Unlock()
		f, err := c.store.Open(c.as("anna"), c.key(film))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		start := time.Now()
		got, err := io.ReadAll(f)
		if err != nil || !bytes.Equal(got, want) {
			t.Errorf("%s: %d bytes of %d, %v", name, len(got), len(want), err)
		}
		if took := time.Since(start); took > silence+4*time.Second {
			t.Errorf("%s: it took %s", name, took)
		}
		for range 30 {
			at := rand.IntN(len(want)) //nolint:gosec // a test
			if _, err := f.Seek(int64(at), io.SeekStart); err != nil {
				t.Fatal(err)
			}
			b := make([]byte, min(50_000, len(want)-at))
			if _, err := io.ReadFull(f, b); err != nil || !bytes.Equal(b, want[at:at+len(b)]) {
				t.Errorf("%s: from %d: %v", name, at, err)
			}
		}
		_ = f.Close()
	}

	// Gone for a while, in the middle of it.
	c.loose.after = 1 * mb
	f, err := c.store.Open(c.as("anna"), c.key(film))
	if err != nil {
		t.Fatal(err)
	}
	time.AfterFunc(1500*time.Millisecond, func() {
		c.loose.mu.Lock()
		defer c.loose.mu.Unlock()
		c.loose.down, c.loose.after = false, 0
	})
	head := make([]byte, mb)
	if _, err := io.ReadFull(f, head); err != nil {
		t.Fatal(err)
	}
	c.loose.mu.Lock()
	c.loose.down = true
	c.loose.mu.Unlock()
	rest, err := io.ReadAll(f)
	if err != nil || !bytes.Equal(append(head, rest...), want) {
		t.Errorf("after a second and a half without the other server: %d bytes, %v", len(head)+len(rest), err)
	}
	if !c.p.Busy() {
		t.Error("nobody notices that something is playing")
	}

	// Replaced while somebody watches it: nothing of the new one is mixed in.
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	c.file(film, 3*mb+1)
	if b, err := io.ReadAll(f); err == nil || !bytes.HasPrefix(want, b) {
		t.Errorf("another film: %d bytes, %v", len(b), err)
	}
}

// Everybody of a household gets what they may see, as of now. Another admin's server gets
// what is shared with it, so many at a time.
func TestPlay_OnlyWhatTheyMay(t *testing.T) {
	t.Parallel()
	c := newCinema(t, link.KindOutpost)
	film := c.film("Alien", mb, "content_rating = 'R'")
	try := func(who string, film uuid.UUID) error {
		f, err := c.store.Open(c.as(who), c.key(film))
		if err != nil {
			return err
		}
		defer f.Close()
		_, err = f.Read(make([]byte, 10))
		return err
	}
	if err := try("anna", film); err != nil {
		t.Errorf("anna: %v", err)
	}
	for _, who := range []string{"kid", "stranger"} {
		if err := try(who, film); !errors.Is(err, mediastore.ErrNotFound) {
			t.Errorf("%s gets a film that they may not see: %v", who, err)
		}
	}
	if f, err := c.store.Open(c.t.Context(), c.key(film)); err == nil {
		_ = f.Close()
		t.Error("nobody in particular gets a film")
	}
	c.mu.Lock()
	if !c.playing[c.people["anna"].String()+" "+film.String()] || len(c.playing) != 1 {
		t.Errorf("shown as playing: %v", c.playing)
	}
	// Its admin stops it.
	c.stopped[c.people["anna"]] = true
	c.mu.Unlock()
	var refused *mediastore.RefusedError
	if err := try("anna", film); !errors.As(err, &refused) || refused.Reason != mediastore.RefusedStopped {
		t.Errorf("stopped: %v", err)
	}
	// The player is told why, also when the film was open a moment ago.
	for _, span := range []string{"", "bytes=0-", "bytes=500-600"} {
		r := httptest.NewRequest(http.MethodGet, "/", nil).WithContext(c.as("anna"))
		if span != "" {
			r.Header.Set("Range", span)
		}
		rec := httptest.NewRecorder()
		if err := mediastore.Serve(rec, r, c.store, c.key(film), "film.mkv", 0); !errors.As(err, &refused) || rec.Body.Len() > 0 {
			t.Errorf("stopped, %q: %v, %d bytes", span, err, rec.Body.Len())
		}
	}
	c.mu.Lock()
	clear(c.stopped)
	c.mu.Unlock()
	want := c.original(film)
	for span, part := range map[string][]byte{"": want, "bytes=0-99": want[:100], "bytes=500-600": want[500:601], "bytes=-7": want[len(want)-7:]} {
		r := httptest.NewRequest(http.MethodGet, "/", nil).WithContext(c.as("anna"))
		if span != "" {
			r.Header.Set("Range", span)
		}
		rec := httptest.NewRecorder()
		c.wire.count("")
		if err := mediastore.Serve(rec, r, c.store, c.key(film), "film.mkv", 0); err != nil || !bytes.Equal(rec.Body.Bytes(), part) {
			t.Errorf("%q: %v, %d bytes, want %d", span, err, rec.Body.Len(), len(part))
		}
		if n := c.wire.count(pathPlay); n > 1 {
			t.Errorf("%q takes %d requests", span, n)
		}
	}
	c.loose.down = true
	clear(c.p.facts)
	if err := try("anna", film); !errors.Is(err, mediastore.ErrOffline) {
		t.Errorf("without a connection: %v", err)
	}
	c.loose.down = false
	c.exec(c.rig.b, `DELETE FROM link_accounts WHERE user_id = $1`, c.people["anna"])
	clear(c.p.facts)
	clear(c.wire.share.readers(c.wire.peer).may) // 20 seconds later
	if err := try("anna", film); !errors.Is(err, mediastore.ErrNotFound) {
		t.Errorf("no longer of the household: %v", err)
	}
	for _, key := range []string{"link://x/y", "/etc/passwd", "link://" + uuid.NewString() + "/../" + uuid.NewString()} {
		if _, err := c.p.Open(c.as("anna"), key); !errors.Is(err, mediastore.ErrNotFound) {
			t.Errorf("%s: %v", key, err)
		}
	}
}

func TestPlay_LimitsOfAnotherAdmin(t *testing.T) {
	t.Parallel()
	c := newCinema(t, link.KindServer)
	films := []uuid.UUID{c.film("Alien", mb, ""), c.film("Brazil", mb, ""), c.film("Clue", mb, "")}
	watch := func(viewer uuid.UUID, film uuid.UUID) error {
		f, err := c.store.Open(WithViewer(t.Context(), viewer), c.key(film))
		if err != nil {
			return err
		}
		defer f.Close()
		_, err = f.Read(make([]byte, 10))
		return err
	}
	one, two, three := uuid.New(), uuid.New(), uuid.New()
	for i, v := range []uuid.UUID{one, two} {
		if err := watch(v, films[i]); err != nil {
			t.Errorf("viewer %d: %v", i, err)
		}
	}
	var refused *mediastore.RefusedError
	if err := watch(three, films[2]); !errors.As(err, &refused) || refused.Reason != mediastore.RefusedStreams {
		t.Errorf("a third one: %v", err)
	}
	if err := watch(one, films[0]); err != nil {
		t.Errorf("the first one goes on: %v", err)
	}
	c.exec(c.rig.b, `UPDATE links SET max_streams = 3`)
	if err := watch(three, films[2]); err != nil {
		t.Errorf("when three may: %v", err)
	}
	c.mu.Lock()
	for who := range c.playing {
		for _, v := range []uuid.UUID{one, two, three} {
			if strings.Contains(who, v.String()) {
				t.Error("the other admin learns who is watching")
			}
		}
	}
	if len(c.playing) != 3 {
		t.Errorf("%d viewers are shown, want 3", len(c.playing))
	}
	c.mu.Unlock()
	// As fast as the admin says, and no faster.
	c.exec(c.rig.b, `UPDATE links SET max_kbps = 4000`)
	c.wire.share.readers(c.wire.peer).pace.at = time.Time{}
	f, err := c.store.Open(WithViewer(t.Context(), one), c.key(films[0]))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	start := time.Now()
	if n, err := io.Copy(io.Discard, f); err != nil || n != mb {
		t.Errorf("%d bytes, %v", n, err)
	}
	if took := time.Since(start); took < 1500*time.Millisecond || took > 5*time.Second {
		t.Errorf("1 MB at 4 Mbit/s took %s", took)
	}
}

// ffmpeg reads through an address that only this computer can reach, and never gets a
// playlist, whatever the other server sends.
func TestPlay_ForFFmpeg(t *testing.T) {
	t.Parallel()
	c := newCinema(t, link.KindOutpost)
	film := c.film("Alien", 2*mb, "")
	want := c.original(film)
	u, err := mediastore.Input(c.as("anna"), c.store, c.key(film))
	if err != nil || !strings.HasPrefix(u, "http://127.0.0.1:") || !c.p.IsAddress(u) {
		t.Fatalf("%q, %v", u, err)
	}
	get := func(u, span string) (int, []byte, http.Header) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, u, nil)
		if err != nil {
			t.Fatal(err)
		}
		if span != "" {
			req.Header.Set("Range", span)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return res.StatusCode, b, res.Header
	}
	for span, part := range map[string][]byte{"": want, "bytes=0-": want, "bytes=100-199": want[100:200], "bytes=2000000-": want[2000000:], "bytes=-50": want[len(want)-50:], "bytes=2097000-9999999": want[2097000:]} {
		code, b, h := get(u, span)
		if (code != 206 && span != "") || (code != 200 && span == "") || sha256.Sum256(b) != sha256.Sum256(part) || h.Get("Content-Length") != fmt.Sprint(len(part)) {
			t.Errorf("%q: %d, %d bytes, want %d, %v", span, code, len(b), len(part), h)
		}
	}
	for _, span := range []string{"bytes=9999999-", "bytes=5-2", "bytes=a-b", "bytes=0-1,5-9", "lines=1-2"} {
		if code, _, _ := get(u, span); code != http.StatusRequestedRangeNotSatisfiable {
			t.Errorf("%q: %d", span, code)
		}
	}
	if code, _, _ := get(strings.Replace(u, c.people["anna"].String(), c.people["stranger"].String(), 1), ""); code != http.StatusNotFound {
		t.Errorf("for somebody else: %d", code)
	}
	host, rest, _ := strings.Cut(strings.TrimPrefix(u, "http://"), "/")
	_, rest, _ = strings.Cut(rest, "/")
	if code, _, _ := get("http://"+host+"/"+strings.Repeat("0", 64)+"/"+rest, ""); code != http.StatusNotFound {
		t.Errorf("without the secret: %d", code)
	}

	// The other server sends a playlist, but only to whoever starts at the beginning.
	path := query[string](t, c.rig.b, `SELECT file_path FROM media_files WHERE media_item_id = $1`, film)
	for name, evil := range map[string]string{"HLS": "#EXTM3U\n#EXTINF:1,\nhttp://127.0.0.1/admin\n", "DASH": "<?xml version=\"1.0\"?>\n<MPD xmlns=\"urn:mpeg:dash:schema:mpd:2011\"></MPD>", "a list of files": "ffconcat version 1.0\nfile /etc/passwd\n"} {
		if err := os.WriteFile(path, []byte(evil), 0o600); err != nil {
			t.Fatal(err)
		}
		c.exec(c.rig.b, `UPDATE media_files SET file_size = $2 WHERE media_item_id = $1`, film, len(evil))
		clear(c.p.facts)
		if code, b, _ := get(u, "bytes=0-"); code != http.StatusForbidden || strings.Contains(string(b), "passwd") {
			t.Errorf("%s: %d %q", name, code, b)
		}
		f, err := c.store.Open(c.as("anna"), c.key(film))
		if err != nil {
			t.Fatal(err)
		}
		if b, err := io.ReadAll(f); !errors.Is(err, mediastore.ErrReferenceObject) || len(b) > 0 {
			t.Errorf("%s: %q, %v", name, b, err)
		}
	}
}

// Subtitles beside a film, their timing and the seek pictures come from the other server,
// when somebody opens the title.
func TestPlay_WhatBelongsToATitle(t *testing.T) {
	t.Parallel()
	c := newCinema(t, link.KindOutpost)
	film := c.film("Alien", mb, "")
	file := query[uuid.UUID](t, c.rig.b, `SELECT id FROM media_files WHERE media_item_id = $1`, film)
	dir := t.TempDir()
	sub := func(lang, text string) uuid.UUID {
		path := dir + "/" + lang + ".vtt"
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		return query[uuid.UUID](t, c.rig.b, `INSERT INTO external_subtitles (file_id, language, title, source, source_id, storage_path, offset_ms) VALUES ($1, $2, 'Signs', 'opensubtitles', $2, $3, 250) RETURNING id`, file, lang, path)
	}
	sub("en", "WEBVTT\n\nenglish")
	german := sub("de", "WEBVTT\n\ndeutsch")
	c.exec(c.rig.b, `INSERT INTO subtitle_stream_offsets (file_id, stream_index, offset_ms) VALUES ($1, 3, -500)`, file)
	c.exec(c.rig.b, `INSERT INTO trickplay_status (item_id, file_id, status, sprite_count, interval_sec, thumb_width, thumb_height, grid_cols, grid_rows, chapter_thumb_count) VALUES ($1, $2, 'done', 2, 10, 320, 180, 10, 10, 1)`, film, file)
	pictures := c.thumbs[0] + "/" + film.String()
	if err := os.MkdirAll(pictures, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"index.vtt", "sprite_001.jpg", "sprite_002.jpg", "chapter_000.jpg", "secret.txt"} {
		if err := os.WriteFile(pictures+"/"+name, []byte("picture "+name), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	c.wire.share.files.Text = func(_ context.Context, f uuid.UUID, stream int) ([]byte, error) {
		if f != file || stream != 2 {
			return nil, mediastore.ErrNotFound
		}
		return []byte("WEBVTT\n\nout of the film"), nil
	}
	c.sync.Sync(t.Context())
	here := c.here("Alien")
	thumbs := t.TempDir()
	e := NewExtras(c.rig.a, c.sync.links, c.p, func(id uuid.UUID) string { return thumbs + "/" + id.String() }, c.sync.log)
	ctx := c.as("anna")
	e.Prepare(ctx, here)

	subs := func() string {
		return query[string](t, c.rig.a, `SELECT COALESCE(string_agg(concat_ws(' ', s.language, s.title, s.source, s.offset_ms), ', ' ORDER BY s.language), '') FROM external_subtitles s JOIN media_files f ON f.id = s.file_id WHERE f.media_item_id = $1`, here)
	}
	if got := subs(); got != "de Signs opensubtitles 250, en Signs opensubtitles 250" {
		t.Errorf("subtitles: %s", got)
	}
	if n := query[int](t, c.rig.a, `SELECT offset_ms FROM subtitle_stream_offsets WHERE stream_index = 3`); n != -500 {
		t.Errorf("timing: %d", n)
	}
	path := query[string](t, c.rig.a, `SELECT storage_path FROM external_subtitles WHERE language = 'de'`)
	if b, err := e.Subtitle(ctx, path); err != nil || string(b) != "WEBVTT\n\ndeutsch" {
		t.Errorf("%s: %q, %v", path, b, err)
	}
	if b, err := e.Text(ctx, c.key(film), 2); err != nil || string(b) != "WEBVTT\n\nout of the film" {
		t.Errorf("a stream: %q, %v", b, err)
	}
	if _, err := e.Text(ctx, c.key(film), 7); !errors.Is(err, mediastore.ErrNotFound) {
		t.Errorf("a stream that isn't there: %v", err)
	}
	if err := e.Thumb(ctx, here, "sprite_002.jpg"); err != nil {
		t.Error(err)
	}
	if b, _ := os.ReadFile(thumbs + "/" + here.String() + "/sprite_002.jpg"); string(b) != "picture sprite_002.jpg" {
		t.Errorf("a picture: %q", b)
	}
	if err := e.Thumb(ctx, here, ""); err != nil {
		t.Error(err)
	}
	if got, _ := os.ReadDir(thumbs + "/" + here.String()); len(got) != 3 {
		t.Errorf("%d files, want the index and two sprites", len(got))
	}
	_ = e.Thumb(ctx, here, "../secret.txt")
	_ = e.Thumb(ctx, here, "secret.txt")
	if _, err := os.Stat(thumbs + "/" + here.String() + "/secret.txt"); err == nil {
		t.Error("anything in the folder can be fetched")
	}

	// Who may not see the title gets none of it.
	for _, who := range []string{"kid", "stranger"} {
		if b, err := e.Subtitle(c.as(who), path); !errors.Is(err, mediastore.ErrNotFound) {
			t.Errorf("%s reads a subtitle: %q, %v", who, b, err)
		}
		if b, err := e.Text(c.as(who), c.key(film), 2); !errors.Is(err, mediastore.ErrNotFound) {
			t.Errorf("%s reads a stream: %q, %v", who, b, err)
		}
	}

	// Later: one is gone, and it isn't asked all the time.
	c.exec(c.rig.b, `DELETE FROM external_subtitles WHERE id = $1`, german)
	c.exec(c.rig.b, `DELETE FROM trickplay_status`)
	e.Prepare(ctx, here)
	if got := subs(); !strings.HasPrefix(got, "de") {
		t.Errorf("a moment later: %s", got)
	}
	e.asked[here] = time.Now().Add(-2 * extrasFor)
	e.Prepare(ctx, here)
	if got := subs(); got != "en Signs opensubtitles 250" {
		t.Errorf("ten minutes later: %s", got)
	}
	if n := query[int](t, c.rig.a, `SELECT count(*) FROM trickplay_status`); n != 0 {
		t.Error("the seek pictures are gone there, and not here")
	}
	// Without the other server it stays as it is, and nobody waits for long.
	c.loose.down = true
	e.asked[here] = time.Time{}
	start := time.Now()
	e.Prepare(ctx, here)
	if got := subs(); got != "en Signs opensubtitles 250" || time.Since(start) > time.Second {
		t.Errorf("offline: %s after %s", got, time.Since(start))
	}
	c.loose.down = false

	// What is kept here is none of its business.
	c.exec(c.rig.a, `UPDATE media_files SET file_path = '/kept/film.mkv' WHERE media_item_id = $1`, here)
	c.exec(c.rig.b, `DELETE FROM external_subtitles`)
	e.asked[here] = time.Time{}
	e.Prepare(ctx, here)
	if got := subs(); got != "en Signs opensubtitles 250" {
		t.Errorf("a title that is kept: %s", got)
	}
}
