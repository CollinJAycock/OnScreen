package transcode

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"
)

// The worker's pre-probe must carry the same probe caps as the encode it
// precedes, ahead of the input (they are input options).
func TestSourceProbeArgs_CarryProbeCaps(t *testing.T) {
	args := sourceProbeArgs("/media/movie.mkv")
	in := slices.Index(args, "/media/movie.mkv")
	ad := slices.Index(args, "-analyzeduration")
	ps := slices.Index(args, "-probesize")
	if ad < 0 || ps < 0 {
		t.Fatalf("pre-probe argv has no probe caps: %v", args)
	}
	if args[ad+1] != probeCapArgs[1] || args[ps+1] != probeCapArgs[3] {
		t.Errorf("pre-probe caps %s/%s differ from the encode's %v", args[ad+1], args[ps+1], probeCapArgs)
	}
	if in != len(args)-1 || ad > in || ps > in {
		t.Errorf("probe caps must precede the input: %v", args)
	}
	// The encode itself still carries them.
	hls := BuildHLS(BuildArgs{InputPath: "/media/movie.mkv", SessionDir: t.TempDir(), Encoder: EncoderCopy, AudioCodec: "copy", AudioStreamIndex: -1})
	if !slices.Contains(hls, "-analyzeduration") || !slices.Contains(hls, "-probesize") {
		t.Errorf("BuildHLS lost its probe caps: %v", hls)
	}
}

func countingProbe(t *testing.T) *atomic.Int32 {
	t.Helper()
	var n atomic.Int32
	old := runSourceProbe
	runSourceProbe = func(context.Context, string) (sourceProbe, bool) {
		n.Add(1)
		return sourceProbe{rotationDeg: 90, bitrateKbps: 1234}, true
	}
	t.Cleanup(func() { runSourceProbe = old })
	return &n
}

// A rung switch or a scrub restart re-dispatches a job for the same file; its
// probe is reused until the file changes.
func TestSourceProbeCache_LocalFileKeyedOnSizeAndMtime(t *testing.T) {
	n := countingProbe(t)
	var c sourceProbeCache
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "movie.mkv")
	if err := os.WriteFile(path, []byte("v1"), 0o600); err != nil {
		t.Fatal(err)
	}

	for i := 0; i < 3; i++ {
		if p := c.probe(ctx, path); p.rotationDeg != 90 || p.bitrateKbps != 1234 {
			t.Fatalf("probe = %+v", p)
		}
	}
	if got := n.Load(); got != 1 {
		t.Fatalf("ffprobe ran %d times for an unchanged file, want 1", got)
	}

	// Replaced file (new size and mtime) → probed again.
	if err := os.WriteFile(path, []byte("version 2"), 0o600); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(time.Hour)
	if err := os.Chtimes(path, future, future); err != nil {
		t.Fatal(err)
	}
	c.probe(ctx, path)
	if got := n.Load(); got != 2 {
		t.Fatalf("ffprobe ran %d times after the file changed, want 2", got)
	}
}

func TestSourceProbeCache_FailedProbeNotCached(t *testing.T) {
	var n atomic.Int32
	old := runSourceProbe
	runSourceProbe = func(context.Context, string) (sourceProbe, bool) {
		n.Add(1)
		return sourceProbe{}, false
	}
	t.Cleanup(func() { runSourceProbe = old })
	var c sourceProbeCache
	path := filepath.Join(t.TempDir(), "movie.mkv")
	if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	c.probe(context.Background(), path)
	c.probe(context.Background(), path)
	if got := n.Load(); got != 2 {
		t.Errorf("a failed probe was cached (%d runs, want 2)", got)
	}
}

// A storage-less worker reads the source over HTTP with a per-session token;
// the identity comes from a ranged GET and ignores the token.
func TestSourceProbeCache_HTTPSourceKeyedOnValidator(t *testing.T) {
	n := countingProbe(t)
	var c sourceProbeCache
	ctx := context.Background()
	mod := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	body := bytes.Repeat([]byte("a"), 4096)
	var gets atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gets.Add(1)
		if r.Header.Get("Range") != "bytes=0-0" {
			t.Errorf("identity request Range = %q", r.Header.Get("Range"))
		}
		http.ServeContent(w, r, "movie.mkv", mod, bytes.NewReader(body))
	}))
	defer srv.Close()

	c.probe(ctx, srv.URL+"/media/stream/f1?token=a")
	c.probe(ctx, srv.URL+"/media/stream/f1?token=b")
	if got := n.Load(); got != 1 {
		t.Fatalf("ffprobe ran %d times for one unchanged HTTP source, want 1", got)
	}
	// Another file on the same host is its own entry.
	c.probe(ctx, srv.URL+"/media/stream/f2?token=a")
	if got := n.Load(); got != 2 {
		t.Fatalf("a different file reused another file's probe (%d runs, want 2)", got)
	}
	// The file changes on the primary → new Last-Modified → probed again.
	mod = mod.Add(time.Hour)
	c.probe(ctx, srv.URL+"/media/stream/f1?token=c")
	if got := n.Load(); got != 3 {
		t.Fatalf("ffprobe ran %d times after the HTTP source changed, want 3", got)
	}
	if gets.Load() != 4 {
		t.Errorf("identity requests = %d, want 4", gets.Load())
	}
}

// No validator (and no size) → no identity → always probe.
func TestSourceProbeCache_HTTPWithoutValidatorNotCached(t *testing.T) {
	n := countingProbe(t)
	var c sourceProbeCache
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Range", "bytes 0-0/10")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write([]byte("a"))
	}))
	defer srv.Close()
	c.probe(context.Background(), srv.URL+"/x")
	c.probe(context.Background(), srv.URL+"/x")
	if got := n.Load(); got != 2 {
		t.Errorf("source without a validator was cached (%d runs, want 2)", got)
	}
}

func TestSourceProbeCache_Bounded(t *testing.T) {
	var c sourceProbeCache
	t0 := time.Unix(1_700_000_000, 0)
	for i := 0; i < sourceProbeCacheMax+10; i++ {
		c.store(string(rune('a'+i%26))+time.Duration(i).String(), sourceProbe{}, t0.Add(time.Duration(i)*time.Second))
	}
	if len(c.m) != sourceProbeCacheMax {
		t.Errorf("cache holds %d entries, want the %d cap", len(c.m), sourceProbeCacheMax)
	}
}
