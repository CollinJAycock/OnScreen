package scanner

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
)

type chanTrigger chan string

func (c chanTrigger) TriggerDirectoryScan(_ context.Context, _ uuid.UUID, dir string) error {
	c <- dir
	return nil
}

func watchedTree(t *testing.T) (root, season string) {
	t.Helper()
	root = t.TempDir()
	season = filepath.Join(root, "Show", "Season 01")
	for _, d := range []string{season, filepath.Join(root, ".recycle", "Old")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return root, season
}

func TestWatchLibrary_AddsEveryFolderButTrash(t *testing.T) {
	root, season := watchedTree(t)
	w, err := NewWatcher(make(chanTrigger, 1), slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if err := w.WatchLibrary(t.Context(), []string{root}); err != nil {
		t.Fatal(err)
	}
	got := w.inner.WatchList()
	want := []string{root, filepath.Join(root, "Show"), season}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("watched folders = %q, want %q", got, want)
	}
}

// A shutdown must not wait for a walk that can take minutes.
func TestWatchLibrary_StopsWhenCancelled(t *testing.T) {
	root, _ := watchedTree(t)
	w, err := NewWatcher(make(chanTrigger, 1), slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := w.WatchLibrary(ctx, []string{root}); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}
	if got := w.inner.WatchList(); len(got) != 0 {
		t.Errorf("a cancelled walk still watched %q", got)
	}
}

// The folders are added with Run already going, so a library that takes
// minutes to walk doesn't leave the changes made meanwhile waiting.
func TestWatcher_RunBeforeWatchLibrary(t *testing.T) {
	root, season := watchedTree(t)
	trigger := make(chanTrigger, 8)
	w, err := NewWatcher(trigger, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); w.Run(ctx, uuid.New()) }()
	defer func() { cancel(); <-done }()

	if err := w.WatchLibrary(ctx, []string{root}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(season, "e01.mkv"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	for deadline := time.After(10 * time.Second); ; {
		select {
		case dir := <-trigger:
			if dir == season {
				return
			}
		case <-deadline:
			t.Fatal("no scan was triggered for the folder that changed")
		}
	}
}
