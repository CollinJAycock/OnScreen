package scanner

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/domain/media"
)

// missingFile writes a file that an earlier scan has read and a later one hasn't
// found, and returns its path and row. Its item is hidden, not deleted.
func missingFile(t *testing.T, svc *mockMediaService, root, name, itemType string) (string, *media.File) {
	t.Helper()
	path := filepath.Join(root, name)
	touchFile(t, path)
	past := time.Now().Add(-time.Hour)
	if err := os.Chtimes(path, past, past); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	hash, err := HashFile(context.Background(), path, fi)
	if err != nil {
		t.Fatal(err)
	}
	poster, durationMS, codec := "poster.jpg", int64(1000), "h264"
	item := &media.Item{ID: uuid.New(), Type: itemType, Title: "Film", PosterPath: &poster}
	svc.items[item.ID] = item
	row := &media.File{ID: uuid.New(), MediaItemID: item.ID, FilePath: path, FileSize: fi.Size(), FileHash: hash, DurationMS: &durationMS,
		VideoCodec: &codec, Status: "missing", ScannedAt: time.Now()}
	svc.fileByPath[path] = row
	return path, row
}

// A file that went missing is back, and brings its item back before the scan
// looks for one by name. If something else has the item's place by then, the file
// goes there. On any other error it stays missing for the next scan.
func TestProcessFile_MissingFileComesBack(t *testing.T) {
	const capture = "News - 2026-12-26 2000 [abcd1234].mp4"
	for _, tc := range []struct {
		name, library, file string
		touched             bool  // it has another date than before
		restoreErr          error // of the item
		wantErr             bool
		wantActive          int  // MarkFileActive calls: the row is right as it is
		wantStored          bool // the file was read again
		wantByName          bool // for an item found by its name
		wantRecording       bool // or as a new DVR recording
	}{
		{name: "as it was", library: "movie", file: "Film (2020).mkv", wantActive: 1},
		{name: "with another date", library: "movie", file: "Film (2020).mkv", touched: true, wantActive: 1},
		{name: "with another date, read again", library: "home_video", file: "Film.mp4", touched: true, wantStored: true, wantByName: true},
		{name: "recording", library: "dvr", file: capture, wantActive: 1},
		{name: "place taken", library: "movie", file: "Film (2020).mkv", restoreErr: media.ErrConflict, wantStored: true, wantByName: true},
		{name: "place taken, with another date", library: "movie", file: "Film (2020).mkv", touched: true, restoreErr: media.ErrConflict, wantStored: true, wantByName: true},
		{name: "recording, place taken", library: "dvr", file: capture, restoreErr: media.ErrConflict, wantStored: true, wantRecording: true},
		{name: "film in a DVR library, place taken", library: "dvr", file: "Film (2020).mkv", restoreErr: media.ErrConflict, wantStored: true, wantByName: true},
		{name: "database error", library: "movie", file: "Film (2020).mkv", restoreErr: errors.New("deadlock detected"), wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, svc := t.TempDir(), newMockMediaService()
			path, row := missingFile(t, svc, root, tc.file, "movie")
			if tc.touched {
				if err := os.Chtimes(path, time.Now(), time.Now().Add(time.Minute)); err != nil {
					t.Fatal(err)
				}
			}
			svc.restoreErr = tc.restoreErr
			was := row.MediaItemID
			_, _, _, err := newTestScanner(svc).processFile(context.Background(), uuid.New(), tc.library, path, []string{root})
			if (err != nil) != tc.wantErr {
				t.Fatalf("processFile: %v, want an error = %v", err, tc.wantErr)
			}
			if !slices.Equal(svc.restoredItems, []uuid.UUID{was}) {
				t.Errorf("restored %v, want %v once", svc.restoredItems, was)
			}
			if svc.markActiveCalls != tc.wantActive || len(svc.fileCalls) > 0 != tc.wantStored {
				t.Errorf("marked active %d times and stored %d times, want %d and stored = %v", svc.markActiveCalls, len(svc.fileCalls), tc.wantActive, tc.wantStored)
			}
			if len(svc.flatCalls) > 0 != tc.wantByName || len(svc.recordingCalls) > 0 != tc.wantRecording {
				t.Errorf("filed by name %d times and as a recording %d times, want %v and %v", len(svc.flatCalls), len(svc.recordingCalls), tc.wantByName, tc.wantRecording)
			}
			if tc.wantStored && svc.fileCalls[0].KeepItem {
				t.Error("stored without letting go of the old item")
			}
		})
	}
}

// Or it is back under another name. Its row moves along, with what hangs on it,
// and it is filed by the new name, which may be a corrected one: the item it had
// is hidden again then. A recording stays on its own item.
func TestProcessFile_MissingFileUnderAnotherName(t *testing.T) {
	for _, tc := range []struct {
		name, library, file string
		restoreErr          error
		wantHidden          bool
	}{
		{name: "film", library: "movie", file: "Another Film (2020).mkv", wantHidden: true},
		{name: "film, place taken", library: "movie", file: "Another Film (2020).mkv", restoreErr: media.ErrConflict},
		{name: "recording", library: "dvr", file: "News - 2026-12-26 2000 [abcd1234] (2).mp4"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, svc := t.TempDir(), newMockMediaService()
			path, row := missingFile(t, svc, root, tc.file, "movie")
			delete(svc.fileByPath, path) // known by an old name only
			row.FilePath, svc.missingByHash = filepath.Join(root, "old.mkv"), map[string]*media.File{*row.FileHash: row}
			svc.restoreErr = tc.restoreErr
			was := row.MediaItemID
			item, _, _, err := newTestScanner(svc).processFile(context.Background(), uuid.New(), tc.library, path, []string{root})
			if err != nil {
				t.Fatalf("processFile: %v", err)
			}
			if len(svc.missingByHash) != 0 || !slices.Equal(svc.restoredItems, []uuid.UUID{was}) {
				t.Errorf("the row wasn't moved (%d left), or restored %v; want %v", len(svc.missingByHash), svc.restoredItems, was)
			}
			if len(svc.fileCalls) != 1 || svc.fileCalls[0].FilePath != path {
				t.Errorf("stored %+v, want the file under its new name", svc.fileCalls)
			}
			if kept := item.ID == was; kept != (tc.library == "dvr") || len(svc.recordingCalls) != 0 {
				t.Errorf("on its old item = %v, added as a recording %d times", kept, len(svc.recordingCalls))
			}
			if hidden := slices.Equal(svc.hiddenItems, []uuid.UUID{was}); hidden != tc.wantHidden {
				t.Errorf("hid %v, want the old item hidden = %v", svc.hiddenItems, tc.wantHidden)
			}
		})
	}
}

// A missing file's path can have a playlist now, which is refused. The item,
// restored for the file, is hidden again.
func TestProcessFile_PlaylistInPlaceOfAMissingFile(t *testing.T) {
	root, path := writePlaylistAs(t, "Film (2020).mkv")
	svc := newMockMediaService()
	row := &media.File{ID: uuid.New(), MediaItemID: uuid.New(), FilePath: path, FileSize: 123, Status: "missing"}
	svc.fileByPath[path] = row
	if _, _, _, err := newTestScanner(svc).processFile(context.Background(), uuid.New(), "movie", path, []string{root}); !errors.Is(err, ErrUnsafeContainer) {
		t.Fatalf("processFile: %v, want ErrUnsafeContainer", err)
	}
	if !slices.Equal(svc.missingFiles, []uuid.UUID{row.ID}) || !slices.Equal(svc.hiddenItems, []uuid.UUID{row.MediaItemID}) {
		t.Errorf("missing %v, hidden %v; want %v and its item %v", svc.missingFiles, svc.hiddenItems, row.ID, row.MediaItemID)
	}
}

// What a full scan doesn't find in the library's folders is missing. What lies
// outside them, since they were changed, is deleted. Then what has been missing
// for too long goes, in this library, unless the scan may not have seen it all.
func TestScan_FilesItDoesNotFind(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"A (2020).mkv", "B (2020).mkv"} {
		touchFile(t, filepath.Join(root, name))
	}
	ref := func(path string) media.FileRef {
		return media.FileRef{ID: uuid.New(), MediaItemID: uuid.New(), FilePath: path}
	}
	gone, outside, beside := ref(filepath.Join(root, "Gone (2020).mkv")), ref(filepath.Join(filepath.Dir(root), "elsewhere", "X (2020).mkv")), ref(root+"-2"+string(filepath.Separator)+"Y (2020).mkv")
	many := []media.FileRef{gone}
	for range 5 {
		many = append(many, ref(filepath.Join(root, uuid.NewString()+".mkv")))
	}
	for _, tc := range []struct {
		name                     string
		active                   []media.FileRef
		activeErr                error
		folderOnly               bool
		wantMissing, wantDeleted []uuid.UUID
		wantPurge                bool
	}{
		{name: "some", active: []media.FileRef{gone, outside, beside}, wantMissing: []uuid.UUID{gone.ID}, wantDeleted: []uuid.UUID{outside.ID, beside.ID}, wantPurge: true},
		{name: "none", wantPurge: true},
		{name: "most of the library is away", active: many},
		{name: "the list can't be read", active: []media.FileRef{gone}, activeErr: errors.New("db down")},
		{name: "scan of one folder", active: []media.FileRef{gone}, folderOnly: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := &missingRecorder{mockMediaService: newMockMediaService()}
			svc.activeRefs, svc.activeRefsErr = tc.active, tc.activeErr
			s := New(svc, nil, serialConc{}, slog.New(slog.DiscardHandler)).WithMissingFileGrace(func() time.Duration { return time.Hour })
			library := uuid.New()
			var err error
			if tc.folderOnly {
				_, err = s.ScanDirectory(context.Background(), library, "movie", root, []string{root})
			} else {
				_, err = s.ScanLibrary(context.Background(), library, "movie", []string{root})
			}
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(svc.missing, tc.wantMissing) || !slices.Equal(svc.deletedFiles, tc.wantDeleted) {
				t.Errorf("missing %v, deleted %v; want %v and %v", svc.missing, svc.deletedFiles, tc.wantMissing, tc.wantDeleted)
			}
			if n := len(tc.wantMissing) + len(tc.wantDeleted); len(svc.hiddenItems) != n {
				t.Errorf("looked at %d items to hide, want %d", len(svc.hiddenItems), n)
			}
			if tc.wantPurge != (len(svc.purges) == 1) || len(svc.purges) > 1 {
				t.Fatalf("deleted old missing files %d times, want %v", len(svc.purges), tc.wantPurge)
			}
			if tc.wantPurge && (svc.purges[0] != time.Hour || svc.purged[0] != library || svc.markedBefore[0] != len(tc.wantMissing)) {
				t.Errorf("deleted them after %v in library %v with %d marked before, want 1h, %v and %d",
					svc.purges[0], svc.purged[0], svc.markedBefore[0], library, len(tc.wantMissing))
			}
		})
	}
}
