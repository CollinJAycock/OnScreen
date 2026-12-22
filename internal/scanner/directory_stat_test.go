package scanner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/domain/media"
	"github.com/onscreen/onscreen/internal/mediastore"
)

// Local.Stat answers for a directory again (FileInfo.IsDir, size 0): the
// refresh-art sweep's folder probe needs it. The scanner wants files, so it
// stats through mediastore.StatFile. A directory where an indexed file was
// (the file replaced by a folder, or a link to one) must not pass the mtime
// fast skip as an unchanged zero-byte file and be marked active again.
func TestProcessFile_DirectoryIsRefused(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "Movies", "Z (2024)", "Z (2024).mkv")
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-time.Hour)
	if err := os.Chtimes(path, past, past); err != nil {
		t.Fatal(err)
	}
	svc := newMockMediaService()
	movie := &media.Item{ID: uuid.New(), Type: "movie", Title: "Z"}
	svc.items[movie.ID] = movie
	hash := "unchanged"
	svc.fileByPath[path] = &media.File{ID: uuid.New(), MediaItemID: movie.ID, FilePath: path, FileSize: 0,
		FileHash: &hash, Status: "missing", ScannedAt: time.Now()}

	_, _, _, err := newTestScanner(svc).processFile(context.Background(), uuid.New(), "movie", path, []string{root})
	if !errors.Is(err, mediastore.ErrNotRegular) {
		t.Errorf("processFile(directory) err = %v, want ErrNotRegular", err)
	}
	if len(svc.fileCalls) != 0 {
		t.Errorf("a directory was indexed (%d upserts)", len(svc.fileCalls))
	}
}

// posterExists is the rescan short-circuit for extracted art: a directory
// named poster.jpg is not a poster, so the scan tries to write one (and logs
// the failure) instead of keeping a path the artwork route can't serve.
func TestPosterExists_DirectoryIsNotAPoster(t *testing.T) {
	dir := t.TempDir()
	s := newTestScanner(newMockMediaService())
	ctx := context.Background()

	poster := filepath.Join(dir, "poster.jpg")
	if err := os.Mkdir(poster, 0o755); err != nil {
		t.Fatal(err)
	}
	if s.posterExists(ctx, poster) {
		t.Error("posterExists(directory) = true")
	}
	file := filepath.Join(dir, "cover.jpg")
	if err := os.WriteFile(file, []byte("jpeg"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !s.posterExists(ctx, file) {
		t.Error("posterExists(file) = false")
	}
}
