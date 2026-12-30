package scanner

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"
)

// treeWatcher tells what changes in the folders of a library, and in all that is below them. What it is depends on
// the system (newTreeWatcher).
type treeWatcher interface {
	// watch begins with a folder of a library. It returns when all that is below is watched, which can take minutes,
	// or when ctx is cancelled.
	watch(ctx context.Context, root string) error
	// appeared is to be called for each new folder. It doesn't wait for anything.
	appeared(dir string)
	// events are what has changed.
	events() <-chan fsnotify.Event
	// errors are for the log, but for fsnotify.ErrEventOverflow: then some changes were too many.
	errors() <-chan error
	// missed has folders where something can have changed unnoticed.
	missed() <-chan string
	Close() error
}

// everyFolder is a treeWatcher that has fsnotify watch each folder: that doesn't look at what is below one.
type everyFolder struct {
	inner  *fsnotify.Watcher
	logger *slog.Logger
	ctx    context.Context // until it is closed
	cancel context.CancelFunc
	// adding is held (for reading) by each add under way; Close waits for them.
	adding sync.RWMutex

	mu      sync.Mutex
	waiting []string      // new folders that aren't watched yet
	more    chan struct{} // has something in it if there are any
	late    chan string   // those that are watched now
}

func newEveryFolder(logger *slog.Logger) (*everyFolder, error) {
	inner, err := fsnotify.NewWatcher()
	if err != nil {
		return nil, err
	}
	f := &everyFolder{inner: inner, logger: logger, more: make(chan struct{}, 1), late: make(chan string)}
	f.ctx, f.cancel = context.WithCancel(context.Background())
	go f.watchNewFolders()
	return f, nil
}

func (f *everyFolder) events() <-chan fsnotify.Event { return f.inner.Events }
func (f *everyFolder) errors() <-chan error          { return f.inner.Errors }

// missed has the new folders that are watched now: files that came before that sent no event.
func (f *everyFolder) missed() <-chan string { return f.late }

func (f *everyFolder) watch(ctx context.Context, root string) error {
	f.watchTree(ctx, root)
	return ctx.Err()
}

// watchTree adds root and every folder below it. It reports whether it could
// add any.
func (f *everyFolder) watchTree(ctx context.Context, root string) (added bool) {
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
		switch err := f.add(path); {
		case err == nil:
			added = true
		case errors.Is(err, fsnotify.ErrClosed):
			return filepath.SkipAll // shut down mid-walk
		case errors.Is(err, fs.ErrNotExist):
			// gone again already, like a downloader's temporary folder
		default:
			f.logger.Warn("failed to watch dir", "path", path, "err", err)
		}
		return nil
	})
	return added
}

func (f *everyFolder) add(dir string) error {
	f.adding.RLock()
	defer f.adding.RUnlock()
	return f.inner.Add(dir)
}

// waitForListing waits until a new folder can be listed, for up to a second: on
// Windows, whoever has moved it in still has it open for a moment.
func waitForListing(ctx context.Context, logger *slog.Logger, dir string) {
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
	logger.Warn("can't list a new folder, so what is in it isn't noticed", "path", dir, "err", err)
}

// appeared has a new folder added, with everything below it. That is done by a
// goroutine of its own, never by the one that takes the events. On Windows,
// fsnotify answers Add from the goroutine that also hands over the events: once
// more of those had come than its channel holds (50), an Add from there and
// fsnotify waited for each other for good.
func (f *everyFolder) appeared(dir string) {
	f.mu.Lock()
	f.waiting = append(f.waiting, dir)
	f.mu.Unlock()
	select {
	case f.more <- struct{}{}:
	default:
	}
}

// next takes the first of the new folders that are waiting; "" if none is.
func (f *everyFolder) next() (dir string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.waiting) > 0 {
		dir, f.waiting = f.waiting[0], f.waiting[1:]
	}
	return dir
}

func (f *everyFolder) watchNewFolders() {
	for {
		select {
		case <-f.ctx.Done():
			return
		case <-f.more:
		}
		for dir := f.next(); dir != ""; dir = f.next() {
			waitForListing(f.ctx, f.logger, dir)
			if !f.watchTree(f.ctx, dir) {
				continue
			}
			select {
			case <-f.ctx.Done():
				return
			case f.late <- dir:
			}
		}
	}
}

// Close closes it once the adds under way are done: closed under an Add,
// fsnotify never answers it on Windows. Its answers come from the goroutine that
// also hands over the events, so those are taken until it is closed.
func (f *everyFolder) Close() (err error) {
	f.cancel()
	closed := make(chan struct{})
	go func() {
		defer close(closed)
		f.adding.Lock()
		defer f.adding.Unlock()
		err = f.inner.Close()
	}()
	for {
		select {
		case <-closed:
			return err
		case <-f.inner.Events:
		case <-f.inner.Errors:
		}
	}
}
