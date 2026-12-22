package v1

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/domain/media"
)

// An embedded subtitle extraction is whatever the source file makes ffmpeg
// write, so a huge (or compression-bomb) text track used to fill the cache
// disk and be read whole into memory on every request. These pin the cap.

func withSubtitleCap(t *testing.T, n int64) {
	t.Helper()
	old := maxEmbeddedSubtitleBytes
	maxEmbeddedSubtitleBytes = n
	t.Cleanup(func() { maxEmbeddedSubtitleBytes = old })
}

// subtitleCapFixture is a handler with a cache dir and one text stream (3)
// on a file whose source doesn't exist, so any attempt to extract fails.
func subtitleCapFixture(t *testing.T) (*ItemHandler, string, uuid.UUID) {
	t.Helper()
	cacheDir := t.TempDir()
	fileID, itemID := uuid.New(), uuid.New()
	ms := &mockItemMedia{
		file: &media.File{ID: fileID, Status: "active", FilePath: filepath.Join(cacheDir, "missing.mkv"),
			MediaItemID: itemID, SubtitleStreams: []byte(`[{"index":3,"codec":"subrip"}]`)},
		item: &media.Item{ID: itemID, LibraryID: uuid.New(), Type: "movie"},
	}
	h := newItemHandler(ms).WithSubtitleCache(cacheDir)
	cachePath := filepath.Join(cacheDir, "embedded", fileID.String(), "3.vtt")
	if err := os.MkdirAll(filepath.Dir(cachePath), 0o755); err != nil {
		t.Fatal(err)
	}
	return h, cachePath, fileID
}

func serveSubtitleReq(h *ItemHandler, fileID uuid.UUID, query string, hdr map[string]string) *httptest.ResponseRecorder {
	req := withChiParams(httptest.NewRequest("GET", "/x"+query, nil), "fileId", fileID.String(), "streamIndex", "3")
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeSubtitle(rec, withViewer(req))
	return rec
}

func TestServeSubtitle_CachedTrackPastCapIsRefused(t *testing.T) {
	withSubtitleCap(t, 64)
	h, cachePath, fileID := subtitleCapFixture(t)
	big := "WEBVTT\n\n" + strings.Repeat("00:00:01.000 --> 00:00:02.000\nline\n\n", 100)
	if err := os.WriteFile(cachePath, []byte(big), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", t.TempDir()) // no ffmpeg: an extraction attempt would 500
	for i, q := range []string{"", "?start_ms=1000"} {
		rec := serveSubtitleReq(h, fileID, q, nil)
		if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "SUBTITLE_TOO_LARGE") {
			t.Fatalf("query %q: status %d body %.80q; want 422 SUBTITLE_TOO_LARGE", q, rec.Code, rec.Body.String())
		}
		if i == 0 {
			// The oversized cache file is replaced by the marker, so later
			// requests don't stat (or keep) it again.
			if _, err := os.Stat(cachePath); !os.IsNotExist(err) {
				t.Fatalf("oversized cache file still there (stat err %v)", err)
			}
			if _, err := os.Stat(cachePath + subtitleTooLargeSuffix); err != nil {
				t.Fatalf("no too-large marker: %v", err)
			}
		}
	}
}

// Shifting a large cached track holds it (twice) in memory for as long as
// the client reads, so those requests take one of a few slots; a small
// track or no offset doesn't wait.
func TestServeSubtitle_LargeShiftWaitsForASlot(t *testing.T) {
	old := subtitleShiftFreeBytes
	subtitleShiftFreeBytes = 64
	t.Cleanup(func() { subtitleShiftFreeBytes = old })
	h, cachePath, fileID := subtitleCapFixture(t)
	if cap(h.subtitleShiftSem) != subtitleShiftSlots {
		t.Fatalf("shift semaphore has %d slots, want %d", cap(h.subtitleShiftSem), subtitleShiftSlots)
	}
	big := "WEBVTT\n\n" + strings.Repeat("00:00:01.000 --> 00:00:02.000\nline\n\n", 10)
	if err := os.WriteFile(cachePath, []byte(big), 0o644); err != nil {
		t.Fatal(err)
	}
	// Every slot busy.
	for range cap(h.subtitleShiftSem) {
		h.subtitleShiftSem <- struct{}{}
	}

	// No offset: streamed from the file, no slot needed.
	if rec := serveSubtitleReq(h, fileID, "", nil); rec.Code != http.StatusOK || rec.Body.String() != big {
		t.Fatalf("no offset: status %d body %.60q", rec.Code, rec.Body.String())
	}

	// An offset waits for a slot...
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- serveSubtitleReq(h, fileID, "?start_ms=500", nil) }()
	select {
	case rec := <-done:
		t.Fatalf("shifted a large track with every slot busy: status %d", rec.Code)
	case <-time.After(200 * time.Millisecond):
	}
	// ...and is served once one frees.
	<-h.subtitleShiftSem
	select {
	case rec := <-done:
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "00:00:00.500 --> 00:00:01.500") {
			t.Fatalf("after a slot freed: status %d body %.80q", rec.Code, rec.Body.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("still waiting after a slot freed")
	}
	if n := len(h.subtitleShiftSem); n != cap(h.subtitleShiftSem)-1 {
		t.Fatalf("%d slots taken after the request, want %d (its slot given back)", n, cap(h.subtitleShiftSem)-1)
	}

	// A client that gives up while waiting gets nothing and takes no slot.
	h.subtitleShiftSem <- struct{}{}
	ctx, cancel := context.WithCancel(context.Background())
	req := withChiParams(httptest.NewRequest("GET", "/x?start_ms=500", nil).WithContext(ctx), "fileId", fileID.String(), "streamIndex", "3")
	rec := httptest.NewRecorder()
	go func() { time.Sleep(50 * time.Millisecond); cancel() }()
	h.ServeSubtitle(rec, withViewer(req))
	if rec.Body.Len() != 0 {
		t.Fatalf("wrote %d bytes to a client that went away", rec.Body.Len())
	}

	// A small track is shifted without a slot.
	subtitleShiftFreeBytes = int64(len(big))
	if rec := serveSubtitleReq(h, fileID, "?start_ms=500", nil); rec.Code != http.StatusOK {
		t.Fatalf("small track with every slot busy: status %d", rec.Code)
	}
}

func TestServeSubtitle_TooLargeMarkerSkipsExtraction(t *testing.T) {
	h, cachePath, fileID := subtitleCapFixture(t)
	if err := os.WriteFile(cachePath+subtitleTooLargeSuffix, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", t.TempDir()) // no ffmpeg: an extraction attempt would 500
	rec := serveSubtitleReq(h, fileID, "", nil)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status %d body %q; want 422 from the marker", rec.Code, rec.Body.String())
	}
}

// With no offset a cached track is streamed from the file, not buffered, and
// still revalidates to a 304; an offset still shifts the cues.
func TestServeSubtitle_CachedNoOffsetStreamsAndRevalidates(t *testing.T) {
	h, cachePath, fileID := subtitleCapFixture(t)
	want := "WEBVTT\n\n00:00:01.000 --> 00:00:02.000\nCached\n"
	if err := os.WriteFile(cachePath, []byte(want), 0o644); err != nil {
		t.Fatal(err)
	}
	rec := serveSubtitleReq(h, fileID, "", nil)
	if rec.Code != http.StatusOK || rec.Body.String() != want {
		t.Fatalf("status %d body %q", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "text/vtt; charset=utf-8" {
		t.Errorf("Content-Type = %q", ct)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "private, no-cache" {
		t.Errorf("Cache-Control = %q", cc)
	}
	if lm := rec.Header().Get("Last-Modified"); lm != "" {
		t.Errorf("Last-Modified = %q; revalidation must go by ETag only", lm)
	}
	etag := rec.Header().Get("ETag")
	if etag == "" {
		t.Fatal("no ETag")
	}
	if rec := serveSubtitleReq(h, fileID, "", map[string]string{"If-None-Match": etag}); rec.Code != http.StatusNotModified {
		t.Errorf("revalidation: %d, want 304", rec.Code)
	}
	shifted := serveSubtitleReq(h, fileID, "?start_ms=500", map[string]string{"If-None-Match": etag})
	if shifted.Code != http.StatusOK || !strings.Contains(shifted.Body.String(), "00:00:00.500 --> 00:00:01.500") {
		t.Errorf("with an offset: %d %q", shifted.Code, shifted.Body.String())
	}
	if shifted.Header().Get("ETag") == etag {
		t.Error("an offset must change the ETag")
	}
}

func TestSubtitleCapWriter_StopsAtTheCap(t *testing.T) {
	withSubtitleCap(t, 10)
	var buf bytes.Buffer
	w := newSubtitleCapWriter(&buf)
	if n, err := w.Write([]byte("123456")); n != 6 || err != nil {
		t.Fatalf("first write = %d, %v", n, err)
	}
	if w.exceeded {
		t.Fatal("exceeded before the cap")
	}
	n, err := w.Write([]byte("7890ab"))
	if n != 4 || !errors.Is(err, errSubtitleTooLarge) || !w.exceeded {
		t.Fatalf("write past the cap = %d, %v (exceeded %v)", n, err, w.exceeded)
	}
	if _, err := w.Write([]byte("c")); !errors.Is(err, errSubtitleTooLarge) {
		t.Fatalf("write after the cap = %v", err)
	}
	if buf.String() != "1234567890" {
		t.Fatalf("buffer = %q", buf.String())
	}
}
