package scanner

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Sidecar files in a library folder are read during every scan, so an
// oversized one (a multi-GB cover.jpg or .lrc) used to be read whole and run
// the server out of memory on each full scan. Each read is now capped.

func lowerSidecarCaps(t *testing.T, lrc, art int64) {
	t.Helper()
	oldLRC, oldArt := maxLRCSidecarBytes, maxSidecarArtBytes
	maxLRCSidecarBytes, maxSidecarArtBytes = lrc, art
	t.Cleanup(func() { maxLRCSidecarBytes, maxSidecarArtBytes = oldLRC, oldArt })
}

func TestReadLRCSidecar_SkipsOversizedFile(t *testing.T) {
	lowerSidecarCaps(t, 32, 1<<20)
	dir := t.TempDir()
	audio := filepath.Join(dir, "song.flac")
	write(t, audio, []byte("audio"))
	write(t, filepath.Join(dir, "song.lrc"), []byte(strings.Repeat("[00:01.00]la\n", 10)))
	if got := readLRCSidecar(audio, nil); got != "" {
		t.Fatalf("oversized .lrc returned %d bytes, want it skipped", len(got))
	}
	write(t, filepath.Join(dir, "song.lrc"), []byte("[00:01.00]la"))
	if got := readLRCSidecar(audio, nil); got != "[00:01.00]la" {
		t.Fatalf("small .lrc = %q", got)
	}
}

// An oversized candidate is skipped like an empty one, so the next one in
// priority order still wins.
func TestFindArtOnDisk_SkipsOversizedCandidate(t *testing.T) {
	lowerSidecarCaps(t, 1<<20, 16)
	dir := t.TempDir()
	write(t, filepath.Join(dir, "cover.jpg"), bytes.Repeat([]byte("c"), 64))
	write(t, filepath.Join(dir, "folder.jpg"), []byte("folder-bytes"))
	got, ok := findArtOnDisk(dir, albumArtFilenames, nil)
	if !ok || string(got) != "folder-bytes" {
		t.Fatalf("got ok=%v %q; want the folder.jpg under the cap", ok, got)
	}
}

func TestFindArtOnDisk_SkipsDirectoryNamedLikeArt(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "cover.jpg"), 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(dir, "folder.jpg"), []byte("folder-bytes"))
	if got, ok := findArtOnDisk(dir, albumArtFilenames, nil); !ok || string(got) != "folder-bytes" {
		t.Fatalf("got ok=%v %q", ok, got)
	}
}

func TestFindArtViaStore_SkipsOversizedArt(t *testing.T) {
	lowerSidecarCaps(t, 1<<20, 16)
	store := &fakeRemoteStore{files: map[string][]byte{
		"/srv/media/Music/Artist/Album/cover.jpg": bytes.Repeat([]byte("c"), 64),
	}}
	s := New(nil, nil, stubConc{}, slog.Default()).WithMediaStore(store)
	if data, ok := s.findArt(context.Background(), "/srv/media/Music/Artist/Album", albumArtFilenames, nil); ok {
		t.Fatalf("oversized remote art returned %d bytes, want it skipped", len(data))
	}
}
