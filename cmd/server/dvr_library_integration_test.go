//go:build integration

// DVR recordings in the library, against a real Postgres, through the
// production adapters, media service, scanner, DVR importer and library routes:
//
//   - every finished recording has a library item of its own, so Watch on the
//     Recordings page opens that recording, whatever shares its title;
//   - an import that is tried again doesn't leave a second item;
//   - a capture that is still running isn't in the library yet;
//   - the DVR library's page lists the recordings, with the paging, sorting,
//     letters and filters of any other library;
//   - recordings that a release up to 3.2.1 put on one item are split up at the
//     next scan, and the links of those a scan has moved are put right;
//   - what was filed once stays there when the folder is renamed.
//
// Run with: go test -tags "dev integration" ./cmd/server/ -run Integration_DVRLibrary
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/onscreen/onscreen/internal/api/middleware"
	v1 "github.com/onscreen/onscreen/internal/api/v1"
	"github.com/onscreen/onscreen/internal/auth"
	"github.com/onscreen/onscreen/internal/db/gen"
	"github.com/onscreen/onscreen/internal/domain/library"
	"github.com/onscreen/onscreen/internal/domain/media"
	"github.com/onscreen/onscreen/internal/livetv"
)

type dvrLibraryFixture struct {
	*sizeFixture
	svc      *media.Service
	importer *dvrMediaCreator
	routes   http.Handler
	user     uuid.UUID
	channel  uuid.UUID
}

func newDVRLibraryFixture(t *testing.T) *dvrLibraryFixture {
	t.Helper()
	f := newSizeFixture(t, "dvr")
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	a, la := &mediaAdapter{q: f.q}, &libraryAdapter{q: f.q}
	svc := media.NewService(a, a, logger)
	h := v1.NewLibraryHandler(library.NewService(la, la, nil, logger), logger).WithMedia(svc).WithWatchState(f.q)
	r := chi.NewRouter()
	r.Get("/libraries/{id}/items", h.Items)
	r.Get("/libraries/{id}/items/letters", h.ItemLetters)
	r.Get("/libraries/{id}/items/position", h.ItemPosition)
	r.Get("/libraries/{id}/random", h.Random)
	r.Get("/libraries/{id}/years", h.Years)
	out := &dvrLibraryFixture{sizeFixture: f, svc: svc, importer: &dvrMediaCreator{svc: svc}, routes: r}
	user, err := f.q.CreateUser(context.Background(), gen.CreateUserParams{Username: "dvr-" + uuid.NewString()[:8]})
	if err != nil {
		t.Fatal(err)
	}
	out.user = user.ID
	var tuner uuid.UUID
	f.one(&tuner, `INSERT INTO tuner_devices (type, name) VALUES ('m3u', 'T') RETURNING id`)
	f.one(&out.channel, `INSERT INTO channels (tuner_id, number, name) VALUES ($1, '1', 'One') RETURNING id`, tuner)
	return out
}

// scanFolder does what the server does for a change in the library's folder, and
// after an import. It returns how many files were new.
func (f *dvrLibraryFixture) scanFolder() int {
	f.t.Helper()
	res, err := f.sc.ScanDirectory(context.Background(), f.lib.ID, f.lib.Type, f.root, []string{f.root})
	if err != nil {
		f.t.Fatal(err)
	}
	return res.New
}

// one reads a single value.
func (f *sizeFixture) one(dst any, sql string, args ...any) {
	f.t.Helper()
	if err := f.pool.QueryRow(context.Background(), sql, args...).Scan(dst); err != nil {
		f.t.Fatalf("%s: %v", sql, err)
	}
}

// testRecording is a row of the recordings table and the file it was captured to.
type testRecording struct {
	id   uuid.UUID
	path string
	p    livetv.DVRMediaItemParams
}

// evening is the 26th of December, 20:00, and days after it.
func evening(days int) time.Time { return time.Date(2026, 12, 26+days, 20, 0, 0, 0, time.Local) }

// record captures a programme: the row is still 'recording' and the file dated
// now. season 0 is a programme without numbers.
func (f *dvrLibraryFixture) record(title, subtitle string, season, episode int32, at time.Time) *testRecording {
	f.t.Helper()
	r := &testRecording{id: uuid.New(), p: livetv.DVRMediaItemParams{LibraryID: f.lib.ID, Title: title, AiredAt: &at}}
	if subtitle != "" {
		r.p.Subtitle = &subtitle
	}
	if season > 0 {
		r.p.SeasonNum, r.p.EpisodeNum = &season, &episode
	}
	r.path = filepath.Join(f.root, fmt.Sprintf("%s - %s [%s].mp4", title, at.UTC().Format("2006-01-02 1504"), r.id.String()[:8]))
	r.p.FilePath = r.path
	writeNow(f.t, r.path, []byte(r.id.String()))
	f.exec(`
		INSERT INTO recordings (id, user_id, channel_id, title, subtitle, season_num, episode_num, status, starts_at, ends_at, file_path)
		VALUES ($1, $2, $3, $4, $5, $6, $7, 'recording', $8, $9, $10)`,
		r.id, f.user, f.channel, title, r.p.Subtitle, r.p.SeasonNum, r.p.EpisodeNum, at, at.Add(time.Hour), r.path)
	return r
}

// finish does what the DVR worker does when the capture has ended.
func (f *dvrLibraryFixture) finish(r *testRecording) {
	f.t.Helper()
	id, err := f.importer.CreateDVRMediaItem(context.Background(), r.p)
	if err != nil {
		f.t.Fatalf("import %s: %v", r.p.Title, err)
	}
	if err := f.q.SetRecordingCompleted(context.Background(), gen.SetRecordingCompletedParams{ID: r.id, ItemID: pgtype.UUID{Bytes: id, Valid: true}}); err != nil {
		f.t.Fatal(err)
	}
}

// settle dates the recording's file back, as if some time had passed.
func settle(t *testing.T, rs ...*testRecording) {
	t.Helper()
	for _, r := range rs {
		past := time.Now().Add(-time.Hour)
		if err := os.Chtimes(r.path, past, past); err != nil {
			t.Fatal(err)
		}
	}
}

// linked is the library item the Recordings page opens for the recording.
func (f *dvrLibraryFixture) linked(r *testRecording) uuid.UUID {
	f.t.Helper()
	var id pgtype.UUID
	f.one(&id, `SELECT item_id FROM recordings WHERE id = $1`, r.id)
	return id.Bytes
}

// wantOwnItems checks that Watch opens each recording: its item is there and
// has the recording's file and no other.
func (f *dvrLibraryFixture) wantOwnItems(when string, rs ...*testRecording) {
	f.t.Helper()
	for _, r := range rs {
		id := f.linked(r)
		if _, err := f.svc.GetItem(context.Background(), id); err != nil {
			f.t.Errorf("%s: the item of %q (%s) is gone", when, r.p.Title, filepath.Base(r.path))
			continue
		}
		files, err := f.svc.GetFiles(context.Background(), id)
		if err != nil {
			f.t.Fatal(err)
		}
		if len(files) != 1 || files[0].FilePath != r.path {
			var on []string
			for _, file := range files {
				on = append(on, filepath.Base(file.FilePath))
			}
			f.t.Errorf("%s: the item of %s has %q", when, filepath.Base(r.path), on)
		}
	}
}

type listedItem struct {
	ID    uuid.UUID `json:"id"`
	Type  string    `json:"type"`
	Title string    `json:"title"`
}

// get requests a route under the library as the fixture's user.
func (f *dvrLibraryFixture) get(route string, data any) (total int64) {
	f.t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/libraries/"+f.lib.ID.String()+route, nil)
	req = req.WithContext(middleware.WithClaims(req.Context(), &auth.Claims{UserID: f.user, IsAdmin: true}))
	rec := httptest.NewRecorder()
	f.routes.ServeHTTP(rec, req)
	body := struct {
		Data any `json:"data"`
		Meta struct {
			Total int64 `json:"total"`
		} `json:"meta"`
	}{Data: data}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); rec.Code != http.StatusOK || err != nil {
		f.t.Errorf("GET %s: %d %s", route, rec.Code, bytes.TrimSpace(rec.Body.Bytes()))
	}
	return body.Meta.Total
}

func (f *dvrLibraryFixture) titles(query string) []string {
	f.t.Helper()
	var items []listedItem
	f.get("/items"+query, &items)
	out := make([]string, 0, len(items))
	for _, it := range items {
		out = append(out, it.Title)
	}
	return out
}

func (f *dvrLibraryFixture) wantTitles(when, query string, want ...string) {
	f.t.Helper()
	if got := f.titles(query); !slices.Equal(got, want) {
		f.t.Errorf("%s: the page lists\n  %q, want\n  %q", when, got, want)
	}
}

func TestIntegration_DVRLibrary_EachRecordingHasItsOwnItem(t *testing.T) {
	type programme struct {
		title, subtitle string
		season, episode int32
		day             int
	}
	for _, tc := range []struct {
		name       string
		programmes []programme
		want       []string // titles, sorted
	}{
		{"episodes of one show",
			[]programme{{"Evening Show", "The Big Day", 2, 5, 0}, {"Evening Show", "The Storm", 2, 6, 1}, {"Evening Show", "", 2, 7, 2}},
			[]string{"Evening Show · S02E05 · The Big Day", "Evening Show · S02E06 · The Storm", "Evening Show · S02E07"}},
		{"a daily programme without numbers",
			[]programme{{"News", "", 0, 0, 0}, {"News", "", 0, 0, 1}, {"News", "", 0, 0, 2}},
			[]string{"News", "News · 2026-12-27", "News · 2026-12-28"}},
		{"one episode, recorded three times on two days",
			[]programme{{"Evening Show", "The Big Day", 2, 5, 0}, {"Evening Show", "The Big Day", 2, 5, 3}, {"Evening Show", "The Big Day", 2, 5, 3}},
			[]string{"Evening Show · S02E05 · The Big Day", "Evening Show · S02E05 · The Big Day · 2026-12-29", "Evening Show · S02E05 · The Big Day · 2026-12-29 20:00"}},
		{"subtitles without numbers",
			[]programme{{"Match Day", "North v South", 0, 0, 0}, {"Match Day", "Match Day", 0, 0, 1}},
			[]string{"Match Day", "Match Day · North v South"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newDVRLibraryFixture(t)
			var rs []*testRecording
			for _, p := range tc.programmes {
				r := f.record(p.title, p.subtitle, p.season, p.episode, evening(p.day))
				f.finish(r)
				rs = append(rs, r)
			}
			f.wantOwnItems("after the import", rs...)
			f.wantTitles("after the import", "", tc.want...)
			settle(t, rs...)
			f.scan()
			f.scan()
			f.wantOwnItems("after two scans", rs...)
			f.wantTitles("after two scans", "", tc.want...)
		})
	}
}

// A film keeps its name and type, which is what TMDB finds it by. TMDB may
// have renamed it and set the year it came out by the time it is recorded
// again, and the second recording is still not the first one's.
func TestIntegration_DVRLibrary_FilmRecordedAgain(t *testing.T) {
	f := newDVRLibraryFixture(t)
	first := f.record("Casablanca", "", 0, 0, evening(0))
	f.finish(first)
	var typ string
	f.one(&typ, `SELECT type FROM media_items WHERE id = $1`, f.linked(first))
	if typ != "movie" {
		t.Errorf("a recorded film has type %q, want movie", typ)
	}
	f.exec(`UPDATE media_items SET title = 'Casablanca', year = 1942, tmdb_id = 289 WHERE id = $1`, f.linked(first))

	second := f.record("Casablanca", "", 0, 0, evening(4))
	f.finish(second)
	settle(t, first, second)
	f.scan()
	f.wantOwnItems("after the second recording", first, second)
	f.wantTitles("after the second recording", "", "Casablanca", "Casablanca · 2026-12-30")
}

func TestIntegration_DVRLibrary_RetriedImport(t *testing.T) {
	f := newDVRLibraryFixture(t)
	r := f.record("News", "", 0, 0, evening(0))
	f.exec(`CREATE FUNCTION refuse() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'refused'; END $$`)
	f.exec(`CREATE TRIGGER refuse BEFORE INSERT ON media_files FOR EACH ROW EXECUTE FUNCTION refuse()`)
	if _, err := f.importer.CreateDVRMediaItem(context.Background(), r.p); err == nil {
		t.Fatal("the import went through although the file couldn't be stored")
	}
	f.exec(`DROP TRIGGER refuse ON media_files`)
	f.finish(r)
	first := f.linked(r)
	f.finish(r) // tried again although it had gone through
	if f.linked(r) != first {
		t.Error("the repeated import made another item")
	}
	f.wantOwnItems("after the retries", r)
	f.wantTitles("after the retries", "", "News")
}

// A scan can run while a programme is being recorded; in a watched library one
// runs seconds after the start. What is there can't be played yet, so the DVR
// worker adds it at the end, and has the folder scanned. That scan is the first to
// find it, for all that waits for something new.
func TestIntegration_DVRLibrary_RunningCaptureIsNotListed(t *testing.T) {
	f := newDVRLibraryFixture(t)
	f.importer.logger = slog.New(slog.DiscardHandler)
	var scanned []int
	f.importer.scan = func(_ context.Context, id uuid.UUID, path string) error {
		if id != f.lib.ID || filepath.Dir(path) != f.root {
			t.Errorf("asked for a scan of %s in library %v", path, id)
		}
		scanned = append(scanned, f.scanFolder())
		return nil
	}
	running, stalled := f.record("Evening Show", "The Big Day", 2, 5, evening(0)), f.record("News", "", 0, 0, evening(0))
	settle(t, stalled)
	f.scan()
	if n := f.scanFolder(); n != 0 {
		t.Errorf("a scan found %d new files", n)
	}
	f.wantTitles("while recording", "")

	f.finish(running)
	f.finish(stalled)
	f.wantOwnItems("after the import", running, stalled)
	f.wantTitles("after the import", "", "Evening Show · S02E05 · The Big Day", "News")
	if !slices.Equal(scanned, []int{1, 1}) || f.scanFolder() != 0 {
		t.Errorf("the scans after the imports found %v new files, want one each", scanned)
	}
	var unread int
	f.one(&unread, `SELECT count(*) FROM media_files WHERE file_hash IS NULL`)
	if unread != 0 {
		t.Errorf("%d recordings weren't read", unread)
	}
}

// What the DVR worker hasn't added, a scan does: recordings from before there was
// a DVR library, ones that failed, and files whose recordings were deleted from
// the list. The scan reads several at a time.
func TestIntegration_DVRLibrary_ScanAddsWhatIsLeft(t *testing.T) {
	f := newDVRLibraryFixture(t)
	early := f.record("Evening Show", "The Big Day", 2, 5, evening(0))
	failed := f.record("Evening Show", "The Storm", 2, 6, evening(1))
	f.exec(`UPDATE recordings SET status = 'completed' WHERE id = $1`, early.id)
	f.exec(`UPDATE recordings SET status = 'failed' WHERE id = $1`, failed.id)
	settle(t, early, failed)
	var deleted []*testRecording
	for range 12 {
		r := f.record("News", "", 0, 0, evening(0))
		f.exec(`DELETE FROM recordings WHERE id = $1`, r.id)
		deleted = append(deleted, r)
	}
	settle(t, deleted...)
	f.scan()
	f.wantOwnItems("after the scan", early)
	if f.linked(failed) != uuid.Nil {
		t.Error("a failed recording got a Watch button")
	}
	want := []string{"Evening Show · S02E05 · The Big Day", "Evening Show · S02E06 · The Storm", "News", "News · 2026-12-26", "News · 2026-12-26 20:00"}
	for n := 2; n <= 10; n++ {
		want = append(want, fmt.Sprintf("News · 2026-12-26 20:00 (%d)", n))
	}
	got := f.titles("")
	sort.Strings(got)
	sort.Strings(want)
	if !slices.Equal(got, want) {
		t.Errorf("the page lists\n  %q, want\n  %q", got, want)
	}
}

// A file that went missing and is found under another name is the same recording.
// Its item was deleted meanwhile, and comes back.
func TestIntegration_DVRLibrary_RenamedFileKeepsItsItem(t *testing.T) {
	f := newDVRLibraryFixture(t)
	r1, r2 := f.record("News", "", 0, 0, evening(0)), f.record("News", "", 0, 0, evening(1))
	f.finish(r1)
	f.finish(r2)
	settle(t, r1, r2)
	f.scan()
	f.exec(`UPDATE media_files SET status = 'missing', missing_since = NOW() WHERE file_path = $1`, r1.path)
	f.exec(`UPDATE media_items SET deleted_at = NOW() WHERE id = $1`, f.linked(r1))
	renamed := filepath.Join(f.root, "News - 2026-12-26 1200 [abcd1234] (2).mp4")
	if err := os.Rename(r1.path, renamed); err != nil {
		t.Fatal(err)
	}
	r1.path = renamed
	f.scan()
	f.wantOwnItems("after the scan", r1, r2)
	f.wantTitles("after the scan", "", "News", "News · 2026-12-27")
}

// A recording can lose its item while its file stays, or comes back. If another
// recording has the title by then, it gets a new item.
func TestIntegration_DVRLibrary_DeletedItemComesBack(t *testing.T) {
	f := newDVRLibraryFixture(t)
	r1, quiz := f.record("News", "", 0, 0, evening(0)), f.record("Quiz", "", 0, 0, evening(0))
	f.finish(r1)
	f.finish(quiz)
	settle(t, r1, quiz)
	f.scan()
	quizItem := f.linked(quiz)
	f.exec(`UPDATE media_items SET deleted_at = NOW() WHERE library_id = $1`, f.lib.ID)
	r2 := f.record("News", "", 0, 0, evening(1))
	f.finish(r2)
	settle(t, r2)
	f.scan()
	f.wantOwnItems("after the scan", r1, r2, quiz)
	f.wantTitles("after the scan", "", "News", "News · 2026-12-26", "Quiz")
	if f.linked(quiz) != quizItem {
		t.Error("the item whose title is free wasn't restored")
	}
}

func TestIntegration_DVRLibrary_Page(t *testing.T) {
	f := newDVRLibraryFixture(t)
	show5 := f.record("Evening Show", "The Big Day", 2, 5, evening(0))
	news := f.record("News", "", 0, 0, evening(1))
	show6 := f.record("Evening Show", "The Storm", 2, 6, evening(2))
	film := f.record("Casablanca", "", 0, 0, evening(3))
	quiz := f.record("1 Question", "", 0, 0, evening(4))
	all := []*testRecording{show5, news, show6, film, quiz}
	for _, r := range all {
		f.finish(r)
	}
	const (
		tShow5, tShow6 = "Evening Show · S02E05 · The Big Day", "Evening Show · S02E06 · The Storm"
	)
	f.wantTitles("by title", "", "1 Question", "Casablanca", tShow5, tShow6, "News")
	f.wantTitles("by title, descending", "?sort=title&sort_dir=desc", "News", tShow6, tShow5, "Casablanca", "1 Question")
	f.wantTitles("newest first", "?sort=created_at&sort_dir=desc", "1 Question", "Casablanca", tShow6, "News", tShow5)
	f.wantTitles("oldest first", "?sort=created_at&sort_dir=asc", tShow5, "News", tShow6, "Casablanca", "1 Question")
	f.wantTitles("second page", "?limit=2&offset=2", tShow5, tShow6)
	f.wantTitles("last page", "?limit=2&offset=4", "News")
	f.wantTitles("past the end", "?limit=2&offset=6")
	var items []listedItem
	if total := f.get("/items?limit=2", &items); total != 5 {
		t.Errorf("total = %d, want 5", total)
	}

	var letters []v1.ItemLetterResponse
	f.get("/items/letters", &letters)
	want := []v1.ItemLetterResponse{{Letter: "#", Count: 1, Offset: 0}, {Letter: "C", Count: 1, Offset: 1}, {Letter: "E", Count: 2, Offset: 2}, {Letter: "N", Count: 1, Offset: 4}}
	if !slices.Equal(letters, want) {
		t.Errorf("letters = %+v, want %+v", letters, want)
	}
	for query, offset := range map[string]int64{"": 3, "&sort=created_at&sort_dir=desc": 2} {
		var pos v1.ItemPositionResponse
		f.get("/items/position?item_id="+f.linked(show6).String()+query, &pos)
		if pos.Offset != offset || pos.Total != 5 {
			t.Errorf("position%s = %+v, want %d of 5", query, pos, offset)
		}
	}

	// One is watched, and one is from another year.
	f.exec(`
		INSERT INTO watch_events (user_id, media_id, event_type, position_ms, duration_ms, occurred_at)
		VALUES ($1, $2, 'scrobble', 3500000, 3600000, NOW())`, f.user, f.linked(news))
	f.exec(`UPDATE media_items SET year = 1942 WHERE id = $1`, f.linked(film))
	f.wantTitles("watched", "?watch=watched", "News")
	f.wantTitles("unwatched", "?watch=unwatched", "1 Question", "Casablanca", tShow5, tShow6)
	f.wantTitles("from the forties", "?year_max=1949", "Casablanca")
	if total := f.get("/items?watch=unwatched&limit=1", &items); total != 4 {
		t.Errorf("total of the unwatched = %d, want 4", total)
	}
	var years []v1.YearCountResponse
	f.get("/years", &years)
	if len(years) != 2 || years[0].Year != 2026 || years[0].Count != 4 || years[1].Year != 1942 {
		t.Errorf("years = %+v, want 4 from 2026 and one from 1942", years)
	}
	picked := map[uuid.UUID]bool{}
	for i := 0; i < 60; i++ {
		var pick v1.RandomItemResponse
		f.get("/random?watch=unwatched", &pick)
		picked[uuid.MustParse(pick.ID)] = true
	}
	if len(picked) != 4 || picked[f.linked(news)] {
		t.Errorf("60 random picks of the unwatched found %d items (the watched one: %v), want the 4", len(picked), picked[f.linked(news)])
	}
}

// oldItem puts the recordings on one library item, as releases up to 3.2.1
// did, each with a file of the given height; Watch opened the best one. A
// recording was added when it had aired, and the item with the first.
func (f *dvrLibraryFixture) oldItem(typ, title string, heights []int, rs ...*testRecording) uuid.UUID {
	f.t.Helper()
	added := evening(-1)
	if len(rs) > 0 {
		added = *rs[0].p.AiredAt
	}
	var item uuid.UUID
	f.one(&item, `INSERT INTO media_items (library_id, type, title, sort_title, year, created_at) VALUES ($1, $2, $3, $3, 2026, $4) RETURNING id`,
		f.lib.ID, typ, title, added)
	for i, r := range rs {
		f.exec(`
			INSERT INTO media_files (media_item_id, file_path, file_size, video_codec, resolution_w, resolution_h, bitrate, duration_ms, created_at)
			VALUES ($1, $2, 1, 'h264', $3, $3, 1000000, 3600000, $4)`, item, r.path, heights[i], *r.p.AiredAt)
		f.exec(`UPDATE recordings SET status = 'completed', item_id = $2 WHERE id = $1`, r.id, item)
	}
	settle(f.t, rs...)
	return item
}

func TestIntegration_DVRLibrary_OldRecordingsAreSplitUp(t *testing.T) {
	f := newDVRLibraryFixture(t)
	hour := func(h int) time.Time { return evening(0).Add(time.Duration(h) * time.Hour) }
	// Two episodes on the item that the first import made.
	a5, a6 := f.record("Evening Show", "The Big Day", 2, 5, hour(0)), f.record("Evening Show", "The Storm", 2, 6, hour(24))
	shared := f.oldItem("episode", "Evening Show", []int{720, 1080}, a5, a6)
	// Three episodes of another that a scan has moved to an item named after
	// the file. The item they're linked to was deleted.
	b1, b2, b3 := f.record("CSI- Miami", "", 1, 1, hour(1)), f.record("CSI- Miami", "", 1, 2, hour(25)), f.record("CSI- Miami", "", 1, 3, hour(49))
	moved := f.oldItem("movie", "CSI- Miami -", []int{1080, 720, 720}, b1, b2, b3)
	f.exec(`UPDATE recordings SET title = 'CSI: Miami' WHERE id = ANY($1)`, []uuid.UUID{b1.id, b2.id, b3.id})
	var gone uuid.UUID
	f.one(&gone, `INSERT INTO media_items (library_id, type, title, sort_title, year, deleted_at) VALUES ($1, 'episode', 'CSI: Miami', 'CSI: Miami', 2026, NOW()) RETURNING id`, f.lib.ID)
	f.exec(`UPDATE recordings SET item_id = $2 WHERE id = ANY($1)`, []uuid.UUID{b1.id, b2.id, b3.id}, gone)
	// A daily programme, whose item an admin has renamed.
	c1, c2 := f.record("News", "", 0, 0, hour(2)), f.record("News", "", 0, 0, hour(26))
	edited := f.oldItem("movie", "Evening News", []int{720, 720}, c1, c2)
	f.exec(`UPDATE media_items SET locked_fields = ARRAY['title'] WHERE id = $1`, edited)
	// A film that TMDB has matched.
	e1, e2 := f.record("Casablanca", "Restored", 0, 0, hour(4)), f.record("Casablanca", "Restored", 0, 0, hour(28))
	f.exec(`UPDATE media_items SET tmdb_id = 289, year = 1942 WHERE id = $1`, f.oldItem("movie", "Casablanca", []int{1080, 720}, e1, e2))
	// Two files that a scan has added, whose recordings are not in the list.
	d1, d2 := f.record("Quiz", "", 0, 0, hour(3)), f.record("Quiz", "", 0, 0, hour(27))
	quiz := f.oldItem("movie", "Quiz -", []int{720, 720}, d1, d2)
	f.exec(`DELETE FROM recordings WHERE item_id = $1`, quiz)
	// A film that isn't a recording, in two versions.
	film := f.oldItem("movie", "Holiday Film", nil)
	for _, name := range []string{"Holiday Film (2026).mkv", "Holiday Film (2026) 4K.mkv"} {
		p := filepath.Join(f.root, name)
		writeOld(t, p, []byte(name))
		f.exec(`INSERT INTO media_files (media_item_id, file_path, file_size) VALUES ($1, $2, 1)`, film, p)
	}
	// The user is half-way through what Watch opened of the first show.
	f.exec(`
		INSERT INTO watch_events (user_id, media_id, event_type, position_ms, duration_ms, occurred_at)
		VALUES ($1, $2, 'stop', 1800000, 3600000, NOW())`, f.user, shared)

	f.scan()
	recordings := []*testRecording{a5, a6, b1, b2, b3, c1, c2, e1, e2}
	f.wantOwnItems("after the scan", recordings...)
	for name, tc := range map[string]struct {
		r    *testRecording
		item uuid.UUID
	}{"the episode Watch opened": {a6, shared}, "the moved episode Watch would open": {b1, moved}} {
		if got := f.linked(tc.r); got != tc.item {
			t.Errorf("%s left its item", name)
		}
	}
	var progress int
	f.one(&progress, `SELECT count(*) FROM user_watch_state WHERE user_id = $1 AND media_id = $2 AND resumable`, f.user, f.linked(a6))
	if progress != 1 {
		t.Error("the watch progress didn't stay with the episode that was watched")
	}
	got := f.titles("")
	want := []string{
		"Casablanca", "Casablanca · Restored", // TMDB's title stays, on the one that Watch opened
		"CSI: Miami · S01E01", "CSI: Miami · S01E02", "CSI: Miami · S01E03",
		"Evening News", // the admin's title stays, on one of the two
		"Evening Show · S02E05 · The Big Day", "Evening Show · S02E06 · The Storm",
		"Holiday Film", "News", "Quiz", "Quiz · 2026-12-27",
	}
	if !slices.Equal(got, want) {
		t.Errorf("the page lists\n  %q, want\n  %q", got, want)
	}
	// A split recording was added when its file was, not just now. (Which of the
	// two News has the admin's title isn't fixed: they are equally good.)
	news := map[bool][]string{false: {"News", "Evening News"}, true: {"Evening News", "News"}}[f.linked(c1) == edited]
	f.wantTitles("newest first", "?sort=created_at&sort_dir=desc", "CSI: Miami · S01E03", "Casablanca · Restored", "Quiz · 2026-12-27", news[1],
		"CSI: Miami · S01E02", "Evening Show · S02E06 · The Storm", "Casablanca", "Quiz", news[0], "CSI: Miami · S01E01", "Evening Show · S02E05 · The Big Day", "Holiday Film")
	files, err := f.svc.GetFiles(context.Background(), film)
	if err != nil || len(files) != 2 {
		t.Errorf("the film in two versions has %d files (%v), want 2", len(files), err)
	}

	before := map[uuid.UUID]uuid.UUID{}
	for _, r := range recordings {
		before[r.id] = f.linked(r)
	}
	f.scan()
	for _, r := range recordings {
		if f.linked(r) != before[r.id] {
			t.Errorf("another scan moved %s", filepath.Base(r.path))
		}
	}
	f.wantTitles("after another scan", "", want...)
}
