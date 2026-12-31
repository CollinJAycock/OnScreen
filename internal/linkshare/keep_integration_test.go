//go:build integration

package linkshare

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"io"
	"math/rand/v2"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/onscreen/onscreen/internal/db/gen"
	"github.com/onscreen/onscreen/internal/domain/watchlimit"
	"github.com/onscreen/onscreen/internal/itemlabel"
	"github.com/onscreen/onscreen/internal/link"
	"github.com/onscreen/onscreen/internal/mediastore"
	"github.com/onscreen/onscreen/internal/scanner"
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

// pick has the caretaker pick titles, the first one last, and so to be copied first.
func (b *box) pick(titles ...uuid.UUID) {
	b.t.Helper()
	for _, id := range slices.Backward(titles) {
		if err := b.wire.share.PinFor(b.t.Context(), b.people["anna"], b.linkB, Pin{Item: id}, true); err != nil {
			b.t.Fatal(err)
		}
	}
}

func (b *box) takeOff(titles ...uuid.UUID) {
	b.t.Helper()
	for _, id := range titles {
		if err := b.wire.share.PinFor(b.t.Context(), b.people["anna"], b.linkB, Pin{Item: id}, false); err != nil {
			b.t.Fatal(err)
		}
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

func TestKeep_WhatWasPicked(t *testing.T) {
	b := newBox(t, "movie", 100*mb)
	heat, bear := b.film("Heat", 13*mb, `content_rating = 'R'`), b.film("Bear", 2*mb, `content_rating = 'PG'`)
	b.film("Ronin", mb, `content_rating = 'R'`)
	b.pick(heat, bear)
	b.follow()
	b.wantKept("the picks", "Bear, Heat")

	src := query[string](t, b.b, `SELECT file_path FROM media_files WHERE media_item_id = $1`, heat)
	dst := query[string](t, b.a, `SELECT f.file_path FROM media_files f WHERE f.media_item_id = $1`, b.here("Heat"))
	x, _ := os.ReadFile(src)
	y, _ := os.ReadFile(dst)
	if !bytes.Equal(x, y) || len(x) != 13*mb {
		t.Error("the copy isn't like the original")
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

	// Taken off, it is deleted, once nobody is watching it.
	b.playing[b.here("Heat")] = true
	b.takeOff(heat)
	b.follow()
	b.wantKept("taken off while somebody watches it", "Bear, Heat")
	clear(b.playing)
	b.work()
	b.wantKept("and when they are done", "Bear")
}

// Nothing comes by itself, whatever people watch, list or like.
func TestKeep_NothingByItself(t *testing.T) {
	b := newBox(t, "show", 100*mb)
	lost, dark, west := b.series("Lost", 2, 4), b.series("Dark", 1, 5), b.series("West", 1, 5)
	b.at("anna", lost["1x2"], 100)
	b.at("ben", dark["1x2"], 40)
	b.exec(b.b, `INSERT INTO user_watch_status (user_id, media_item_id, status) SELECT u.id, mi.id, 'plan_to_watch' FROM users u, media_items mi WHERE mi.type IN ('show', 'episode')`)
	b.exec(b.b, `INSERT INTO user_favorites (user_id, media_id) SELECT u.id, mi.id FROM users u, media_items mi`)
	b.wire.count("")
	b.follow()
	b.follow()
	b.wantKept("without a pick", "")
	for _, r := range b.wire.requests {
		if strings.Contains(r, pathFiles) || strings.HasSuffix(r, "/files") {
			t.Errorf("it asked for files: %s", r)
		}
	}
	b.pick(west["1x3"])
	b.follow()
	b.wantKept("one episode was picked", "West 1x3")
	b.at("anna", west["1x3"], 100)
	b.follow()
	b.wantKept("and watched", "West 1x3")
	if got := b.offline("anna"); got != "West, West 1, West 1x3" {
		t.Errorf("offline: %s", got)
	}

	// A main server from before says who wants what, and has no list of picks.
	b.wire.edit = func(path string, body []byte) []byte {
		if strings.HasPrefix(path, pathWanted) {
			return []byte(`{"lock_days":60,"people":[],"titles":{}}`)
		}
		return body
	}
	b.follow()
	b.wantKept("the main server is an older one", "West 1x3")
	if b.k.problem == "" {
		t.Error("nobody is told that it has to be updated")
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

func TestKeep_Picking(t *testing.T) {
	b := newBox(t, "show", 100*mb)
	lost := b.series("Lost", 2, 3)
	b.follow()
	ctx := t.Context()
	anna := b.people["anna"]
	st, err := b.k.Title(ctx, anna, b.here("Lost 2"), true, itemlabel.Filter{})
	if want := int64(1020 + 1021 + 1022); err != nil || st.Pinned || !st.CanPin || st.Size != want {
		t.Errorf("before: %+v, %v; want %d bytes", st, err, want)
	}
	if err := b.k.Pin(ctx, anna, b.here("Lost 2")); err != nil {
		t.Fatal(err)
	}
	b.follow()
	b.wantKept("a season", "Lost 2x1, Lost 2x2, Lost 2x3")
	if st, err = b.k.Title(ctx, anna, b.here("Lost 2"), true, itemlabel.Filter{}); err != nil || !st.Pinned || !st.CanPin || st.Kept != 3 || st.Total != 3 {
		t.Errorf("the season: %+v, %v", st, err)
	}
	if st, _ = b.k.Title(ctx, anna, b.here("Lost"), true, itemlabel.Filter{}); st.Pinned || st.Kept != 3 || st.Total != 9 {
		t.Errorf("the show: %+v", st)
	}
	if st, _ = b.k.Title(ctx, b.people["ben"], b.here("Lost 2"), false, itemlabel.Filter{}); st.Pinned || st.CanPin || st.Kept != 3 {
		t.Errorf("for ben: %+v", st)
	}

	// On the main server, too: a playlist.
	list := query[uuid.UUID](t, b.b, `INSERT INTO collections (name, type, user_id) VALUES ('Trip', 'playlist', $1) RETURNING id`, anna)
	b.exec(b.b, `INSERT INTO collection_items (collection_id, media_item_id, position) VALUES ($1, $2, 1)`, list, lost["1x1"])
	if err := b.wire.share.PinFor(ctx, anna, b.linkB, Pin{Playlist: list}, true); err != nil {
		t.Fatal(err)
	}
	mine, err := b.wire.share.MyOutposts(ctx, anna, Pin{Item: lost["2"]})
	if err != nil || len(mine) != 1 || !mine[0].Pinned || mine[0].Name != "Sam's server" {
		t.Errorf("anna's outposts: %+v, %v", mine, err)
	}
	for _, who := range []string{"ben", "kid", "stranger"} { // they don't look after it
		if mine, _ = b.wire.share.MyOutposts(ctx, b.people[who], Pin{}); len(mine) != 0 {
			t.Errorf("%s's outposts: %+v", who, mine)
		}
	}
	b.follow()
	b.wantKept("a playlist", "Lost 1x1, Lost 2x1, Lost 2x2, Lost 2x3")
	b.k.pins = heldPins{}
	picks, err := b.k.Picks(ctx, anna, itemlabel.Filter{})
	if err != nil || len(picks) != 2 || picks[0].Title != "Lost 2" || picks[0].Total != 3 || picks[0].Here != 3 || !picks[1].Playlist || picks[1].Title != "Trip" {
		t.Errorf("the page lists %+v, %v", picks, err)
	}

	// Only the one who looks after it, and only what they may see.
	for what, err := range map[string]error{
		"somebody else there":            b.wire.share.PinFor(ctx, b.people["ben"], b.linkB, Pin{Item: lost["1"]}, true),
		"a child":                        b.wire.share.PinFor(ctx, b.people["kid"], b.linkB, Pin{Item: lost["1"]}, true),
		"a stranger":                     b.wire.share.PinFor(ctx, b.people["stranger"], b.linkB, Pin{Item: lost["1"]}, true),
		"on the box, somebody else":      b.k.Pin(ctx, b.people["ben"], b.here("Lost 1")),
		"on the box, somebody else, off": b.k.TakeOff(ctx, b.people["ben"], b.here("Lost 2")),
		"no such outpost":                b.wire.share.PinFor(ctx, anna, uuid.New(), Pin{Item: lost["1"]}, true),
		"no such title":                  b.wire.share.PinFor(ctx, anna, b.linkB, Pin{Item: uuid.New()}, true),
	} {
		if !errors.Is(err, ErrNotPinnable) {
			t.Errorf("%s: %v", what, err)
		}
	}
	b.wire.down = true
	if err := b.k.Pin(ctx, anna, b.here("Lost 1")); !errors.Is(err, ErrOffline) {
		t.Errorf("offline: %v", err)
	}
	b.wire.down = false
	if err := b.k.TakeOff(ctx, anna, b.here("Lost 2")); err != nil {
		t.Fatal(err)
	}
	b.follow()
	b.wantKept("the season is taken off", "Lost 1x1")
	if err := b.k.UnpinPlaylist(ctx, anna, list); err != nil {
		t.Fatal(err)
	}
	b.follow()
	b.wantKept("and the playlist", "")

	// Whoever looks after it from now on has the same picks.
	b.pick(lost["1"])
	b.exec(b.b, `UPDATE link_accounts SET caretaker = false`)
	b.exec(b.b, `UPDATE link_accounts SET caretaker = true WHERE user_id = $1`, b.people["ben"])
	b.follow()
	b.wantKept("somebody else looks after it", "Lost 1x1, Lost 1x2, Lost 1x3")
	if err := b.k.TakeOff(ctx, b.people["ben"], b.here("Lost 1")); err != nil {
		t.Fatal(err)
	}
	b.follow()
	b.wantKept("and takes it off", "")
}

// Only what was taken off is deleted. A copy that no pick covers any more, for whatever reason,
// stays until somebody says so.
func TestKeep_OnlyWhatWasTakenOffGoes(t *testing.T) {
	b := newBox(t, "show", 100*mb)
	ctx := t.Context()
	lost, dark := b.series("Lost", 1, 2), b.series("Dark", 1, 2)
	b.pick(lost["1"], dark["1"])
	b.follow()
	b.wantKept("at first", "Dark 1x1, Dark 1x2, Lost 1x1, Lost 1x2")
	page := func() Shelf {
		t.Helper()
		s, err := b.k.Shelf(ctx, b.people["anna"], itemlabel.Filter{})
		if err != nil {
			t.Fatal(err)
		}
		return s
	}

	// A backup of the main server from before was restored: it knows nothing of the picks.
	pins := query[int](t, b.b, `WITH gone AS (DELETE FROM outpost_pins RETURNING 1) SELECT count(*)::int FROM gone`)
	b.follow()
	b.wantKept("the picks are lost", "Dark 1x1, Dark 1x2, Lost 1x1, Lost 1x2")
	if s := page(); pins != 2 || s.Unpicked != 4 || s.UnpickedBytes == 0 || !s.Kept[0].Unpicked {
		t.Errorf("the page says that %d titles aren't picked any more", s.Unpicked)
	}
	b.pick(lost["1"])
	b.follow()
	if s := page(); s.Unpicked != 2 {
		t.Errorf("one was picked again, and %d aren't", s.Unpicked)
	}
	if err := b.k.TakeOffUnpicked(ctx, b.people["anna"]); err != nil {
		t.Fatal(err)
	}
	b.follow()
	b.wantKept("the rest is taken off", "Lost 1x1, Lost 1x2")

	// Two picks cover an episode, and one is taken off.
	b.pick(lost["1x1"])
	b.takeOff(lost["1"])
	b.follow()
	b.wantKept("one episode is picked by itself", "Lost 1x1")
	b.pick(lost["1"])
	b.follow()
	b.wantKept("picked again", "Lost 1x1, Lost 1x2")
}

// Merged into another entry, a show and a film take their pick along.
func TestKeep_MergedTitles(t *testing.T) {
	b := newBox(t, "show", 100*mb)
	lost, again := b.series("Lost", 1, 2), b.series("Lost (2004)", 0, 0)
	b.pick(lost[""])
	b.follow()
	b.wantKept("at first", "Lost 0x1, Lost 0x2, Lost 1x1, Lost 1x2")
	// What the scan does with two of the same (media.Service.applyDedupePairs).
	b.exec(b.b, `UPDATE media_items SET parent_id = $2, index = index + 5, updated_at = now() WHERE parent_id = $1`, lost[""], again[""])
	if err := gen.New(b.b).ReparentMediaFilesByItem(t.Context(), gen.ReparentMediaFilesByItemParams{FromItem: lost[""], ToItem: again[""]}); err != nil {
		t.Fatal(err)
	}
	b.exec(b.b, `UPDATE media_items SET deleted_at = now(), updated_at = now() WHERE id = $1`, lost[""])
	b.follow()
	b.wantKept("after the merge", "Lost 0x1, Lost 0x2, Lost 1x1, Lost 1x2")
	mine, err := b.wire.share.MyOutposts(t.Context(), b.people["anna"], Pin{Item: again[""]})
	if err != nil || len(mine) != 1 || !mine[0].Pinned {
		t.Errorf("the other entry is picked: %+v, %v", mine, err)
	}
	if s, err := b.k.Shelf(t.Context(), b.people["anna"], itemlabel.Filter{}); err != nil || s.Unpicked != 0 {
		t.Errorf("%d titles aren't picked any more, %v", s.Unpicked, err)
	}
}

// Files come back on the main server while it works out its answer. Nothing goes because of it.
func TestShare_AnswersAsOfOneMoment(t *testing.T) {
	b := newBox(t, "movie", 100*mb)
	b.exec(b.b, `INSERT INTO media_items (library_id, type, title, sort_title) SELECT $1, 'movie', 'Film ' || n, 'Film ' || n FROM generate_series(1, 1500) n`, b.lib)
	b.exec(b.b, `INSERT INTO media_files (media_item_id, file_path, file_size, status) SELECT id, '/x/' || id, 5, 'missing' FROM media_items`)
	b.exec(b.b, `INSERT INTO outpost_pins (link_id, item_id) SELECT $1, id FROM media_items`, b.linkB)
	have := query[[]uuid.UUID](t, b.b, `SELECT array_agg(id) FROM media_items`)
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
				_, _ = b.b.Exec(context.Background(), `UPDATE media_files SET status = $1 WHERE media_item_id = ANY ($2)`, []string{"active", "missing"}[i/30%2], have[i*50%1500:i*50%1500+50])
			}
		}
	}()
	for range 8 {
		out, err := b.wire.share.wantedBy(t.Context(), b.wire.peer, have)
		if err != nil {
			t.Fatal(err)
		}
		if n := len(out.Titles) + len(out.Away); n != len(have) || len(out.Off) != 0 || len(out.Wanted) != len(out.Titles) {
			t.Errorf("of %d titles, %d may be kept, %d are picked, %d are away, %d were taken off", len(have), len(out.Titles), len(out.Wanted), len(out.Away), len(out.Off))
		}
	}
	close(stop)
	<-done
}

// Whoever looks after it from now on takes over the picks, but not somebody's playlist. What
// was copied for that stays.
func TestKeep_AnothersPlaylist(t *testing.T) {
	b := newBox(t, "movie", 100*mb)
	ctx := t.Context()
	heat, ronin, speed := b.film("Heat", mb, ""), b.film("Ronin", mb, ""), b.film("Speed", mb, "")
	list := query[uuid.UUID](t, b.b, `INSERT INTO collections (name, type, user_id) VALUES ('Surprise for Ben', 'playlist', $1) RETURNING id`, b.people["anna"])
	b.exec(b.b, `INSERT INTO collection_items (collection_id, media_item_id, position) VALUES ($1, $2, 1)`, list, heat)
	if err := b.wire.share.PinFor(ctx, b.people["anna"], b.linkB, Pin{Playlist: list}, true); err != nil {
		t.Fatal(err)
	}
	b.pick(ronin)
	b.follow()
	b.wantKept("anna's", "Heat, Ronin")
	b.exec(b.b, `UPDATE link_accounts SET caretaker = false`)
	b.exec(b.b, `UPDATE link_accounts SET caretaker = true WHERE user_id = $1`, b.people["ben"])
	b.exec(b.b, `INSERT INTO collection_items (collection_id, media_item_id, position) VALUES ($1, $2, 2)`, list, speed)
	b.k.pins = heldPins{}
	b.follow()
	b.wantKept("ben looks after it now", "Heat, Ronin")
	picks, err := b.k.Picks(ctx, b.people["ben"], itemlabel.Filter{})
	if err != nil || len(picks) != 1 || picks[0].Title != "Ronin" {
		t.Errorf("his picks: %+v, %v", picks, err)
	}
	b.exec(b.b, `DELETE FROM collections`)
	b.follow()
	b.wantKept("the playlist is deleted", "Heat, Ronin")
	if err := b.k.TakeOff(ctx, b.people["ben"], b.here("Heat")); err != nil {
		t.Fatal(err)
	}
	b.follow()
	b.wantKept("and he takes it off", "Ronin")
}

// A pick can be taken off while its drive is away on the main server.
func TestKeep_TakenOffWhileAway(t *testing.T) {
	b := newBox(t, "show", 100*mb)
	ctx := t.Context()
	lost, dark := b.series("Lost", 1, 2), b.series("Dark", 1, 2)
	b.pick(lost[""], dark["1"])
	b.follow()
	here := b.here("Lost")
	b.exec(b.b, `UPDATE media_files SET status = 'missing', missing_since = now()`)
	b.exec(b.b, `UPDATE media_items SET deleted_at = now(), updated_at = now()`)
	b.follow()
	folders := func() int { d, _ := b.k.folders(); return len(d) }
	if n := folders(); n != 6 {
		t.Fatalf("%d of 6 copies are left while the drive is away", n)
	}
	b.k.pins = heldPins{}
	picks, err := b.k.Picks(ctx, b.people["anna"], itemlabel.Filter{})
	if err != nil || len(picks) != 2 || !picks[0].Unknown || picks[0].Title != "" || picks[0].ID != here {
		t.Errorf("the page lists %+v, %v", picks, err)
	}
	if err := b.k.TakeOff(ctx, b.people["anna"], here); err != nil {
		t.Fatal(err)
	}
	b.follow()
	if n := folders(); n != 2 {
		t.Errorf("%d copies are left, want the 2 of the other show", n)
	}
	b.exec(b.b, `UPDATE media_files SET status = 'active', missing_since = NULL`)
	b.exec(b.b, `UPDATE media_items SET deleted_at = NULL, updated_at = now()`)
	b.follow()
	b.wantKept("the drive is back", "Dark 1x1, Dark 1x2")
}

// A pick that waits for room gets it as soon as there is some.
func TestKeep_RoomComesFree(t *testing.T) {
	b := newBox(t, "movie", 50*mb)
	a, c := b.film("A", 30*mb, ""), b.film("C", 30*mb, "")
	b.pick(a)
	b.follow()
	b.playing[b.here("A")] = true
	b.takeOff(a)
	b.pick(c)
	for range 3 {
		b.follow()
	}
	b.wantKept("A is being watched", "A")
	clear(b.playing)
	b.work()
	b.wantKept("and is over", "C")
}

// What was half copied before an update is still there after it.
func TestKeep_HalfCopiedAcrossAnUpdate(t *testing.T) {
	b := newBox(t, "movie", 500*mb)
	b.pick(b.film("Heat", 100*mb, ""))
	b.wire.edit = func(path string, body []byte) []byte {
		if strings.HasPrefix(path, pathFiles) {
			return body[:len(body)*3/4]
		}
		return body
	}
	b.sync.Sync(t.Context())
	b.k.step(t.Context())
	done := func() int64 { return query[int64](t, b.a, `SELECT COALESCE(sum(done), 0) FROM outpost_files`) }
	if done() < 70*mb {
		t.Fatalf("%d MB are there", done()/mb)
	}
	b.exec(b.a, `DELETE FROM outpost_wanted`) // the migration does that
	b.start()
	b.work()
	if done() < 70*mb {
		t.Error("it was thrown away before anybody said what is picked")
	}
	b.wire.edit = nil
	b.exec(b.a, `UPDATE outpost_titles SET retry_at = NULL`)
	b.follow()
	b.wantKept("afterwards", "Heat")
}

// More than an outpost can have is refused, and what is there stays.
func TestShare_TooManyPicks(t *testing.T) {
	b := newBox(t, "movie", 100*mb)
	b.pick(b.film("Heat", mb, ""))
	b.exec(b.b, `INSERT INTO media_items (library_id, type, title, sort_title) SELECT $1, 'movie', 'Film ' || n, 'Film ' || n FROM generate_series(1, $2) n`, b.lib, maxPins)
	b.exec(b.b, `INSERT INTO outpost_pins (link_id, item_id) SELECT $1, id FROM media_items WHERE title LIKE 'Film %' AND title <> 'Film 1'`, b.linkB)
	one := query[uuid.UUID](t, b.b, `SELECT id FROM media_items WHERE title = 'Film 1'`)
	b.exec(b.b, `INSERT INTO media_files (media_item_id, file_path, file_size) VALUES ($1, '/x', 5)`, one)
	if err := b.wire.share.PinFor(t.Context(), b.people["anna"], b.linkB, Pin{Item: one}, true); !errors.Is(err, ErrTooManyPins) {
		t.Errorf("one too many: %v", err)
	}
	if n := query[int](t, b.b, `SELECT count(*) FROM outpost_pins`); n != maxPins {
		t.Errorf("%d are picked", n)
	}
}

// Copying goes on where it stopped, also after the connection or the power was cut.
func TestKeep_Resumes(t *testing.T) {
	b := newBox(t, "movie", 1000*mb)
	heat := b.film("Heat", 150*mb, "")
	b.pick(heat)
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
	b.pick(heat)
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
	b.pick(ronin)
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
	b.pick(b.film("Speed", 2*mb, ""))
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

// When the disk is full, nothing is deleted to make room: a new pick waits.
func TestKeep_Room(t *testing.T) {
	b := newBox(t, "movie", 100*mb)
	id := map[string]uuid.UUID{}
	for _, n := range []string{"A", "B", "C", "D", "E"} {
		id[n] = b.film(n, 25*mb, "")
	}
	b.pick(id["A"], id["B"], id["C"], id["D"])
	b.follow()
	b.wantKept("full", "A, B, C, D")
	b.exec(b.a, `INSERT INTO watch_progress (user_id, media_id, position_ms, duration_ms, last_event_at, last_completed_at) VALUES ($1, $2, 60000, 60000, now(), now())`, b.people["anna"], b.here("B"))
	b.pick(id["E"])
	b.follow()
	b.wantKept("another pick", "A, B, C, D")
	s, err := b.k.Shelf(t.Context(), b.people["anna"], itemlabel.Filter{})
	if err != nil || s.LeftCount != 1 || len(s.Left) != 1 || s.Left[0].Title != "E" || s.Left[0].Problem != problemNoRoom {
		t.Errorf("the page says that there's no room for %+v, %v", s.Left, err)
	}
	watched := func(who string) (out string) {
		s, _ := b.k.Shelf(t.Context(), b.people[who], itemlabel.Filter{})
		for _, k := range s.Kept {
			if k.Watched {
				out += k.Title
			}
		}
		return out
	}
	if watched("anna") != "B" || watched("ben") != "" {
		t.Errorf("anna has watched %q, says her page, and ben %q", watched("anna"), watched("ben"))
	}
	b.takeOff(id["B"])
	b.follow()
	b.wantKept("one was taken off", "A, C, D, E")

	// The caretaker allows less than the picks take: that is their decision.
	b.playing[b.here("A")], b.playing[b.here("C")] = true, true
	b.exec(b.a, `UPDATE outpost_box SET limit_bytes = $1`, 60*mb)
	if err := b.k.Load(t.Context()); err != nil {
		t.Fatal(err)
	}
	b.follow()
	b.wantKept("less space, and two are being watched", "A, C, E")
	clear(b.playing)
	b.work()
	b.wantKept("when they are done", "A, E")
}

// What somebody may no longer have is off the disk at once.
func TestKeep_EndsWithAccess(t *testing.T) {
	b := newBox(t, "movie", 1000*mb)
	films := b.library(b.b, "movie")
	heat, bear, home := b.film("Heat", mb, ""), b.film("Bear", mb, ""), b.add(b.b, films, "movie", "Home", nil, 0, "")
	b.file(home, mb)
	b.pick(heat, bear, home)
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
	b.pick(heat)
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
	b.pick(b.film("Heat", mb, ""))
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
	b.pick(b.film("Heat", mb, ""))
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
	big := b.film("Long", 35*mb, `content_rating = 'PG'`)
	b.pick(heat, bear, uhd, big)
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
	s, err := b.k.Shelf(ctx, b.people["kid"], kid)
	if err != nil {
		t.Fatal(err)
	}
	if names(s.Kept) != "Bear Dune" || s.Hidden != 1 || s.HiddenBytes != 2*mb || s.Titles != 3 || s.Bytes != 6*mb {
		t.Errorf("the kid sees %q and %d hidden with %d bytes, of %d", names(s.Kept), s.Hidden, s.HiddenBytes, s.Titles)
	}
	if names(s.Left) != "Long" || s.Left[0].Problem != problemNoRoom {
		t.Errorf("no room for %+v", s.Left)
	}
	if len(s.Devices) != 1 || names(s.Devices[0].Fails) != "Dune" {
		t.Errorf("devices: %+v", s.Devices)
	}
	if ok, err := b.k.LabelDevice(ctx, s.Devices[0].ID, " Bedroom\nTV "); !ok || err != nil {
		t.Errorf("a name for it: %v %v", ok, err)
	}
	if s, _ = b.k.Shelf(ctx, b.people["kid"], kid); s.Devices[0].Label != "Bedroom TV" {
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
	if got := hours(); got != "" {
		t.Errorf("no hours any more: %q", got)
	}

	// Without hours of their own, a profile has those of its account on both servers.
	b.exec(b.b, `INSERT INTO user_watch_limit (user_id, daily_limit_minutes) VALUES ($1, 45)`, b.people["anna"])
	b.follow()
	for name, p := range map[string]*pgxpool.Pool{"the main server": b.b, "the outpost": b.a} {
		for who, want := range map[string]int{"anna": 45, "kid": 45, "ben": 0} {
			limit, err := watchlimit.NewStore(p).GetPolicy(t.Context(), b.people[who])
			if err != nil || deref(limit.DailyLimitMinutes) != want {
				t.Errorf("on %s, %s has %d minutes, %v; want %d", name, who, deref(limit.DailyLimitMinutes), err, want)
			}
		}
	}
	// And cleared ones are hours of their own.
	b.exec(b.b, `INSERT INTO user_watch_limit (user_id) VALUES ($1)`, kid)
	b.follow()
	if limit, err := watchlimit.NewStore(b.a).GetPolicy(t.Context(), kid); err != nil || limit.Restricted() {
		t.Errorf("the admin took the limit off the profile: %+v, %v", limit, err)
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

// Copying, looking at the main server and people using the page go on at the same time.
func TestKeep_AllAtOnce(t *testing.T) {
	b := newBox(t, "movie", 60*mb)
	var films []uuid.UUID
	for i := range 12 {
		films = append(films, b.film(fmt.Sprintf("Film %02d", i), 4*mb+i, `content_rating = 'PG'`))
	}
	b.pick(films...)
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	ran := make(chan struct{})
	go func() {
		defer close(ran)
		b.k.Run(ctx)
	}()
	b.sync.Sync(ctx)
	var all sync.WaitGroup
	for _, f := range []func(i int) error{
		func(int) error { b.sync.Sync(ctx); return nil },
		func(int) error { _, err := b.k.Shelf(ctx, b.people["anna"], itemlabel.Filter{}); return err },
		func(i int) error {
			if i%2 == 1 {
				return b.k.Pin(ctx, b.people["anna"], b.here("Film 11"))
			}
			return b.k.TakeOff(ctx, b.people["anna"], b.here("Film 11"))
		},
		func(i int) error { return b.k.SetRules(ctx, Rules{Kbps: ptr(int32(1_000_000 + i))}) },
		func(i int) error {
			b.k.Saw(ctx, "web", fmt.Sprint("Browser ", i%3), "192.168.1.4", "videoDecoder=h264")
			b.k.tick(ctx)
			_, err := b.k.Kept(ctx, b.here("Film 01"))
			return err
		},
	} {
		all.Go(func() {
			for i := range 12 {
				if err := f(i); err != nil {
					t.Errorf("%v", err)
				}
			}
		})
	}
	all.Wait()
	b.sync.Sync(ctx)
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		if n := query[int](t, b.a, `SELECT count(*) FROM outpost_titles WHERE kept`); n == 12 {
			break
		} else if time.Now().After(deadline) {
			t.Fatalf("%d of 12 films are kept", n)
		}
	}
	stop()
	<-ran
	if n := strings.Count(b.kept(), "Film"); n != 12 {
		t.Errorf("%d films play from the disk", n)
	}
}

func (b *box) picture(name string) {
	b.t.Helper()
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 200, 300)), nil); err != nil {
		b.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(b.folder, name), buf.Bytes(), 0o600); err != nil {
		b.t.Fatal(err)
	}
}

// The artwork of what is kept is on the disk too, also of the show it's in, and stays.
func TestKeep_Artwork(t *testing.T) {
	b := newBox(t, "show", 100*mb)
	lost := b.series("Lost", 1, 1)
	for name, id := range map[string]uuid.UUID{"show.jpg": lost[""], "episode.jpg": lost["1x1"]} {
		b.picture(name)
		b.exec(b.b, `UPDATE media_items SET poster_path = $2, updated_at = now() WHERE id = $1`, id, name)
	}
	b.pick(lost["1x1"])
	b.follow()
	b.wantKept("an episode", "Lost 1x1")
	b.wire.down = true
	for _, title := range []string{"Lost", "Lost 1x1"} {
		rel := query[string](t, b.a, `SELECT poster_path FROM media_items WHERE title = $1`, title)
		if err := b.art.Ensure(t.Context(), rel); err != nil {
			t.Errorf("the picture of %s, offline: %v", title, err)
		}
		old := time.Now().Add(-60 * 24 * time.Hour)
		if err := os.Chtimes(filepath.Join(b.art.Dir(), filepath.FromSlash(rel)), old, old); err != nil {
			t.Fatal(err)
		}
	}
	b.art.swept = time.Time{}
	b.sync.Sync(t.Context()) // sweeps old pictures once a day
	for _, title := range []string{"Lost", "Lost 1x1"} {
		if _, err := os.Stat(filepath.Join(b.art.Dir(), filepath.FromSlash(query[string](t, b.a, `SELECT poster_path FROM media_items WHERE title = $1`, title)))); err != nil {
			t.Errorf("the picture of %s after two months: %v", title, err)
		}
	}
}

// Anybody who can write to a library folder can put a link there that leads to a file of the
// server's own. It isn't sent, whatever its name is.
func TestShare_PlantedLinks(t *testing.T) {
	b := newBox(t, "movie", 100*mb)
	secret := filepath.Join(t.TempDir(), ".env")
	if err := os.WriteFile(secret, []byte("SECRET_KEY=hunter2"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, filepath.Join(b.folder, "probe")); err != nil {
		t.Skip("no symbolic links here:", err)
	}
	real := b.film("Real", mb, "")
	b.exec(b.b, `UPDATE media_files SET video_codec = 'h264'`)
	hash := func(item uuid.UUID) string {
		return query[string](t, b.b, `SELECT file_path FROM media_files WHERE media_item_id = $1`, item)
	}
	// One that never was a film, one that was when it was scanned, and an honest one.
	planted, swapped, honest := b.film("Planted", 18, ""), b.film("Swapped", 18, ""), b.film("Honest", mb, "")
	b.exec(b.b, `UPDATE media_files SET video_codec = NULL, audio_codec = NULL WHERE media_item_id = $1`, planted)
	for _, id := range []uuid.UUID{swapped, honest} {
		b.exec(b.b, `UPDATE media_files SET video_codec = 'h264', file_hash = $2 WHERE media_item_id = $1`, id, hashOf(t, hash(id)))
	}
	target := filepath.Join(t.TempDir(), "honest.mkv")
	if err := os.Rename(hash(honest), target); err != nil {
		t.Fatal(err)
	}
	for id, to := range map[uuid.UUID]string{planted: secret, swapped: secret, honest: target} {
		_ = os.Remove(hash(id))
		if err := os.Symlink(to, hash(id)); err != nil {
			t.Fatal(err)
		}
	}
	b.pick(real, planted, swapped, honest)
	b.follow()
	b.wantKept("only films", "Honest, Real")
	for _, id := range []uuid.UUID{planted, swapped} {
		file := query[uuid.UUID](t, b.b, `SELECT id FROM media_files WHERE media_item_id = $1`, id)
		res, err := b.wire.Do(t.Context(), uuid.Nil, http.MethodGet, pathFiles+"/"+file.String(), nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(res.Body)
		if res.StatusCode != http.StatusNotFound || bytes.Contains(body, []byte("hunter2")) || res.Header.Get("ETag") != "" {
			t.Errorf("asked for directly: %d %s", res.StatusCode, body)
		}
	}
}

func hashOf(t *testing.T, path string) string {
	t.Helper()
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	h, err := scanner.HashFile(t.Context(), path, fi)
	if err != nil {
		t.Fatal(err)
	}
	return *h
}

// A drive that is unplugged on the main server for a day doesn't cost the copies.
func TestKeep_AwayOnTheMainServer(t *testing.T) {
	b := newBox(t, "movie", 1000*mb)
	heat, bear := b.film("Heat", 2*mb, ""), b.film("Bear", mb, "")
	b.pick(heat, bear)
	b.follow()
	b.wantKept("at first", "Bear, Heat")
	disk := func() int {
		dirs, _ := b.k.folders()
		return len(dirs)
	}
	b.exec(b.b, `UPDATE media_files SET status = 'missing', missing_since = now() WHERE media_item_id = $1`, heat)
	b.exec(b.b, `UPDATE media_items SET deleted_at = now(), updated_at = now() WHERE id = $1`, heat)
	b.follow()
	if got := b.sees(b.people["anna"]); got != "Bear" {
		t.Errorf("while its drive is away: %s", got)
	}
	if disk() != 2 {
		t.Fatal("the copy was deleted")
	}
	if s, err := b.k.Shelf(t.Context(), b.people["anna"], itemlabel.Filter{}); err != nil || s.Bytes != 3*mb {
		t.Errorf("the page counts %d bytes, %v", s.Bytes, err)
	}
	b.exec(b.b, `UPDATE media_files SET status = 'active', missing_since = NULL`)
	b.exec(b.b, `UPDATE media_items SET deleted_at = NULL, updated_at = now()`)
	b.wire.count("")
	b.follow()
	b.wantKept("the drive is back", "Bear, Heat")
	if n := b.wire.count("GET " + pathFiles); n != 0 {
		t.Errorf("%d files were copied again", n)
	}

	// The box hides a title for a moment while another takes its place.
	b.exec(b.a, `UPDATE media_items SET deleted_at = now() WHERE title = 'Bear'`)
	b.work()
	if disk() != 2 {
		t.Error("a title that is being replaced in the catalog was removed")
	}
	b.exec(b.a, `UPDATE media_items SET deleted_at = NULL`)

	// And given up for good.
	b.exec(b.b, `DELETE FROM media_items WHERE id = $1`, heat)
	b.follow()
	b.wantKept("given up", "Bear")
}

// A new pick never pushes out an old one, and one that doesn't fit leaves the room to others.
func TestKeep_OldPicksStay(t *testing.T) {
	b := newBox(t, "movie", 100*mb)
	old, more, small := b.film("Old", 60*mb, ""), b.film("New", 61*mb, ""), b.film("Small", 20*mb, "")
	b.pick(old)
	b.follow()
	b.pick(more)
	b.follow()
	b.wantKept("the new one doesn't fit", "Old")
	b.pick(small)
	b.follow()
	b.wantKept("room for something small", "Old, Small")
	b.takeOff(old)
	b.follow()
	b.wantKept("once the old one is taken off", "New, Small")
}

// When a TV turns up that can't play the version that is here, another one comes. Until
// then the one from before plays.
func TestKeep_AnotherVersionForAnotherTV(t *testing.T) {
	b := newBox(t, "movie", 1000*mb)
	ctx := t.Context()
	film := b.film("Heat", 40*mb, "")
	b.exec(b.b, `UPDATE media_files SET video_codec = 'hevc', container = 'mkv', resolution_w = 3840, resolution_h = 2160, hdr_type = 'hdr10', video_bit_depth = 10, audio_codec = 'aac'`)
	small := filepath.Join(b.folder, "small.mkv")
	if err := os.WriteFile(small, bytes.Repeat([]byte("s"), 4*mb), 0o600); err != nil {
		t.Fatal(err)
	}
	b.exec(b.b, `INSERT INTO media_files (media_item_id, file_path, file_size, container, video_codec, audio_codec, resolution_w, resolution_h, bitrate)
		VALUES ($1, $2, $3, 'mkv', 'h264', 'aac', 1920, 1080, 1000)`, film, small, 4*mb)
	b.pick(film)
	if err := b.k.SetSpeed(ctx, Speed{HD: 2, UHD: 0.2, At: time.Now()}); err != nil {
		t.Fatal(err)
	}
	size := func() int64 {
		return query[int64](t, b.a, `SELECT COALESCE(sum(file_size), 0) FROM media_files WHERE file_path NOT LIKE 'link://%'`)
	}
	b.follow()
	if size() != 40*mb {
		t.Fatalf("with no TV known, %d MB", size()/mb)
	}
	b.k.Saw(ctx, "webos", "LG TV", "192.168.1.7", "videoDecoder=h264,audioDecoder=aac,protocols=mkv,maxWidth=1920,maxHeight=1080")
	b.wire.edit = func(path string, body []byte) []byte { // half of it arrives
		if strings.HasPrefix(path, pathFiles) {
			return body[:len(body)/2]
		}
		return body
	}
	b.work()
	if size() != 40*mb {
		t.Errorf("while the other one is copied, %d MB play", size()/mb)
	}
	b.wire.edit = nil
	b.exec(b.a, `UPDATE outpost_titles SET retry_at = NULL`)
	b.work()
	if size() != 4*mb {
		t.Errorf("for that TV, %d MB", size()/mb)
	}
	if files, _ := os.ReadDir(b.k.dirOf(b.here("Heat"))); len(files) != 1 {
		t.Errorf("%d files are left of it", len(files))
	}
	b.wire.count("")
	b.follow()
	if n := b.wire.count(pathFiles); n != 0 {
		t.Errorf("it is copied over and over: %d requests", n)
	}
}

// Both versions don't fit: then the old one goes first.
func TestKeep_AnotherVersionWithoutRoom(t *testing.T) {
	b := newBox(t, "movie", 50*mb)
	film := b.film("Heat", 40*mb, "")
	b.pick(film)
	b.follow()
	b.wantKept("the only one", "Heat")
	better := filepath.Join(b.folder, "better.mkv")
	if err := os.WriteFile(better, bytes.Repeat([]byte("b"), 30*mb), 0o600); err != nil {
		t.Fatal(err)
	}
	b.exec(b.b, `DELETE FROM media_files`)
	b.exec(b.b, `INSERT INTO media_files (media_item_id, file_path, file_size, container, video_codec) VALUES ($1, $2, $3, 'mkv', 'h264')`, film, better, 30*mb)
	b.follow()
	b.wantKept("replaced by another file", "Heat")
	if got := query[int64](t, b.a, `SELECT sum(done) FROM outpost_files`); got != 30*mb {
		t.Errorf("%d MB are on the disk", got/mb)
	}
}

// Whatever doesn't play from the disk right now isn't listed offline either.
func TestKeep_ReplacedAndNotHereYet(t *testing.T) {
	b := newBox(t, "movie", 1000*mb)
	heat := b.film("Heat", 3*mb, "")
	b.pick(heat)
	b.follow()
	if got := b.offline("anna"); got != "Heat" {
		t.Fatalf("offline: %q", got)
	}
	b.file(heat, 5*mb)
	b.online = false // the catalog came, and then the connection went
	b.k.tick(t.Context())
	b.sync.Sync(t.Context())
	b.k.relabel(t.Context())
	if got := b.offline("anna"); got != "" {
		t.Errorf("listed offline, and doesn't play: %q", got)
	}
	if ok, err := b.k.Kept(t.Context(), b.here("Heat")); ok || err != nil {
		t.Errorf("it is said to be here: %v %v", ok, err)
	}
	b.online = true
	b.k.tick(t.Context())
	b.follow()
	b.wantKept("copied again", "Heat")

	// Only touched there: another time, the same film.
	path := query[string](t, b.b, `SELECT file_path FROM media_files`)
	if err := os.Chtimes(path, time.Now(), time.Now().Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	b.exec(b.b, `INSERT INTO subtitle_stream_offsets (file_id, stream_index, offset_ms) SELECT id, 3, 100 FROM media_files`)
	b.wire.count("")
	b.follow()
	if n := b.wire.count("GET " + pathFiles); n != 0 {
		t.Errorf("a film that was only touched is copied again (%d requests)", n)
	}
	if n := query[int](t, b.a, `SELECT count(*) FROM subtitle_stream_offsets`); n != 1 {
		t.Error("what changed about it didn't come")
	}
}

// A folder with somebody else's films isn't taken over, or emptied, without asking.
func TestKeep_AnothersDisk(t *testing.T) {
	b := newBox(t, "movie", 1000*mb)
	b.pick(b.film("Heat", mb, ""))
	dir := filepath.Join(t.TempDir(), "shared")
	theirs := filepath.Join(dir, uuid.NewString())
	if err := os.MkdirAll(theirs, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, mark := range []string{"", uuid.NewString()} {
		if mark != "" {
			_ = os.WriteFile(filepath.Join(dir, diskFile), []byte(mark), 0o600)
		}
		b.exec(b.a, `UPDATE outpost_box SET disk_id = ''`)
		b.k.cfg.Dir = dir
		b.start()
		b.follow()
		if _, err := os.Stat(theirs); err != nil || b.k.disk != DiskOther {
			t.Fatalf("mark %q: problem %q, their films: %v", mark, b.k.disk, err)
		}
	}
	if err := b.k.NewDisk(t.Context()); err != nil {
		t.Fatal(err)
	}
	b.follow()
	b.wantKept("after asking", "Heat")
	if _, err := os.Stat(theirs); !errors.Is(err, os.ErrNotExist) {
		t.Error("it didn't start over")
	}
}

// Copying stops soon after the hours for it end, also when it is slow.
// Copying waits while somebody watches something from the main server.
func TestKeep_WaitsForWhoIsWatching(t *testing.T) {
	b := newBox(t, "movie", 1000*mb)
	b.pick(b.film("Heat", 40*mb, ""), b.film("Alien", mb, ""))
	if err := b.k.SetRules(t.Context(), Rules{Kbps: ptr(int32(40_000))}); err != nil {
		t.Fatal(err)
	}
	began := time.Now()
	b.k.cfg.Busy = func() bool { return time.Since(began) > time.Second } // they begin in the middle of it
	b.follow()
	if d := time.Since(began); d > 7*time.Second {
		t.Errorf("it went on for %s", d)
	}
	if done := query[int64](t, b.a, `SELECT done FROM outpost_files`); done == 0 || done >= 40*mb {
		t.Errorf("%d bytes are there", done)
	}
	b.wantKept("while somebody watches", "")
	b.k.cfg.Busy = func() bool { return false }
	if err := b.k.SetRules(t.Context(), Rules{}); err != nil {
		t.Fatal(err)
	}
	b.work()
	b.wantKept("afterwards", "Alien, Heat")
}

func TestKeep_StopsWithTheHour(t *testing.T) {
	b := newBox(t, "movie", 1000*mb)
	b.pick(b.film("Heat", 40*mb, ""))
	if err := b.k.SetRules(t.Context(), Rules{From: ptr(int16(0)), Until: ptr(int16(60)), Kbps: ptr(int32(40_000))}); err != nil {
		t.Fatal(err)
	}
	began := time.Now()
	b.k.cfg.now = func() time.Time { // 0:59:59 and so on
		return time.Date(2026, 12, 30, 0, 59, 59, 0, time.Local).Add(time.Since(began))
	}
	b.follow()
	if d := time.Since(began); d > 7*time.Second {
		t.Errorf("it went on for %s", d)
	}
	if done := query[int64](t, b.a, `SELECT done FROM outpost_files`); done == 0 || done >= 40*mb {
		t.Errorf("%d bytes are there", done)
	}
	b.wantKept("past the hour", "")
}

// Over a slow line it is copied in pieces, for whoever begins to watch meanwhile.
func TestKeep_InPiecesOverASlowLine(t *testing.T) {
	t.Parallel()
	b := newBox(t, "movie", 100*mb)
	film := b.film("Alien", mb, "")
	b.follow()
	b.k.cfg.Piece = func(uuid.UUID) int64 { return 300_000 }
	b.pick(film)
	b.wire.count("")
	b.follow()
	b.work()
	if n := b.wire.count("GET " + pathFiles); n != 4 {
		t.Errorf("%d requests for 1 MB", n)
	}
	b.wantKept("in pieces", "Alien")
}
