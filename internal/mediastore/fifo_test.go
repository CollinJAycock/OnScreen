//go:build linux || darwin || freebsd || netbsd || openbsd

package mediastore

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"syscall"
	"testing"
)

// B2: a FIFO (directly or through a planted link) is never media, and opening
// one blocks until a writer appears. Local.Stat answers for directories, but
// not for a FIFO; StatFile, Open and Serve refuse it without opening it.
// (Windows has no FIFOs in the filesystem, so this test is Unix-only.)
func TestLocal_RefusesFIFOWithoutOpening(t *testing.T) {
	dir := t.TempDir()
	fifo := filepath.Join(dir, "Movie (2024).mkv")
	if err := syscall.Mkfifo(fifo, 0o644); err != nil {
		t.Skipf("mkfifo not supported here: %v", err)
	}
	link := filepath.Join(dir, "Linked (2024).mkv")
	symlinkOrSkip(t, fifo, link)

	ctx := context.Background()
	for _, key := range []string{fifo, link} {
		if _, err := (Local{}).Stat(ctx, key); !errors.Is(err, ErrNotRegular) {
			t.Errorf("%s: Stat err = %v, want ErrNotRegular", key, err)
		}
		if _, err := StatFile(ctx, Local{}, key); !errors.Is(err, ErrNotRegular) {
			t.Errorf("%s: StatFile err = %v, want ErrNotRegular", key, err)
		}
		if f, err := (Local{}).Open(ctx, key); !errors.Is(err, ErrNotRegular) {
			if f != nil {
				f.Close()
			}
			t.Errorf("%s: Open err = %v, want ErrNotRegular", key, err)
		}
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/media/stream/x", nil)
		if err := Serve(rec, req, Local{}, key, "Movie (2024).mkv", 0); !errors.Is(err, ErrNotRegular) {
			t.Errorf("%s: Serve err = %v, want ErrNotRegular", key, err)
		}
	}
}
