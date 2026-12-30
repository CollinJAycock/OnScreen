package scanner

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unsafe"

	"github.com/fsnotify/fsnotify"
	"golang.org/x/sys/windows"
)

// Windows renames or moves no folder while somebody has one below it open, and fsnotify opens each folder that it
// watches. So nobody could give a show with seasons another name, or an author with books, as long as the server
// ran. But Windows can tell of everything below a folder if only that one is open. (fsnotify can do so as well, but
// as of v1.10.1, it doesn't let others ask for it.)
//
// Network drives are still watched folder by folder. If a program on a NAS changes a file, and not another computer by
// way of the share, Samba only tells those who watch the very folder that the file is in. Windows tells those who watch
// a folder above it as well, but it lets no computer watch more than 512 folders of its shares, or 64 if it is no
// server ("AsynchronousCredits"). So a share where that isn't enough is watched as a whole.

// trees watches the folders of libraries with all that is below them.
type trees struct {
	logger *slog.Logger
	retry  time.Duration                           // how long to wait until a folder that is gone is looked for again
	check  time.Duration                           // how often to look whether a folder is still the one that is watched
	settle time.Duration                           // how long the server of a network drive can take to say that it can't watch a folder
	room   int                                     // how many bytes Windows can write at once
	remote func(root string) bool                  // whether a folder is on a network drive
	each   func(*slog.Logger) (treeWatcher, error) // what watches it folder by folder then

	ctx     context.Context // until it is closed
	cancel  context.CancelFunc
	closed  windows.Handle // an event that is set then, for those who wait for Windows
	running sync.WaitGroup // those who use that

	mu      sync.Mutex
	roots   []string
	waiting []treeChange  // what has changed and wasn't passed on yet
	more    chan struct{} // has something in it if there is any
	out     chan fsnotify.Event
	lost    chan string
}

// treeChange is an event, or a folder of a library where there may be some that nobody knows of.
type treeChange struct {
	event  fsnotify.Event
	missed string
}

// maxWaiting is how many changes can wait. If there are more, the library has to be scanned anyway.
const maxWaiting = 100_000

func newTreeWatcher(logger *slog.Logger) (treeWatcher, error) { return newTrees(logger) }

func newTrees(logger *slog.Logger) (*trees, error) {
	closed, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		return nil, os.NewSyscallError("CreateEvent", err)
	}
	t := &trees{logger: logger, retry: 30 * time.Second, check: 5 * time.Minute, settle: 500 * time.Millisecond, room: 64 << 10, closed: closed,
		remote: isRemote, each: func(logger *slog.Logger) (treeWatcher, error) { return newEveryFolder(logger) },
		more: make(chan struct{}, 1), out: make(chan fsnotify.Event), lost: make(chan string)}
	t.ctx, t.cancel = context.WithCancel(context.Background())
	t.running.Go(t.passOn)
	return t, nil
}

func isRemote(root string) bool {
	volume := filepath.VolumeName(root)
	if rest, ok := strings.CutPrefix(volume, `\\`); ok && rest != "" && rest[0] != '?' && rest[0] != '.' {
		return true // \\server\share, whether that is there or not
	}
	drive, err := windows.UTF16PtrFromString(volume + `\`)
	return err == nil && windows.GetDriveType(drive) == windows.DRIVE_REMOTE
}

func (t *trees) events() <-chan fsnotify.Event { return t.out }
func (t *trees) errors() <-chan error          { return nil }
func (t *trees) missed() <-chan string         { return t.lost }

// appeared has no new folder to watch: it is below one that is watched. But if it can't be listed yet, the scan of its
// parent finds nothing in it.
func (t *trees) appeared(dir string) {
	if _, err := os.ReadDir(dir); err == nil || errors.Is(err, fs.ErrNotExist) || errors.Is(err, fs.ErrPermission) {
		return
	}
	go func() {
		waitForListing(t.ctx, t.logger, dir)
		t.add(treeChange{missed: dir})
	}()
}

// Close stops it. The channels stay open: nobody is told of anything any more.
func (t *trees) Close() error {
	t.mu.Lock()
	t.cancel()
	t.mu.Unlock()
	if err := windows.SetEvent(t.closed); err != nil {
		return os.NewSyscallError("SetEvent", err)
	}
	t.running.Wait()
	return windows.CloseHandle(t.closed)
}

func (t *trees) watch(ctx context.Context, root string) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	root, begun := filepath.Clean(root), make(chan struct{})
	t.mu.Lock()
	if t.ctx.Err() != nil {
		t.mu.Unlock()
		return fsnotify.ErrClosed
	}
	t.roots = append(t.roots, root)
	t.running.Go(func() { t.keepWatching(root, sync.OnceFunc(func() { close(begun) })) })
	t.mu.Unlock()
	select {
	case <-begun:
	case <-ctx.Done():
	}
	return ctx.Err()
}

// keepWatching watches a folder until the watcher is closed. If the folder is gone, or its drive, it waits until that is
// back. begun is called when it is watched, or can't be.
func (t *trees) keepWatching(root string, begun func()) {
	defer begun()
	var last string
	for first := true; ; first = false {
		watch := t.watchTree
		if t.remote(root) {
			watch = t.watchFolders
		}
		err := watch(root, func() {
			if begun(); !first {
				last = ""
				t.logger.Info("a folder of a library is there again, and watched for changes", "path", root)
				t.add(treeChange{missed: root})
			}
		})
		if begun(); t.ctx.Err() != nil {
			return
		}
		if err != nil && err.Error() != last {
			last = err.Error()
			t.logger.Warn("a folder of a library can't be watched for changes; trying it again until it can", "path", root, "err", err)
		}
		for there := false; !there; there = isFolder(root) {
			select {
			case <-time.After(t.retry):
			case <-t.ctx.Done():
				return
			}
		}
	}
}

func isFolder(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

// treeRead is what Windows writes to until it has been asked not to.
type treeRead struct {
	overlapped windows.Overlapped
	buffer     []uint32 // aligned as it needs it
}

// watchTree has Windows tell of what changes below a folder. It calls begun once that is so. It returns nil when the
// watcher is closed, and else why that is over.
func (t *trees) watchTree(root string, begun func()) error {
	path, err := windows.UTF16PtrFromString(root)
	if err != nil {
		return err
	}
	folder, err := windows.CreateFile(path, windows.FILE_LIST_DIRECTORY, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OVERLAPPED, 0)
	if err != nil {
		return os.NewSyscallError("CreateFile", err)
	}
	defer windows.CloseHandle(folder)
	changed, err := windows.CreateEvent(nil, 0, 0, nil)
	if err != nil {
		return os.NewSyscallError("CreateEvent", err)
	}
	defer windows.CloseHandle(changed)
	read := newTreeRead(changed, t.room)
	for first := true; ; first = false {
		if err := windows.ReadDirectoryChanges(folder, (*byte)(unsafe.Pointer(unsafe.SliceData(read.buffer))), uint32(4*len(read.buffer)), true,
			windows.FILE_NOTIFY_CHANGE_FILE_NAME|windows.FILE_NOTIFY_CHANGE_DIR_NAME|windows.FILE_NOTIFY_CHANGE_LAST_WRITE, nil, &read.overlapped, 0); err != nil {
			return os.NewSyscallError("ReadDirectoryChanges", err)
		}
		var size uint32
		if first {
			if t.remote(root) {
				time.Sleep(t.settle)
				if err := windows.GetOverlappedResult(folder, &read.overlapped, &size, false); errors.Is(err, windows.ERROR_NO_SYSTEM_RESOURCES) {
					return os.NewSyscallError("ReadDirectoryChanges", err)
				}
			}
			begun()
		}
		if err := t.waitFor(folder, changed, root); err != nil || t.ctx.Err() != nil {
			// It mustn't write there any more when this returns.
			_ = windows.CancelIoEx(folder, &read.overlapped)
			_ = windows.GetOverlappedResult(folder, &read.overlapped, &size, true)
			return err
		}
		switch err := windows.GetOverlappedResult(folder, &read.overlapped, &size, false); {
		case errors.Is(err, windows.ERROR_NOTIFY_ENUM_DIR), err == nil && size == 0:
			t.logger.Warn("too much has changed at once in a folder of a library; scanning all of it", "path", root)
			t.add(treeChange{missed: root})
		case err != nil:
			return os.NewSyscallError("ReadDirectoryChanges", err)
		default:
			t.add(read.changes(root, size)...)
		}
	}
}

// newTreeRead keeps it out of the stack, which can be moved while Windows writes to it.
//
//go:noinline
func newTreeRead(changed windows.Handle, room int) *treeRead {
	return &treeRead{overlapped: windows.Overlapped{HEvent: changed}, buffer: make([]uint32, room/4)}
}

// waitFor returns when something has changed, or when the watcher is closed. It is an error if the folder isn't the one
// at its path any more: it can have been given another name, and there is a new one.
func (t *trees) waitFor(folder, changed windows.Handle, root string) error {
	for {
		which, err := windows.WaitForMultipleObjects([]windows.Handle{changed, t.closed}, false, uint32(t.check.Milliseconds()))
		switch {
		case err != nil:
			return os.NewSyscallError("WaitForMultipleObjects", err)
		case which != uint32(windows.WAIT_TIMEOUT):
			return nil
		case !isAt(folder, root):
			return fmt.Errorf("%s is another folder now, or isn't there", root)
		}
	}
}

// isAt reports whether a folder is still at its path.
func isAt(folder windows.Handle, path string) bool {
	var is, was windows.ByHandleFileInformation
	at, err := os.Open(path)
	if err != nil {
		return false
	}
	defer at.Close()
	return windows.GetFileInformationByHandle(windows.Handle(at.Fd()), &is) == nil && windows.GetFileInformationByHandle(folder, &was) == nil &&
		is.VolumeSerialNumber == was.VolumeSerialNumber && is.FileIndexHigh == was.FileIndexHigh && is.FileIndexLow == was.FileIndexLow
}

var treeOps = map[uint32]fsnotify.Op{
	windows.FILE_ACTION_ADDED:            fsnotify.Create,
	windows.FILE_ACTION_REMOVED:          fsnotify.Remove,
	windows.FILE_ACTION_MODIFIED:         fsnotify.Write,
	windows.FILE_ACTION_RENAMED_OLD_NAME: fsnotify.Rename,
	windows.FILE_ACTION_RENAMED_NEW_NAME: fsnotify.Create,
}

// changes are what Windows has written: size bytes about the folder root. Those in trash don't count.
func (r *treeRead) changes(root string, size uint32) (changes []treeChange) {
	data := unsafe.Slice((*byte)(unsafe.Pointer(unsafe.SliceData(r.buffer))), size)
	for {
		entry := (*windows.FileNotifyInformation)(unsafe.Pointer(unsafe.SliceData(data)))
		name := windows.UTF16ToString(unsafe.Slice(&entry.FileName, entry.FileNameLength/2))
		if op := treeOps[entry.Action]; op != 0 && !slices.ContainsFunc(strings.Split(name, `\`), shouldSkipDir) {
			changes = append(changes, treeChange{event: fsnotify.Event{Name: filepath.Join(root, name), Op: op}})
		}
		if entry.NextEntryOffset == 0 {
			return changes
		}
		data = data[entry.NextEntryOffset:]
	}
}

// add notes changes to be passed on. It doesn't wait for that: until Windows is asked again, it has little room for more.
func (t *trees) add(changes ...treeChange) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, change := range changes {
		if n := len(t.waiting); n == 0 || t.waiting[n-1] != change { // a long copy says the same again and again
			t.waiting = append(t.waiting, change)
		}
	}
	if len(t.waiting) > maxWaiting {
		t.waiting = nil
		for _, root := range t.roots {
			t.waiting = append(t.waiting, treeChange{missed: root})
		}
	}
	select {
	case t.more <- struct{}{}:
	default:
	}
}

func (t *trees) passOn() {
	for {
		select {
		case <-t.more:
		case <-t.ctx.Done():
			return
		}
		t.mu.Lock()
		waiting := t.waiting
		t.waiting = nil
		t.mu.Unlock()
		for _, change := range waiting {
			out, lost := t.out, t.lost
			switch {
			case change.missed != "":
				out = nil
			case change.event.Op == fsnotify.Write && isFolder(change.event.Name):
				continue // something in it has changed, and that is there itself
			default:
				lost = nil
			}
			select {
			case out <- change.event:
			case lost <- change.missed:
			case <-t.ctx.Done():
				return
			}
		}
	}
}

// watchFolders is watchTree for a network drive.
func (t *trees) watchFolders(root string, begun func()) error {
	f, err := t.each(t.logger)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(t.ctx)
	complete := false
	err = t.passOnFrom(ctx, f, root, func() { complete = true; begun() })
	cancel()
	closed := make(chan struct{})
	go func() { // it can take long until it has closed all folders
		defer close(closed)
		closeQuietly(f, t.settle)
	}()
	if !errors.Is(err, windows.ERROR_NO_SYSTEM_RESOURCES) {
		return err
	}
	select { // there is no room for another request until then
	case <-closed:
	case <-time.After(10 * time.Second):
	case <-t.ctx.Done():
		return nil
	}
	return t.watchTree(root, func() {
		t.logger.Info("a network drive doesn't let every folder of a library be watched; watching it as a whole", "path", root)
		if begun(); complete {
			t.add(treeChange{missed: root}) // it wasn't watched for a moment
		}
	})
}

// passOnFrom passes on what f tells of a folder and all below it, until ctx is cancelled or it can't any more.
func (t *trees) passOnFrom(ctx context.Context, f treeWatcher, root string, begun func()) error {
	all := make(chan struct{})
	go func() {
		if f.watch(ctx, root) == nil {
			time.Sleep(t.settle)
			close(all)
		}
	}()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-all:
			begun()
			all = nil
		case event := <-f.events():
			if event.Op.Has(fsnotify.Create) && !shouldSkipDir(filepath.Base(event.Name)) && isFolder(event.Name) {
				f.appeared(event.Name)
			}
			if t.add(treeChange{event: event}); event.Name == root && event.Op.Has(fsnotify.Remove) {
				return fmt.Errorf("%s is gone", root)
			}
		case dir := <-f.missed():
			t.add(treeChange{missed: dir})
		case err := <-f.errors():
			if !errors.Is(err, fsnotify.ErrEventOverflow) {
				return err
			}
			t.add(treeChange{missed: root})
		}
	}
}

// closeQuietly closes it when it has no more errors to tell of. If one folder can't be watched any more, others can't
// either, and fsnotify (v1.10.1) never closes if it is just about to say so.
func closeQuietly(f treeWatcher, settle time.Duration) {
	for quiet := time.After(settle); quiet != nil; {
		select {
		case <-f.events():
		case <-f.missed():
		case <-f.errors():
			quiet = time.After(settle)
		case <-quiet:
			quiet = nil
		}
	}
	f.Close()
}
