package scanner

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// moveSlowly moves a new folder "Artist" with one "Album" in it into the library.
// Whoever does so still has it open for a moment, and it can't be listed until then.
func moveSlowly(t *testing.T, root string) (moved string) {
	t.Helper()
	artist := filepath.Join(t.TempDir(), "Artist")
	if err := os.MkdirAll(filepath.Join(artist, "Album"), 0o755); err != nil {
		t.Fatal(err)
	}
	name, err := syscall.UTF16PtrFromString(artist)
	if err != nil {
		t.Fatal(err)
	}
	const deleteAccess = 0x10000 // what a move opens the folder with
	mover, err := syscall.CreateFile(name, deleteAccess, syscall.FILE_SHARE_READ|syscall.FILE_SHARE_WRITE|syscall.FILE_SHARE_DELETE,
		nil, syscall.OPEN_EXISTING, syscall.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		t.Fatal(err)
	}
	time.AfterFunc(800*time.Millisecond, func() { _ = syscall.CloseHandle(mover) })
	moved = filepath.Join(root, "Artist")
	if err := os.Rename(artist, moved); err != nil {
		t.Fatal(err)
	}
	if _, err := os.ReadDir(moved); err == nil {
		t.Skip("this Windows lists a folder that is being moved")
	}
	return moved
}

// Its subfolders have to be watched all the same.
func TestWatcher_FolderThatCannotBeListedYet(t *testing.T) {
	root := t.TempDir()
	f, _ := startWatcher(t, root, make(chanTrigger, 1024))
	moved := moveSlowly(t, root)
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		for _, dir := range f.inner.WatchList() {
			if strings.EqualFold(dir, filepath.Join(moved, "Album")) {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("Album isn't watched: %v", f.inner.WatchList())
		}
	}
}

// And the scan of the library's folder comes too early for it.
func TestTrees_FolderThatCannotBeListedYet(t *testing.T) {
	root := t.TempDir()
	l := watchTestTrees(t, newTestTrees(t, false), root)
	moveSlowly(t, root)
	l.wantScan("")
	select { // one more, of the folder itself or again of the library
	case dir := <-l.trigger:
		if dir != root && dir != l.path("Artist") {
			t.Errorf("a scan of %q", dir)
		}
	case <-time.After(5 * time.Second):
		t.Error("what is in the folder isn't scanned")
	}
}
