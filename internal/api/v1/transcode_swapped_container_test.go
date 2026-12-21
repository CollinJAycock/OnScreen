package v1

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/config"
	"github.com/onscreen/onscreen/internal/domain/media"
	"github.com/onscreen/onscreen/internal/mediastore"
	"github.com/onscreen/onscreen/internal/scanner"
	"github.com/onscreen/onscreen/internal/testvalkey"
	"github.com/onscreen/onscreen/internal/transcode"
)

// swappedFile returns a media row that was indexed as real Matroska — full
// codec + resolution metadata, so lazyReprobe's "metadata complete" early
// return applies — whose on-disk bytes have since been replaced by content.
func swappedFile(t *testing.T, content string) media.File {
	t.Helper()
	path := filepath.Join(t.TempDir(), "movie.mkv")
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	w, h := 1920, 1080
	return media.File{
		ID:          uuid.New(),
		FilePath:    path,
		Container:   strPtr("matroska,webm"),
		VideoCodec:  strPtr("h264"),
		AudioCodec:  strPtr("aac"),
		ResolutionW: &w,
		ResolutionH: &h,
	}
}

var playlistPayloads = map[string]string{
	"hls":      "#EXTM3U\n#EXTINF:10,\nfile:///etc/passwd\n",
	"ffconcat": "ffconcat version 1.0\nfile '/etc/passwd'\n",
}

// A file indexed as Matroska and later replaced at the same path by a playlist
// kept its old row, and lazyReprobe returned before probing because the row's
// metadata was complete — so Decide handed out a verdict and Start transcoded
// the playlist, following the references inside it.
func TestDecision_RefusesFileSwappedForPlaylist(t *testing.T) {
	for name, payload := range playlistPayloads {
		t.Run(name, func(t *testing.T) {
			h := newDecisionHandler(t, swappedFile(t, payload))
			rec := httptest.NewRecorder()
			h.Decision(rec, decisionRequest(t, "videoDecoder=h264,audioDecoder=aac,protocols=mkv:mp4", true))
			if rec.Code != http.StatusUnsupportedMediaType || !bodyHas(rec, "UNSUPPORTED_CONTAINER") {
				t.Errorf("got %d %s, want 415 UNSUPPORTED_CONTAINER", rec.Code, rec.Body.String())
			}
		})
	}
}

// startSwapped runs Start for file with verify as the pre-flight check.
func startSwapped(t *testing.T, file media.File,
	verify func(context.Context, string) (scanner.SourceStatus, error)) *httptest.ResponseRecorder {
	t.Helper()
	v := testvalkey.New(t)
	h := NewNativeTranscodeHandler(transcode.NewSessionStore(v), transcode.NewSegmentTokenManager(v),
		&mockTranscodeMedia{
			item:  &media.Item{ID: uuid.New(), Type: "movie", Title: "Test"},
			files: []media.File{file},
		}, &config.Config{TranscodeMaxHeight: 2160}, slog.Default()).WithLibraryAccess(allowAllLibraries{}).
		WithVerifySource(verify)

	req := httptest.NewRequest("POST", "/api/v1/items/"+uuid.New().String()+"/transcode",
		bytes.NewReader([]byte(`{"height":720}`)))
	req = withChiParam(req, "id", uuid.New().String())
	req = withClaims(req)
	rec := httptest.NewRecorder()
	h.Start(rec, req)
	return rec
}

// verifyMustNotRun fails the test if Start reaches the ffprobe pre-flight.
func verifyMustNotRun(t *testing.T) func(context.Context, string) (scanner.SourceStatus, error) {
	return func(context.Context, string) (scanner.SourceStatus, error) {
		t.Error("VerifySource (ffprobe) ran on a playlist/reference container")
		return scanner.SourceOK, nil
	}
}

// Start used to run VerifySource — an ffprobe, whose HLS demuxer follows the
// references in the playlist — BEFORE the byte sniff, and answered 422
// SOURCE_UNREADABLE instead of 415. The sniff must come first.
func TestStart_RefusesFileSwappedForPlaylist(t *testing.T) {
	for name, payload := range playlistPayloads {
		t.Run(name, func(t *testing.T) {
			rec := startSwapped(t, swappedFile(t, payload), verifyMustNotRun(t))
			if rec.Code != http.StatusUnsupportedMediaType || !bodyHas(rec, "UNSUPPORTED_CONTAINER") {
				t.Errorf("got %d %s, want 415 UNSUPPORTED_CONTAINER", rec.Code, rec.Body.String())
			}
		})
	}
}

// A row whose stored container is itself a reference demuxer is refused on the
// stored name alone, also before VerifySource.
func TestStart_RefusesStoredReferenceContainerBeforeProbe(t *testing.T) {
	f := swappedFile(t, "\x1a\x45\xdf\xa3binary")
	f.Container = strPtr("hls")
	rec := startSwapped(t, f, verifyMustNotRun(t))
	if rec.Code != http.StatusUnsupportedMediaType || !bodyHas(rec, "UNSUPPORTED_CONTAINER") {
		t.Errorf("got %d %s, want 415 UNSUPPORTED_CONTAINER", rec.Code, rec.Body.String())
	}
}

// Swapped between the handler's sniff and VerifySource: VerifySource's own
// sniff refuses it, and Start still reports 415, not 422.
func TestStart_VerifySourceUnsafeContainerIs415(t *testing.T) {
	rec := startSwapped(t, swappedFile(t, "\x1a\x45\xdf\xa3binary"),
		func(context.Context, string) (scanner.SourceStatus, error) {
			return scanner.SourceUnreadable, scanner.ErrUnsafeContainer
		})
	if rec.Code != http.StatusUnsupportedMediaType || !bodyHas(rec, "UNSUPPORTED_CONTAINER") {
		t.Errorf("got %d %s, want 415 UNSUPPORTED_CONTAINER", rec.Code, rec.Body.String())
	}
}

// Control: real (binary) media at the path still gets a verdict — the sniff
// must not refuse ordinary files.
func TestDecision_BinaryMediaStillPlays(t *testing.T) {
	h := newDecisionHandler(t, swappedFile(t, "\x1a\x45\xdf\xa3\x9f\x42\x86\x81\x01matroska-ish"))
	rec := httptest.NewRecorder()
	h.Decision(rec, decisionRequest(t, "videoDecoder=h264,audioDecoder=aac,protocols=mkv:mp4", true))
	if rec.Code != http.StatusOK {
		t.Errorf("binary media refused: got %d %s", rec.Code, rec.Body.String())
	}
}

// objectSourceStore is an object-storage-shaped Store holding the source: a
// transcode worker would be handed its signed URL.
type objectSourceStore struct{ body string }

func (s objectSourceStore) Open(context.Context, string) (io.ReadSeekCloser, error) {
	return staticNopCloser{strings.NewReader(s.body)}, nil
}
func (s objectSourceStore) Stat(context.Context, string) (mediastore.FileInfo, error) {
	return mediastore.FileInfo{Size: int64(len(s.body))}, nil
}
func (s objectSourceStore) SignedURL(context.Context, string, time.Duration) (string, error) {
	return "https://bucket.example/movie.mkv?X-Amz-Signature=x", nil
}

// A22: with object storage the swapped-file sniff used to be skipped ("the
// scan-time ffprobe format check is the guard"), so a source replaced in the
// bucket by a manifest reached ffprobe / the worker's ffmpeg as a signed URL,
// with the network stack on. Start now reads the object through the store.
func TestStart_RefusesObjectStorageManifestBeforeProbe(t *testing.T) {
	for name, payload := range map[string]string{
		"hls":  "#EXTM3U\n#EXTINF:10,\nhttp://169.254.169.254/latest/meta-data/?x.ts\n",
		"dash": `<?xml version="1.0"?><MPD><Period><BaseURL>http://10.0.0.1/admin</BaseURL></Period></MPD>`,
	} {
		t.Run(name, func(t *testing.T) {
			f := swappedFile(t, "\x1a\x45\xdf\xa3binary") // the local bytes are not what's served
			f.FilePath = "/media/Movies/movie.mkv"
			v := testvalkey.New(t)
			h := NewNativeTranscodeHandler(transcode.NewSessionStore(v), transcode.NewSegmentTokenManager(v),
				&mockTranscodeMedia{
					item:  &media.Item{ID: uuid.New(), Type: "movie", Title: "Test"},
					files: []media.File{f},
				}, &config.Config{TranscodeMaxHeight: 2160}, slog.Default()).WithLibraryAccess(allowAllLibraries{}).
				WithVerifySource(verifyMustNotRun(t)).WithMediaStore(objectSourceStore{body: payload})
			req := httptest.NewRequest("POST", "/api/v1/items/"+uuid.New().String()+"/transcode",
				bytes.NewReader([]byte(`{"height":720}`)))
			req = withClaims(withChiParam(req, "id", uuid.New().String()))
			rec := httptest.NewRecorder()
			h.Start(rec, req)
			if rec.Code != http.StatusUnsupportedMediaType || !bodyHas(rec, "UNSUPPORTED_CONTAINER") {
				t.Errorf("got %d %s, want 415 UNSUPPORTED_CONTAINER", rec.Code, rec.Body.String())
			}
		})
	}
}

// flakyObjectStore is an object-storage source whose reads can fail and whose
// opens are counted.
type flakyObjectStore struct {
	body     string
	mtime    time.Time
	openErrs int // the next openErrs opens fail
	opens    int
	statErr  error
}

func (s *flakyObjectStore) Open(context.Context, string) (io.ReadSeekCloser, error) {
	s.opens++
	if s.openErrs > 0 {
		s.openErrs--
		return nil, errors.New("connection reset by peer")
	}
	return staticNopCloser{strings.NewReader(s.body)}, nil
}
func (s *flakyObjectStore) Stat(context.Context, string) (mediastore.FileInfo, error) {
	if s.statErr != nil {
		return mediastore.FileInfo{}, s.statErr
	}
	return mediastore.FileInfo{Size: int64(len(s.body)), ModTime: s.mtime}, nil
}
func (s *flakyObjectStore) SignedURL(context.Context, string, time.Duration) (string, error) {
	return "https://bucket.example/movie.mkv?X-Amz-Signature=x", nil
}

func objectSourceFile() *media.File {
	w, h := 1920, 1080
	return &media.File{
		ID: uuid.New(), FilePath: "/media/Movies/movie.mkv", Container: strPtr("matroska,webm"),
		VideoCodec: strPtr("h264"), ResolutionW: &w, ResolutionH: &h,
	}
}

const mkvBytes = "\x1a\x45\xdf\xa3\x9f\x42\x86\x81\x01matroska"

// A22 follow-up: the object-storage sniff ignored its read error and let the
// source through (fail-open), although the worker then opens the signed URL
// with the network stack on. A read that fails twice now refuses the source
// with a retryable 503; a single failure is retried.
func TestRefuseReferenceContainer_ObjectReadErrorFailsClosed(t *testing.T) {
	ctx := context.Background()
	store := &flakyObjectStore{body: mkvBytes, openErrs: 2}
	h := (&NativeTranscodeHandler{logger: slog.Default()}).WithMediaStore(store)
	f := objectSourceFile()
	err := h.refuseReferenceContainer(ctx, f)
	if !errors.Is(err, errSourceUnchecked) {
		t.Fatalf("unreadable object: err = %v, want errSourceUnchecked", err)
	}
	if store.opens != 2 {
		t.Errorf("opens = %d, want 2 (one retry)", store.opens)
	}
	rec := httptest.NewRecorder()
	h.failSourceCheck(rec, httptest.NewRequest(http.MethodPost, "/", nil), f, err)
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("unreadable object answered %d %s, want 503", rec.Code, rec.Body.String())
	}

	// One transient failure: the retry reads it.
	store = &flakyObjectStore{body: mkvBytes, openErrs: 1}
	h = (&NativeTranscodeHandler{logger: slog.Default()}).WithMediaStore(store)
	if err := h.refuseReferenceContainer(ctx, f); err != nil {
		t.Errorf("one failed read: err = %v, want the retry to pass it", err)
	}

	// A missing object is SOURCE_MISSING, not a retry.
	store = &flakyObjectStore{statErr: mediastore.ErrNotFound}
	h = (&NativeTranscodeHandler{logger: slog.Default()}).WithMediaStore(store)
	err = h.refuseReferenceContainer(ctx, f)
	rec = httptest.NewRecorder()
	h.failSourceCheck(rec, httptest.NewRequest(http.MethodPost, "/", nil), f, err)
	if rec.Code != http.StatusUnprocessableEntity || !bodyHas(rec, "SOURCE_MISSING") {
		t.Errorf("missing object answered %d %s, want 422 SOURCE_MISSING", rec.Code, rec.Body.String())
	}
}

// Every Decision and Start used to GET each part's object to sniff it. The
// verdict is now remembered per file and object version: a repeat costs a
// HEAD, and an object replaced in place (new size / modtime) is read again.
func TestRefuseReferenceContainer_CachesVerdictPerObjectVersion(t *testing.T) {
	ctx := context.Background()
	store := &flakyObjectStore{body: mkvBytes, mtime: time.Unix(1700000000, 0)}
	h := (&NativeTranscodeHandler{logger: slog.Default()}).WithMediaStore(store)
	f := objectSourceFile()
	for i := 0; i < 3; i++ {
		if err := h.refuseReferenceContainer(ctx, f); err != nil {
			t.Fatalf("media object refused: %v", err)
		}
	}
	if store.opens != 1 {
		t.Errorf("opens = %d over three checks, want 1", store.opens)
	}

	// Replaced in the bucket by a manifest: a new version, sniffed again.
	store.body = "#EXTM3U\n#EXTINF:10,\nhttp://169.254.169.254/latest/meta-data/?x.ts\n"
	store.mtime = store.mtime.Add(time.Minute)
	if err := h.refuseReferenceContainer(ctx, f); !errors.Is(err, scanner.ErrUnsafeContainer) {
		t.Errorf("swapped manifest: err = %v, want ErrUnsafeContainer", err)
	}
	if err := h.refuseReferenceContainer(ctx, f); !errors.Is(err, scanner.ErrUnsafeContainer) {
		t.Errorf("swapped manifest (cached): err = %v, want ErrUnsafeContainer", err)
	}
	if store.opens != 2 {
		t.Errorf("opens = %d, want 2 (one per object version)", store.opens)
	}

	// Another file at the same size and modtime is its own entry.
	if err := h.refuseReferenceContainer(ctx, objectSourceFile()); !errors.Is(err, scanner.ErrUnsafeContainer) || store.opens != 3 {
		t.Errorf("other file: err = %v opens = %d, want ErrUnsafeContainer after its own read", err, store.opens)
	}
}
