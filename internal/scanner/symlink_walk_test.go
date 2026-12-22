package scanner

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
)

// B2: the walk collected every non-directory entry, so a link named like
// media but pointing at a directory, device or FIFO was indexed (and a FIFO's
// open blocked the scan). Links to regular files are still followed — debrid
// and rclone libraries link out of the library root — and a dangling link is
// still collected, as before, so an offline mount doesn't read as deleted.
func TestWalkLibraryFiles_FollowsLinksOnlyToRegularFiles(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	target := filepath.Join(outside, "debrid", "Real (2024).mkv")
	touchFile(t, target)
	link := func(target, name string) string {
		p := filepath.Join(root, "Movies", name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, p); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		return p
	}
	toFile := link(target, "Real (2024).mkv")
	toDir := link(outside, "Evil (2024).mkv")
	dangling := link(filepath.Join(outside, "gone.mkv"), "Offline (2024).mkv")
	plain := filepath.Join(root, "Movies", "Plain (2024).mkv")
	touchFile(t, plain)

	s := &Scanner{logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	got, err := s.walkLibraryFiles(context.Background(), []string{root}, []string{root}, "movie")
	if err != nil {
		t.Fatalf("walkLibraryFiles: %v", err)
	}
	seen := map[string]bool{}
	for _, p := range got {
		seen[p] = true
	}
	for _, want := range []string{toFile, dangling, plain} {
		if !seen[want] {
			t.Errorf("walk dropped %q", want)
		}
	}
	if seen[toDir] {
		t.Errorf("walk collected %q, a link to a directory", toDir)
	}
}
