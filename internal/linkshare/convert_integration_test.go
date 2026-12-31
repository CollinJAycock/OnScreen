//go:build integration

package linkshare

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/domain/media"
	"github.com/onscreen/onscreen/internal/link"
	"github.com/onscreen/onscreen/internal/mediastore"
	"github.com/onscreen/onscreen/internal/testvalkey"
	"github.com/onscreen/onscreen/internal/transcode"
)

// workshop is a cinema whose other side converts too, with a worker that does what it's told.
type workshop struct {
	*cinema
	conv        *Converter
	here, there *transcode.SessionStore

	mu     sync.Mutex
	jobs   []transcode.TranscodeJob
	killed []string
	made   map[string][]byte // what the worker has made, by its name
	lazy   bool              // it doesn't take jobs
}

func newWorkshop(t *testing.T, kind string) *workshop {
	t.Helper()
	s := &workshop{cinema: newCinema(t, kind), here: transcode.NewSessionStore(testvalkey.New(t)), there: transcode.NewSessionStore(testvalkey.New(t)),
		made: map[string][]byte{
			"index.m3u8":   []byte("#EXTM3U\n#EXTINF:4,\nseg00000.ts\nhttp://evil.example/x.ts\n"),
			"seg00000.ts":  bytes.Repeat([]byte("first "), 200_000),
			"seg00001.ts":  []byte("second"),
			"init.mp4":     []byte("head"),
			"seg00000.m4s": []byte("piece"),
		}}
	s.wire.share.WithConverting(Converting{Sessions: s.there,
		Send: func(w http.ResponseWriter, r *http.Request, _ *transcode.Session, part string) {
			s.mu.Lock()
			b, ok := s.made[part]
			s.mu.Unlock()
			if !ok {
				http.Error(w, "not yet", http.StatusServiceUnavailable)
				return
			}
			w.Header().Set("Content-Type", "text/html") // it doesn't get to say so
			_, _ = w.Write(b)
		},
		Head:   func(context.Context, *transcode.Session, string) int { return 1 },
		Kill:   func(id string) { s.mu.Lock(); defer s.mu.Unlock(); s.killed = append(s.killed, id) },
		Most:   func() (int, int, int) { return 1920, 1080, 10_000 },
		Source: func(_ context.Context, file uuid.UUID, _ string) string { return "http://source/" + file.String() },
	})
	if err := s.there.RegisterWorker(t.Context(), transcode.WorkerRegistration{ID: "w", Addr: "there:7073", MaxSessions: 9,
		Capabilities: []string{"h264_nvenc", "hevc_nvenc"}, Features: []string{transcode.WorkerFeatureNightMode, transcode.WorkerFeatureBurnSubtitles}}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	t.Cleanup(func() { cancel(); <-done })
	go func() {
		defer close(done)
		for ctx.Err() == nil {
			s.mu.Lock()
			lazy := s.lazy
			s.mu.Unlock()
			if lazy {
				time.Sleep(20 * time.Millisecond)
				continue
			}
			j, err := s.there.DequeueJob(ctx, "there:7073", time.Second)
			if err != nil || j == nil {
				continue
			}
			s.mu.Lock()
			s.jobs = append(s.jobs, *j)
			s.mu.Unlock()
			_ = s.there.SetWorkerInfo(ctx, j.SessionID, "w", "there:7073", j.PreferHEVC, false)
		}
	}()
	s.p.pause = 0
	s.conv = NewConverter(s.rig.a, s.p, s.here, s.sync.log)
	serve, err := s.p.Listen(t.Context()) // again, with what it has made
	if err != nil {
		t.Fatal(err)
	}
	go serve()
	s.here.WithElsewhere(s.conv.Dispatch)
	return s
}

// begin has somebody start watching a film that has to be converted there.
func (s *workshop) begin(viewer uuid.UUID, film uuid.UUID, change func(j *transcode.TranscodeJob)) (id string, err error) {
	s.t.Helper()
	id = transcode.NewSessionID()
	if err := s.here.Create(s.t.Context(), transcode.Session{ID: id, UserID: viewer, MediaItemID: uuid.New(), CreatedAt: time.Now()}); err != nil {
		s.t.Fatal(err)
	}
	j := transcode.TranscodeJob{SessionID: id, FilePath: s.key(film), Elsewhere: true, Decision: "transcode", StartOffsetSec: 42, Width: 1280, Height: 720,
		BitrateKbps: 4000, AudioCodec: "aac", AudioChannels: 2, AudioStreamIndex: -1}
	if change != nil {
		change(&j)
	}
	_, err = s.here.DispatchJob(s.t.Context(), j)
	return id, err
}

// get fetches something the way a worker's files are fetched.
func (s *workshop) get(method, addr, path string) (int, []byte, http.Header) {
	s.t.Helper()
	host, ok := s.conv.Worker(addr)
	if !ok {
		s.t.Fatalf("%s isn't a linked server's address", addr)
	}
	req, err := http.NewRequestWithContext(s.t.Context(), method, "http://"+host+path, nil)
	if err != nil {
		s.t.Fatal(err)
	}
	res, err := http.DefaultClient.Do(req) //nolint:gosec // this test's own server
	if err != nil {
		s.t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, b, res.Header
}

func (s *workshop) uhd(title string) uuid.UUID {
	film := s.film(title, mb, "")
	s.exec(s.rig.b, `UPDATE media_files SET video_codec = 'hevc', audio_codec = 'dts', hdr_type = 'hdr10', resolution_w = 3840, resolution_h = 2160, duration_ms = 6000000 WHERE media_item_id = $1`, film)
	return film
}

// The other server converts a film as one of this server's workers would, and its files
// come from there as if they were here.
func TestConvert_LikeAWorker(t *testing.T) {
	t.Parallel()
	s := newWorkshop(t, link.KindOutpost)
	film := s.uhd("Alien")
	able, err := s.conv.Able(s.as("anna"), s.key(film))
	if err != nil || !able.Has(transcode.WorkerFeatureNightMode) || able.Has(transcode.WorkerFeatureDVTonemap) || !able.Encodes("hevc") || able.Encodes("av1") || able.Height != 1080 || able.Kbps != 10_000 {
		t.Fatalf("what it can do: %+v, %v", able, err)
	}
	id, err := s.begin(s.people["anna"], film, func(j *transcode.TranscodeJob) {
		j.Height, j.Width, j.BitrateKbps, j.PreferHEVC, j.NightMode, j.OutputTSOffsetSec = 2160, 3840, 50_000, true, true, 42
		j.BurnSubtitle = &transcode.SubtitleBurn{StreamIndex: 4}
	})
	if err != nil {
		t.Fatal(err)
	}
	sess, err := s.here.Get(t.Context(), id)
	if err != nil || sess.WorkerAddr != LinkClient(s.linkA) || !sess.HEVCOutput {
		t.Fatalf("the session here: %+v, %v", sess, err)
	}
	s.mu.Lock()
	if len(s.jobs) != 1 {
		t.Fatalf("%d jobs", len(s.jobs))
	}
	j := s.jobs[0]
	s.mu.Unlock()
	// What the film is like and where it is comes from the server that has it, and its
	// limits count.
	if !strings.HasSuffix(j.FilePath, film.String()+".mkv") || !j.IsHEVC || !j.NeedsToneMap || j.NoAudio || !strings.HasPrefix(j.SourceURL, "http://source/") ||
		j.Width != 1920 || j.Height != 1080 || j.BitrateKbps != 10_000 || j.StartOffsetSec != 42 || j.OutputTSOffsetSec != 42 || !j.PreferHEVC || !j.NightMode || j.BurnSubtitle.StreamIndex != 4 || j.Elsewhere {
		t.Errorf("the job there: %+v", j)
	}
	if code, b, _ := s.get("GET", sess.WorkerAddr, "/segments/"+sess.DirName()+"/index.m3u8"); code != 200 || string(b) != "#EXTM3U\n#EXTINF:4,\nseg00000.ts\n" {
		t.Errorf("the playlist: %d %q", code, b)
	}
	if code, b, h := s.get("GET", sess.WorkerAddr, "/segments/"+sess.DirName()+"/seg00000.ts"); code != 200 || !bytes.Equal(b, s.made["seg00000.ts"]) || strings.Contains(h.Get("Content-Type"), "html") {
		t.Errorf("a piece: %d, %d bytes, %q", code, len(b), h.Get("Content-Type"))
	}
	if code, _, _ := s.get("HEAD", sess.WorkerAddr, "/segments/"+sess.DirName()+"/init.mp4"); code != 200 {
		t.Errorf("is it there: %d", code)
	}
	if code, _, _ := s.get("HEAD", sess.WorkerAddr, "/segments/"+sess.DirName()+"/seg00009.ts"); code != 503 {
		t.Errorf("one that isn't there yet: %d", code)
	}
	if code, b, _ := s.get("GET", sess.WorkerAddr, "/seghead/"+sess.DirName()+"?ext=.ts"); code != 200 || string(b) != "1" {
		t.Errorf("how far it is: %d %q", code, b)
	}
	for _, path := range []string{"/segments/" + sess.DirName() + "/..%2f..%2fetc%2fpasswd", "/segments/" + sess.DirName() + "/other.txt", "/segments/other/seg00000.ts", "/seghead/" + sess.DirName() + "?ext=.exe"} {
		if code, _, _ := s.get("GET", sess.WorkerAddr, path); code < 400 {
			t.Errorf("%s: %d", path, code)
		}
	}
	// The admin there sees who watches what, as one stream.
	cards := 0
	all, _ := s.there.List(t.Context())
	for _, one := range all {
		if one.ParentID == "" {
			cards++
			if one.UserID != s.people["anna"] || one.MediaItemID != film || one.ClientIP != LinkClient(s.wire.peer.ID) || one.LastActivityAt.IsZero() || one.OutputHeight != 1080 {
				t.Errorf("the card: %+v", one)
			}
		}
	}
	if cards != 1 || len(all) != 2 {
		t.Errorf("%d cards of %d sessions", cards, len(all))
	}
	// Nobody who watches the same at home ends it by that.
	if list, _ := s.there.ListByUserItem(t.Context(), s.people["anna"], film); len(list) != 0 {
		t.Errorf("%d sessions would be replaced", len(list))
	}
	if !s.p.Busy() {
		t.Error("an outpost goes on copying meanwhile")
	}
	s.conv.KillSession(id)
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		s.mu.Lock()
		killed := len(s.killed)
		s.mu.Unlock()
		if _, err := s.there.Get(t.Context(), j.SessionID); err != nil && killed == 1 {
			break
		}
		if time.Now().After(end) {
			t.Fatal("it goes on there after everybody has left")
		}
	}
}

// A film in two files is converted as one, and only with its own files.
func TestConvert_InParts(t *testing.T) {
	t.Parallel()
	s := newWorkshop(t, link.KindOutpost)
	film, other := s.uhd("Alien"), s.uhd("Brazil")
	second := uuid.New()
	s.exec(s.rig.b, `INSERT INTO media_files (id, media_item_id, file_path, file_size, video_codec, duration_ms) VALUES ($1, $2, '/films/cd2.mkv', 1, 'hevc', 5000000)`, second, film)
	parts := func(keys ...string) func(j *transcode.TranscodeJob) {
		return func(j *transcode.TranscodeJob) {
			for _, k := range keys {
				j.Parts = append(j.Parts, transcode.SourcePart{FilePath: k})
			}
		}
	}
	key2 := "link://" + s.linkA.String() + "/" + second.String()
	if _, err := s.begin(s.people["anna"], film, parts(s.key(film), key2)); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	j := s.jobs[0]
	s.mu.Unlock()
	if len(j.Parts) != 2 || j.Parts[1].FilePath != "/films/cd2.mkv" || j.Parts[1].DurationMS != 5_000_000 || transcode.PartsDurationSec(j.Parts) != 11_000 {
		t.Errorf("its parts: %+v", j.Parts)
	}
	if _, err := s.begin(s.people["anna"], film, parts(s.key(film), s.key(other))); !errors.Is(err, mediastore.ErrNotFound) {
		t.Errorf("with a part of another film: %v", err)
	}
	if _, err := s.begin(s.people["anna"], film, parts(s.key(film), "/etc/passwd")); err == nil {
		t.Error("with a file from here")
	}
}

// Pieces arrive whole whatever happens to the connection, and an answer that got lost
// doesn't have a film converted twice.
func TestConvert_OverABrokenLink(t *testing.T) {
	t.Parallel()
	s := newWorkshop(t, link.KindOutpost)
	film := s.uhd("Alien")
	id, err := s.begin(s.people["anna"], film, nil)
	if err != nil {
		t.Fatal(err)
	}
	sess, _ := s.here.Get(t.Context(), id)
	set := func(change func()) { s.loose.mu.Lock(); change(); s.loose.mu.Unlock() }
	set(func() { s.loose.after = 500_000 })
	path := "/segments/" + sess.DirName() + "/seg00000.ts"
	s.mu.Lock()
	want := s.made["seg00000.ts"]
	s.mu.Unlock()
	time.AfterFunc(1500*time.Millisecond, func() { set(func() { s.loose.after = 0 }) })
	if code, b, _ := s.get("GET", sess.WorkerAddr, path); code != 200 || !bytes.Equal(b, want) {
		t.Errorf("a connection that breaks in every piece: %d, %d bytes", code, len(b))
	}
	set(func() { s.loose.down = true })
	time.AfterFunc(2*time.Second, func() { set(func() { s.loose.down = false }) })
	if code, b, _ := s.get("GET", sess.WorkerAddr, path); code != 200 || !bytes.Equal(b, want) {
		t.Errorf("a connection that is gone for a while: %d, %d bytes", code, len(b))
	}
	// The same job once more, because nobody heard the answer.
	if _, err := s.here.DispatchJob(t.Context(), transcode.TranscodeJob{SessionID: id, FilePath: s.key(film), Elsewhere: true, StartOffsetSec: 42, Width: 1280, Height: 720,
		BitrateKbps: 4000, AudioCodec: "aac", AudioStreamIndex: -1}); err != nil {
		t.Error(err)
	}
	s.mu.Lock()
	if len(s.jobs) != 1 {
		t.Errorf("%d conversions of one film", len(s.jobs))
	}
	s.mu.Unlock()
	set(func() { s.loose.down = true })
	if _, err := s.begin(s.people["anna"], film, nil); !errors.Is(err, mediastore.ErrOffline) {
		t.Errorf("without a connection: %v", err)
	}
}

// Who may not have something converted there doesn't get it, by any way.
func TestConvert_Refused(t *testing.T) {
	t.Parallel()
	s := newWorkshop(t, link.KindOutpost)
	film := s.uhd("Alien")
	reason := func(err error) string {
		var refused *mediastore.RefusedError
		switch {
		case errors.As(err, &refused):
			return refused.Reason
		case errors.Is(err, mediastore.ErrNotFound):
			return "not found"
		}
		return fmt.Sprint(err)
	}
	both := func(what string, viewer uuid.UUID, want string) {
		t.Helper()
		if _, err := s.conv.Able(WithViewer(t.Context(), viewer), s.key(film)); reason(err) != want {
			t.Errorf("%s: asked, %v", what, err)
		}
		if _, err := s.begin(viewer, film, nil); reason(err) != want {
			t.Errorf("%s: begun, %v", what, err)
		}
	}
	both("a stranger", uuid.New(), "not found")
	both("somebody who may", s.people["anna"], "<nil>")
	id, err := s.begin(s.people["anna"], film, nil)
	if err != nil {
		t.Fatal(err)
	}
	sess, _ := s.here.Get(t.Context(), id)
	s.cinema.mu.Lock()
	s.stopped[s.people["anna"]] = true
	s.cinema.mu.Unlock()
	both("when the admin has stopped them", s.people["anna"], mediastore.RefusedStopped)
	if code, _, _ := s.get("GET", sess.WorkerAddr, "/segments/"+sess.DirName()+"/seg00000.ts"); code != 403 {
		t.Errorf("a piece after that: %d", code)
	}
	if code, _, _ := s.get("GET", sess.WorkerAddr, "/segments/"+sess.DirName()+"/seg00000.ts"); code != 404 {
		t.Errorf("and it has ended: %d", code)
	}
	// A film that is taken away stops for those who are watching it.
	id, err = s.begin(s.people["ben"], film, nil)
	if err != nil {
		t.Fatal(err)
	}
	sess, _ = s.here.Get(t.Context(), id)
	s.exec(s.rig.b, `UPDATE media_items SET deleted_at = now() WHERE id = $1`, film)
	r := s.wire.share.readers(s.wire.peer)
	r.mu.Lock()
	clear(r.may)
	r.mu.Unlock()
	if code, _, _ := s.get("GET", sess.WorkerAddr, "/segments/"+sess.DirName()+"/seg00000.ts"); code != 404 {
		t.Errorf("a piece of a film that is gone: %d", code)
	}
	// Whatever else a server might send.
	for _, body := range []string{"", "{}", `{"name":"x"}`, strings.Repeat("[", 100_000)} {
		res, err := s.loose.Do(t.Context(), s.linkA, "POST", pathConvert, http.Header{headerViewer: {s.people["anna"].String()}}, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		if res.StatusCode != 400 {
			t.Errorf("%.20q: %d", body, res.StatusCode)
		}
	}
}

// Another admin's server has what it may use: so many at a time, and nothing of a library
// that is only to be played as it is.
func TestConvert_LimitsOfAnotherAdmin(t *testing.T) {
	t.Parallel()
	s := newWorkshop(t, link.KindServer)
	films := []uuid.UUID{s.uhd("Alien"), s.uhd("Brazil")}
	s.exec(s.rig.b, `UPDATE links SET max_streams = 5, max_conversions = 1`)
	refused := func(err error, reason string) bool {
		var r *mediastore.RefusedError
		return errors.As(err, &r) && r.Reason == reason
	}
	one, two := uuid.New(), uuid.New()
	if _, err := s.begin(one, films[0], nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.begin(one, films[0], nil); err != nil {
		t.Errorf("another quality of the same: %v", err)
	}
	if _, err := s.begin(two, films[1], nil); !refused(err, mediastore.RefusedConversions) {
		t.Errorf("a second one: %v", err)
	}
	if _, err := s.conv.Able(WithViewer(t.Context(), two), s.key(films[1])); !refused(err, mediastore.RefusedConversions) {
		t.Errorf("a second one asks: %v", err)
	}
	if f, err := s.store.Open(WithViewer(t.Context(), two), s.key(films[1])); err != nil {
		t.Errorf("as it is: %v", err)
	} else {
		_ = f.Close()
	}
	s.exec(s.rig.b, `UPDATE links SET max_streams = 1, max_conversions = 0`)
	if _, err := s.begin(two, films[1], nil); !refused(err, mediastore.RefusedStreams) {
		t.Errorf("when one may watch at a time: %v", err)
	}
	s.exec(s.rig.b, `UPDATE links SET max_streams = 0`)
	if _, err := s.begin(two, films[1], nil); err != nil {
		t.Errorf("without a limit: %v", err)
	}
	all, _ := s.there.List(t.Context())
	for _, x := range all {
		if x.UserID == one || x.UserID == two {
			t.Error("the other admin learns who is watching")
		}
	}
	s.exec(s.rig.b, `UPDATE link_shares SET direct_only = true`)
	if _, err := s.begin(one, films[0], nil); !refused(err, mediastore.RefusedDirectOnly) {
		t.Errorf("from a library that isn't converted: %v", err)
	}
}

// running lists what is converted there.
func (s *workshop) running() (jobs, cards []transcode.Session) {
	s.t.Helper()
	all, err := s.there.List(s.t.Context())
	if err != nil {
		s.t.Fatal(err)
	}
	for _, one := range all {
		if one.ParentID != "" {
			jobs = append(jobs, one)
		} else {
			cards = append(cards, one)
		}
	}
	return jobs, cards
}

// quiet has nobody fetch anything for so long.
func (s *workshop) quiet(by time.Duration) {
	s.t.Helper()
	jobs, _ := s.running()
	for _, one := range jobs {
		one.CreatedAt, one.LastActivityAt = usedAt(one).Add(-by), time.Time{}
		if err := s.there.Create(s.t.Context(), one); err != nil {
			s.t.Fatal(err)
		}
	}
	rs := s.wire.share.readers(s.wire.peer)
	rs.mu.Lock()
	defer rs.mu.Unlock()
	for _, p := range rs.playing {
		p.last = p.last.Add(-by)
	}
}

// However a linked server goes about it, no more is converted for it than the admin allows.
func TestConvert_NoWayAroundTheLimit(t *testing.T) {
	t.Parallel()
	s := newWorkshop(t, link.KindServer)
	film, second := s.uhd("Alien"), s.uhd("Brazil")
	s.exec(s.rig.b, `UPDATE links SET max_streams = 1, max_conversions = 1`)
	viewer := uuid.New()
	var last string
	for i := range 6 {
		id, err := s.begin(viewer, film, nil)
		if err != nil {
			t.Fatalf("quality %d of a film: %v", i, err)
		}
		last = id
	}
	if jobs, cards := s.running(); len(jobs) != perViewer || len(cards) != 1 {
		t.Errorf("%d jobs and %d cards for one who tries every quality", len(jobs), len(cards))
	}
	// They pause. Their ffmpeg goes on for three minutes, so nobody else gets one.
	for range 3 {
		s.quiet(46 * time.Second)
		if _, err := s.begin(uuid.New(), second, nil); err == nil {
			t.Error("another one, while the first still runs")
		}
	}
	s.quiet(time.Minute)
	other := uuid.New()
	if _, err := s.begin(other, second, nil); err != nil {
		t.Errorf("after that: %v", err)
	}
	// Now the first one goes on, and there is only room for one.
	sess, err := s.here.Get(t.Context(), last)
	if err != nil {
		t.Fatal(err)
	}
	if code, _, _ := s.get("GET", sess.WorkerAddr, "/segments/"+sess.DirName()+"/seg00000.ts"); code != http.StatusTooManyRequests {
		t.Errorf("whoever comes back finds their place taken: %d", code)
	}
}

// Nothing is made larger than it is.
func TestConvert_NotLargerThanTheSource(t *testing.T) {
	t.Parallel()
	s := newWorkshop(t, link.KindOutpost)
	film := s.uhd("Alien")
	s.exec(s.rig.b, `UPDATE media_files SET resolution_w = 720, resolution_h = 480 WHERE media_item_id = $1`, film)
	if _, err := s.begin(s.people["anna"], film, func(j *transcode.TranscodeJob) { j.Width, j.Height = 3840, 2160 }); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if j := s.jobs[0]; j.Width != 720 || j.Height != 480 {
		t.Errorf("%d×%d", j.Width, j.Height)
	}
}

// What has ended doesn't count any more, however it ended.
func TestConvert_EndedIsEnded(t *testing.T) {
	t.Parallel()
	s := newWorkshop(t, link.KindServer)
	viewer := uuid.New()
	films := []uuid.UUID{s.uhd("Alien"), s.uhd("Brazil"), s.uhd("Casablanca"), s.uhd("Dune")}
	s.exec(s.rig.b, `UPDATE links SET max_streams = 1, max_conversions = 1`)
	for i, f := range films {
		id, err := s.begin(viewer, f, nil)
		if err != nil {
			t.Fatalf("film %d: %v", i+1, err)
		}
		if i%2 == 0 {
			s.conv.KillSession(id)
		}
		// The page that they close says only that they have stopped: the session goes, and
		// nobody ends what runs elsewhere.
		_ = s.here.Delete(t.Context(), id)
		s.conv.sweep(t.Context())
		for end := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
			jobs, cards := s.running()
			if len(jobs)+len(cards) == 0 {
				break
			}
			if time.Now().After(end) {
				t.Fatalf("film %d: %d jobs and %d cards are left", i+1, len(jobs), len(cards))
			}
		}
	}
	// One that begins again under the same name, as a quality step does after a jump, takes
	// the place of the one before.
	id, err := s.begin(viewer, films[0], nil)
	if err != nil {
		t.Fatal(err)
	}
	sess, _ := s.here.Get(t.Context(), id)
	sess.Incarnation = 1
	if err := s.here.Create(t.Context(), *sess); err != nil {
		t.Fatal(err)
	}
	s.conv.sweep(t.Context())
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if jobs, _ := s.running(); len(jobs) == 0 {
			break
		} else if time.Now().After(end) {
			t.Fatal("the one before goes on")
		}
	}
}

// The connection breaks while a job waits for a worker, and it is asked for again: one
// conversion comes of that, and the viewer gets it.
func TestConvert_AskedForTwice(t *testing.T) {
	t.Parallel()
	s := newWorkshop(t, link.KindOutpost)
	film := s.uhd("Alien")
	s.mu.Lock()
	s.lazy = true
	s.mu.Unlock()
	time.Sleep(1200 * time.Millisecond) // the worker has stopped looking
	id := transcode.NewSessionID()
	if err := s.here.Create(t.Context(), transcode.Session{ID: id, UserID: s.people["anna"], MediaItemID: uuid.New(), CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	ask := func(ctx context.Context) chan error {
		c := make(chan error, 1)
		go func() {
			a := convertAsk{Name: id, Films: []uuid.UUID{uuid.MustParse(s.key(film)[len(s.key(film))-36:])}, Width: 1280, Height: 720, Kbps: 4000, Audio: "aac", AudioStream: -1}
			c <- s.p.once(ctx, 25*time.Second, s.linkA, s.people["anna"], http.MethodPost, pathConvert, mustMarshal(t, a), new(convertReply))
		}()
		return c
	}
	first, giveUp := context.WithCancel(t.Context())
	one := ask(first)
	time.Sleep(400 * time.Millisecond)
	two := ask(t.Context())
	time.Sleep(400 * time.Millisecond)
	giveUp()
	<-one
	s.mu.Lock()
	s.lazy = false
	s.mu.Unlock()
	if err := <-two; err != nil {
		t.Errorf("the second attempt: %v", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.jobs) != 1 {
		t.Errorf("%d conversions", len(s.jobs))
	}
}

func mustMarshal(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// What an outpost keeps is called something else on its main server.
func TestConvert_OriginalOfWhatIsKept(t *testing.T) {
	t.Parallel()
	s := newWorkshop(t, link.KindOutpost)
	film := s.uhd("Alien")
	s.follow()
	here := s.box.here("Alien")
	file := query[uuid.UUID](t, s.rig.a, `SELECT id FROM media_files WHERE media_item_id = $1`, here)
	if key, ok := s.conv.Original(t.Context(), media.File{ID: file, FilePath: s.key(film)}); !ok || key != s.key(film) {
		t.Errorf("one that isn't kept: %q, %v", key, ok)
	}
	s.plan("anna", film)
	s.follow()
	s.work()
	path := query[string](t, s.rig.a, `SELECT file_path FROM media_files WHERE id = $1`, file)
	if mediastore.IsRemote(path) {
		t.Fatalf("it isn't kept: %s", path)
	}
	if key, ok := s.conv.Original(t.Context(), media.File{ID: file, FilePath: path}); !ok || key != s.key(film) {
		t.Errorf("one that is kept: %q, %v, want %q", key, ok, s.key(film))
	}
	if key, ok := s.conv.Original(t.Context(), media.File{ID: uuid.New(), FilePath: "/media/own.mkv"}); ok {
		t.Errorf("one of its own: %q", key)
	}
}

// How fast the line is becomes known without anybody watching: by a test, within the limit
// that the other admin has set.
func TestConvert_MeasuresTheLine(t *testing.T) {
	t.Parallel()
	s := newWorkshop(t, link.KindServer)
	film := s.uhd("Alien")
	s.exec(s.rig.b, `UPDATE links SET max_kbps = 8000`)
	s.p.Reached(t.Context(), s.linkA)
	if kbps, known := s.conv.Room(s.as("anna"), s.key(film)); !known || kbps < 7000 || kbps > 9500 {
		t.Errorf("a line of 8 Mbit/s: %d, %v", kbps, known)
	}
	if _, known := s.conv.Room(s.as("anna"), "link://"+uuid.NewString()+"/"+uuid.NewString()); known {
		t.Error("nothing is known about another one")
	}
}

// Downloads are allowed library by library, and the other server is told.
func TestConvert_DownloadsAreOffered(t *testing.T) {
	t.Parallel()
	s := newWorkshop(t, link.KindServer)
	may := func() bool {
		t.Helper()
		offers, err := s.sync.offers(t.Context(), link.Peer{ID: s.linkA, Kind: link.KindServer})
		if err != nil || len(offers) != 1 {
			t.Fatalf("%v, %v", offers, err)
		}
		return offers[0].Downloads
	}
	if may() {
		t.Error("nobody has allowed it")
	}
	s.exec(s.rig.b, `UPDATE link_shares SET downloads = true`)
	if !may() {
		t.Error("it is allowed now")
	}
}
