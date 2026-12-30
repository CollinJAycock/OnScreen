//go:build integration

// A finished DVR recording on its way into the library, against a real
// Postgres, through the production media adapter, media service, scanner and
// DVR importer. The DVR worker imports a recording on its next tick (every five
// seconds), and in a watched library a scan can find the file first:
//
//   - whichever comes first, and also when they meet, the recording ends up
//     with its codecs and duration, on the library item it is linked to;
//   - what a scan has read is there right after the import;
//   - a recording that lost its codecs and duration to a release up to 3.2.1
//     gets them back at the next scan.
//
// Run with: go test -tags "dev integration" ./cmd/server/ -run Integration_DVRImport
package main

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/domain/media"
	"github.com/onscreen/onscreen/internal/livetv"
	"github.com/onscreen/onscreen/internal/mediastore"
)

type dvrImportFixture struct {
	*sizeFixture
	importer *dvrMediaCreator
	params   livetv.DVRMediaItemParams
	path     string
	content  []byte    // the finished recording
	item     uuid.UUID // the item the recording is linked to, once imported
}

func newDVRImportFixture(t *testing.T, episode bool) *dvrImportFixture {
	t.Helper()
	f := newSizeFixture(t, "dvr")
	made := filepath.Join(t.TempDir(), "recording.mp4")
	film(t, made, 3)
	content, err := os.ReadFile(made)
	if err != nil {
		t.Fatal(err)
	}
	a := &mediaAdapter{q: f.q}
	path := filepath.Join(f.root, "Evening Show - 2026-12-26 2000 [abcd1234].mp4")
	at := time.Date(2026, 12, 26, 20, 0, 0, 0, time.UTC)
	p := livetv.DVRMediaItemParams{LibraryID: f.lib.ID, Title: "Evening Show", FilePath: path, AiredAt: &at}
	if episode {
		season, number := int32(2), int32(5)
		p.SeasonNum, p.EpisodeNum = &season, &number
	}
	return &dvrImportFixture{sizeFixture: f, params: p, path: path, content: content,
		importer: &dvrMediaCreator{svc: media.NewService(a, a, slog.New(slog.NewTextHandler(io.Discard, nil)))}}
}

// record leaves the first part of the recording on disk, or all of it.
func (f *dvrImportFixture) record(finished bool) {
	f.t.Helper()
	content := f.content
	if !finished {
		content = content[:len(content)/2]
	}
	writeNow(f.t, f.path, content)
}

func (f *dvrImportFixture) importRecording() {
	f.t.Helper()
	id, err := f.importer.CreateDVRMediaItem(context.Background(), f.params)
	if err != nil {
		f.t.Fatalf("import: %v", err)
	}
	f.item = id
}

func (f *dvrImportFixture) wantComplete(when string) {
	f.t.Helper()
	row := f.row(f.path)
	if row.VideoCodec == nil || row.DurationMs == nil {
		f.t.Errorf("%s: codec %v, duration %v; want both", when, row.VideoCodec, row.DurationMs)
	}
	if row.FileSize != int64(len(f.content)) {
		f.t.Errorf("%s: size %d, want %d", when, row.FileSize, len(f.content))
	}
	f.wantOnItem(when)
}

// wantOnItem checks what the Recordings page needs to play the recording: that
// the item it is linked to is there and has the file.
func (f *dvrImportFixture) wantOnItem(when string) {
	f.t.Helper()
	var live bool
	if err := f.pool.QueryRow(context.Background(), `SELECT deleted_at IS NULL FROM media_items WHERE id = $1`, f.item).Scan(&live); err != nil {
		f.t.Fatal(err)
	}
	if on := f.row(f.path).MediaItemID == f.item; !live || !on {
		f.t.Errorf("%s: the recording's item is live: %v, and has the file: %v", when, live, on)
	}
}

// importingStore imports the recording the moment a scan opens its file.
type importingStore struct {
	mediastore.Local
	onOpen func()
}

func (s *importingStore) Open(ctx context.Context, key string) (io.ReadSeekCloser, error) {
	if do := s.onOpen; do != nil {
		s.onOpen = nil
		do()
	}
	return s.Local.Open(ctx, key)
}

func TestIntegration_DVRImport_KeepsCodecsAndItem(t *testing.T) {
	for _, kind := range []struct {
		name    string
		episode bool
	}{{"one-off", false}, {"episode", true}} {
		for _, tc := range []struct {
			name string
			run  func(f *dvrImportFixture)
		}{
			{"imported first", func(f *dvrImportFixture) {
				f.record(true)
				f.importRecording()
				f.wantOnItem("after the import")
			}},
			{"scanned first", func(f *dvrImportFixture) {
				f.record(true)
				f.scan()
				f.importRecording()
				f.wantComplete("after the import")
			}},
			{"scanned while it was being recorded", func(f *dvrImportFixture) {
				f.record(false)
				f.scan()
				f.record(true)
				f.importRecording()
				f.wantOnItem("after the import")
			}},
			{"remuxed after the import", func(f *dvrImportFixture) {
				f.record(true)
				f.importRecording()
				// What post-processing does to the file and its row.
				remuxed := strings.TrimSuffix(f.path, ".mp4") + ".mkv"
				if err := os.Rename(f.path, remuxed); err != nil {
					f.t.Fatal(err)
				}
				f.exec(`UPDATE media_files SET file_path = $2, file_hash = NULL WHERE file_path = $1`, f.path, remuxed)
				f.path = remuxed
			}},
			{"its item deleted before a scan", func(f *dvrImportFixture) {
				f.record(true)
				f.importRecording()
				f.exec(`UPDATE media_items SET deleted_at = NOW() WHERE id = $1`, f.item)
			}},
			{"imported while a scan reads it", func(f *dvrImportFixture) {
				f.record(true)
				f.sc.WithMediaStore(&importingStore{onOpen: f.importRecording})
				f.scan()
				f.wantComplete("after that scan")
				f.sc.WithMediaStore(nil)
			}},
		} {
			t.Run(kind.name+", "+tc.name, func(t *testing.T) {
				f := newDVRImportFixture(t, kind.episode)
				tc.run(f)
				f.scan()
				f.wantComplete("after the next scan")
				f.scan()
				f.wantComplete("after another scan")
			})
		}
	}
}

func TestIntegration_DVRImport_LostCodecsComeBack(t *testing.T) {
	for _, episode := range []bool{false, true} {
		f := newDVRImportFixture(t, episode)
		f.record(true)
		f.importRecording()
		f.scan()
		// What the import of a recording that had been scanned left behind.
		f.exec(`
			UPDATE media_files
			SET video_codec = NULL, audio_codec = NULL, resolution_w = NULL, resolution_h = NULL, bitrate = NULL,
			    frame_rate = NULL, duration_ms = NULL, scanned_at = NOW()
			WHERE file_path = $1`, f.path)
		past := time.Now().Add(-time.Hour)
		if err := os.Chtimes(f.path, past, past); err != nil {
			t.Fatal(err)
		}

		f.scan()
		f.wantComplete("after the next scan")
		settled := f.row(f.path).ScannedAt.Time
		f.scan()
		if again := f.row(f.path).ScannedAt.Time; !again.Equal(settled) {
			t.Error("the recording is still read by every scan")
		}
	}
}
