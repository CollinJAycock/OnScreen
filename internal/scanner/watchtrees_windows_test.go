package scanner

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf16"
	"unsafe"

	"github.com/fsnotify/fsnotify"
	"golang.org/x/sys/windows"
)

// newTestTrees is a watcher that looks soon whether a folder is there again.
func newTestTrees(t *testing.T, remote bool) *trees {
	t.Helper()
	w, err := newTrees(slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	w.retry, w.check, w.settle, w.remote = 50*time.Millisecond, 100*time.Millisecond, 200*time.Millisecond, func(string) bool { return remote }
	return w
}

// watchTestTrees has a library watched by it.
func watchTestTrees(t *testing.T, w *trees, root string) *watchedLibrary {
	t.Helper()
	trigger := make(chanTrigger, 1000)
	return watchLibrary(t, root, &Watcher{inner: w, trigger: trigger, logger: slog.New(slog.DiscardHandler)}, trigger)
}

// wantQuiet waits until nothing is scanned for a moment.
func (l *watchedLibrary) wantQuiet() {
	for {
		select {
		case <-l.trigger:
		case <-time.After(800 * time.Millisecond):
			return
		}
	}
}

// eventually tries something again until it works: Windows takes a while to delete a folder that was open.
func eventually(t *testing.T, what string, do func() error) {
	t.Helper()
	var err error
	for range 200 {
		if err = do(); err == nil {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("%s: %v", what, err)
}

// The files in a folder with a new name are watched there.
func TestTrees_InRenamedFolders(t *testing.T) {
	root, _ := watchedTree(t)
	l := watchTestTrees(t, newTestTrees(t, false), root)
	if err := os.Rename(l.path("Show"), l.path("Show (2020)")); err != nil {
		t.Fatal(err)
	}
	l.wantScan("")
	l.write("Show (2020)/Season 01/e02.mkv")
	if others := l.wantScan("Show (2020)/Season 01"); len(others) > 0 {
		t.Errorf("a new episode has %q scanned, too", others)
	}
	l.wantNoScan("after the scan")
	if err := os.Remove(l.path("Show (2020)/Season 01/e02.mkv")); err != nil {
		t.Fatal(err)
	}
	l.wantScan("Show (2020)/Season 01")
}

// On a network drive, each folder is watched, also a new one with folders in it.
func TestTrees_OnANetworkDrive(t *testing.T) {
	root, _ := watchedTree(t)
	l := watchTestTrees(t, newTestTrees(t, true), root)
	if err := os.Rename(l.path("Show"), l.path("Other")); err == nil {
		t.Error("nobody has the season open, so it isn't watched folder by folder")
	}
	l.write("Show/Season 01/e01.mkv")
	l.wantScan("Show/Season 01")
	l.write("New/Season 01/e01.mkv")
	l.wantScan("")
	eventually(t, "a file in a new folder", func() error {
		l.write("New/Season 01/e02.mkv")
		select {
		case dir := <-l.trigger:
			if dir == l.path("New/Season 01") {
				return nil
			}
			return fmt.Errorf("a scan of %q", dir)
		case <-time.After(time.Second):
			return fmt.Errorf("no scan")
		}
	})
	l.wantQuiet()
	l.write("New/.recycle/e03.mkv")
	l.wantNoScan("a file in the trash")
}

// testShare is a network drive that can say that something is wrong.
type testShare struct {
	*everyFolder
	t       *testing.T
	errs    chan error
	sending *atomic.Bool // there are more errors to come
	closed  *atomic.Bool
}

func (s testShare) errors() <-chan error { return s.errs }

func (s testShare) Close() error {
	if s.sending.Load() {
		s.t.Error("closed while it tells of errors, which fsnotify never answers")
	}
	err := s.everyFolder.Close()
	time.Sleep(time.Second) // it can take long
	s.closed.Store(true)
	return err
}

// Windows lets only so many folders of its shares be watched, and says so for each one that is too many. Then the
// library is watched as a whole. But if the connection is lost, it is watched folder by folder again.
func TestTrees_ErrorsOnANetworkDrive(t *testing.T) {
	for _, tc := range []struct {
		name          string
		err           error
		atOnce, whole bool
	}{
		{"too many folders", windows.ERROR_NO_SYSTEM_RESOURCES, true, true},
		{"one new folder too many", windows.ERROR_NO_SYSTEM_RESOURCES, false, true},
		{"the connection is lost", windows.ERROR_NETNAME_DELETED, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, _ := watchedTree(t)
			w, errs, sending, closed := newTestTrees(t, true), make(chan error), new(atomic.Bool), new(atomic.Bool)
			began := false
			w.each = func(logger *slog.Logger) (treeWatcher, error) {
				f, err := newEveryFolder(logger)
				if err != nil || began {
					return f, err // nothing is wrong any more
				}
				began = true
				return testShare{f, t, errs, sending, closed}, nil
			}
			sending.Store(true)
			fail := func() {
				for range 4 {
					time.Sleep(100 * time.Millisecond)
					select {
					case errs <- os.NewSyscallError("GetQueuedCompletionPort", tc.err):
					case <-time.After(5 * time.Second):
						t.Error("nobody takes an error")
					}
				}
				sending.Store(false)
			}
			if tc.atOnce {
				go fail()
			}
			l := watchTestTrees(t, w, root)
			if tc.atOnce {
				l.wantNoScan("it is watched for the first time")
			} else {
				l.write("Show/Season 01/e01.mkv")
				l.wantScan("Show/Season 01")
				fail()
				l.wantScan("") // it wasn't watched for a moment
			}
			if tc.whole && !closed.Load() {
				t.Error("it is watched as a whole before the folders are closed, for which there is no room")
			}
			l.wantQuiet()
			if err := os.Rename(l.path("Show"), l.path("Show (2020)")); (err == nil) != tc.whole {
				t.Errorf("rename a folder with others in it: %v", err)
			}
			if tc.whole {
				l.wantScan("")
				l.write("Show (2020)/Season 01/e02.mkv")
				l.wantScan("Show (2020)/Season 01")
			}
		})
	}
}

// New folders on a network drive are scanned when they are watched: files that came before that sent no event.
func TestTrees_WatchedLateOnANetworkDrive(t *testing.T) {
	root, _ := watchedTree(t)
	w, lost := newTestTrees(t, true), make(chan string)
	w.each = func(*slog.Logger) (treeWatcher, error) { return brokenWatcher{lost: lost}, nil }
	l := watchTestTrees(t, w, root)
	lost <- l.path("Show")
	l.wantScan("Show")
}

// A library's folder is gone for a while, and so is its drive now and then. When it is back, it is scanned, and
// watched as before.
func TestTrees_ComesBack(t *testing.T) {
	for _, remote := range []bool{false, true} {
		for _, tc := range []struct {
			name       string
			away, back func(root string) error
		}{
			{"deleted", os.RemoveAll, func(root string) error { return os.MkdirAll(filepath.Join(root, "Show"), 0o755) }},
			{"another folder in its place", func(root string) error { return os.Rename(root, root+" (old)") }, func(root string) error {
				return os.MkdirAll(filepath.Join(root, "Show"), 0o755)
			}},
		} {
			if remote && tc.name != "deleted" {
				continue // the folders in it are open
			}
			t.Run(fmt.Sprintf("%s, on a network drive: %v", tc.name, remote), func(t *testing.T) {
				root := filepath.Join(t.TempDir(), "library")
				if err := tc.back(root); err != nil {
					t.Fatal(err)
				}
				l := watchTestTrees(t, newTestTrees(t, remote), root)
				eventually(t, "take it away", func() error { return tc.away(root) })
				l.wantQuiet()
				eventually(t, "bring it back", func() error { return tc.back(root) })
				l.wantScan("")
				l.wantQuiet()
				for _, name := range []string{"e01.mkv", "e02.mkv"} {
					l.write("Show/" + name)
					if others := l.wantScan("Show"); len(others) > 0 {
						t.Errorf("%s has %q scanned, too", name, others)
					}
				}
			})
		}
	}
}

// A drive isn't there yet when the server starts.
func TestTrees_ComesLater(t *testing.T) {
	root := filepath.Join(t.TempDir(), "library")
	l := watchTestTrees(t, newTestTrees(t, false), root)
	l.wantNoScan("without the folder")
	l.write("Show/e01.mkv")
	l.wantScan("")
	l.write("Show/e02.mkv")
	l.wantScan("Show")
}

// Windows has no room for what has changed, and says only that. So all of the library is scanned.
func TestTrees_TooMuchAtOnce(t *testing.T) {
	root, _ := watchedTree(t)
	w := newTestTrees(t, false)
	w.room = 16 // less than one name takes
	l := watchTestTrees(t, w, root)
	l.write("Show/Season 01/e01.mkv")
	l.wantScan("")
	l.write("Show/Season 01/e02.mkv")
	l.wantScan("")
}

// Many files come faster than they are looked at, and each of their folders is scanned.
func TestTrees_ManyFiles(t *testing.T) {
	root := t.TempDir()
	l := watchTestTrees(t, newTestTrees(t, false), root)
	want := map[string]bool{}
	for i := range 40 {
		for j := range 25 {
			l.write(fmt.Sprintf("Show %02d/Season/e%02d.mkv", i, j))
		}
		want[l.path(fmt.Sprintf("Show %02d/Season", i))] = true
	}
	for deadline := time.After(20 * time.Second); len(want) > 0; {
		select {
		case dir := <-l.trigger:
			if delete(want, dir); dir == root {
				return // it is all scanned then
			}
		case <-deadline:
			t.Fatalf("%d folders weren't scanned", len(want))
		}
	}
}

// What Windows writes: several changes at once, each with a name and where the next one begins.
func TestTreeRead_Changes(t *testing.T) {
	read := newTreeRead(0, 4096)
	data := unsafe.Slice((*byte)(unsafe.Pointer(unsafe.SliceData(read.buffer))), 4096)
	var at, size uint32
	for i, change := range []struct {
		action uint32
		name   string
	}{
		{windows.FILE_ACTION_ADDED, `Show\e01.mkv`},
		{windows.FILE_ACTION_MODIFIED, `Show\e01.mkv`},
		{windows.FILE_ACTION_ADDED, `.recycle\e02.mkv`},
		{windows.FILE_ACTION_RENAMED_OLD_NAME, "Émile"},
		{windows.FILE_ACTION_RENAMED_NEW_NAME, "Zola, Émile"},
		{99, "something new"},
		{windows.FILE_ACTION_REMOVED, `Show\Season 01\東京.mkv`},
	} {
		if i > 0 { // the one before says where this one is
			next := (size + 3) &^ 3
			(*windows.FileNotifyInformation)(unsafe.Pointer(&data[at])).NextEntryOffset = next - at
			at = next
		}
		entry, name := (*windows.FileNotifyInformation)(unsafe.Pointer(&data[at])), utf16.Encode([]rune(change.name))
		entry.Action, entry.FileNameLength = change.action, uint32(2*len(name))
		copy(unsafe.Slice(&entry.FileName, len(name)), name)
		size = at + uint32(unsafe.Offsetof(entry.FileName)) + entry.FileNameLength
	}
	var got []string
	for _, change := range read.changes(`D:\Library`, size) {
		got = append(got, change.event.String())
	}
	want := []string{
		`CREATE        "D:\\Library\\Show\\e01.mkv"`, `WRITE         "D:\\Library\\Show\\e01.mkv"`,
		`RENAME        "D:\\Library\\Émile"`, `CREATE        "D:\\Library\\Zola, Émile"`, `REMOVE        "D:\\Library\\Show\\Season 01\\東京.mkv"`,
	}
	if !slices.Equal(got, want) {
		t.Errorf("got\n  %s, want\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
}

func TestTrees_Waiting(t *testing.T) {
	w := &trees{more: make(chan struct{}, 1), roots: []string{"one", "two"}}
	event := func(name string) treeChange {
		return treeChange{event: fsnotify.Event{Name: name, Op: fsnotify.Write}}
	}
	w.add(event("a"), event("a"), event("b"))
	w.add(event("b"), event("a"))
	if len(w.waiting) != 3 {
		t.Errorf("the same again and again: %v wait", w.waiting)
	}
	for i := range maxWaiting {
		w.add(event(fmt.Sprint(i)))
	}
	if len(w.waiting) > 2+3 || w.waiting[0].missed != "one" || w.waiting[1].missed != "two" {
		t.Errorf("after too many, %d wait, beginning with %v", len(w.waiting), w.waiting[:2])
	}
}

// It ends when it is closed, whatever it is waiting for.
func TestTrees_Close(t *testing.T) {
	for _, remote := range []bool{false, true} {
		w := newTestTrees(t, remote)
		root, season := watchedTree(t)
		for _, folder := range []string{root, filepath.Join(root, "not there")} {
			if err := w.watch(t.Context(), folder); err != nil {
				t.Fatal(err)
			}
		}
		for i := range 10 { // which nobody takes
			if err := os.WriteFile(filepath.Join(season, fmt.Sprint(i)), []byte("x"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		closed := make(chan error, 1)
		go func() { closed <- w.Close() }()
		select {
		case err := <-closed:
			if err != nil {
				t.Errorf("remote %v: %v", remote, err)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("remote %v: it doesn't end", remote)
		}
		if err := w.watch(t.Context(), root); !errors.Is(err, fsnotify.ErrClosed) {
			t.Errorf("remote %v: another folder after that: %v", remote, err)
		}
	}
}

func TestIsRemote(t *testing.T) {
	here := t.TempDir()
	for path, want := range map[string]bool{here: false, `\\?\` + here: false, `C:\`: false, `relative\folder`: false, `\\nas\media\Films`: true, `\\nas\media`: true} {
		if got := isRemote(path); got != want {
			t.Errorf("%s: got %v", path, got)
		}
	}
}
