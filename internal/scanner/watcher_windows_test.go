package scanner

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Whoever moves a folder into the library still has it open for a moment, and it
// can't be listed until then. Its subfolders have to be watched all the same.
func TestWatcher_FolderThatCannotBeListedYet(t *testing.T) {
	root, elsewhere := t.TempDir(), t.TempDir()
	trigger := make(chanTrigger, 1024)
	w, _ := startWatcher(t, root, trigger)

	artist := filepath.Join(elsewhere, "Artist")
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
	time.AfterFunc(400*time.Millisecond, func() { _ = syscall.CloseHandle(mover) })
	moved := filepath.Join(root, "Artist")
	if err := os.Rename(artist, moved); err != nil {
		t.Fatal(err)
	}
	if _, err := os.ReadDir(moved); err == nil {
		t.Skip("this Windows lists a folder that is being moved")
	}

	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		for _, dir := range w.inner.WatchList() {
			if strings.EqualFold(dir, filepath.Join(moved, "Album")) {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("Album isn't watched: %v", w.inner.WatchList())
		}
	}
}
