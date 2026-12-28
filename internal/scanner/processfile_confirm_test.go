package scanner

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/domain/media"
)

// A scan can catch a file half-way through a copy, and nothing about the
// finished file has to tell: Windows reserves the full size first and sets the
// original's old date at the end. So a file written minutes ago, or one that
// replaces another, is left for the next scan to read once more, and only then
// does the mtime + size fast skip apply to it (confirmLater).
//
// The second read compares the content. If it is the same, the file isn't
// probed and filed again, not even in the libraries that otherwise do that for
// every file they don't skip. Audiobooks are the exception, because there a
// cleared scanned_at also asks for a new import.
func TestProcessFile_ConfirmLater(t *testing.T) {
	// The audiobook's new import looks for a cover online.
	client := externalArtHTTPClient
	externalArtHTTPClient = &http.Client{Transport: &missArtTransport{hits: map[string]int{}}}
	t.Cleanup(func() { externalArtHTTPClient = client })

	const old, fresh = time.Hour, time.Minute
	epoch := time.Unix(0, 0)
	other := "hash of the file it replaces"
	for _, tc := range []struct {
		name    string
		library string
		age     time.Duration
		// The row before the scan; known false: there is none.
		known     bool
		hash      *string // nil: the file's own
		scannedAt time.Time

		wantStored, wantRecheck bool
	}{
		{name: "new file with an old date", library: "movie", age: old, wantStored: true},
		{name: "new file written just now", library: "movie", age: fresh, wantStored: true, wantRecheck: true},
		{name: "new track written just now", library: "music", age: fresh, wantStored: true, wantRecheck: true},
		{name: "replaced, with an old date", library: "movie", age: old, known: true, hash: &other, scannedAt: epoch, wantStored: true, wantRecheck: true},

		{name: "read again, still fresh", library: "movie", age: fresh, known: true, scannedAt: epoch, wantRecheck: true},
		{name: "read again, settled", library: "movie", age: old, known: true, scannedAt: epoch},
		{name: "track read again, still fresh", library: "music", age: fresh, known: true, scannedAt: epoch, wantRecheck: true},
		{name: "track read again, settled", library: "music", age: old, known: true, scannedAt: epoch},
		{name: "home video read again, settled", library: "home_video", age: old, known: true, scannedAt: epoch},
		{name: "track touched after a scan", library: "music", age: old, known: true, scannedAt: time.Now().Add(-2 * time.Hour), wantStored: true},
		{name: "audiobook marked for a new import", library: "audiobook", age: old, known: true, scannedAt: epoch, wantStored: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ext := ".mkv"
			if tc.library == "music" || tc.library == "audiobook" {
				ext = ".mp3"
			}
			root := t.TempDir()
			path := filepath.Join(root, "Someone", "Something", "01 Something"+ext)
			touchFile(t, path)
			date := time.Now().Add(-tc.age)
			if err := os.Chtimes(path, date, date); err != nil {
				t.Fatal(err)
			}
			ctx := context.Background()
			svc := newMockMediaService()
			var row *media.File
			if tc.known {
				fi, err := os.Stat(path)
				if err != nil {
					t.Fatal(err)
				}
				hash := tc.hash
				if hash == nil {
					if hash, err = HashFile(ctx, path, fi); err != nil {
						t.Fatal(err)
					}
				}
				poster, durationMS := "poster.jpg", int64(1000)
				item := &media.Item{ID: uuid.New(), Type: fileTypeForLibrary(tc.library), Title: "Something", PosterPath: &poster}
				svc.items[item.ID] = item
				row = &media.File{ID: uuid.New(), MediaItemID: item.ID, FilePath: path, FileSize: fi.Size(), FileHash: hash,
					DurationMS: &durationMS, Status: "active", ScannedAt: tc.scannedAt}
				svc.fileByPath[path] = row
			}

			if _, _, _, err := newTestScanner(svc).processFile(ctx, uuid.New(), tc.library, path, []string{root}); err != nil {
				t.Fatalf("processFile: %v", err)
			}
			if stored := len(svc.fileCalls) > 0; stored != tc.wantStored {
				t.Errorf("probed and stored = %v, want %v", stored, tc.wantStored)
			}
			if recheck := len(svc.recheckCalls) > 0; recheck != tc.wantRecheck {
				t.Errorf("left for the next scan to confirm = %v, want %v", recheck, tc.wantRecheck)
			}
			if !tc.wantStored && tc.wantRecheck && svc.recheckCalls[0] != row.ID {
				t.Errorf("another file is to be confirmed: %v, want %v", svc.recheckCalls[0], row.ID)
			}
		})
	}
}
