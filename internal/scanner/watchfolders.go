package scanner

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"

	"github.com/fsnotify/fsnotify"
)

// treeWatcher tells what changes in the folders of a library, and in all that is below them. What it is depends on
// the system (newTreeWatcher).
type treeWatcher interface {
	// watch begins with a folder of a library. It returns when all that is below is watched, which can take minutes,
	// or when ctx is cancelled.
	watch(ctx context.Context, root string) error
	// appeared is to be called for each new folder.
	appeared(dir string)
	// events are what has changed. The channel is closed with the watcher.
	events() <-chan fsnotify.Event
	// errors are for the log, but for fsnotify.ErrEventOverflow: then some changes were too many.
	errors() <-chan error
	// missed has folders of a library where something can have changed unnoticed.
	missed() <-chan string
	Close() error
}

// everyFolder is a treeWatcher that has fsnotify watch each folder: that doesn't look at what is below one.
type everyFolder struct {
	inner  *fsnotify.Watcher
	logger *slog.Logger
}

func newEveryFolder(logger *slog.Logger) (*everyFolder, error) {
	inner, err := fsnotify.NewWatcher()
	if err != nil {
		return nil, err
	}
	return &everyFolder{inner, logger}, nil
}

func (f *everyFolder) watch(ctx context.Context, root string) error {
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
		if err := f.inner.Add(path); err != nil {
			if errors.Is(err, fsnotify.ErrClosed) {
				return filepath.SkipAll // shut down mid-walk
			}
			f.logger.Warn("failed to watch dir", "path", path, "err", err)
		}
		return nil
	})
	return ctx.Err()
}

// appeared watches a new folder and its subtree, so files dropped inside it are also detected.
func (f *everyFolder) appeared(dir string) {
	_ = filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil || !d.IsDir() {
			return nil
		}
		if shouldSkipDir(d.Name()) {
			return filepath.SkipDir
		}
		_ = f.inner.Add(p)
		return nil
	})
}

func (f *everyFolder) events() <-chan fsnotify.Event { return f.inner.Events }
func (f *everyFolder) errors() <-chan error          { return f.inner.Errors }
func (f *everyFolder) missed() <-chan string         { return nil }
func (f *everyFolder) Close() error                  { return f.inner.Close() }
