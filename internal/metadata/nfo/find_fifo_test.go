//go:build linux || darwin || freebsd || netbsd || openbsd

package nfo

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// A FIFO in a library folder named like an NFO used to count as one: the
// Find functions accepted anything that wasn't a directory, and every caller
// then opened it, which blocks until a writer appears, so a scan or
// enrichment goroutine hung forever. Only regular files are NFOs now.
// (Windows has no FIFOs in the filesystem, so this test is Unix-only.)
func TestFind_IgnoresFIFOs(t *testing.T) {
	dir := t.TempDir()
	mkfifo := func(name string) {
		t.Helper()
		if err := syscall.Mkfifo(filepath.Join(dir, name), 0o644); err != nil {
			t.Skipf("mkfifo not supported here: %v", err)
		}
	}
	mkfifo("Film.nfo")
	mkfifo("movie.nfo")
	mkfifo("tvshow.nfo")
	mkfifo("S01E01.nfo")

	if p, err := FindMovieNFO(filepath.Join(dir, "Film.mkv")); !errors.Is(err, ErrNoSidecar) {
		t.Errorf("FindMovieNFO = %q, %v; want ErrNoSidecar for FIFOs", p, err)
	}
	if p, err := FindShowNFO(dir); !errors.Is(err, ErrNoSidecar) {
		t.Errorf("FindShowNFO = %q, %v; want ErrNoSidecar for a FIFO", p, err)
	}
	if p, err := FindEpisodeNFO(filepath.Join(dir, "S01E01.mkv")); !errors.Is(err, ErrNoSidecar) {
		t.Errorf("FindEpisodeNFO = %q, %v; want ErrNoSidecar for a FIFO", p, err)
	}

	// A FIFO at the preferred name doesn't hide a real movie.nfo behind it.
	if err := os.Remove(filepath.Join(dir, "movie.nfo")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "movie.nfo"), []byte("<movie/>"), 0o644); err != nil {
		t.Fatal(err)
	}
	if p, err := FindMovieNFO(filepath.Join(dir, "Film.mkv")); err != nil || filepath.Base(p) != "movie.nfo" {
		t.Errorf("FindMovieNFO = %q, %v; want the regular movie.nfo", p, err)
	}
}
