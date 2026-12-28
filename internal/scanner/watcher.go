package scanner

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/metadata/nfo"
)

// WatchTrigger is called when fsnotify detects a change in a watched directory.
// It receives the library ID and the affected directory path.
type WatchTrigger interface {
	TriggerDirectoryScan(ctx context.Context, libraryID uuid.UUID, dirPath string) error
}

// Watcher wraps fsnotify and debounces directory change events.
// On change it triggers a targeted re-scan of the affected directory only —
// move semantics are resolved by the reconciliation step in the scanner (ADR-011).
type Watcher struct {
	inner     *fsnotify.Watcher
	trigger   WatchTrigger
	logger    *slog.Logger
	closeOnce sync.Once
	// adding is held (for reading) by each add under way; Close waits for them.
	adding sync.RWMutex
}

// NewWatcher creates a Watcher.
func NewWatcher(trigger WatchTrigger, logger *slog.Logger) (*Watcher, error) {
	w, err := fsnotify.NewWatcher()
	if err != nil {
		return nil, err
	}
	return &Watcher{inner: w, trigger: trigger, logger: logger}, nil
}

// WatchLibrary adds all scan paths (and every subdirectory within them) to
// the watcher. fsnotify does not watch recursively on Linux/WSL, so we walk
// the tree and add each directory individually.
//
// On a large library with a cold disk cache the walk takes minutes. Call it
// with Run already going, so a change in a folder added early is handled
// while the rest are still being added, and never from a path that something
// waits on. It stops early, with ctx's error, when ctx is cancelled.
func (w *Watcher) WatchLibrary(ctx context.Context, paths []string) error {
	for _, root := range paths {
		w.watchTree(ctx, root)
	}
	return ctx.Err()
}

// watchTree adds root and every folder below it. It reports whether it could
// add any.
func (w *Watcher) watchTree(ctx context.Context, root string) (added bool) {
	_ = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if ctx.Err() != nil {
			return filepath.SkipAll
		}
		if err != nil || !d.IsDir() {
			return nil
		}
		// Mirror the scan walk's skip list — no point watching
		// .recycle / $RECYCLE.BIN / .Trash-* / @eaDir / etc.,
		// since the scanner will never descend into them anyway.
		// Watching them just burns inotify watch budget and fires
		// useless triggers when SMB clients delete things.
		if shouldSkipDir(d.Name()) {
			return filepath.SkipDir
		}
		switch err := w.add(path); {
		case err == nil:
			added = true
		case errors.Is(err, fsnotify.ErrClosed):
			return filepath.SkipAll // shut down mid-walk
		case errors.Is(err, fs.ErrNotExist):
			// gone again already, like a downloader's temporary folder
		default:
			w.logger.Warn("failed to watch dir", "path", path, "err", err)
		}
		return nil
	})
	return added
}

func (w *Watcher) add(dir string) error {
	w.adding.RLock()
	defer w.adding.RUnlock()
	return w.inner.Add(dir)
}

// waitForListing waits until a new folder can be listed, for up to a second: on
// Windows, whoever has moved it in still has it open for a moment.
func (w *Watcher) waitForListing(ctx context.Context, dir string) {
	var err error
	for range 20 {
		if _, err = os.ReadDir(dir); err == nil || errors.Is(err, fs.ErrNotExist) || errors.Is(err, fs.ErrPermission) {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(50 * time.Millisecond):
		}
	}
	w.logger.Warn("can't list a new folder, so its subfolders aren't watched", "path", dir, "err", err)
}

// watchNewFolders adds each folder it gets from folders, with everything below
// it, and then passes it on to watched.
func (w *Watcher) watchNewFolders(ctx context.Context, folders <-chan string, watched chan<- string) {
	for {
		select {
		case <-ctx.Done():
			return
		case dir := <-folders:
			w.waitForListing(ctx, dir)
			if !w.watchTree(ctx, dir) {
				continue
			}
			select {
			case <-ctx.Done():
				return
			case watched <- dir:
			}
		}
	}
}

// Run processes fsnotify events until ctx is cancelled.
// Events are debounced per directory with a 500ms window to avoid
// triggering a scan for every file in a batch copy.
func (w *Watcher) Run(ctx context.Context, libraryID uuid.UUID) {
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	debounce := map[string]*time.Timer{}
	// debounceFired is used by AfterFunc callbacks to signal the main loop
	// that a debounce timer has expired and the directory should be scanned.
	debounceFired := make(chan string, 64)
	const debounceDur = 500 * time.Millisecond
	scanSoon := func(dir string) {
		if t, exists := debounce[dir]; exists {
			t.Reset(debounceDur)
			return
		}
		debounce[dir] = time.AfterFunc(debounceDur, func() {
			select {
			case debounceFired <- dir:
			case <-ctx.Done():
			}
		})
	}

	// New folders are added by a goroutine of their own, never from the loop
	// below. On Windows, fsnotify answers Add from the goroutine that also
	// hands over the events: once more of those had come than its channel holds
	// (50), an Add from this loop and fsnotify waited for each other for good.
	folders, watched := make(chan string), make(chan string)
	go w.watchNewFolders(ctx, folders, watched)
	var waiting []string // new folders it hasn't taken yet

	for {
		var next string
		var give chan<- string // nil, which is never ready, when none is waiting
		if len(waiting) > 0 {
			next, give = waiting[0], folders
		}
		select {
		case <-ctx.Done():
			// Stop all pending timers before exiting.
			for _, t := range debounce {
				t.Stop()
			}
			w.Close()
			return

		case dir := <-debounceFired:
			// Only scan if this dir's timer is still registered. A timer that
			// fired and was then Reset by a racing event sends twice; the
			// stale second send finds the entry already gone and is skipped,
			// avoiding a redundant rescan.
			if _, ok := debounce[dir]; !ok {
				continue
			}
			delete(debounce, dir)
			if err := w.trigger.TriggerDirectoryScan(ctx, libraryID, dir); err != nil {
				w.logger.Warn("directory scan trigger failed",
					"dir", dir, "err", err)
			}

		case give <- next:
			waiting = waiting[1:]

		case dir := <-watched:
			// Files that came before the folder was watched sent no event. The
			// scan of its parent finds them if it is still to come.
			if _, due := debounce[dirOf(dir)]; due {
				dir = dirOf(dir)
			}
			scanSoon(dir)

		case event, ok := <-w.inner.Events:
			if !ok {
				return
			}
			// Ignore CHMOD events — they fire on every access.
			if event.Op == fsnotify.Chmod {
				continue
			}
			// Ignore OnScreen's own NFO writes (libraries with save_nfo):
			// the temp file they go through and the NFO it becomes. A
			// rescan of the folder would find nothing changed, so the
			// event is pure noise.
			if isOwnNFOWrite(event.Name) {
				continue
			}

			// When a new directory appears, add it (and its subtree) to the
			// watcher so files dropped inside it are also detected.
			if event.Op&fsnotify.Create != 0 {
				if fi, err := os.Stat(event.Name); err == nil && fi.IsDir() {
					// Don't subscribe to newly-created trash directories.
					// SMB clients creating a .recycle/<name>/ tree should
					// be invisible to the watcher.
					if shouldSkipDir(fi.Name()) {
						continue
					}
					waiting = append(waiting, event.Name)
				}
			}

			scanSoon(dirOf(event.Name))

		case err, ok := <-w.inner.Errors:
			if !ok {
				return
			}
			w.logger.Error("fsnotify error", "err", err)
		}
	}
}

// Close shuts down the watcher. Safe to call multiple times.
func (w *Watcher) Close() error {
	var err error
	w.closeOnce.Do(func() {
		// Closed under an Add, fsnotify never answers it on Windows, so the ones
		// under way come first. Its answers come from the goroutine that also
		// hands over the events: take those until it is closed.
		closed := make(chan struct{})
		go func() {
			defer close(closed)
			w.adding.Lock()
			defer w.adding.Unlock()
			err = w.inner.Close()
		}()
		for {
			select {
			case <-closed:
				return
			case <-w.inner.Events:
			case <-w.inner.Errors:
			}
		}
	})
	return err
}

// isOwnNFOWrite reports whether path is a file the NFO writer produces: its
// temporary file, or an .nfo carrying OnScreen's marker.
func isOwnNFOWrite(path string) bool {
	if strings.HasSuffix(path, nfo.TempSuffix) {
		return true
	}
	return strings.EqualFold(filepath.Ext(path), ".nfo") && nfo.IsOurs(path)
}

func dirOf(path string) string {
	// filepath.Dir works on both Unix and Windows.
	// We use the stdlib import here rather than importing filepath to avoid
	// a circular import — the package already uses it indirectly.
	for i := len(path) - 1; i >= 0; i-- {
		if path[i] == '/' || path[i] == '\\' {
			return path[:i]
		}
	}
	return path
}
