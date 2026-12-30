package scanner

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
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

// startWatcher runs a watcher on root until stop is called, at the latest when
// the test ends.
func startWatcher(t *testing.T, root string, trigger WatchTrigger) (w *Watcher, stop func()) {
	t.Helper()
	w, err := NewWatcher(trigger, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); w.Run(ctx, uuid.New()) }()
	stop = func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("the watcher didn't stop")
		}
	}
	t.Cleanup(stop)
	if err := w.WatchLibrary(ctx, []string{root}); err != nil {
		t.Fatal(err)
	}
	return w, stop
}

// heldTrigger is a trigger whose first scan waits: the watcher does nothing
// else until release is closed.
type heldTrigger struct {
	chanTrigger
	entered, release chan struct{}
}

func newHeldTrigger() *heldTrigger {
	return &heldTrigger{make(chanTrigger, 1024), make(chan struct{}), make(chan struct{})}
}

func (h *heldTrigger) TriggerDirectoryScan(ctx context.Context, id uuid.UUID, dir string) error {
	select {
	case <-h.release:
	default:
		close(h.entered)
		<-h.release
	}
	return h.chanTrigger.TriggerDirectoryScan(ctx, id, dir)
}

func (h *heldTrigger) waitUntilEntered(t *testing.T) {
	t.Helper()
	select {
	case <-h.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("no scan was triggered")
	}
}

func waitForWatches(t *testing.T, w *Watcher, want int) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); len(w.inner.WatchList()) != want; {
		if time.Now().After(deadline) {
			t.Fatalf("%d folders are watched, want %d", len(w.inner.WatchList()), want)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// waitForScan waits until a scan of one of dirs is triggered.
func waitForScan(t *testing.T, trigger chanTrigger, dirs ...string) {
	t.Helper()
	for deadline := time.After(10 * time.Second); ; {
		select {
		case dir := <-trigger:
			if slices.Contains(dirs, dir) {
				return
			}
		case <-deadline:
			t.Fatalf("no scan was triggered for %q", dirs)
		}
	}
}

func writeFile(t *testing.T, path string) {
	t.Helper()
	if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// Many folders at once, as when an archive is unpacked into the library. On
// Windows, adding them from the loop that takes the events made fsnotify and
// that loop wait for each other as soon as more than 51 events had come, and
// the library was no longer watched.
func TestWatcher_ManyNewFoldersAtOnce(t *testing.T) {
	root := t.TempDir()
	held := newHeldTrigger()
	w, _ := startWatcher(t, root, held)
	writeFile(t, filepath.Join(root, "first.flac"))
	held.waitUntilEntered(t)
	const n = 120
	var last string
	for i := range n {
		last = filepath.Join(root, fmt.Sprintf("Album %03d", i))
		if err := os.Mkdir(last, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	close(held.release)
	waitForWatches(t, w, 1+n)
	writeFile(t, filepath.Join(last, "01.flac"))
	waitForScan(t, held.chanTrigger, last)
}

// One folder with many in it, moved into the library: each of them sent an
// event as it was added.
func TestWatcher_FolderWithManyFoldersMovedIn(t *testing.T) {
	outside, root := filepath.Join(t.TempDir(), "Artist"), t.TempDir()
	const n = 120
	for i := range n {
		album := filepath.Join(outside, fmt.Sprintf("Album %03d", i))
		if err := os.MkdirAll(album, 0o755); err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(album, "01.flac"))
	}
	trigger := make(chanTrigger, 1024)
	w, _ := startWatcher(t, root, trigger)
	artist := filepath.Join(root, "Artist")
	if err := os.Rename(outside, artist); err != nil {
		t.Fatal(err)
	}
	waitForWatches(t, w, 2+n)
	waitForScan(t, trigger, root)
}

// More folders have come due for a scan than the loop has room for, when it
// stops.
func TestWatcher_LeavesNothingBehind(t *testing.T) {
	root := t.TempDir()
	var albums []string
	for i := range 100 {
		albums = append(albums, filepath.Join(root, fmt.Sprintf("Album %03d", i)))
		if err := os.Mkdir(albums[i], 0o755); err != nil {
			t.Fatal(err)
		}
	}
	held := newHeldTrigger()
	_, stop := startWatcher(t, root, held)
	for _, album := range albums {
		writeFile(t, filepath.Join(album, "01.flac"))
	}
	held.waitUntilEntered(t)
	time.Sleep(300 * time.Millisecond) // until the others are due too
	time.AfterFunc(50*time.Millisecond, func() { close(held.release) })
	stop()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		buf := make([]byte, 1<<20)
		stacks := string(buf[:runtime.Stack(buf, true)])
		if !strings.Contains(stacks, "scanner.(*Watcher)") {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d goroutines are left", strings.Count(stacks, "scanner.(*Watcher)"))
		}
	}
}

// Adding a folder can take longer than the scan of its parent waits. A file that
// arrives after that scan and before the folder is watched sends no event (on
// Windows, its folder's own change does).
func TestWatcher_ScansAFolderItWatchedLate(t *testing.T) {
	root := t.TempDir()
	trigger := make(chanTrigger, 1024)
	w, _ := startWatcher(t, root, trigger)

	w.adding.Lock() // nothing can be added for now
	album := filepath.Join(root, "Album")
	if err := os.Mkdir(album, 0o755); err != nil {
		t.Fatal(err)
	}
	waitForScan(t, trigger, root)
	writeFile(t, filepath.Join(album, "01.flac"))
	w.adding.Unlock()
	waitForScan(t, trigger, album, root)
}

// Closed under an Add, fsnotify would never answer it on Windows.
func TestWatcher_ClosesWhileFoldersAreAdded(t *testing.T) {
	root := t.TempDir()
	for i := range 200 {
		if err := os.MkdirAll(filepath.Join(root, fmt.Sprintf("Artist %03d", i), "Album"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for range 60 {
		w, err := NewWatcher(make(chanTrigger, 1024), slog.New(slog.DiscardHandler))
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{}, 2)
		go func() { w.Run(ctx, uuid.New()); done <- struct{}{} }()
		go func() { _ = w.WatchLibrary(ctx, []string{root}); done <- struct{}{} }()
		time.Sleep(3 * time.Millisecond) // in the middle of it
		cancel()
		for range 2 {
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("something still waits for the closed watcher")
			}
		}
	}
}

// On Windows, an add under way ends only when the events that are waiting have
// been taken.
func TestWatcher_CloseTakesTheWaitingEvents(t *testing.T) {
	root := t.TempDir()
	w, err := NewWatcher(make(chanTrigger, 1), slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	if err := w.WatchLibrary(t.Context(), []string{root}); err != nil {
		t.Fatal(err)
	}
	for i := range 120 { // nobody takes these events: Run isn't going
		if err := os.Mkdir(filepath.Join(root, fmt.Sprintf("Album %03d", i)), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(100 * time.Millisecond)
	closed := make(chan struct{})
	go func() {
		go func() { _ = w.add(filepath.Join(root, "Album 000")) }()
		time.Sleep(100 * time.Millisecond)
		w.Close()
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("Close waits for the add for good")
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
