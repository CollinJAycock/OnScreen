//go:build integration

package linkshare

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/itemlabel"
	"github.com/onscreen/onscreen/internal/link"
	"github.com/onscreen/onscreen/internal/mediastore"
)

// box is an outpost with a disk of its own.
type box struct {
	*rig
	k       *Keeper
	people  map[string]uuid.UUID
	free    int64 // on its disk, for what it keeps
	playing map[uuid.UUID]bool
	online  bool
	thumbs  [2]string // on the main server, here
}

const mb = 1 << 20

// newBox sets up a main server with a library of a kind, and an outpost of it with room
// for so many bytes.
func newBox(t *testing.T, kind string, room int64) *box {
	t.Helper()
	b := &box{rig: newRig(t, kind), free: room, playing: map[uuid.UUID]bool{}, online: true, thumbs: [2]string{t.TempDir(), t.TempDir()}}
	b.people = b.outpost()
	b.wire.share.WithFiles(Files{Store: mediastore.Local{}, Write: b.b, Thumbs: func(id uuid.UUID) string { return filepath.Join(b.thumbs[0], id.String()) }})
	b.start()
	return b
}

// start is a (re)start of the outpost.
func (b *box) start() {
	b.t.Helper()
	dir := filepath.Join(b.thumbs[1], "kept")
	if b.k != nil {
		dir = b.k.cfg.Dir
	}
	b.k = NewKeeper(b.sync, KeeperConfig{Dir: dir, Online: func(context.Context) bool { return b.online },
		Playing: func(context.Context) map[uuid.UUID]bool { return b.playing },
		Thumbs:  func(id uuid.UUID) string { return filepath.Join(b.thumbs[1], id.String()) },
		space: func(dir string) (int64, int64, error) {
			used := int64(0)
			err := filepath.WalkDir(dir, func(_ string, d os.DirEntry, err error) error {
				if err == nil && strings.HasSuffix(d.Name(), ".mkv") {
					fi, _ := d.Info()
					used += fi.Size()
				}
				return nil
			})
			return 2<<30 + b.free - used, 40 << 30, err // 2 GB are left alone
		}}, b.sync.log)
	if err := b.k.Load(b.t.Context()); err != nil {
		b.t.Fatal(err)
	}
	b.k.checkDisk(b.t.Context())
	b.k.checkFiles(b.t.Context())
	b.k.tick(b.t.Context())
}

// film adds a title with a real file of so many bytes to the main server.
func (b *box) film(title string, size int, set string) uuid.UUID {
	b.t.Helper()
	id := b.add(b.b, b.lib, "movie", title, nil, 0, set)
	b.file(id, size)
	return id
}

func (b *box) file(item uuid.UUID, size int) string {
	b.t.Helper()
	data := make([]byte, size)
	src := rand.NewChaCha8([32]byte{byte(size)}) //nolint:gosec // test data
	_, _ = src.Read(data)
	path := filepath.Join(b.folder, item.String()+".mkv")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		b.t.Fatal(err)
	}
	b.exec(b.b, `UPDATE media_files SET file_path = $2, file_size = $3, bitrate = $3 WHERE media_item_id = $1`, item, path, size)
	return path
}

func (b *box) plan(who string, titles ...uuid.UUID) {
	b.t.Helper()
	for i, id := range titles {
		b.exec(b.b, `INSERT INTO user_watch_status (user_id, media_item_id, status, updated_at) VALUES ($1, $2, 'plan_to_watch', now() - $3 * interval '1 minute')
			ON CONFLICT (user_id, media_item_id) DO UPDATE SET status = 'plan_to_watch'`, b.people[who], id, i)
	}
}

// at puts somebody somewhere in a title: 100 is watched.
func (b *box) at(who string, item uuid.UUID, percent int) {
	b.t.Helper()
	b.exec(b.b, `INSERT INTO watch_progress (user_id, media_id, position_ms, duration_ms, last_event_at, last_completed_at)
		VALUES ($1, $2, $3 * 600, 60000, clock_timestamp(), CASE WHEN $3 = 100 THEN clock_timestamp() END)
		ON CONFLICT (user_id, media_id) DO UPDATE SET position_ms = EXCLUDED.position_ms, last_event_at = EXCLUDED.last_event_at, last_completed_at = EXCLUDED.last_completed_at`,
		b.people[who], item, percent)
}

// follow has the outpost look at the main server, and do everything there is to do.
func (b *box) follow() {
	b.t.Helper()
	b.sync.Sync(b.t.Context())
	b.work()
}

func (b *box) work() {
	b.t.Helper()
	for range 200 {
		if !b.k.step(b.t.Context()) {
			return
		}
	}
	b.t.Fatal("it never comes to an end")
}

// kept lists what plays from the outpost's disk, and checks that the files are there
// and like the originals.
func (b *box) kept() string {
	b.t.Helper()
	rows, err := b.a.Query(b.t.Context(), `SELECT mi.title, f.file_path, f.file_size, t.kept IS TRUE FROM media_files f JOIN media_items mi ON mi.id = f.media_item_id
		LEFT JOIN outpost_titles t ON t.item_id = mi.id WHERE f.file_path NOT LIKE 'link://%' ORDER BY mi.title`)
	if err != nil {
		b.t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var title, path string
		var size int64
		var kept bool
		if err := rows.Scan(&title, &path, &size, &kept); err != nil {
			b.t.Fatal(err)
		}
		if fi, err := os.Stat(path); err != nil || fi.Size() != size || !kept {
			b.t.Errorf("%s: %v, kept %v", title, err, kept)
		}
		out = append(out, title)
	}
	return strings.Join(out, ", ")
}

func (b *box) wantKept(what, titles string) {
	b.t.Helper()
	if got := b.kept(); got != titles {
		b.t.Errorf("%s: kept\n got  %s\n want %s", what, got, titles)
	}
	dirs, _ := os.ReadDir(b.k.cfg.Dir)
	for _, d := range dirs { // nothing is left of what was removed
		if d.IsDir() && query[int](b.t, b.a, `SELECT count(*) FROM outpost_titles WHERE item_id::text = $1`, d.Name()) != 1 {
			b.t.Errorf("%s: the folder %s belongs to nothing", what, d.Name())
		}
	}
}

// here is a title's id on the outpost.
func (b *box) here(title string) uuid.UUID {
	b.t.Helper()
	return query[uuid.UUID](b.t, b.a, `SELECT id FROM media_items WHERE title = $1`, title)
}

// offline lists what somebody is shown while the main server can't be reached.
func (b *box) offline(who string) string {
	b.t.Helper()
	return query[string](b.t, b.a, `SELECT COALESCE(string_agg(mi.title, ', ' ORDER BY mi.title), '') FROM users u, media_items mi
		WHERE u.id = $1 AND mi.deleted_at IS NULL AND media_item_id_labels_permitted(mi.id, u.blocked_labels || $2, u.allowed_labels)`, b.people[who], []string{LabelAway})
}

func TestKeep_FilmsOfTheWatchlist(t *testing.T) {
	b := newBox(t, "movie", 100*mb)
	heat, bear := b.film("Heat", 13*mb, `content_rating = 'R'`), b.film("Bear", 2*mb, `content_rating = 'PG'`)
	b.film("Ronin", mb, `content_rating = 'R'`)
	b.plan("anna", heat)
	b.plan("kid", heat, bear) // the kid may not see Heat, so it isn't on their list
	b.follow()
	b.wantKept("the watchlists", "Bear, Heat")

	src := query[string](t, b.b, `SELECT file_path FROM media_files WHERE media_item_id = $1`, heat)
	dst := query[string](t, b.a, `SELECT f.file_path FROM media_files f WHERE f.media_item_id = $1`, b.here("Heat"))
	x, _ := os.ReadFile(src)
	y, _ := os.ReadFile(dst)
	if !bytes.Equal(x, y) || len(x) != 13*mb {
		t.Error("the copy isn't like the original")
	}
	if n := query[int](t, b.a, `SELECT count(*) FROM outpost_wanted w JOIN media_items mi ON mi.id = w.item_id WHERE w.user_id = $1 AND mi.title = 'Heat'`, b.people["kid"]); n != 0 {
		t.Error("the kid's list has a film they may not see")
	}

	// Offline, everybody sees what is kept of what they may see, and online all of it.
	for who, want := range map[string]string{"anna": "Bear, Heat", "kid": "Bear", "ben": "Bear, Heat"} {
		if got := b.offline(who); got != want {
			t.Errorf("%s, offline: %q, want %q", who, got, want)
		}
	}
	if got := b.sees(b.people["anna"]); got != "Bear, Heat, Ronin" {
		t.Errorf("online: %q", got)
	}

	// Nothing changed: nothing is copied, and not even asked about.
	b.wire.count("")
	b.follow()
	if n := b.wire.count(pathFiles); n != 0 {
		t.Errorf("%d requests for files when nothing had changed", n)
	}

	// The catalog is copied again: what is kept stays where it is.
	b.exec(b.b, `UPDATE media_items SET summary = 'Los Angeles', updated_at = now() WHERE id = $1`, heat)
	b.follow()
	b.wantKept("new details", "Bear, Heat")
	if got := query[string](t, b.a, `SELECT summary FROM media_items WHERE title = 'Heat'`); got != "Los Angeles" {
		t.Errorf("the summary: %q", got)
	}

	// Off all lists, it stays for as long as there is room.
	b.exec(b.b, `DELETE FROM user_watch_status`)
	b.follow()
	b.wantKept("off all lists", "Bear, Heat")
	if n := query[int](t, b.a, `SELECT count(*) FROM outpost_wanted`); n != 0 {
		t.Errorf("%d titles are still wanted", n)
	}
}

func (b *box) series(name string, seasons, episodes int) map[string]uuid.UUID {
	b.t.Helper()
	out := map[string]uuid.UUID{"": b.add(b.b, b.lib, "show", name, nil, 0, `content_rating = 'TV-PG'`)}
	show := out[""]
	for s := range seasons + 1 { // season 0 has the specials
		season := b.add(b.b, b.lib, "season", fmt.Sprintf("%s %d", name, s), &show, 0, "")
		b.exec(b.b, `UPDATE media_items SET index = $2 WHERE id = $1`, season, s)
		out[fmt.Sprint(s)] = season
		for e := range episodes {
			key := fmt.Sprintf("%dx%d", s, e+1)
			id := b.add(b.b, b.lib, "episode", name+" "+key, &season, e+1, "")
			b.file(id, 1000+10*s+e)
			out[key] = id
		}
	}
	return out
}

// The next three episodes of every show that somebody watches are kept.
func TestKeep_NextEpisodes(t *testing.T) {
	b := newBox(t, "show", 100*mb)
	lost, dark, west := b.series("Lost", 2, 4), b.series("Dark", 1, 5), b.series("West", 1, 5)
	b.at("anna", lost["1x2"], 100) // finished: the next three, across the end of the season
	b.at("ben", dark["1x2"], 40)   // in the middle: that one and the next three
	b.plan("teen", west[""])       // the teen sees only what has the label
	b.plan("ben", west[""])        // hasn't begun: the first three, and no specials
	b.follow()
	b.wantKept("what they watch", "Dark 1x2, Dark 1x3, Dark 1x4, Dark 1x5, Lost 1x3, Lost 1x4, Lost 2x1, West 1x1, West 1x2, West 1x3")

	// Offline, a show and a season are listed when something in them is kept.
	if got := b.offline("anna"); got != "Dark, Dark 1, Dark 1x2, Dark 1x3, Dark 1x4, Dark 1x5, Lost, Lost 1, Lost 1x3, Lost 1x4, Lost 2, Lost 2x1, West, West 1, West 1x1, West 1x2, West 1x3" {
		t.Errorf("offline: %s", got)
	}
	if got := b.offline("teen"); got != "" {
		t.Errorf("the teen, offline: %s", got)
	}

	// Anna goes on: the next one comes, and what she has seen is only removed when
	// there is no room.
	b.at("anna", lost["1x3"], 100)
	b.follow()
	if got := b.kept(); !strings.Contains(got, "Lost 2x2") || !strings.Contains(got, "Lost 1x3") {
		t.Errorf("after another episode: %s", got)
	}
}

func TestKeep_Pins(t *testing.T) {
	b := newBox(t, "show", 100*mb)
	lost := b.series("Lost", 2, 3)
	b.follow()
	ctx := t.Context()
	anna := b.people["anna"]
	if err := b.k.Pin(ctx, anna, b.here("Lost 2"), true); err != nil {
		t.Fatal(err)
	}
	b.follow()
	b.wantKept("a pinned season", "Lost 2x1, Lost 2x2, Lost 2x3")
	st, err := b.k.Title(ctx, anna, b.here("Lost 2"), itemlabel.Filter{})
	if err != nil || !st.Pinned || !st.CanPin || st.Kept != 3 || st.Total != 3 {
		t.Errorf("the season: %+v, %v", st, err)
	}
	if st, _ = b.k.Title(ctx, anna, b.here("Lost"), itemlabel.Filter{}); st.Pinned || st.Kept != 3 || st.Total != 9 {
		t.Errorf("the show: %+v", st)
	}
	if st, _ = b.k.Title(ctx, b.people["ben"], b.here("Lost 2"), itemlabel.Filter{}); st.Pinned {
		t.Error("ben sees anna's pin")
	}

	// On the main server, too: a playlist, in which she may see everything.
	list := query[uuid.UUID](t, b.b, `INSERT INTO collections (name, type, user_id) VALUES ('Trip', 'playlist', $1) RETURNING id`, anna)
	b.exec(b.b, `INSERT INTO collection_items (collection_id, media_item_id, position) VALUES ($1, $2, 1)`, list, lost["1x1"])
	if err := b.wire.share.PinFor(ctx, anna, b.linkB, Pin{Playlist: list}, true); err != nil {
		t.Fatal(err)
	}
	mine, err := b.wire.share.MyOutposts(ctx, b.people["kid"], Pin{Item: lost["2"]})
	if err != nil || len(mine) != 1 || mine[0].Pinned || mine[0].Name != "Sam's server" {
		t.Errorf("the kid's outposts: %+v, %v", mine, err)
	}
	if mine, _ = b.wire.share.MyOutposts(ctx, anna, Pin{Item: lost["2"]}); len(mine) != 1 || !mine[0].Pinned {
		t.Errorf("anna's outposts: %+v", mine)
	}
	if mine, _ = b.wire.share.MyOutposts(ctx, b.people["stranger"], Pin{}); len(mine) != 0 {
		t.Errorf("the stranger's outposts: %+v", mine)
	}
	b.follow()
	b.wantKept("a pinned playlist", "Lost 1x1, Lost 2x1, Lost 2x2, Lost 2x3")

	// Not somebody who doesn't live there, nor what they may not see.
	for what, err := range map[string]error{
		"a stranger":       b.wire.share.PinFor(ctx, b.people["stranger"], b.linkB, Pin{Item: lost["1"]}, true),
		"another's teen":   b.wire.share.PinFor(ctx, b.people["teen"], b.linkB, Pin{Item: lost["1"]}, true),
		"on the box, teen": b.k.Pin(ctx, b.people["teen"], b.here("Lost 1"), true),
		"no such outpost":  b.wire.share.PinFor(ctx, anna, uuid.New(), Pin{Item: lost["1"]}, true),
	} {
		if !errors.Is(err, ErrNotPinnable) {
			t.Errorf("%s: %v", what, err)
		}
	}
	b.wire.down = true
	if err := b.k.Pin(ctx, anna, b.here("Lost 1"), true); !errors.Is(err, ErrOffline) {
		t.Errorf("offline: %v", err)
	}
	b.wire.down = false
	if err := b.k.Pin(ctx, anna, b.here("Lost 2"), false); err != nil {
		t.Fatal(err)
	}
	if n := query[int](t, b.b, `SELECT count(*) FROM outpost_pins WHERE item_id IS NOT NULL`); n != 0 {
		t.Errorf("%d pins left", n)
	}

	// What is new in a library, for who asked for it.
	lib := query[uuid.UUID](t, b.a, `SELECT id FROM libraries WHERE link_id IS NOT NULL`)
	if err := b.k.KeepNew(ctx, b.people["ben"], lib, true); err != nil {
		t.Fatal(err)
	}
	if p, err := b.k.Pins(ctx, b.people["ben"]); err != nil || !p.Libraries[lib] {
		t.Errorf("ben's libraries: %+v, %v", p, err)
	}
	b.follow()
	if got := query[int](t, b.a, `SELECT count(*) FROM outpost_wanted WHERE why = 'new' AND user_id = $1`, b.people["ben"]); got != 9 {
		t.Errorf("%d new titles, want 9", got)
	}
}

// Copying goes on where it stopped, also after the connection or the power was cut.
func TestKeep_Resumes(t *testing.T) {
	b := newBox(t, "movie", 1000*mb)
	heat := b.film("Heat", 150*mb, "")
	b.plan("anna", heat)
	cut := 100 * mb
	b.wire.edit = func(path string, body []byte) []byte {
		if strings.HasPrefix(path, pathFiles) && len(body) > cut {
			return body[:cut]
		}
		return body
	}
	b.sync.Sync(t.Context())
	b.k.step(t.Context())
	b.wantKept("cut off", "")
	done := func() int64 { return query[int64](t, b.a, `SELECT done FROM outpost_files`) }
	if got := done(); got != int64(cut) {
		t.Fatalf("%d bytes are there, want %d", got, cut)
	}
	if p := query[string](t, b.a, `SELECT problem FROM outpost_titles`); p != problemConnection {
		t.Errorf("problem %q", p)
	}
	// The power goes too: what wasn't made sure to be on the disk is rubbish.
	path := query[string](t, b.a, `SELECT path FROM outpost_files`)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.Write(make([]byte, 5*mb))
	_ = f.Close()
	b.wire.edit = nil
	b.wire.count("")
	b.start()
	b.exec(b.a, `UPDATE outpost_titles SET retry_at = NULL`)
	b.follow()
	b.wantKept("afterwards", "Heat")
	x, _ := os.ReadFile(query[string](t, b.b, `SELECT file_path FROM media_files`))
	y, _ := os.ReadFile(path)
	if !bytes.Equal(x, y) {
		t.Error("the copy isn't like the original")
	}
	if n := b.wire.count("GET " + pathFiles); n != 1 {
		t.Errorf("%d requests for the rest", n)
	}
}

// A file that is replaced on the main server is copied again, and never mixed up with
// the one from before.
func TestKeep_ReplacedFiles(t *testing.T) {
	b := newBox(t, "movie", 1000*mb)
	heat := b.film("Heat", 3*mb, "")
	b.plan("anna", heat)
	b.follow()
	b.wantKept("at first", "Heat")

	path := b.file(heat, 5*mb) // and the main server has noticed
	b.exec(b.b, `UPDATE media_files SET file_hash = 'new'`)
	b.follow()
	b.wantKept("another file", "Heat")
	if fi, err := os.Stat(query[string](t, b.a, `SELECT file_path FROM media_files`)); err != nil || fi.Size() != 5*mb {
		t.Errorf("%v %v", fi, err)
	}

	// Replaced while it is copied.
	ronin := b.film("Ronin", 100*mb, "")
	b.plan("anna", ronin)
	b.wire.edit = func(p string, body []byte) []byte {
		if strings.HasPrefix(p, pathFiles) {
			return body[:len(body)/2]
		}
		return body
	}
	b.follow()
	b.wire.edit = nil
	if err := os.WriteFile(filepath.Join(b.folder, ronin.String()+".mkv"), make([]byte, 100*mb), 0o600); err != nil {
		t.Fatal(err)
	}
	b.exec(b.a, `UPDATE outpost_titles SET retry_at = NULL`)
	b.follow()
	b.wantKept("replaced while copying", "Heat, Ronin")
	y, _ := os.ReadFile(query[string](t, b.a, `SELECT f.file_path FROM media_files f JOIN media_items mi ON mi.id = f.media_item_id WHERE mi.title = 'Ronin'`))
	if !bytes.Equal(y, make([]byte, 100*mb)) {
		t.Error("the copy is a mix of both files")
	}
	_ = path

	// Something arrives that isn't what was sent.
	b.plan("anna", b.film("Speed", 2*mb, ""))
	b.wire.edit = func(p string, body []byte) []byte {
		if strings.HasPrefix(p, pathFiles) {
			body[mb]++
		}
		return body
	}
	b.follow()
	if p := query[string](t, b.a, `SELECT problem FROM outpost_titles WHERE NOT kept`); p != problemDamaged {
		t.Errorf("problem %q", p)
	}
	b.wantKept("damaged on the way", "Heat, Ronin")
}

// When the disk is full, first goes what they have watched, then what nobody wants any
// more. Never what somebody is watching, or wants.
func TestKeep_MakesRoom(t *testing.T) {
	b := newBox(t, "movie", 100*mb)
	id := map[string]uuid.UUID{}
	for _, n := range []string{"A", "B", "C", "D"} {
		id[n] = b.film(n, 25*mb, "")
	}
	b.plan("anna", id["A"], id["B"], id["C"], id["D"])
	b.follow()
	b.wantKept("full", "A, B, C, D")

	b.exec(b.b, `DELETE FROM user_watch_status WHERE media_item_id <> $1`, id["D"])
	b.at("anna", id["B"], 100)
	b.playing[b.here("A")] = true
	b.follow()
	b.wantKept("nothing else is wanted", "A, B, C, D")

	e := b.film("E", 25*mb, "")
	b.plan("ben", e)
	b.follow()
	b.wantKept("the watched one goes first", "A, C, D, E")
	f := b.film("F", 25*mb, "")
	b.plan("ben", f)
	b.follow()
	b.wantKept("then the oldest that isn't playing", "A, D, E, F")
	b.plan("ben", b.film("G", 25*mb, ""))
	b.follow()
	b.wantKept("the last one is being watched", "A, D, E, F")
	if p := query[string](t, b.a, `SELECT t.problem FROM outpost_titles t JOIN media_items mi ON mi.id = t.item_id WHERE mi.title = 'G'`); p != problemNoRoom {
		t.Errorf("problem %q", p)
	}
	clear(b.playing)
	b.exec(b.a, `UPDATE outpost_titles SET retry_at = NULL`)
	b.work()
	b.wantKept("until they are done", "D, E, F, G")

	// The caretaker allows less.
	if err := b.k.SetRules(t.Context(), Rules{Bytes: ptr(int64(1 << 30))}); err != nil {
		t.Fatal(err)
	}
	b.exec(b.b, `DELETE FROM user_watch_status WHERE media_item_id = $1`, id["D"])
	b.exec(b.a, `UPDATE outpost_box SET limit_bytes = $1`, 75*mb)
	if err := b.k.Load(t.Context()); err != nil {
		t.Fatal(err)
	}
	b.follow()
	if n := query[int64](t, b.a, `SELECT sum(done) FROM outpost_files`); n > 75*mb {
		t.Errorf("%d MB are kept, of 75 allowed", n/mb)
	}
}

// What somebody may no longer have is off the disk at once.
func TestKeep_EndsWithAccess(t *testing.T) {
	b := newBox(t, "movie", 1000*mb)
	films := b.library(b.b, "movie")
	heat, bear, home := b.film("Heat", mb, ""), b.film("Bear", mb, ""), b.add(b.b, films, "movie", "Home", nil, 0, "")
	b.file(home, mb)
	b.plan("anna", heat, bear, home)
	b.follow()
	b.wantKept("at first", "Bear, Heat, Home")

	b.exec(b.b, `UPDATE media_items SET deleted_at = now() WHERE id = $1`, heat)
	b.follow()
	b.wantKept("a title is removed", "Bear, Home")

	b.exec(b.b, `INSERT INTO outpost_withheld (link_id, library_id) VALUES ($1, $2)`, b.linkB, films)
	b.follow()
	b.wantKept("the admin doesn't let that library be kept", "Bear")
	if got := b.sees(b.people["anna"]); got != "Bear, Home" {
		t.Errorf("it is still listed: %s", got)
	}
	b.exec(b.b, `DELETE FROM outpost_withheld`)
	b.follow()
	b.wantKept("and lets it again", "Bear, Home")

	b.exec(b.b, `UPDATE media_items SET labels = '{private}', updated_at = now() WHERE id = $1`, bear)
	b.exec(b.b, `UPDATE users SET blocked_labels = '{private}'`)
	b.follow()
	b.wantKept("nobody of them may see it", "Home")

	if _, err := link.NewPGStore(b.a).Remove(t.Context(), b.linkA); err != nil {
		t.Fatal(err)
	}
	b.follow()
	b.wantKept("the outpost is disconnected", "")
	if n := query[int](t, b.a, `SELECT count(*) FROM outpost_box WHERE contact_at IS NULL AND limit_bytes IS NULL`); n != 1 {
		t.Error("it remembers its main server")
	}
}

// Subtitles, their corrections and the pictures for seeking come with a title.
func TestKeep_WhatBelongsToATitle(t *testing.T) {
	b := newBox(t, "movie", 1000*mb)
	heat := b.film("Heat", mb, "")
	b.plan("anna", heat)
	file := query[uuid.UUID](t, b.b, `SELECT id FROM media_files`)
	vtt := filepath.Join(b.folder, "heat.vtt")
	_ = os.WriteFile(vtt, []byte("WEBVTT\n\n00:01.000 --> 00:02.000\nHello\n"), 0o600)
	b.exec(b.b, `INSERT INTO external_subtitles (file_id, language, title, source, source_id, storage_path, offset_ms, sdh) VALUES ($1, 'es', 'Latino', 'opensubtitles', '77', $2, 250, true)`, file, vtt)
	b.exec(b.b, `INSERT INTO subtitle_stream_offsets (file_id, stream_index, offset_ms) VALUES ($1, 3, -500)`, file)
	b.exec(b.b, `INSERT INTO trickplay_status (item_id, file_id, status, sprite_count, chapter_thumb_count, generated_at) VALUES ($1, $2, 'done', 2, 1, now())`, heat, file)
	seek := filepath.Join(b.thumbs[0], heat.String())
	_ = os.MkdirAll(seek, 0o755)
	for _, n := range []string{"index.vtt", "sprite_001.jpg", "sprite_002.jpg", "chapter_000.jpg"} {
		_ = os.WriteFile(filepath.Join(seek, n), []byte(n), 0o600)
	}
	b.follow()
	b.wantKept("with everything", "Heat")
	got := query[string](t, b.a, `SELECT concat_ws('|', s.language, s.title, s.source, s.source_id, s.offset_ms, s.sdh, o.stream_index, o.offset_ms, t.status, t.sprite_count, t.chapter_thumb_count, t.file_id = f.id)
		FROM media_files f JOIN external_subtitles s ON s.file_id = f.id JOIN subtitle_stream_offsets o ON o.file_id = f.id JOIN trickplay_status t ON t.item_id = f.media_item_id`)
	if want := "es|Latino|opensubtitles|77|250|t|3|-500|done|2|1|t"; got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
	if text, err := os.ReadFile(query[string](t, b.a, `SELECT storage_path FROM external_subtitles`)); err != nil || !strings.Contains(string(text), "Hello") {
		t.Errorf("the subtitle: %q %v", text, err)
	}
	here := filepath.Join(b.thumbs[1], b.here("Heat").String())
	for _, n := range []string{"index.vtt", "sprite_002.jpg", "chapter_000.jpg"} {
		if text, _ := os.ReadFile(filepath.Join(here, n)); string(text) != n {
			t.Errorf("%s: %q", n, text)
		}
	}

	// Another subtitle on the main server: it comes, and the film isn't copied again.
	_ = os.WriteFile(vtt+"2", []byte("WEBVTT\n"), 0o600)
	b.exec(b.b, `DELETE FROM external_subtitles`)
	b.exec(b.b, `INSERT INTO external_subtitles (file_id, language, source, source_id, storage_path) VALUES ($1, 'fr', 'ocr', '2', $2)`, file, vtt+"2")
	b.wire.count("")
	b.follow()
	if got := query[string](t, b.a, `SELECT string_agg(language, ',') FROM external_subtitles`); got != "fr" {
		t.Errorf("subtitles: %s", got)
	}
	for _, r := range b.wire.requests {
		if strings.HasPrefix(r, "GET "+pathFiles) && !strings.Contains(r, "subtitles") {
			t.Error("the film was copied again")
		}
	}
	if files, _ := os.ReadDir(b.k.dirOf(b.here("Heat"))); len(files) != 2 {
		t.Errorf("%d files, want the film and one subtitle", len(files))
	}
	b.exec(b.b, `UPDATE media_items SET deleted_at = now()`)
	b.follow()
	if _, err := os.Stat(here); !errors.Is(err, os.ErrNotExist) {
		t.Error("the seek pictures of a removed title are still there")
	}
}

// A disk that isn't there after a restart isn't an empty one.
func TestKeep_MissingDisk(t *testing.T) {
	b := newBox(t, "movie", 1000*mb)
	b.plan("anna", b.film("Heat", mb, ""))
	b.follow()
	b.wantKept("at first", "Heat")

	away := b.k.cfg.Dir + "-away"
	if err := os.Rename(b.k.cfg.Dir, away); err != nil {
		t.Fatal(err)
	}
	b.wire.count("")
	b.start()
	b.follow()
	if b.k.disk != DiskMissing || b.wire.count(pathFiles) != 0 {
		t.Errorf("problem %q, or it began to copy to another disk", b.k.disk)
	}
	if n := query[int](t, b.a, `SELECT count(*) FROM outpost_titles WHERE kept`); n != 1 {
		t.Error("it forgot what is on the disk")
	}
	_ = os.RemoveAll(b.k.cfg.Dir)
	if err := os.Rename(away, b.k.cfg.Dir); err != nil {
		t.Fatal(err)
	}
	b.k.checkDisk(t.Context())
	b.follow()
	b.wantKept("the disk is back", "Heat")

	// A new disk: the caretaker says so.
	if err := os.RemoveAll(b.k.cfg.Dir); err != nil {
		t.Fatal(err)
	}
	b.start()
	if err := b.k.NewDisk(t.Context()); err != nil {
		t.Fatal(err)
	}
	b.wantKept("a new disk", "")
	b.follow()
	b.wantKept("a new disk, after a while", "Heat")

	// One file is missing: that one is copied again.
	if err := os.Remove(query[string](t, b.a, `SELECT path FROM outpost_files`)); err != nil {
		t.Fatal(err)
	}
	b.start()
	b.follow()
	b.wantKept("a file was missing", "Heat")
}

func TestKeep_HoursAndOffline(t *testing.T) {
	b := newBox(t, "movie", 1000*mb)
	b.plan("anna", b.film("Heat", mb, ""))
	noon := time.Date(2026, 12, 30, 12, 0, 0, 0, time.Local)
	b.k.cfg.now = func() time.Time { return noon }
	if err := b.k.SetRules(t.Context(), Rules{From: ptr(int16(60)), Until: ptr(int16(300)), Kbps: ptr(int32(50_000))}); err != nil {
		t.Fatal(err)
	}
	b.follow()
	b.wantKept("at noon", "")
	b.k.cfg.now = func() time.Time { return noon.Add(14 * time.Hour) }
	b.work()
	b.wantKept("at two at night", "Heat")
	for _, r := range []Rules{{Bytes: ptr(int64(5))}, {From: ptr(int16(5))}, {From: ptr(int16(5)), Until: ptr(int16(1440))}, {Kbps: ptr(int32(0))}} {
		if err := b.k.SetRules(t.Context(), r); !errors.Is(err, ErrRules) {
			t.Errorf("%+v: %v", r, err)
		}
	}

	// The connection drops. After a moment, not at once, lists show what is kept.
	b.online = false
	b.k.tick(t.Context())
	if b.k.Offline() {
		t.Error("offline at once")
	}
	b.k.since = b.k.since.Add(-lookAway)
	b.k.tick(t.Context())
	if !b.k.Offline() {
		t.Error("not offline after a while")
	}
	b.k.away = 61 * 24 * time.Hour
	if !b.k.Locked() {
		t.Error("it isn't locked after 61 days")
	}
	b.k.saved = time.Time{}
	b.k.tick(t.Context())
	b.start() // after a restart as well
	if !b.k.Locked() {
		t.Error("a restart opens it again")
	}
	b.online = true
	b.k.tick(t.Context())
	if b.k.Offline() || b.k.Locked() {
		t.Error("it is back, and still offline or locked")
	}
	var rep Report
	if err := json.Unmarshal(query[[]byte](t, b.b, `SELECT report FROM outposts`), &rep); err != nil || rep.Titles != 1 || rep.Bytes != mb {
		t.Errorf("what the admin sees: %+v, %v", rep, err)
	}
	// The admin changes the days.
	b.exec(b.b, `UPDATE outposts SET lock_days = 0`)
	b.follow()
	b.online, b.k.online = false, false
	b.k.away = 900 * 24 * time.Hour
	if b.k.Locked() {
		t.Error("the admin turned locking off")
	}
}

func TestKeep_ShelfAndDevices(t *testing.T) {
	b := newBox(t, "movie", 40*mb)
	heat, bear, uhd := b.film("Heat", 2*mb, `content_rating = 'R'`), b.film("Bear", mb, `content_rating = 'PG'`), b.film("Dune", 3*mb, `content_rating = 'PG'`)
	b.exec(b.b, `UPDATE media_files SET video_codec = 'hevc', container = 'matroska', resolution_w = 3840, resolution_h = 2160, hdr_type = 'hdr10' WHERE media_item_id = $1`, uhd)
	b.exec(b.b, `UPDATE media_files SET video_codec = 'h264', container = 'matroska', resolution_w = 1920, resolution_h = 1080 WHERE media_item_id <> $1`, uhd)
	big := b.film("Long", 30*mb, `content_rating = 'PG'`)
	b.plan("anna", heat, bear, uhd, big)
	ctx := t.Context()
	b.follow()
	caps := "videoDecoder=h264,audioDecoder=aac:eac3,protocols=mkv:mp4:matroska,maxWidth=1920,maxHeight=1080"
	b.k.Saw(ctx, "android", "Android app", "192.168.1.7", caps)
	b.k.Saw(ctx, "android", "Android app", "192.168.1.7", caps)
	b.k.Saw(ctx, "web", "", "192.168.1.8", caps)
	if err := b.k.SetSpeed(ctx, Speed{HD: 3, UHD: 0.2, At: time.Now()}); err != nil {
		t.Fatal(err)
	}
	names := func(in []ShelfTitle) string {
		var out []string
		for _, t := range in {
			out = append(out, t.Title)
		}
		return strings.Join(out, " ")
	}
	kid := itemlabel.Filter{Blocked: []string{hiddenLabel(b.people["kid"])}, Allowed: []string{viewerLabel(b.people["kid"])}}
	s, err := b.k.Shelf(ctx, kid)
	if err != nil {
		t.Fatal(err)
	}
	if names(s.Kept) != "Bear Dune" || s.Hidden != 1 || s.HiddenBytes != 2*mb || s.Titles != 3 || s.Bytes != 6*mb {
		t.Errorf("the kid sees %q and %d hidden with %d bytes, of %d", names(s.Kept), s.Hidden, s.HiddenBytes, s.Titles)
	}
	if names(s.Left) != "Long" || s.Left[0].Problem != leftTooBig {
		t.Errorf("no room for %+v", s.Left)
	}
	if len(s.Devices) != 1 || names(s.Devices[0].Fails) != "Dune" {
		t.Errorf("devices: %+v", s.Devices)
	}
	if ok, err := b.k.LabelDevice(ctx, s.Devices[0].ID, " Bedroom\nTV "); !ok || err != nil {
		t.Errorf("a name for it: %v %v", ok, err)
	}
	if s, _ = b.k.Shelf(ctx, kid); s.Devices[0].Label != "Bedroom TV" {
		t.Errorf("its name: %q", s.Devices[0].Label)
	}
	if ok, _ := b.k.ForgetDevice(ctx, s.Devices[0].ID); !ok {
		t.Error("it can't be forgotten")
	}
	for who, want := range map[string]bool{"anna": true, "ben": false, "kid": false} {
		if got, err := b.k.Caretaker(ctx, b.people[who]); got != want || err != nil {
			t.Errorf("%s looks after it: %v %v", who, got, err)
		}
	}
}

// Children's viewing hours reach the outpost.
func TestOutpost_ViewingHours(t *testing.T) {
	b := newBox(t, "movie", mb)
	b.film("Bear", mb, `content_rating = 'PG'`)
	kid := b.people["kid"]
	hours := func() string {
		return query[string](t, b.a, `SELECT COALESCE((SELECT concat_ws(' ', COALESCE(daily_limit_minutes::text, '-'), COALESCE(allowed_start_minute::text, '-'), COALESCE(allowed_end_minute::text, '-')) FROM user_watch_limit WHERE user_id = $1), '')`, kid)
	}
	b.exec(b.b, `INSERT INTO user_watch_limit (user_id, daily_limit_minutes, allowed_start_minute, allowed_end_minute) VALUES ($1, 90, 480, 1200)`, kid)
	b.follow()
	if got := hours(); got != "90 480 1200" {
		t.Errorf("when the kid is new here: %q", got)
	}
	mark, _, _ := b.look(b.people)
	b.exec(b.b, `UPDATE user_watch_limit SET daily_limit_minutes = 30, allowed_start_minute = NULL, allowed_end_minute = NULL`)
	if now, _, _ := b.look(b.people); now == mark {
		t.Error("the outpost isn't told")
	}
	b.follow()
	if got := hours(); got != "30 - -" {
		t.Errorf("other hours: %q", got)
	}
	b.exec(b.b, `DELETE FROM user_watch_limit`)
	b.follow()
	if got := hours(); got != "- - -" {
		t.Errorf("no hours any more: %q", got)
	}
}

// Streams end with the access they were started with.
func TestOutpost_EndsStreams(t *testing.T) {
	b := newBox(t, "movie", mb)
	b.film("Bear", mb, `content_rating = 'PG'`)
	var ended []uuid.UUID
	b.sync.hooks.Ended = func(_ context.Context, people []uuid.UUID) { ended = append(ended, people...) }
	b.follow()
	for _, c := range []struct{ what, sql, who string }{
		{"nothing changed", `SELECT 1`, ""},
		{"a lower limit", `UPDATE users SET max_content_rating = 'G' WHERE username = 'kid'`, "kid"},
		{"signed out everywhere", `INSERT INTO sign_outs (user_id, at) SELECT id, now() FROM users WHERE username = 'ben' ON CONFLICT (user_id) DO UPDATE SET at = now()`, "ben"},
		{"moved out", `DELETE FROM link_accounts WHERE user_id = (SELECT id FROM users WHERE username = 'ben')`, "ben"},
	} {
		ended = nil
		b.exec(b.b, c.sql)
		b.follow()
		var names []string
		for name, id := range b.people {
			if slices.Contains(ended, id) {
				names = append(names, name)
			}
		}
		if got := strings.Join(names, " "); got != c.who {
			t.Errorf("%s: %q, want %q", c.what, got, c.who)
		}
	}
}

// The main server sends files only to an outpost, only of titles that somebody there may
// see, and only from libraries that the admin lets it keep.
func TestShare_FilesOnlyForWhoMayKeepThem(t *testing.T) {
	b := newBox(t, "movie", mb)
	heat, tape := b.film("Heat", mb, ""), b.film("Tape", mb, `labels = '{secret}'`)
	b.exec(b.b, `UPDATE users SET blocked_labels = '{secret}'`)
	b.exec(b.b, `UPDATE libraries SET is_private = false`)
	file := func(item uuid.UUID) string {
		return query[uuid.UUID](t, b.b, `SELECT id FROM media_files WHERE media_item_id = $1`, item).String()
	}
	seek := filepath.Join(b.thumbs[0], heat.String())
	_ = os.MkdirAll(seek, 0o755)
	_ = os.WriteFile(filepath.Join(seek, "index.vtt"), []byte("x"), 0o600)
	_ = os.WriteFile(filepath.Join(b.thumbs[0], "secret.vtt"), []byte("x"), 0o600)
	vtt := filepath.Join(b.folder, "a.vtt")
	_ = os.WriteFile(vtt, []byte("WEBVTT"), 0o600)
	sub := query[uuid.UUID](t, b.b, `INSERT INTO external_subtitles (file_id, language, source, storage_path) VALUES ($1, 'en', 'x', $2) RETURNING id`, uuid.MustParse(file(heat)), vtt).String()
	get := func(path string) int {
		t.Helper()
		method, body := http.MethodGet, ""
		if m, p, ok := strings.Cut(path, " "); ok {
			method, path, body = m, p, `{"person":"`+b.people["anna"].String()+`"}`
		}
		res, err := b.wire.Do(t.Context(), uuid.Nil, method, path, http.Header{}, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		return res.StatusCode
	}
	ways := func(item uuid.UUID) []string {
		return []string{pathFiles + "/" + file(item), pathFiles + "/" + file(item) + "/subtitles/" + sub, pathItems + "/" + item.String() + "/files", pathItems + "/" + item.String() + "/seek/index.vtt"}
	}
	for _, p := range ways(heat) {
		if got := get(p); got != http.StatusOK {
			t.Errorf("%s: %d", p, got)
		}
	}
	for _, p := range append(ways(tape), pathFiles+"/"+uuid.NewString(), pathFiles+"/x", pathItems+"/"+heat.String()+"/seek/..%2Fsecret.vtt",
		pathItems+"/"+heat.String()+"/seek/secret.vtt", pathFiles+"/"+file(heat)+"/subtitles/"+uuid.NewString()) {
		if got := get(p); got != http.StatusNotFound {
			t.Errorf("%s: %d, want 404", p, got)
		}
	}
	b.exec(b.b, `INSERT INTO outpost_withheld (link_id, library_id) VALUES ($1, $2)`, b.linkB, b.lib)
	for _, p := range ways(heat) {
		if got := get(p); got != http.StatusNotFound {
			t.Errorf("withheld, %s: %d, want 404", p, got)
		}
	}
	b.exec(b.b, `DELETE FROM outpost_withheld`)
	b.wire.peer.Kind = link.KindServer // a linked server, whatever is shared with it
	b.exec(b.b, `UPDATE links SET kind = 'server'`)
	b.share("")
	for _, p := range append(ways(heat), "POST "+pathWanted, "POST "+pathPins, "POST "+pathReport) {
		if got := get(p); got != http.StatusNotFound && got != http.StatusMethodNotAllowed {
			t.Errorf("a linked server, %s: %d", p, got)
		}
	}
}
