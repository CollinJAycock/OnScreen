package preencode

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/mediastore"
	"github.com/onscreen/onscreen/internal/staticabr"
	"github.com/onscreen/onscreen/internal/transcode"
)

func discardLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// readOnlyStore is a Store that is NOT a Putter.
type readOnlyStore struct{}

func (readOnlyStore) Open(context.Context, string) (io.ReadSeekCloser, error) {
	return nil, mediastore.ErrNotFound
}
func (readOnlyStore) Stat(context.Context, string) (mediastore.FileInfo, error) {
	return mediastore.FileInfo{}, mediastore.ErrNotFound
}
func (readOnlyStore) SignedURL(context.Context, string, time.Duration) (string, error) {
	return "", nil
}

func TestRungArgs_H264(t *testing.T) {
	e := New(nil, "", "ffmpeg", 6, 0, discardLogger())
	r := transcode.Rendition{Label: "720p", Height: 720, Width: 1280, BitrateKbps: 4000}
	args := strings.Join(e.rungArgs("/media/src.mkv", "h264", r, "/tmp/720p"), " ")

	for _, want := range []string{"libx264", "scale=-2:720", "4000k", "-f hls", "index.m3u8", "0:a:0?", "-hls_playlist_type vod"} {
		if !strings.Contains(args, want) {
			t.Errorf("args missing %q in: %s", want, args)
		}
	}
	if strings.Contains(args, "hvc1") {
		t.Error("h264 must not set the hvc1 tag")
	}
	if strings.Contains(args, "-reconnect") {
		t.Error("a local path input must not get reconnect flags")
	}
}

func TestRungArgs_HEVC_TagAndURLReconnect(t *testing.T) {
	e := New(nil, "", "ffmpeg", 6, 0, discardLogger())
	r := transcode.Rendition{Label: "1080p", Height: 1080, Width: 1920, BitrateKbps: 6000}
	args := strings.Join(e.rungArgs("https://cdn.example/src.mkv", "hevc", r, "/tmp/1080p"), " ")

	for _, want := range []string{"libx265", "-tag:v hvc1", "-reconnect 1"} {
		if !strings.Contains(args, want) {
			t.Errorf("args missing %q in: %s", want, args)
		}
	}
}

func TestEncode_ReadOnlyStoreErrors(t *testing.T) {
	// The Putter check happens before any ffmpeg work, so this needs no ffmpeg.
	e := New(readOnlyStore{}, "", "ffmpeg", 6, 0, discardLogger())
	err := e.Encode(context.Background(), staticabr.Source{
		FileID: uuid.New(), Width: 1920, Height: 1080, BitrateKbps: 8000, Codec: "h264",
	})
	if err == nil {
		t.Error("expected an error encoding to a read-only store")
	}
}

func TestKey_PrefixApplied(t *testing.T) {
	e := New(nil, "/var/cache/static", "ffmpeg", 6, 0, discardLogger())
	if got := e.key(staticabr.MasterKey(uuid.Nil)); !strings.HasPrefix(got, "/var/cache/static/static-abr/") {
		t.Errorf("key not prefixed: %s", got)
	}
	// Empty prefix (object storage) leaves the key bucket-relative.
	e2 := New(nil, "", "ffmpeg", 6, 0, discardLogger())
	if got := e2.key("static-abr/x/master.m3u8"); got != "static-abr/x/master.m3u8" {
		t.Errorf("empty prefix changed key: %s", got)
	}
}

// manifestStore is a writable object-storage-shaped Store whose source object
// is a DASH manifest: a signed URL handed to ffmpeg would have it fetch every
// URL the manifest names.
type manifestStore struct{}

func (manifestStore) Open(context.Context, string) (io.ReadSeekCloser, error) {
	return nopRSC{strings.NewReader(`<MPD><BaseURL>http://169.254.169.254/latest/</BaseURL></MPD>`)}, nil
}
func (manifestStore) Stat(context.Context, string) (mediastore.FileInfo, error) {
	return mediastore.FileInfo{Size: 64}, nil
}
func (manifestStore) SignedURL(context.Context, string, time.Duration) (string, error) {
	return "https://bucket.example/src.mkv?X-Amz-Signature=x", nil
}
func (manifestStore) Put(context.Context, string, []byte) error { return nil }

type nopRSC struct{ io.ReadSeeker }

func (nopRSC) Close() error { return nil }

// A22: the source object is read through the store and refused before ffmpeg
// (here a binary that doesn't exist, so any exec would fail differently) runs.
func TestEncode_RefusesManifestSourceObject(t *testing.T) {
	e := New(manifestStore{}, "", "ffmpeg-must-not-run", 6, 0, discardLogger())
	err := e.Encode(context.Background(), staticabr.Source{
		FileID: uuid.New(), FilePath: "/media/Movies/x.mkv", Width: 1920, Height: 1080, BitrateKbps: 8000, Codec: "h264",
	})
	if !errors.Is(err, mediastore.ErrReferenceObject) {
		t.Errorf("Encode = %v, want ErrReferenceObject before any ffmpeg run", err)
	}
}

// The planner decides what to encode by asking a checker whether a ladder
// exists. With a local STATIC_ABR_ROOT the encoder writes under that root, so a
// checker without the same prefix never finds the output and the same titles
// re-encode every night. Encoder.Checker is the one the planner must use.
func TestChecker_FindsEncoderOutputUnderPrefix(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	store := mediastore.Local{}
	e := New(store, root, "ffmpeg", 6, 0, discardLogger())

	id := uuid.New()
	// The two keys Encode writes last, through the same key function.
	if err := store.Put(ctx, e.key(staticabr.MasterKey(id)), []byte("#EXTM3U\n")); err != nil {
		t.Fatalf("put master: %v", err)
	}
	if err := store.Put(ctx, e.key(staticabr.HashKey(id)), []byte("hash-1")); err != nil {
		t.Fatalf("put hash: %v", err)
	}

	ok, err := e.Checker().IsEncoded(ctx, id, "hash-1")
	if err != nil {
		t.Fatalf("IsEncoded: %v", err)
	}
	if !ok {
		t.Fatal("Checker does not see a ladder the encoder wrote under a non-empty prefix")
	}
	if ok, _ := e.Checker().IsEncoded(ctx, id, "hash-2"); ok {
		t.Error("a changed source hash must read as not encoded")
	}

	plan, err := staticabr.Plan(ctx, []staticabr.Title{{FileID: id, SourceHash: "hash-1", PlayCount: 10}}, e.Checker(), 3, 10)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if len(plan) != 0 {
		t.Errorf("Plan re-selected an already-encoded title: %+v", plan)
	}
}
