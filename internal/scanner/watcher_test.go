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

	"github.com/fsnotify/fsnotify"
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

func TestEveryFolder_ButTrash(t *testing.T) {
	root, season := watchedTree(t)
	f, err := newEveryFolder(slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := f.watch(t.Context(), root); err != nil {
		t.Fatal(err)
	}
	got := f.inner.WatchList()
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
	f, err := newEveryFolder(slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := f.watch(ctx, root); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}
	if got := f.inner.WatchList(); len(got) != 0 {
		t.Errorf("a cancelled walk still watched %q", got)
	}
}

// watchedLibrary is a library that is watched, until the test is over.
type watchedLibrary struct {
	t       *testing.T
	root    string
	trigger chanTrigger
	w       *Watcher
}

func watchLibrary(t *testing.T, root string, w *Watcher, trigger chanTrigger) *watchedLibrary {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); w.Run(ctx, uuid.New()) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(20 * time.Second):
			t.Error("the watcher doesn't stop")
		}
	})
	if err := w.WatchLibrary(ctx, []string{root}); err != nil {
		t.Fatal(err)
	}
	return &watchedLibrary{t, root, trigger, w}
}

func newWatchedLibrary(t *testing.T, root string) *watchedLibrary {
	t.Helper()
	trigger := make(chanTrigger, 100)
	w, err := NewWatcher(trigger, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	return watchLibrary(t, root, w, trigger)
}

func (l *watchedLibrary) path(name string) string {
	return filepath.Join(l.root, filepath.FromSlash(name))
}

func (l *watchedLibrary) write(name string) {
	l.t.Helper()
	if err := os.MkdirAll(filepath.Dir(l.path(name)), 0o755); err != nil {
		l.t.Fatal(err)
	}
	if err := os.WriteFile(l.path(name), []byte(name), 0o644); err != nil {
		l.t.Fatal(err)
	}
}

// wantScan waits until a folder is scanned. Those that are scanned before that are in others.
func (l *watchedLibrary) wantScan(folder string) (others []string) {
	l.t.Helper()
	for deadline := time.After(10 * time.Second); ; {
		select {
		case dir := <-l.trigger:
			if dir == l.path(folder) {
				return others
			}
			others = append(others, dir)
		case <-deadline:
			l.t.Fatalf("no scan of %q was triggered, only of %q", folder, others)
		}
	}
}

// wantNoScan waits a moment, and sees that nothing is scanned.
func (l *watchedLibrary) wantNoScan(why string) {
	l.t.Helper()
	select {
	case dir := <-l.trigger:
		l.t.Errorf("%s: a scan of %q", why, dir)
	case <-time.After(1200 * time.Millisecond):
	}
}

// The folders are added with Run already going, so a library that takes
// minutes to walk doesn't leave the changes made meanwhile waiting.
func TestWatcher_RunBeforeWatchLibrary(t *testing.T) {
	root, _ := watchedTree(t)
	l := newWatchedLibrary(t, root)
	l.write("Show/Season 01/e01.mkv")
	l.wantScan("Show/Season 01")
}

// Somebody gives a folder with folders in it another name, or puts it elsewhere, while they are watched.
func TestWatcher_RenamedFolders(t *testing.T) {
	root, _ := watchedTree(t)
	l := newWatchedLibrary(t, root)
	if err := os.Rename(l.path("Show"), l.path("Show (2020)")); err != nil {
		t.Fatalf("rename a show with a season: %v", err)
	}
	l.wantScan("")
	l.write("Jane Austen/Emma/01.mp3")
	l.write("Anne Bronte/Agnes Grey/01.mp3")
	l.wantScan("") // and the new folders are watched by then
	l.write("Anne Bronte/Agnes Grey/02.mp3")
	l.wantScan("Anne Bronte/Agnes Grey")
	if err := os.Rename(l.path("Jane Austen"), l.path("Austen, Jane")); err != nil {
		t.Fatalf("rename an author with a new book: %v", err)
	}
	l.wantScan("")
	if err := os.Rename(l.path("Austen, Jane/Emma"), l.path("Anne Bronte/Emma")); err != nil {
		t.Fatalf("give a book to another author: %v", err)
	}
	l.wantScan("Anne Bronte")
}

func TestWatcher_IgnoresTrash(t *testing.T) {
	root, _ := watchedTree(t)
	l := newWatchedLibrary(t, root)
	l.write(".recycle/Old/e01.mkv")
	l.write(".recycle/New/e02.mkv")
	l.wantNoScan("a file in the trash")
	l.write("$RECYCLE.BIN/e03.mkv")
	l.write("Show/.Trash-1000/files/e04.mkv")
	l.wantNoScan("a new folder for trash")
}

// brokenWatcher is a treeWatcher that says what the test has it say.
type brokenWatcher struct {
	treeWatcher
	errs chan error
	lost chan string
}

func (b brokenWatcher) watch(context.Context, string) error { return nil }
func (b brokenWatcher) events() <-chan fsnotify.Event       { return nil }
func (b brokenWatcher) errors() <-chan error                { return b.errs }
func (b brokenWatcher) missed() <-chan string               { return b.lost }
func (b brokenWatcher) Close() error                        { return nil }

// If the system can't tell of all changes, the library is scanned.
func TestWatcher_MissedChanges(t *testing.T) {
	b, trigger := brokenWatcher{errs: make(chan error), lost: make(chan string)}, make(chanTrigger, 100)
	w := &Watcher{inner: b, trigger: trigger, logger: slog.New(slog.DiscardHandler), roots: []string{filepath.Join("lib", "one")}}
	l := watchLibrary(t, "lib", w, trigger)
	b.errs <- errors.New("something else")
	l.wantNoScan("another error")
	b.errs <- fsnotify.ErrEventOverflow
	if others := l.wantScan("one"); len(others) == 0 {
		l.wantScan("")
	} else if !slices.Equal(others, []string{"lib"}) {
		t.Errorf("too many changes: scans of %q, too", others)
	}
	l.wantNoScan("after that")
	b.lost <- l.path("one")
	l.wantScan("one")
}
