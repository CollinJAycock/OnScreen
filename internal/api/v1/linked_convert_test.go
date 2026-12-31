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
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/domain/media"
	"github.com/onscreen/onscreen/internal/linkshare"
	"github.com/onscreen/onscreen/internal/mediastore"
	"github.com/onscreen/onscreen/internal/testvalkey"
	"github.com/onscreen/onscreen/internal/transcode"
)

// farAway is the server that a title comes from.
type farAway struct {
	room  int // of the line; 0: nobody knows
	able  linkshare.Able
	err   error
	asked int
}

func (f *farAway) Original(_ context.Context, file media.File) (string, bool) {
	if mediastore.IsRemote(file.FilePath) {
		return file.FilePath, true
	}
	return "link://there/" + file.ID.String(), strings.HasPrefix(file.FilePath, "/kept/")
}
func (f *farAway) Room(context.Context, string) (int, bool) { return f.room, f.room > 0 }
func (f *farAway) Able(context.Context, string) (linkshare.Able, error) {
	f.asked++
	return f.able, f.err
}

// films is what a linked server sends.
type films struct{}

func (films) Open(context.Context, string) (io.ReadSeekCloser, error) {
	return struct {
		io.ReadSeeker
		io.Closer
	}{strings.NewReader("\x1aE\xdf\xa3 a film"), io.NopCloser(nil)}, nil
}
func (films) Stat(context.Context, string) (mediastore.FileInfo, error) {
	return mediastore.FileInfo{Size: 10}, nil
}
func (films) Address(context.Context, string) (string, error) { return "http://127.0.0.1:1/x", nil }

func mustJSON(v any) []byte { b, _ := json.Marshal(v); return b }

// A title is played as it is, converted here, or converted where it is: whatever works.
func TestStart_WhereATitleIsConverted(t *testing.T) {
	const theirs, kept, own = "link://there/film", "/kept/film.mkv", "/media/film.mkv"
	refused := func(reason string) error { return &mediastore.RefusedError{Reason: reason} }
	slowBox := func(media.File) bool { return false }
	for _, c := range []struct {
		name     string
		path     string
		mbit     int // of the film
		room     int // of the line, in Mbit/s
		hdr      string
		converts func(media.File) bool
		err      error
		height   int  // that the viewer picked
		copies   bool // the player asks for the picture as it is
		decision string
		reason   string
		start    string // "here", "there", or the error
		most     int    // kbit/s of the conversion
	}{
		{name: "the line is fast enough", path: theirs, mbit: 10, room: 50, copies: true, decision: "directPlay", start: "here"},
		{name: "nobody has measured the line", path: theirs, mbit: 60, copies: true, decision: "directPlay", start: "here"},
		{name: "too slow for the original", path: theirs, mbit: 20, room: 10, copies: true, decision: "transcode", reason: ReasonLinkSpeed, start: "there", most: 8000},
		{name: "just about, without anything to spare", path: theirs, mbit: 20, room: 22, copies: true, decision: "transcode", reason: ReasonLinkSpeed, start: "there", most: 17_600},
		{name: "a smaller picture over a fast line", path: theirs, mbit: 20, room: 100, height: 480, decision: "directPlay", start: "here"},
		{name: "a smaller picture over a slow one", path: theirs, mbit: 20, room: 10, height: 480, decision: "transcode", reason: ReasonLinkSpeed, start: "there", most: 8000},
		{name: "a small box, and nothing to convert", path: theirs, mbit: 10, room: 50, converts: slowBox, copies: true, decision: "directPlay", start: "here"},
		{name: "a small box", path: theirs, mbit: 10, room: 50, converts: slowBox, height: 480, decision: "directPlay", start: "there", most: 40_000},
		{name: "a small box, and what it keeps", path: kept, mbit: 90, room: 20, converts: slowBox, height: 480, decision: "directPlay", start: "there", most: 16_000},
		{name: "what it keeps, as it is", path: kept, mbit: 90, room: 20, converts: slowBox, copies: true, decision: "directPlay", start: "here"},
		{name: "a small box without its main server", path: kept, mbit: 10, converts: slowBox, height: 480, err: mediastore.ErrOffline, decision: "directPlay", start: "409 TOO_SLOW"},
		{name: "a small box and an own film", path: own, mbit: 10, converts: slowBox, height: 480, decision: "directPlay", start: "409 TOO_SLOW"},
		{name: "as many as it allows", path: theirs, mbit: 20, room: 10, err: refused(mediastore.RefusedConversions), copies: true, decision: "transcode", reason: ReasonLinkSpeed, start: "429 LINK_BUSY"},
		{name: "stopped there", path: theirs, mbit: 20, room: 10, err: refused(mediastore.RefusedStopped), copies: true, decision: "transcode", reason: ReasonLinkSpeed, start: "403 PLAYBACK_STOPPED"},
		{name: "never converted there", path: theirs, mbit: 20, room: 10, err: refused(mediastore.RefusedDirectOnly), copies: true, decision: "transcode", reason: ReasonLinkSpeed, start: "409 LINK_TOO_SLOW"},
		{name: "never converted there, and it just fits", path: theirs, mbit: 20, room: 21, err: refused(mediastore.RefusedDirectOnly), copies: true, decision: "directPlay", start: "here"},
		{name: "never converted there, for a small box", path: theirs, mbit: 10, room: 50, converts: slowBox, height: 480, err: refused(mediastore.RefusedDirectOnly), decision: "directPlay", start: "409 TOO_SLOW"},
		{name: "colours that only the other one can do", path: theirs, mbit: 10, room: 50, hdr: "dolby_vision", decision: "transcode", start: "there", most: 40_000},
	} {
		t.Run(c.name, func(t *testing.T) {
			h, store := newTestHandler(t)
			h.cfg.TranscodeMaxBitrate = 200_000
			h.cfg.TranscodeMaxWidth = 3840
			there := &farAway{room: c.room * 1000, err: c.err, able: linkshare.Able{Features: []string{transcode.WorkerFeatureDVTonemap}}}
			file := media.File{ID: uuid.New(), MediaItemID: uuid.New(), FilePath: c.path, Status: "active", Container: strPtr("mp4"), VideoCodec: strPtr("h264"), AudioCodec: strPtr("aac"),
				ResolutionW: new(1920), ResolutionH: new(1080), Bitrate: new(int64(c.mbit) * 1_000_000), AudioStreams: []byte(`[{"index":1,"codec":"aac","channels":2}]`)}
			if c.hdr != "" {
				file.HDRType, file.VideoCodec, file.DVProfile = &c.hdr, strPtr("hevc"), new(5)
			}
			h.media = &mockTranscodeMedia{item: &media.Item{ID: file.MediaItemID, Type: "movie"}, files: []media.File{file}}
			h.WithMediaStore(mediastore.NewProvider(nil).WithRemote(films{}))
			h.WithElsewhere(there).WithConverts(c.converts)
			var elsewhere *transcode.TranscodeJob
			store.WithElsewhere(func(_ context.Context, j transcode.TranscodeJob) (string, error) {
				elsewhere = &j
				return "link:there", nil
			})
			call := func(handler http.HandlerFunc, body any) (int, map[string]any) {
				req := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(mustJSON(body)))
				req.Header.Set("X-Client-Capabilities", "videoDecoder=h264&audioDecoder=aac&maxWidth=1920&maxHeight=1080")
				rec := httptest.NewRecorder()
				handler(rec, withClaims(withChiParam(req, "id", file.MediaItemID.String())))
				var out struct {
					Data  map[string]any `json:"data"`
					Error map[string]any `json:"error"`
				}
				_ = json.Unmarshal(rec.Body.Bytes(), &out)
				if out.Error != nil {
					return rec.Code, out.Error
				}
				return rec.Code, out.Data
			}
			_, got := call(h.Decision, map[string]any{})
			if reason, _ := got["reason"].(string); got["decision"] != c.decision || reason != c.reason {
				t.Errorf("the decision: %v", got)
			}
			code, got := call(h.Start, transcodeStartRequest{Height: c.height, VideoCopy: c.copies})
			switch {
			case c.start == "here":
				if code != http.StatusOK || elsewhere != nil {
					t.Errorf("started: %d %v, there: %v", code, got, elsewhere)
				}
				if c.err == nil && there.asked > 0 {
					t.Errorf("it was asked %d times for nothing", there.asked)
				}
			case c.start == "there":
				if code != http.StatusOK || elsewhere == nil {
					t.Fatalf("started: %d %v, there: %v", code, got, elsewhere)
				}
				if !mediastore.IsRemote(elsewhere.FilePath) || elsewhere.SourceURL != "" || elsewhere.Encoder != "" || elsewhere.BitrateKbps > c.most || elsewhere.BitrateKbps < 500 {
					t.Errorf("the job: %+v", elsewhere)
				}
				id, _ := got["session_id"].(string)
				if s, err := store.Get(t.Context(), id); err != nil || !s.Elsewhere || !strings.Contains(strings.Join(s.TranscodeReasons, "; "), "Converted by the server it comes from") {
					t.Errorf("the session: %+v, %v", s, err)
				}
			default:
				if fmt.Sprint(code, " ", got["code"]) != c.start || elsewhere != nil {
					t.Errorf("started: %d %v, want %s", code, got, c.start)
				}
			}
		})
	}
}

// Every quality step is converted there too, and begins again there after a jump.
func TestABR_Elsewhere(t *testing.T) {
	h, store := newTestHandler(t)
	h.cfg.TranscodeABR, h.cfg.TranscodeMaxBitrate, h.cfg.TranscodeMaxWidth = true, 200_000, 3840
	file := media.File{ID: uuid.New(), MediaItemID: uuid.New(), FilePath: "link://there/film", Status: "active", Container: strPtr("matroska,webm"), VideoCodec: strPtr("h264"), AudioCodec: strPtr("aac"),
		ResolutionW: new(1920), ResolutionH: new(1080), Bitrate: new(int64(30_000_000)), DurationMS: new(int64(600_000)), FrameRate: new(24.0)}
	h.media = &mockTranscodeMedia{item: &media.Item{ID: file.MediaItemID, Type: "movie"}, files: []media.File{file}}
	h.WithMediaStore(mediastore.NewProvider(nil).WithRemote(films{}))
	h.WithElsewhere(&farAway{room: 10_000, able: linkshare.Able{Height: 720}})
	var jobs []transcode.TranscodeJob
	store.WithElsewhere(func(_ context.Context, j transcode.TranscodeJob) (string, error) {
		jobs = append(jobs, j)
		return "link:there", store.SetWorkerInfo(context.Background(), j.SessionID, "link", "link:there", false, false)
	})
	// What the other server has made comes from an address on this computer.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/secret/there/seghead/") {
			fmt.Fprint(w, "3")
			return
		}
		fmt.Fprint(w, r.URL.Path)
	}))
	defer srv.Close()
	SetLinkedWorker(func(addr string) (string, bool) {
		return strings.TrimPrefix(srv.URL, "http://") + "/secret/" + strings.TrimPrefix(addr, "link:"), true
	})
	defer SetLinkedWorker(nil)
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader("{}"))
	rec := httptest.NewRecorder()
	h.Start(rec, withClaims(withChiParam(req, "id", file.MediaItemID.String())))
	var out struct {
		Data transcodeStartResponse `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	parent, err := store.Get(t.Context(), out.Data.SessionID)
	if err != nil || !parent.ABR || !parent.Elsewhere || len(jobs) != 0 {
		t.Fatalf("%+v, %v", parent, err)
	}
	for _, rung := range parent.ABRRenditions {
		if rung.Height > 720 || rung.BitrateKbps > 8000 {
			t.Errorf("a step that doesn't fit: %+v", rung)
		}
	}
	rung := parent.ABRRenditions[0]
	for _, seg := range []int{0, 100} {
		h.ensureRungChild(t.Context(), parent, rung, abrChildID(parent.ID, rung.Label), seg, false)
		child, err := store.Get(t.Context(), abrChildID(parent.ID, rung.Label))
		if err != nil || !child.Elsewhere || child.WorkerAddr != "link:there" {
			t.Fatalf("the step: %+v, %v", child, err)
		}
		if seg == 0 {
			if head := segHead(t.Context(), child.WorkerAddr, child.DirName(), ".ts"); head != 3 {
				t.Errorf("how far it is: %d", head)
			}
			rec := httptest.NewRecorder()
			h.serveChildFile(rec, httptest.NewRequest(http.MethodGet, "/", nil), child, child.ID, "seg00002.ts")
			if want := "/secret/there/segments/" + child.DirName() + "/seg00002.ts"; rec.Body.String() != want || rec.Header().Get("Content-Type") != "video/MP2T" {
				t.Errorf("a piece: %q as %q, want %q", rec.Body, rec.Header().Get("Content-Type"), want)
			}
			_ = store.Delete(t.Context(), child.ID)
		}
	}
	if len(jobs) != 2 || !jobs[0].Elsewhere || jobs[0].FilePath != "link://there/film" || jobs[1].StartOffsetSec != 400 {
		t.Errorf("the jobs: %+v", jobs)
	}
}

// A worker of this server reads a film with an address that is for this film only, and for
// a day.
func TestSourceFiles(t *testing.T) {
	home := func() string { return NodeHost("10.0.0.5", ":7070") }
	dir := t.TempDir()
	path := filepath.Join(dir, "film.mkv")
	if err := os.WriteFile(path, []byte("a whole film"), 0o600); err != nil {
		t.Fatal(err)
	}
	film := media.File{ID: uuid.New(), FilePath: path, Status: "active", VideoCodec: strPtr("h264")}
	other := media.File{ID: uuid.New(), FilePath: path, Status: "missing", VideoCodec: strPtr("h264")}
	files := &mockTranscodeMedia{files: []media.File{film, other}}
	h := NewSourceFiles(files, mediastore.Local{}, home, "a secret", slog.Default())
	get := func(id uuid.UUID, query, span string) *httptest.ResponseRecorder {
		req := withChiParam(httptest.NewRequest(http.MethodGet, "/media/source/"+id.String()+"?"+query, nil), "id", id.String())
		if span != "" {
			req.Header.Set("Range", span)
		}
		rec := httptest.NewRecorder()
		h.Serve(rec, req)
		return rec
	}
	signed := func(h *SourceFiles, id uuid.UUID, until time.Time) string {
		return fmt.Sprintf("until=%d&token=%s", until.Unix(), h.sign(id, until.Unix()))
	}
	soon := time.Now().Add(time.Hour)
	if rec := get(film.ID, signed(h, film.ID, soon), "bytes=2-6"); rec.Code != http.StatusPartialContent || rec.Body.String() != "whole" {
		t.Errorf("a part of it: %d %q", rec.Code, rec.Body)
	}
	for what, query := range map[string]string{
		"nothing": "", "another film's": signed(h, other.ID, soon), "yesterday's": signed(h, film.ID, time.Now().Add(-time.Minute)),
		"with another day":    strings.Replace(signed(h, film.ID, soon), "until=", "until=9", 1),
		"another server's":    signed(NewSourceFiles(files, mediastore.Local{}, home, "another secret", nil), film.ID, soon),
		"without any secrets": signed(NewSourceFiles(files, mediastore.Local{}, home, "", nil), film.ID, soon),
	} {
		if rec := get(film.ID, query, ""); rec.Code != http.StatusNotFound || strings.Contains(rec.Body.String(), "whole") {
			t.Errorf("%s: %d %q", what, rec.Code, rec.Body)
		}
	}
	if rec := get(other.ID, signed(h, other.ID, soon), ""); rec.Code != http.StatusNotFound {
		t.Errorf("one that is gone: %d", rec.Code)
	}
	if a := h.Address(t.Context(), film.ID, path); !strings.HasPrefix(a, "http://10.0.0.5:7070/media/source/"+film.ID.String()+"?until=") {
		t.Errorf("the address: %s", a)
	}
	if a := NewSourceFiles(files, mediastore.Local{}, home, "", nil).Address(t.Context(), film.ID, path); a != "" {
		t.Errorf("without a secret: %s", a)
	}
}

// rungElsewhere plays one quality step that a linked server converts. The first attempt to
// have it begin can fail.
func rungElsewhere(t *testing.T, fmp4 bool) (get func(name string, giveUp time.Duration) (int, time.Duration), dispatched *atomic.Int64, fail *atomic.Bool) {
	v := testvalkey.New(t)
	h, store, segTok := segmentTestHandler(v)
	parent, rung := abrTestParent(t, store)
	parent.Elsewhere = true
	parent.FilePath = "link://there/film"
	parent.HEVCOutput = fmp4
	if err := store.Create(context.Background(), *parent); err != nil {
		t.Fatal(err)
	}
	dispatched, fail = &atomic.Int64{}, &atomic.Bool{}
	worker := newFakeSegmentWorker(t, 40)
	store.WithElsewhere(func(ctx context.Context, j transcode.TranscodeJob) (string, error) {
		dispatched.Add(1)
		if fail.Load() {
			return "", fmt.Errorf("have it converted: %w", mediastore.ErrOffline)
		}
		return worker.addr, store.SetWorkerInfo(ctx, j.SessionID, "link", worker.addr, fmp4, false)
	})
	tok, err := segTok.Issue(context.Background(), parent.ID, parent.UserID)
	if err != nil {
		t.Fatal(err)
	}
	srv := segmentTestServer(t, h)
	return func(name string, giveUp time.Duration) (int, time.Duration) {
		began := time.Now()
		ctx, cancel := context.WithTimeout(context.Background(), giveUp)
		defer cancel()
		req, _ := http.NewRequestWithContext(ctx, "GET", srv.URL+"/sessions/"+parent.ID+"/abr/"+rung.Label+"/seg/"+name+"?token="+tok, nil)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			return 0, time.Since(began)
		}
		res.Body.Close()
		return res.StatusCode, time.Since(began)
	}, dispatched, fail
}

// The link breaks just when a quality step is to begin. The player is told at once to try
// again, and then it does begin.
func TestABR_ElsewhereAfterAFailure(t *testing.T) {
	for _, c := range []struct {
		fmp4         bool
		first, again string
	}{{true, "init.mp4", "init.mp4"}, {false, "100.ts", "102.ts"}} {
		get, n, fail := rungElsewhere(t, c.fmp4)
		fail.Store(true)
		if code, took := get(c.first, 20*time.Second); code != http.StatusServiceUnavailable || took > 3*time.Second {
			t.Errorf("%s while the link is down: %d after %s", c.first, code, took)
		}
		fail.Store(false)
		if code, took := get(c.again, 20*time.Second); code != http.StatusOK || took > 3*time.Second || n.Load() != 2 {
			t.Errorf("%s when it is back: %d after %s, begun %d times", c.again, code, took, n.Load())
		}
	}
}

// The server ends every answer after a minute, except those that go on. A worker reads a
// film for hours.
func TestSourceFiles_TakesItsTime(t *testing.T) {
	path := filepath.Join(t.TempDir(), "film.mkv")
	if err := os.WriteFile(path, make([]byte, 20<<20), 0o600); err != nil {
		t.Fatal(err)
	}
	film := media.File{ID: uuid.New(), FilePath: path, Status: "active", VideoCodec: strPtr("h264")}
	home := func() string { return "" }
	h := NewSourceFiles(&mockTranscodeMedia{files: []media.File{film}}, mediastore.Local{}, home, "a secret", slog.Default())
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { h.Serve(w, withChiParam(r, "id", film.ID.String())) }))
	srv.Config.WriteTimeout = 500 * time.Millisecond
	srv.Start()
	defer srv.Close()
	until := time.Now().Add(time.Hour).Unix()
	res, err := http.Get(fmt.Sprintf("%s/media/source/%s?until=%d&token=%s", srv.URL, film.ID, until, h.sign(film.ID, until))) //nolint:noctx // a test
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	n := int64(0)
	for range 4 { // as slowly as a film is watched
		m, _ := io.CopyN(io.Discard, res.Body, 4<<20)
		n += m
		time.Sleep(300 * time.Millisecond)
	}
	m, err := io.Copy(io.Discard, res.Body)
	if n+m != 20<<20 || err != nil {
		t.Errorf("%d of %d bytes, %v", n+m, 20<<20, err)
	}
}
