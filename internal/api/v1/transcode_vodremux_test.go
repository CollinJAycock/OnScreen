package v1

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/config"
	"github.com/onscreen/onscreen/internal/domain/media"
	"github.com/onscreen/onscreen/internal/testvalkey"
	"github.com/onscreen/onscreen/internal/transcode"
)

const vodTestDurMS = 40_000

// vodTestMKV synthesises a 40 s MKV with keyframes at known, irregular
// times (the plan reads its Cues) and returns its path and keyframes.
func vodTestMKV(t *testing.T) (string, []float64) {
	t.Helper()
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not available")
	}
	src := filepath.Join(t.TempDir(), "movie.mkv")
	if out, err := exec.Command("ffmpeg", "-v", "error",
		"-f", "lavfi", "-i", "testsrc2=size=160x90:rate=24",
		"-t", "40", "-c:v", "libx264", "-preset", "ultrafast", "-g", "1000",
		"-force_key_frames", "0,1.5,4,4.5,9,13.2,14,20,21,27.5,30,31,38",
		"-y", src).CombinedOutput(); err != nil {
		t.Fatalf("synthesise MKV: %v: %s", err, out)
	}
	kf, err := transcode.MKVVideoKeyframes(src)
	if err != nil {
		t.Fatal(err)
	}
	return src, kf
}

func vodTestParent(t *testing.T, store *transcode.SessionStore, path string) *transcode.Session {
	t.Helper()
	parent := transcode.Session{
		ID:            "vr-parent-" + uuid.NewString(),
		UserID:        uuid.New(),
		MediaItemID:   uuid.New(),
		FileID:        uuid.New(),
		Decision:      "remux",
		FilePath:      path,
		CreatedAt:     time.Now(),
		SegToken:      "tok",
		VODRemux:      true,
		RemuxTSOffset: 0.175,
		DurationMS:    vodTestDurMS,
		RemuxJob: &transcode.TranscodeJob{
			FilePath: path, Decision: "remux", Encoder: "copy",
			AudioCodec: "aac", AudioChannels: 2, IsH264: true,
		},
	}
	if err := store.Create(context.Background(), parent); err != nil {
		t.Fatal(err)
	}
	return &parent
}

func vodTestPlan(t *testing.T, path string) transcode.RemuxPlan {
	t.Helper()
	plan, _, ok := transcode.LoadRemuxPlan(context.Background(), path, vodTestDurMS)
	if !ok {
		t.Fatal("plan refused")
	}
	return plan
}

// vodTestFleet registers a worker of this build: DispatchJob gives a
// VOD-remux run only to a worker that advertises vod_remux_seek.
func vodTestFleet(t *testing.T, store *transcode.SessionStore) {
	t.Helper()
	registerWorker(t, store, []string{transcode.WorkerFeatureVODRemuxSeek})
}

func noMoreJobs(t *testing.T, store *transcode.SessionStore) {
	t.Helper()
	if job, _ := store.DequeueJob(context.Background(), "", 200*time.Millisecond); job != nil {
		t.Fatalf("unexpected job dispatched: %+v", job)
	}
}

func TestEnsureVODRemuxChild_DispatchesAPieceRun(t *testing.T) {
	path, _ := vodTestMKV(t)
	h, store := newTestHandler(t)
	vodTestFleet(t, store)
	ctx := context.Background()
	parent := vodTestParent(t, store, path)
	plan := vodTestPlan(t, path)
	childID := vodRemuxChildID(parent.ID)

	h.ensureVODRemuxChild(ctx, parent, plan, 3, nil)
	job := drainJob(t, store)
	if !job.CopyTS || !job.KeyframePieces {
		t.Errorf("job CopyTS=%v KeyframePieces=%v, want both", job.CopyTS, job.KeyframePieces)
	}
	if job.StartOffsetSec != plan.SeekTarget(3) || job.OutputTSOffsetSec != 0.175 {
		t.Errorf("job seek %v offset %v, want %v and 0.175", job.StartOffsetSec, job.OutputTSOffsetSec, plan.SeekTarget(3))
	}
	if job.AudioCodec != "aac" || job.Encoder != "copy" || job.SessionDir != transcode.SessionDirFor(childID, 0) {
		t.Errorf("job didn't come from the template: %+v", job)
	}
	child, err := store.Get(ctx, childID)
	if err != nil || child.StartSeg != 3 || child.ParentID != parent.ID {
		t.Fatalf("child = %+v, err %v", child, err)
	}

	// A later segment is reachable by the running child: nothing new.
	h.ensureVODRemuxChild(ctx, parent, plan, 5, nil)
	noMoreJobs(t, store)

	// An earlier one restarts it under a new incarnation.
	h.ensureVODRemuxChild(ctx, parent, plan, 1, nil)
	job = drainJob(t, store)
	if job.Incarnation != 1 || job.StartOffsetSec != plan.SeekTarget(1) {
		t.Errorf("restart job incarnation %d seek %v, want 1 and %v", job.Incarnation, job.StartOffsetSec, plan.SeekTarget(1))
	}

	// Two requests found the first run unusable. The slower one leaves the
	// other's new run alone, unless that starts too late for it.
	h.ensureVODRemuxChild(ctx, parent, plan, 2, child)
	noMoreJobs(t, store)
	h.ensureVODRemuxChild(ctx, parent, plan, 0, child)
	if job = drainJob(t, store); job.Incarnation != 2 || job.StartOffsetSec != 0 {
		t.Errorf("restart job incarnation %d seek %v, want 2 and 0", job.Incarnation, job.StartOffsetSec)
	}

	// Two requests after a pause, the one for the later segment first: the
	// other needs an earlier run at once, restart floor or not.
	for i, seg := range []int{4, 3} {
		running, err := store.Get(ctx, childID)
		if err != nil {
			t.Fatal(err)
		}
		h.ensureVODRemuxChild(ctx, parent, plan, seg, running)
		if job = drainJob(t, store); job.Incarnation != 3+i || job.StartOffsetSec != plan.SeekTarget(seg) {
			t.Errorf("segment %d: run %d at %v, want %d at %v", seg, job.Incarnation, job.StartOffsetSec, 3+i, plan.SeekTarget(seg))
		}
	}
}

// writeRun lays out a child run on local disk: piece files with
// recognisable bodies and the run's own playlist.
func writeRun(t *testing.T, child *transcode.Session, durs []float64, ended bool) {
	t.Helper()
	dir := child.Dir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	var pl strings.Builder
	pl.WriteString("#EXTM3U\n#EXT-X-PLAYLIST-TYPE:EVENT\n")
	for j, d := range durs {
		name := fmt.Sprintf("seg%05d.ts", j)
		if err := os.WriteFile(filepath.Join(dir, name), []byte(fmt.Sprintf("piece-%d;", j)), 0o644); err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&pl, "#EXTINF:%.6f,\n%s\n", d, name)
	}
	if ended {
		pl.WriteString("#EXT-X-ENDLIST\n")
	}
	if err := os.WriteFile(filepath.Join(dir, "index.m3u8"), []byte(pl.String()), 0o644); err != nil {
		t.Fatal(err)
	}
}

func vodServer(t *testing.T, h *NativeTranscodeHandler) *httptest.Server {
	r := chi.NewRouter()
	r.Get("/sessions/{sid}/playlist.m3u8", h.Playlist)
	r.Get("/sessions/{sid}/vr/seg/{name}", h.VODRemuxSegment)
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)
	return srv
}

func getBody(t *testing.T, u string) (int, string, string) {
	t.Helper()
	resp, err := http.Get(u)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b), resp.Header.Get("Content-Length")
}

func TestVODRemuxSegment_ServesThePiecesOfASegment(t *testing.T) {
	path, kf := vodTestMKV(t)
	v := testvalkey.New(t)
	store := transcode.NewSessionStore(v)
	vodTestFleet(t, store)
	segTok := transcode.NewSegmentTokenManager(v)
	h := NewNativeTranscodeHandler(store, segTok, &mockTranscodeMedia{}, &config.Config{}, slog.Default()).WithLibraryAccess(allowAllLibraries{})
	ctx := context.Background()
	parent := vodTestParent(t, store, path)
	plan := vodTestPlan(t, path)
	tok, err := segTok.Issue(ctx, parent.ID, parent.UserID)
	if err != nil {
		t.Fatal(err)
	}

	// A finished run from 0: one piece per keyframe, as ffmpeg writes it.
	child := transcode.Session{ID: vodRemuxChildID(parent.ID), UserID: parent.UserID, ParentID: parent.ID, CreatedAt: time.Now()}
	if err := store.Create(ctx, child); err != nil {
		t.Fatal(err)
	}
	var durs []float64
	for j := range kf {
		end := float64(vodTestDurMS) / 1000
		if j+1 < len(kf) {
			end = kf[j+1]
		}
		durs = append(durs, end-kf[j])
	}
	writeRun(t, &child, durs, true)

	srv := vodServer(t, h)
	segURL := func(name string) string {
		return fmt.Sprintf("%s/sessions/%s/vr/seg/%s?token=%s", srv.URL, parent.ID, name, url.QueryEscape(tok))
	}
	for seg := 0; seg < plan.Count(); seg++ {
		s, e := plan.Span(seg)
		var want strings.Builder
		for j, k := range kf {
			if k >= s-0.01 && k < e-0.01 {
				fmt.Fprintf(&want, "piece-%d;", j)
			}
		}
		code, body, clen := getBody(t, segURL(fmt.Sprintf("%d.ts", seg)))
		if code != 200 || body != want.String() || clen != fmt.Sprint(len(want.String())) {
			t.Errorf("segment %d [%v,%v): %d %q (len %s), want %q", seg, s, e, code, body, clen, want.String())
		}
	}
	noMoreJobs(t, store) // every segment came from the existing run

	if code, _, _ := getBody(t, segURL(fmt.Sprintf("%d.ts", plan.Count()))); code != http.StatusNotFound {
		t.Errorf("past the end: %d, want 404", code)
	}
	if code, _, _ := getBody(t, segURL("x.ts")); code != http.StatusBadRequest {
		t.Errorf("bad name: %d, want 400", code)
	}

	// The playlist is the plan's, pointing at these segments.
	code, pl, _ := getBody(t, fmt.Sprintf("%s/sessions/%s/playlist.m3u8?token=%s", srv.URL, parent.ID, url.QueryEscape(tok)))
	if code != 200 || !strings.Contains(pl, "#EXT-X-PLAYLIST-TYPE:VOD") ||
		!strings.Contains(pl, fmt.Sprintf("/api/v1/transcode/sessions/%s/vr/seg/0.ts?token=", parent.ID)) ||
		strings.Count(pl, "#EXTINF:") != plan.Count() {
		t.Errorf("playlist %d:\n%s", code, pl)
	}
}

func TestVODRemuxSegment_MismatchRestartsTheRun(t *testing.T) {
	origWait, origPoll := abrColdStartWait, vodRemuxPoll
	abrColdStartWait, vodRemuxPoll = 400*time.Millisecond, 20*time.Millisecond
	t.Cleanup(func() { abrColdStartWait, vodRemuxPoll = origWait, origPoll })

	path, _ := vodTestMKV(t)
	v := testvalkey.New(t)
	store := transcode.NewSessionStore(v)
	vodTestFleet(t, store)
	segTok := transcode.NewSegmentTokenManager(v)
	h := NewNativeTranscodeHandler(store, segTok, &mockTranscodeMedia{}, &config.Config{}, slog.Default()).WithLibraryAccess(allowAllLibraries{})
	ctx := context.Background()
	parent := vodTestParent(t, store, path)
	tok, _ := segTok.Issue(ctx, parent.ID, parent.UserID)

	// A run whose pieces never land on the plan's boundaries (a worker that
	// ignored KeyframePieces and cut 3 s segments).
	child := transcode.Session{ID: vodRemuxChildID(parent.ID), UserID: parent.UserID, ParentID: parent.ID, CreatedAt: time.Now()}
	if err := store.Create(ctx, child); err != nil {
		t.Fatal(err)
	}
	writeRun(t, &child, []float64{3, 3, 3, 3, 3, 3, 3, 3, 3, 3, 3, 3, 4}, true)

	srv := vodServer(t, h)
	code, _, _ := getBody(t, fmt.Sprintf("%s/sessions/%s/vr/seg/1.ts?token=%s", srv.URL, parent.ID, url.QueryEscape(tok)))
	if code != http.StatusServiceUnavailable {
		t.Errorf("status %d, want 503 while the restarted run spins up", code)
	}
	job := drainJob(t, store)
	if job.Incarnation != 1 || !job.CopyTS {
		t.Errorf("restart job = incarnation %d CopyTS %v, want a fresh piece run", job.Incarnation, job.CopyTS)
	}
}

// TestStart_VODRemuxIsOptIn drives the real Start handler: the same remux
// request becomes a VOD remux only when the client declares vodRemux=1.
func TestStart_VODRemuxIsOptIn(t *testing.T) {
	path, _ := vodTestMKV(t)
	for _, c := range []struct {
		name     string
		optIn    bool
		features []string // what the fleet's one worker advertises
		wantVOD  bool
	}{
		{"vodRemux=1", true, []string{transcode.WorkerFeatureVODRemuxSeek}, true},
		{"no opt-in", false, []string{transcode.WorkerFeatureVODRemuxSeek}, false},
		// Only older workers, which can't run it (v2.7) or not from the middle
		// (v3.0 to v3.2): the client gets the ordinary EVENT remux, not a
		// playlist whose segments all 503.
		{"vodRemux=1 on a v2.7 fleet", true, allWorkerFeatures, false},
		{"vodRemux=1 on a v3.2 fleet", true, []string{transcode.WorkerFeatureVODRemux}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			v := testvalkey.New(t)
			store := transcode.NewSessionStore(v)
			registerWorker(t, store, c.features)
			segTok := transcode.NewSegmentTokenManager(v)
			dur := int64(vodTestDurMS)
			h := NewNativeTranscodeHandler(store, segTok, &mockTranscodeMedia{
				item: &media.Item{ID: uuid.New(), Type: "movie", Title: "Test"},
				files: []media.File{{
					ID: uuid.New(), FilePath: path, Container: strPtr("matroska"),
					VideoCodec: strPtr("h264"), AudioCodec: strPtr("aac"), DurationMS: &dur,
				}},
			}, &config.Config{TranscodeMaxHeight: 2160, TranscodeVODRemux: true}, slog.Default()).WithLibraryAccess(allowAllLibraries{}).
				WithVerifySource(fakeSourceOK)

			raw, _ := json.Marshal(transcodeStartRequest{VideoCopy: true, PositionMS: 21_000})
			req := httptest.NewRequest("POST", "/api/v1/items/x/transcode", bytes.NewReader(raw))
			req = withChiParam(req, "id", uuid.New().String())
			req = withClaims(req)
			caps := "videoDecoder=h264,audioDecoder=aac"
			if c.optIn {
				caps += ",vodRemux=1"
			}
			req.Header.Set("X-Client-Capabilities", caps)
			rec := httptest.NewRecorder()
			h.Start(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("Start: %d %s", rec.Code, rec.Body.String())
			}
			var resp struct {
				Data transcodeStartResponse `json:"data"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
				t.Fatal(err)
			}
			sess, err := store.Get(context.Background(), resp.Data.SessionID)
			if err != nil {
				t.Fatal(err)
			}
			job := drainJob(t, store)
			if !c.wantVOD {
				if sess.VODRemux || job.CopyTS || job.SessionID != sess.ID || resp.Data.FullTimeline {
					t.Errorf("want the EVENT remux: VODRemux=%v CopyTS=%v job for %s", sess.VODRemux, job.CopyTS, job.SessionID)
				}
				return
			}
			plan := vodTestPlan(t, path)
			if !sess.VODRemux || sess.RemuxJob == nil || resp.Data.StartOffsetSec != 0 || !resp.Data.FullTimeline {
				t.Errorf("session VODRemux=%v template=%v start_offset=%v full_timeline=%v",
					sess.VODRemux, sess.RemuxJob != nil, resp.Data.StartOffsetSec, resp.Data.FullTimeline)
			}
			// The child is warm at the resume position's segment.
			wantSeg := plan.SegmentAt(21)
			if job.SessionID != vodRemuxChildID(sess.ID) || !job.CopyTS || job.StartOffsetSec != plan.SeekTarget(wantSeg) {
				t.Errorf("first run %s CopyTS=%v seek %v, want child at segment %d (seek %v)",
					job.SessionID, job.CopyTS, job.StartOffsetSec, wantSeg, plan.SeekTarget(wantSeg))
			}
			noMoreJobs(t, store)
		})
	}
}

func TestVODRemuxSegment_UnreadableRunRestarts(t *testing.T) {
	origWait, origPoll, origAfter := abrColdStartWait, vodRemuxPoll, vodRemuxUnreadableAfter
	abrColdStartWait, vodRemuxPoll, vodRemuxUnreadableAfter = 400*time.Millisecond, 20*time.Millisecond, 0
	t.Cleanup(func() { abrColdStartWait, vodRemuxPoll, vodRemuxUnreadableAfter = origWait, origPoll, origAfter })

	path, _ := vodTestMKV(t)
	v := testvalkey.New(t)
	store := transcode.NewSessionStore(v)
	vodTestFleet(t, store)
	segTok := transcode.NewSegmentTokenManager(v)
	h := NewNativeTranscodeHandler(store, segTok, &mockTranscodeMedia{}, &config.Config{}, slog.Default()).WithLibraryAccess(allowAllLibraries{})
	ctx := context.Background()
	parent := vodTestParent(t, store, path)
	tok, _ := segTok.Issue(ctx, parent.ID, parent.UserID)
	// A child session whose directory has no playlist at all.
	child := transcode.Session{ID: vodRemuxChildID(parent.ID), UserID: parent.UserID, ParentID: parent.ID,
		CreatedAt: time.Now().Add(-time.Minute)}
	if err := store.Create(ctx, child); err != nil {
		t.Fatal(err)
	}
	srv := vodServer(t, h)
	if code, _, _ := getBody(t, fmt.Sprintf("%s/sessions/%s/vr/seg/2.ts?token=%s", srv.URL, parent.ID, url.QueryEscape(tok))); code != http.StatusServiceUnavailable {
		t.Errorf("status %d, want 503 while the fresh run spins up", code)
	}
	if job := drainJob(t, store); job.Incarnation != 1 || job.StartOffsetSec == 0 {
		t.Errorf("restart job incarnation %d seek %v, want a fresh run at segment 2", job.Incarnation, job.StartOffsetSec)
	}
}

// What a request makes of an unfinished run. The worker kills a run nobody has
// asked for in a minute, as during a pause; the run's pieces, its session and
// its playlist without an end all stay.
func TestVODRemuxSegment_DeadRunIsReplaced(t *testing.T) {
	origWait, origPoll, origSilent := abrColdStartWait, vodRemuxPoll, vodRemuxSilentFor
	abrColdStartWait, vodRemuxPoll, vodRemuxSilentFor = 4*time.Second, 20*time.Millisecond, time.Second
	t.Cleanup(func() { abrColdStartWait, vodRemuxPoll, vodRemuxSilentFor = origWait, origPoll, origSilent })

	path, kf := vodTestMKV(t)
	plan := vodTestPlan(t, path)
	last := plan.Count() - 1
	// The durations of the pieces from the start to the end of segment seg.
	upTo := func(seg int) []float64 {
		_, end := plan.Span(seg)
		var durs []float64
		for j := range kf {
			next := float64(vodTestDurMS) / 1000
			if j+1 < len(kf) {
				next = kf[j+1]
			}
			if next <= end+0.01 {
				durs = append(durs, next-kf[j])
			}
		}
		return durs
	}
	for _, tc := range []struct {
		name    string
		written int // the last segment that is complete
		seg     int // the one the player asks for
		age     time.Duration
		alive   bool // it has a heartbeat
		ended   bool
		grows   bool // the rest of seg comes piece by piece while the player waits
		want    int
		replace bool
	}{
		{name: "killed in a pause", written: 1, seg: 2, age: 10 * time.Minute, want: 503, replace: true},
		{name: "killed, but this part is written", written: 1, seg: 1, age: 10 * time.Minute, want: 200},
		{name: "killed before its end mark", written: last, seg: last, age: 10 * time.Minute, want: 503, replace: true},
		{name: "slow, but alive", written: 1, seg: 2, age: 10 * time.Minute, alive: true, want: 503},
		{name: "writing without a heartbeat", written: 0, seg: 2, age: 10 * time.Minute, grows: true, want: 200},
		{name: "just started", written: 1, seg: 2, want: 503},
		{name: "finished long ago", written: last, seg: last, age: 10 * time.Minute, ended: true, want: 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			v := testvalkey.New(t)
			store := transcode.NewSessionStore(v)
			vodTestFleet(t, store)
			segTok := transcode.NewSegmentTokenManager(v)
			h := NewNativeTranscodeHandler(store, segTok, &mockTranscodeMedia{}, &config.Config{}, slog.Default()).WithLibraryAccess(allowAllLibraries{})
			ctx := context.Background()
			parent := vodTestParent(t, store, path)
			tok, _ := segTok.Issue(ctx, parent.ID, parent.UserID)
			child := transcode.Session{ID: vodRemuxChildID(parent.ID), UserID: parent.UserID, ParentID: parent.ID,
				CreatedAt: time.Now().Add(-tc.age)}
			if err := store.Create(ctx, child); err != nil {
				t.Fatal(err)
			}
			if tc.alive {
				if err := store.SetHeartbeat(ctx, child.ID); err != nil {
					t.Fatal(err)
				}
			}
			durs := upTo(tc.written)
			writeRun(t, &child, durs, tc.ended)
			grown := make(chan struct{})
			go func() {
				defer close(grown)
				for n := len(durs) + 1; tc.grows && n <= len(upTo(tc.seg)); n++ {
					time.Sleep(vodRemuxSilentFor / 2)
					writeRun(t, &child, upTo(tc.seg)[:n], false)
				}
			}()

			code, _, _ := getBody(t, fmt.Sprintf("%s/sessions/%s/vr/seg/%d.ts?token=%s", vodServer(t, h).URL, parent.ID, tc.seg, url.QueryEscape(tok)))
			<-grown
			if code != tc.want { // 503: no worker here writes the new run
				t.Errorf("segment %d: %d, want %d", tc.seg, code, tc.want)
			}
			if tc.replace {
				if job := drainJob(t, store); job.Incarnation != 1 || job.StartOffsetSec != plan.SeekTarget(tc.seg) {
					t.Errorf("new run %d at %v, want 1 at %v", job.Incarnation, job.StartOffsetSec, plan.SeekTarget(tc.seg))
				}
			}
			noMoreJobs(t, store)
		})
	}
}

// The user skips while a request for the next part is still open: it must not
// take the run away that the skip has just started.
func TestVODRemuxSegment_SkipKeepsItsRun(t *testing.T) {
	origWait, origPoll := abrColdStartWait, vodRemuxPoll
	abrColdStartWait, vodRemuxPoll = 6*time.Second, 20*time.Millisecond
	t.Cleanup(func() { abrColdStartWait, vodRemuxPoll = origWait, origPoll })

	path, _ := vodTestMKV(t)
	plan := vodTestPlan(t, path)
	last := plan.Count() - 1
	for _, tc := range []struct {
		name          string
		run, old, new int // segments: where the run starts, the request still open, the skip's
		written, skip []float64
		clock         time.Duration // how far the clock of the server that got the skip is off
		files         int           // of the old run, which the skip deletes
	}{
		{name: "ahead", run: 0, old: 1, new: last, written: []float64{1.5, 2.5}, skip: []float64{2}},
		{name: "back", run: last, old: last, new: 0, skip: []float64{1.5, 2.5}},
		{name: "ahead, on a server whose clock is behind", run: 0, old: 1, new: last, written: []float64{1.5, 2.5}, skip: []float64{2}, clock: -time.Minute},
		{name: "ahead, after a long run", run: 0, old: 1, new: last, written: []float64{1.5, 2.5}, skip: []float64{2}, files: 1500},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := testvalkey.New(t)
			store := transcode.NewSessionStore(v)
			vodTestFleet(t, store)
			segTok := transcode.NewSegmentTokenManager(v)
			h := NewNativeTranscodeHandler(store, segTok, &mockTranscodeMedia{}, &config.Config{}, slog.Default()).WithLibraryAccess(allowAllLibraries{})
			srv := vodServer(t, h)
			ctx := context.Background()
			parent := vodTestParent(t, store, path)
			tok, _ := segTok.Issue(ctx, parent.ID, parent.UserID)
			child := transcode.Session{ID: vodRemuxChildID(parent.ID), UserID: parent.UserID, ParentID: parent.ID,
				CreatedAt: time.Now(), StartSeg: tc.run}
			if err := store.Create(ctx, child); err != nil {
				t.Fatal(err)
			}
			writeRun(t, &child, tc.written, false)
			for i := range tc.files {
				if err := os.WriteFile(filepath.Join(child.Dir(), fmt.Sprintf("old%05d.ts", i)), nil, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			ask := func(seg int) <-chan string { // status and Retry-After
				got := make(chan string, 1)
				go func() {
					resp, err := http.Get(fmt.Sprintf("%s/sessions/%s/vr/seg/%d.ts?token=%s", srv.URL, parent.ID, seg, url.QueryEscape(tok)))
					if err != nil {
						got <- err.Error()
						return
					}
					resp.Body.Close()
					got <- fmt.Sprintf("%d %s", resp.StatusCode, resp.Header.Get("Retry-After"))
				}()
				return got
			}

			old := ask(tc.old)
			for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
				if c, err := store.Get(ctx, child.ID); err == nil && !c.LastActivityAt.IsZero() {
					break // it waits for its segment
				}
				if time.Now().After(deadline) {
					t.Fatal("the old request never waited")
				}
			}
			skip := ask(tc.new)
			if job := drainJob(t, store); job.Incarnation != 1 || job.StartOffsetSec != plan.SeekTarget(tc.new) {
				t.Fatalf("the skip started run %d at %v, want 1 at %v", job.Incarnation, job.StartOffsetSec, plan.SeekTarget(tc.new))
			}
			run, err := store.Get(ctx, child.ID)
			if err != nil {
				t.Fatal(err)
			}
			if tc.clock != 0 {
				run.CreatedAt = run.CreatedAt.Add(tc.clock)
				if err := store.Create(ctx, *run); err != nil {
					t.Fatal(err)
				}
			}
			writeRun(t, run, nil, false) // it is up, but has no piece yet
			if got := <-old; got != "503 1" {
				t.Errorf("old request: %q, want 503 and Retry-After 1", got)
			}
			writeRun(t, run, tc.skip, tc.new == last)
			if got := <-skip; got != "200 " {
				t.Errorf("after the skip: %q, want 200", got)
			}
			noMoreJobs(t, store)
		})
	}
}

// Two skips in a row: the second waits for the restart floor, it doesn't fail.
func TestVODRemuxSegment_SecondSkipWaits(t *testing.T) {
	path, _ := vodTestMKV(t)
	plan := vodTestPlan(t, path)
	last := plan.Count() - 1
	v := testvalkey.New(t)
	store := transcode.NewSessionStore(v)
	vodTestFleet(t, store)
	segTok := transcode.NewSegmentTokenManager(v)
	h := NewNativeTranscodeHandler(store, segTok, &mockTranscodeMedia{}, &config.Config{}, slog.Default()).WithLibraryAccess(allowAllLibraries{})
	ctx := context.Background()
	parent := vodTestParent(t, store, path)
	tok, _ := segTok.Issue(ctx, parent.ID, parent.UserID)
	child := transcode.Session{ID: vodRemuxChildID(parent.ID), UserID: parent.UserID, ParentID: parent.ID, CreatedAt: time.Now()}
	if err := store.Create(ctx, child); err != nil {
		t.Fatal(err)
	}
	writeRun(t, &child, []float64{1.5, 2.5}, false)
	if !h.claimForcedRestart(ctx, child.ID) { // the first skip
		t.Fatal("the floor was taken already")
	}

	got := make(chan int, 1)
	go func() {
		resp, err := http.Get(fmt.Sprintf("%s/sessions/%s/vr/seg/%d.ts?token=%s", vodServer(t, h).URL, parent.ID, last, url.QueryEscape(tok)))
		if err != nil {
			got <- 0
			return
		}
		resp.Body.Close()
		got <- resp.StatusCode
	}()
	select {
	case code := <-got:
		t.Fatalf("answered %d instead of waiting", code)
	case <-time.After(abrMinRestartInterval / 2):
	}
	if job := drainJob(t, store); job.Incarnation != 1 || job.StartOffsetSec != plan.SeekTarget(last) {
		t.Fatalf("new run %d at %v, want 1 at %v", job.Incarnation, job.StartOffsetSec, plan.SeekTarget(last))
	}
	run, err := store.Get(ctx, child.ID)
	if err != nil {
		t.Fatal(err)
	}
	writeRun(t, run, []float64{2}, true)
	if code := <-got; code != http.StatusOK {
		t.Errorf("after the second skip: %d, want 200", code)
	}
	noMoreJobs(t, store)
}

// ffmpeg creates init.mp4 a moment before it has anything to write to it, and a
// player asks for it first thing.
func TestWorkerReady_NotWhileTheFileIsEmpty(t *testing.T) {
	dir := t.TempDir()
	srv := httptest.NewServer(http.StripPrefix("/segments/s/", http.FileServer(http.Dir(dir))))
	defer srv.Close()
	local := filepath.Join(dir, "init.mp4")
	for _, tc := range []struct {
		step string
		body *string
		want bool
	}{{"missing", nil, false}, {"empty", strPtr(""), false}, {"written", strPtr("moov"), true}} {
		if tc.body != nil {
			if err := os.WriteFile(local, []byte(*tc.body), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		for where, addr := range map[string]string{"local": "", "remote": strings.TrimPrefix(srv.URL, "http://")} {
			if got := workerReady(context.Background(), addr, "s", "init.mp4", local); got != tc.want {
				t.Errorf("%s, %s: ready = %v, want %v", tc.step, where, got, tc.want)
			}
		}
	}
}
