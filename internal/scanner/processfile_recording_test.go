package scanner

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/domain/media"
)

// recordingMedia is the media service of a DVR library: a deleted item comes
// back when it is restored, and another scan can file the recording under its own
// item (filedUnder) just before this one stores what it read.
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
		filed         bool // by another scan, while this one reads the file
		wantOwn       bool
	}{
		{name: "known recording", library: "dvr", known: true, wantOwn: true},
		{name: "known recording whose item was deleted", library: "dvr", known: true, deleted: true, wantOwn: true},
		{name: "known recording filed during the scan", library: "dvr", known: true, filed: true, wantOwn: true},
		{name: "known film", library: "movie", known: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			path, size := recordingFile(t, root)
			own := &media.Item{ID: uuid.New(), Type: "episode", Title: "Evening Show"}
			svc := &recordingMedia{mockMediaService: newMockMediaService(), deleted: map[uuid.UUID]*media.Item{}}
			on := own.ID
			switch {
			case tc.deleted:
				svc.deleted[own.ID] = own
			case tc.filed:
				shared := &media.Item{ID: uuid.New(), Type: "episode", Title: "Evening Show"}
				svc.items[shared.ID], svc.filedUnder, on = shared, own, shared.ID
			default:
				svc.items[own.ID] = own
			}
			if tc.known {
				// As the import leaves it: not read yet, so no hash.
				svc.fileByPath[path] = &media.File{ID: uuid.New(), MediaItemID: on, FilePath: path, FileSize: size,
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
			if byName := len(svc.flatCalls)+len(svc.recordingCalls) > 0; byName == tc.wantOwn {
				t.Errorf("looked an item up by the file's name = %v", byName)
			}
		})
	}
}

// A new file of a DVR library is added as a recording, by what the DVR's list
// says about it, or else its name. A capture that is still running isn't added,
// nor even read: the DVR worker does that when it has finished.
func TestProcessFile_NewRecording(t *testing.T) {
	const capture = "Evening Show - 2026-12-26 2000 [abcd1234].mp4"
	listed := func(status string) *media.Recording {
		return &media.Recording{ID: uuid.New(), Title: "Evening Show", Subtitle: "The Big Day", StartsAt: time.Now(), Status: status}
	}
	for _, tc := range []struct {
		name, library, file string
		listed              *media.Recording
		wantAdded           string // the subtitle too, if the list was asked
		wantByName          bool
	}{
		{name: "not in the list", library: "dvr", file: capture, wantAdded: "Evening Show"},
		{name: "finished without a DVR library", library: "dvr", file: capture, listed: listed("completed"), wantAdded: "Evening Show: The Big Day"},
		{name: "failed", library: "dvr", file: capture, listed: listed("failed"), wantAdded: "Evening Show: The Big Day"},
		{name: "running", library: "dvr", file: capture, listed: listed("recording")},
		{name: "a film in a DVR library", library: "dvr", file: "Holiday Film (2026).mkv", wantByName: true},
		{name: "a capture's name in a film library", library: "movie", file: capture, wantByName: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, tc.file)
			touchFile(t, path)
			svc := newMockMediaService()
			if tc.listed != nil {
				svc.recordings = map[string]media.Recording{path: *tc.listed}
			}
			item, file, isNew, err := newTestScanner(svc).processFile(context.Background(), uuid.New(), tc.library, path, []string{root})
			if err != nil {
				t.Fatalf("processFile: %v", err)
			}
			added := ""
			if len(svc.recordingCalls) == 1 {
				if added = svc.recordingCalls[0].Title; svc.recordingCalls[0].Subtitle != "" {
					added += ": " + svc.recordingCalls[0].Subtitle
				}
			}
			if added != tc.wantAdded || len(svc.recordingCalls) > 1 {
				t.Errorf("added %+v as a recording, want %q", svc.recordingCalls, tc.wantAdded)
			}
			if byName := len(svc.flatCalls) > 0; byName != tc.wantByName {
				t.Errorf("added by the file's name = %v, want %v", byName, tc.wantByName)
			}
			if want := tc.wantAdded != "" || tc.wantByName; want != isNew || want != (item != nil && file != nil) {
				t.Errorf("item %+v, file %+v, new %v; want something new = %v", item, file, isNew, want)
			} else if want && (file.MediaItemID != item.ID || len(svc.fileCalls) != 1) {
				t.Errorf("the file is on item %v and was stored %d times, want it once on %v", file.MediaItemID, len(svc.fileCalls), item.ID)
			}
		})
	}
}

// knownFiles is a media service that has every file already.
type knownFiles struct{ *mockMediaService }

func (m knownFiles) CreateOrUpdateFile(ctx context.Context, p media.CreateFileParams) (*media.File, bool, error) {
	f, _, err := m.mockMediaService.CreateOrUpdateFile(ctx, p)
	return f, false, err
}

// The DVR worker adds a recording unread. Seek-bar thumbnails and the message
// about new content wait for a scan to find something new, so the scan that
// reads it first says so. Not for one that can't be read, at every scan.
func TestProcessFile_RecordingIsNewWhenItIsRead(t *testing.T) {
	codec, hash := "h264", "h1"
	for _, tc := range []struct {
		name, library string
		hash, codec   *string
		want          bool
	}{
		{name: "just added", library: "dvr", want: true},
		{name: "read before", library: "dvr", hash: &hash, codec: &codec},
		{name: "unreadable", library: "dvr", hash: &hash},
		{name: "remuxed", library: "dvr", codec: &codec},
		{name: "film without a hash", library: "movie"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			path, size := recordingFile(t, root)
			svc := newMockMediaService()
			item := &media.Item{ID: uuid.New(), Type: "movie", Title: "Evening Show"}
			svc.items[item.ID] = item
			svc.fileByPath[path] = &media.File{ID: uuid.New(), MediaItemID: item.ID, FilePath: path, FileSize: size,
				FileHash: tc.hash, VideoCodec: tc.codec, Status: "active"}
			s := newTestScanner(svc)
			s.media = knownFiles{svc}
			_, _, isNew, err := s.processFile(context.Background(), uuid.New(), tc.library, path, []string{root})
			if err != nil {
				t.Fatalf("processFile: %v", err)
			}
			if isNew != tc.want {
				t.Errorf("new = %v, want %v", isNew, tc.want)
			}
		})
	}
}

// Every scan of a DVR library first gives recordings that share an item one of
// their own: the file pass and TMDB go by the items as they are then.
func TestScan_GivesRecordingsTheirOwnItems(t *testing.T) {
	for _, tc := range []struct {
		name, library string
		scoped        bool
		want          int
	}{
		{"DVR library", "dvr", false, 1},
		{"folder of a DVR library", "dvr", true, 1},
		{"film library", "movie", false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			recordingFile(t, root)
			svc := newMockMediaService()
			s := New(svc, nil, stubConc{}, slog.New(slog.DiscardHandler))
			var err error
			if tc.scoped {
				_, err = s.ScanDirectory(context.Background(), uuid.New(), tc.library, root, []string{root})
			} else {
				_, err = s.ScanLibrary(context.Background(), uuid.New(), tc.library, []string{root})
			}
			if err != nil || len(svc.fileCalls) != 1 {
				t.Fatalf("scan stored %d files (%v), want 1", len(svc.fileCalls), err)
			}
			if len(svc.ownItemCalls) != tc.want {
				t.Errorf("ran %d times, want %d", len(svc.ownItemCalls), tc.want)
			} else if tc.want > 0 && svc.ownItemCalls[0] != 0 {
				t.Error("ran after the file pass")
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
