package scanner

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/domain/media"
)

// Up to v3.2.1 a rescan never updated the size of a file it already knew, so
// the row of a file replaced under its path (or first scanned while it was
// still being copied in) has the new file's hash and streams and the old size.
// The mtime + size fast skip refuses such a file on every scan, and the hash
// fast path right after it finds the content unchanged and stops, so that is
// where the size has to be put right, without probing the file again. The scan
// after that takes the fast skip once more.
func TestProcessFile_WrongStoredSizeIsCorrected(t *testing.T) {
	regular := func(t *testing.T, root string) string {
		path := filepath.Join(root, "Movies", "X (2024)", "X (2024).mkv")
		touchFile(t, path)
		past := time.Now().Add(-time.Hour)
		if err := os.Chtimes(path, past, past); err != nil {
			t.Fatal(err)
		}
		return path
	}
	link := func(t *testing.T, root string) string {
		path, _ := linkedMovie(t, root)
		return path
	}
	for _, tc := range []struct {
		name     string
		file     func(t *testing.T, root string) string
		snapshot bool
	}{
		{"regular file", regular, false},
		{"regular file (full-scan snapshot)", regular, true},
		{"symbolic link", link, false},
		{"symbolic link (full-scan snapshot)", link, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			path := tc.file(t, root)
			ctx := context.Background()
			fi, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			hash, err := HashFile(ctx, path, fi)
			if err != nil {
				t.Fatal(err)
			}

			svc := newMockMediaService()
			poster := "poster.jpg" // enriched: nothing else surfaces the item
			libID := uuid.New()
			movie := &media.Item{ID: uuid.New(), LibraryID: libID, Type: "movie", Title: "X", PosterPath: &poster}
			svc.items[movie.ID] = movie
			durationMS := int64(90 * 60 * 1000)
			row := &media.File{ID: uuid.New(), MediaItemID: movie.ID, FilePath: path,
				FileSize: fi.Size() + 1000, FileHash: hash, VideoCodec: strPtr("h264"), DurationMS: &durationMS,
				// Scanned after the file (or link) was made: a second on,
				// file times and time.Now can share a clock tick.
				Status: "active", ScannedAt: time.Now().Add(time.Second)}
			svc.fileByPath[path] = row

			scan := func() {
				t.Helper()
				ctx := ctx
				if tc.snapshot {
					snaps, err := svc.ListFileScanSnapshots(ctx, libID)
					if err != nil || len(snaps) != 1 {
						t.Fatalf("snapshot: %v (%d rows)", err, len(snaps))
					}
					ctx = withScanState(ctx, &scanState{files: map[string]media.FileScanSnapshot{path: snaps[0]}})
				}
				if _, _, _, err := newTestScanner(svc).processFile(ctx, libID, "movie", path, []string{root}); err != nil {
					t.Fatalf("processFile: %v", err)
				}
			}

			scan()
			if want := (sizeCall{row.ID, fi.Size()}); len(svc.sizeCalls) != 1 || svc.sizeCalls[0] != want {
				t.Fatalf("size writes = %+v, want one: %+v", svc.sizeCalls, want)
			}
			if len(svc.fileCalls) != 0 {
				t.Errorf("the file was probed and stored again (%d upserts); only its size was wrong", len(svc.fileCalls))
			}

			svc.markActiveCalls = 0
			scan()
			if len(svc.sizeCalls) != 1 || svc.markActiveCalls != 0 {
				t.Errorf("next scan: %d size writes in all, %d times past the fast skip; want 1 and 0",
					len(svc.sizeCalls), svc.markActiveCalls)
			}
		})
	}
}
