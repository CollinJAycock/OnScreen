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

// linkedMovie makes root/Movies/X (2024)/X (2024).mkv a symbolic link to a
// file outside the library (a debrid / rclone mount), with an mtime an hour
// old, and returns the link's path and size.
func linkedMovie(t *testing.T, root string) (string, int64) {
	t.Helper()
	target := filepath.Join(t.TempDir(), "mount", "X.mkv")
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte("not really a film"), 0o644); err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-time.Hour)
	if err := os.Chtimes(target, past, past); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "Movies", "X (2024)", "X (2024).mkv")
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	fi, err := os.Stat(link)
	if err != nil {
		t.Fatal(err)
	}
	return link, fi.Size()
}

// B2 follow-up: a linked file whose scan-time probe failed (a debrid mount
// that was briefly unreachable) is stored with minimal metadata, and the
// stream and download routes refuse a linked file with no probed media. The
// mtime fast skip then left it that way for good: the title 404'd forever.
// Such a row is probed again on the next scan instead of being skipped.
func TestProcessFile_UnprobedLinkIsProbedAgain(t *testing.T) {
	for _, tc := range []struct {
		name      string
		codec     *string
		wantProbe bool
	}{
		{"unprobed link", nil, true},
		{"probed link", strPtr("h264"), false},
	} {
		for _, snapshot := range []bool{false, true} {
			name := tc.name
			if snapshot {
				name += " (full-scan snapshot)"
			}
			t.Run(name, func(t *testing.T) {
				root := t.TempDir()
				link, size := linkedMovie(t, root)
				svc := newMockMediaService()
				poster := "poster.jpg" // enriched: nothing else surfaces the item
				libID := uuid.New()
				movie := &media.Item{ID: uuid.New(), LibraryID: libID, Type: "movie", Title: "X", PosterPath: &poster}
				svc.items[movie.ID] = movie
				hash := "unchanged"
				// Scanned after the link was made (a second on: file times
				// and time.Now can share a clock tick).
				row := &media.File{ID: uuid.New(), MediaItemID: movie.ID, FilePath: link, FileSize: size,
					FileHash: &hash, Status: "active", ScannedAt: time.Now().Add(time.Second), VideoCodec: tc.codec}
				svc.fileByPath[link] = row

				s := newTestScanner(svc)
				ctx := context.Background()
				if snapshot {
					snaps, err := svc.ListFileScanSnapshots(ctx, libID)
					if err != nil || len(snaps) != 1 {
						t.Fatalf("snapshot: %v (%d rows)", err, len(snaps))
					}
					ctx = withScanState(ctx, &scanState{files: map[string]media.FileScanSnapshot{link: snaps[0]}})
				}
				if _, _, _, err := s.processFile(ctx, libID, "movie", link, []string{root}); err != nil {
					t.Fatalf("processFile: %v", err)
				}
				probed := len(svc.fileCalls) > 0
				if probed != tc.wantProbe {
					t.Errorf("slow path (probe + upsert) ran = %v, want %v", probed, tc.wantProbe)
				}
			})
		}
	}
}

// A regular (unlinked) file with minimal metadata keeps the fast skip: it is
// still served, so nothing is stuck, and a corrupt file isn't re-probed on
// every scan.
func TestProcessFile_UnprobedRegularFileKeepsFastSkip(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "Movies", "Y (2024)", "Y (2024).mkv")
	touchFile(t, path)
	past := time.Now().Add(-time.Hour)
	if err := os.Chtimes(path, past, past); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	svc := newMockMediaService()
	poster := "poster.jpg"
	movie := &media.Item{ID: uuid.New(), Type: "movie", Title: "Y", PosterPath: &poster}
	svc.items[movie.ID] = movie
	hash := "unchanged"
	svc.fileByPath[path] = &media.File{ID: uuid.New(), MediaItemID: movie.ID, FilePath: path, FileSize: fi.Size(),
		FileHash: &hash, Status: "active", ScannedAt: time.Now()}
	if _, _, _, err := newTestScanner(svc).processFile(context.Background(), uuid.New(), "movie", path, []string{root}); err != nil {
		t.Fatalf("processFile: %v", err)
	}
	if len(svc.fileCalls) != 0 {
		t.Errorf("an unlinked unprobed file left the fast skip (%d upserts)", len(svc.fileCalls))
	}
}

// Issue 1 (PR3 review): the probe data vouches for the file it was read
// from, not for the path. A scanned X.mkv replaced by a link to an older file
// of the same size passed the mtime fast skip (size equal, target mtime before
// scanned_at), so the row kept the real film's codecs and hash for good. A
// link made since the row was last processed takes the slow path; a link that
// predates it keeps the fast skip.
func TestProcessFile_LinkSwappedInAfterScanIsReprobed(t *testing.T) {
	for _, tc := range []struct {
		name      string
		scannedAt func() time.Time // when the row was last processed
		wantProbe bool
	}{
		{"link made after the scan", func() time.Time { return time.Now().Add(-time.Minute) }, true},
		{"link made before the scan", func() time.Time { return time.Now().Add(time.Minute) }, false},
	} {
		for _, snapshot := range []bool{false, true} {
			name := tc.name
			if snapshot {
				name += " (full-scan snapshot)"
			}
			t.Run(name, func(t *testing.T) {
				root := t.TempDir()
				// The link and its same-size, hour-old target; the row was the
				// real film that stood at the path before.
				link, size := linkedMovie(t, root)
				svc := newMockMediaService()
				poster := "poster.jpg"
				libID := uuid.New()
				movie := &media.Item{ID: uuid.New(), LibraryID: libID, Type: "movie", Title: "X", PosterPath: &poster}
				svc.items[movie.ID] = movie
				hash := "the real film's hash"
				svc.fileByPath[link] = &media.File{ID: uuid.New(), MediaItemID: movie.ID, FilePath: link, FileSize: size,
					FileHash: &hash, Status: "active", ScannedAt: tc.scannedAt(), VideoCodec: strPtr("h264")}

				s := newTestScanner(svc)
				ctx := context.Background()
				if snapshot {
					snaps, err := svc.ListFileScanSnapshots(ctx, libID)
					if err != nil || len(snaps) != 1 {
						t.Fatalf("snapshot: %v (%d rows)", err, len(snaps))
					}
					ctx = withScanState(ctx, &scanState{files: map[string]media.FileScanSnapshot{link: snaps[0]}})
				}
				if _, _, _, err := s.processFile(ctx, libID, "movie", link, []string{root}); err != nil {
					t.Fatalf("processFile: %v", err)
				}
				if probed := len(svc.fileCalls) > 0; probed != tc.wantProbe {
					t.Errorf("slow path (probe + upsert) ran = %v, want %v", probed, tc.wantProbe)
				}
			})
		}
	}
}
