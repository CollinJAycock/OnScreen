package main

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/scanner"
)

func newWatchTestEnqueuer(t *testing.T) *scanEnqueuer {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	e := &scanEnqueuer{
		logger:    slog.New(slog.DiscardHandler),
		serverCtx: ctx,
		watchers:  make(map[uuid.UUID]*scanner.Watcher),
	}
	t.Cleanup(func() {
		cancel()
		e.watchMu.Lock()
		defer e.watchMu.Unlock()
		for _, w := range e.watchers {
			_ = w.Close() // release the folders before TempDir removes them
		}
	})
	return e
}

// The startup walk and the end of a scan can reach the same library at once.
func TestWatchLibrary_OneWatcherPerLibrary(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "Show", "Season 01"), 0o755); err != nil {
		t.Fatal(err)
	}
	e := newWatchTestEnqueuer(t)
	id := uuid.New()

	first := e.claimWatcher(id)
	if first == nil {
		t.Fatal("the first claim got no watcher")
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() { e.watchLibrary(id, []string{root}) })
	}
	wg.Wait()
	if len(e.watchers) != 1 || e.watchers[id] != first {
		t.Errorf("the library's watcher was replaced: %d registered", len(e.watchers))
	}
}

// Adding a big library's folders takes minutes. Another library's finished
// scan calls watchLibrary too, and must not wait for that.
func TestWatchLibrary_NotBlockedByAnotherLibrary(t *testing.T) {
	e := newWatchTestEnqueuer(t)
	if e.claimWatcher(uuid.New()) == nil { // claimed, folders still being added
		t.Fatal("no watcher")
	}
	done := make(chan struct{})
	go func() { defer close(done); e.watchLibrary(uuid.New(), []string{t.TempDir()}) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("watchLibrary waited for another library")
	}
}

func TestWatchLibrary_NothingAfterShutdown(t *testing.T) {
	e := newWatchTestEnqueuer(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	e.serverCtx = ctx
	e.watchLibrary(uuid.New(), []string{t.TempDir()})
	if len(e.watchers) != 0 {
		t.Error("a watcher was started after shutdown")
	}
}
