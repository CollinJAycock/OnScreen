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
)

// recordingMedia is the media service of a DVR library: a deleted item comes
// back when it is restored, and an import can file the recording under its own
// item (filedUnder) just before the scan stores what it read.
type recordingMedia struct {
	*mockMediaService
	deleted    map[uuid.UUID]*media.Item
	filedUnder *media.Item
}

func (m *recordingMedia) RestoreItemAncestry(_ context.Context, id uuid.UUID) error {
	if it, ok := m.deleted[id]; ok {
		m.items[id] = it
		return nil
	}
	return errors.New("not found")
}

func (m *recordingMedia) CreateOrUpdateFile(ctx context.Context, p media.CreateFileParams) (*media.File, bool, error) {
	f, isNew, err := m.mockMediaService.CreateOrUpdateFile(ctx, p)
	if m.filedUnder != nil && p.KeepItem {
		m.items[m.filedUnder.ID] = m.filedUnder
		f.MediaItemID = m.filedUnder.ID
	}
	return f, isNew, err
}

func recordingFile(t *testing.T, root string) (string, int64) {
	t.Helper()
	path := filepath.Join(root, "Evening Show - 2026-12-26 2000 [abcd1234].mp4")
	touchFile(t, path)
	past := time.Now().Add(-time.Hour)
	if err := os.Chtimes(path, past, past); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return path, fi.Size()
}

// The DVR worker makes a recording's library item from the programme guide and
// links the recording to it. A scan that reads the file again leaves it there:
// going by the file's name, it moved an episode to a new "movie", and the item
// that the Recordings page opens was deleted. Other libraries go by the name.
func TestProcessFile_RecordingStaysOnItsItem(t *testing.T) {
	for _, tc := range []struct {
		name, library string
		known         bool
		deleted       bool // the item, while the file was away
		filed         bool // by the DVR worker, while the scan reads the file
		wantOwn       bool
	}{
		{name: "known recording", library: "dvr", known: true, wantOwn: true},
		{name: "known recording whose item was deleted", library: "dvr", known: true, deleted: true, wantOwn: true},
		{name: "recording filed during the scan", library: "dvr", filed: true, wantOwn: true},
		{name: "new file in a DVR library", library: "dvr"},
		{name: "known film", library: "movie", known: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			path, size := recordingFile(t, root)
			own := &media.Item{ID: uuid.New(), Type: "episode", Title: "Evening Show"}
			svc := &recordingMedia{mockMediaService: newMockMediaService(), deleted: map[uuid.UUID]*media.Item{}}
			switch {
			case tc.deleted:
				svc.deleted[own.ID] = own
			case tc.known:
				svc.items[own.ID] = own
			case tc.filed:
				svc.filedUnder = own
			}
			if tc.known {
				// As the import leaves it: not read yet, so no hash.
				svc.fileByPath[path] = &media.File{ID: uuid.New(), MediaItemID: own.ID, FilePath: path, FileSize: size,
					Status: "active", ScannedAt: time.Now()}
			}
			s := newTestScanner(svc.mockMediaService)
			s.media = svc

			item, file, _, err := s.processFile(context.Background(), uuid.New(), tc.library, path, []string{root})
			if err != nil {
				t.Fatalf("processFile: %v", err)
			}
			if got := item.ID == own.ID && file.MediaItemID == own.ID; got != tc.wantOwn {
				t.Errorf("on the recording's own item = %v (item %+v), want %v", got, item, tc.wantOwn)
			}
			if byName := len(svc.flatCalls) > 0; byName != (!tc.wantOwn || tc.filed) {
				t.Errorf("looked an item up by the file's name = %v", byName)
			}
		})
	}
}

// Up to v3.2.1, importing a recording that a scan had just read cleared its
// codecs and duration, and as nothing about the file had changed, no scan put
// them back. Such a recording is probed again. A film without probe data stays
// skipped, so that a corrupt one isn't probed on every scan.
func TestProcessFile_RecordingWithoutProbeDataIsProbedAgain(t *testing.T) {
	codec, durationMS := "h264", int64(1000)
	for _, tc := range []struct {
		name, library string
		probed        bool
		wantProbe     bool
	}{
		{"recording that lost its codecs", "dvr", false, true},
		{"recording", "dvr", true, false},
		{"film without codecs", "movie", false, false},
	} {
		for _, snapshot := range []bool{false, true} {
			name := tc.name
			if snapshot {
				name += " (full-scan snapshot)"
			}
			t.Run(name, func(t *testing.T) {
				root := t.TempDir()
				path, size := recordingFile(t, root)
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
				poster, libID := "poster.jpg", uuid.New()
				item := &media.Item{ID: uuid.New(), LibraryID: libID, Type: "movie", Title: "Evening Show", PosterPath: &poster}
				svc.items[item.ID] = item
				row := &media.File{ID: uuid.New(), MediaItemID: item.ID, FilePath: path, FileSize: size, FileHash: hash,
					Status: "active", ScannedAt: time.Now()}
				if tc.probed {
					row.VideoCodec, row.DurationMS = &codec, &durationMS
				}
				svc.fileByPath[path] = row
				if snapshot {
					snaps, err := svc.ListFileScanSnapshots(ctx, libID)
					if err != nil || len(snaps) != 1 {
						t.Fatalf("snapshot: %v (%d rows)", err, len(snaps))
					}
					ctx = withScanState(ctx, &scanState{files: map[string]media.FileScanSnapshot{path: snaps[0]}})
				}
				if _, _, _, err := newTestScanner(svc).processFile(ctx, libID, tc.library, path, []string{root}); err != nil {
					t.Fatalf("processFile: %v", err)
				}
				if probed := len(svc.fileCalls) > 0; probed != tc.wantProbe {
					t.Errorf("probed again = %v, want %v", probed, tc.wantProbe)
				}
			})
		}
	}
}
