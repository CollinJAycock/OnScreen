//go:build integration

// Comics, against a real Postgres, through the production adapters, media service and
// scanner:
//
//   - one with uncompressed pages, which ffprobe takes for a video, gets its file, and
//     loses the streams that an older scan has stored for it;
//   - the page count is that of the file as it is now;
//   - no entry stays that has no file.
//
// Videos and songs that couldn't be stored for one odd value get their file too.
//
// Run with: go test -tags "dev integration" ./cmd/server/ -run Integration_Comic
package main

import (
	"archive/zip"
	"bytes"
	"context"
	"fmt"
	"image"
	"image/jpeg"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
)

// uncompressed is a comic, or an EPUB, whose pages are only stored in the archive.
func uncompressed(t *testing.T, pages int, epub bool) []byte {
	t.Helper()
	img, r := image.NewRGBA(image.Rect(0, 0, 400, 600)), rand.New(rand.NewSource(1))
	for i := range img.Pix {
		img.Pix[i] = byte(r.Intn(256))
	}
	var page, archive bytes.Buffer
	if err := jpeg.Encode(&page, img, &jpeg.Options{Quality: 60}); err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(&archive)
	add := func(name string, data []byte) {
		w, err := zw.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Store})
		if err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write(data)
	}
	if epub {
		add("mimetype", []byte("application/epub+zip"))
		add("META-INF/container.xml", []byte(`<?xml version="1.0"?><container version="1.0" xmlns="urn:oasis:names:tc:opendocument:xmlns:container"><rootfiles><rootfile full-path="content.opf" media-type="application/oebps-package+xml"/></rootfiles></container>`))
		spine := ""
		for range pages {
			spine += `<itemref idref="c"/>`
		}
		add("content.opf", []byte(`<?xml version="1.0"?><package version="3.0" xmlns="http://www.idpf.org/2007/opf"><metadata/><manifest><item id="c" href="c.xhtml" media-type="application/xhtml+xml"/></manifest><spine>`+spine+`</spine></package>`))
	}
	for i := range pages {
		add(fmt.Sprintf("%03d.jpg", i+1), page.Bytes())
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return archive.Bytes()
}

func (f *missingFixture) wantBook(when, path string, item uuid.UUID, pages int64) {
	f.t.Helper()
	row := f.row(path)
	if row.VideoCodec != nil || row.ResolutionW != nil || row.FrameRate.Valid || row.Container != nil {
		f.t.Errorf("%s: the book has streams: %v, %v, %v, %v", when, row.Container, row.VideoCodec, row.ResolutionW, row.FrameRate)
	}
	if item != uuid.Nil && row.MediaItemID != item {
		f.t.Errorf("%s: the file is on another entry", when)
	}
	var count *int64
	f.one(&count, `SELECT duration_ms FROM media_items WHERE id = $1 AND deleted_at IS NULL`, row.MediaItemID)
	if count == nil || *count != pages {
		f.t.Errorf("%s: the page count is %v, want %d", when, count, pages)
	}
	var entries int
	f.one(&entries, `SELECT count(*) FROM media_items WHERE library_id = $1 AND deleted_at IS NULL`, f.lib.ID)
	if entries != 1 {
		f.t.Errorf("%s: the library has %d entries, want one", when, entries)
	}
}

func TestIntegration_Comic_WithUncompressedPages(t *testing.T) {
	for _, library := range []string{"book", "manga"} {
		for _, name := range []string{"Book.cbz", "Book.epub"} {
			for _, pages := range []int{1, 2, 24} {
				t.Run(fmt.Sprintf("%s with %d pages in a %s library", name, pages, library), func(t *testing.T) {
					f := newMissingFixture(t, library)
					path := filepath.Join(f.root, name)
					writeOld(t, path, uncompressed(t, pages, filepath.Ext(name) == ".epub"))

					// An older scan has made the entry, but couldn't store the file.
					var item uuid.UUID
					f.one(&item, `INSERT INTO media_items (library_id, type, title, sort_title, duration_ms) VALUES ($1, 'book', 'Book', 'Book', $2) RETURNING id`, f.lib.ID, pages)
					f.scan()
					f.wantBook("after the scan", path, item, int64(pages))

					// Or it has stored what ffprobe said.
					f.exec(`UPDATE media_files SET container = 'mjpeg', video_codec = 'mjpeg', resolution_w = 400, resolution_h = 600, frame_rate = 25`)
					f.exec(`UPDATE media_items SET poster_path = 'x.jpg'`)
					before := f.row(path)
					f.scan()
					row := f.row(path)
					if row.VideoCodec != nil || row.Container != nil || row.ResolutionH != nil {
						t.Errorf("the streams are still there: %v, %v", row.Container, row.VideoCodec)
					}
					if row.ID != before.ID || row.FileSize != before.FileSize || row.FileHash == nil || *row.FileHash != *before.FileHash {
						t.Errorf("the row is another one: %+v", row)
					}
					if codecs, err := f.q.GetVideoCodecBreakdown(context.Background()); err != nil || len(codecs) > 0 {
						t.Errorf("the statistics have %v (%v), want no video", codecs, err)
					}
					f.scan()
					if again := f.row(path); !again.ScannedAt.Time.Equal(row.ScannedAt.Time) {
						t.Error("the next scan did it again")
					}
				})
			}
		}
	}
}

func TestIntegration_Comic_PageCount(t *testing.T) {
	f := newMissingFixture(t, "book")
	path, full := filepath.Join(f.root, "Comic.cbz"), comic(t, 9)
	writeNow(t, path, full[:len(full)/2])
	f.scan()
	item := f.row(path).MediaItemID
	f.wantBook("half copied", path, item, 0)
	writeOld(t, path, full)
	f.scan()
	f.wantBook("when the copy is done", path, item, 9)
	writeOld(t, path, comic(t, 12))
	f.scan()
	f.wantBook("replaced by a longer one", path, item, 12)
	writeOld(t, path, comic(t, 5))
	f.scanFolder(path)
	f.wantBook("replaced by a shorter one", path, item, 5)
}

// A comic that an older scanner has called "01" belongs to "Batman 01", which is there
// already. Its own entry has no file then.
func TestIntegration_Comic_NoEntryWithoutAFile(t *testing.T) {
	f := newMissingFixture(t, "book")
	first, second := f.put("Batman/01.cbz"), f.put("smaller/Batman/01.cbz")
	f.scan()
	var old uuid.UUID
	f.one(&old, `INSERT INTO media_items (library_id, type, title, sort_title) VALUES ($1, 'book', '01', '01') RETURNING id`, f.lib.ID)
	f.exec(`UPDATE media_files SET media_item_id = $1 WHERE id = $2`, old, f.row(first).ID)
	f.sc = f.newScanner(nil, oneByOne{})
	f.scan()
	if f.row(first).MediaItemID != f.row(second).MediaItemID {
		t.Errorf("the library has %q", f.entries())
	}
	f.wantListed("after the scan", f.lib.ID, "Batman 01 [01.cbz, 01.cbz]")
}

// A video from a phone can have its frames at uneven times. ffprobe gives the clock that
// they are counted in for the frame rate then, which can't be stored. An older scan has
// left the entry without its file.
func TestIntegration_Comic_VideosWithUnevenFramesToo(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg isn't installed")
	}
	made := filepath.Join(t.TempDir(), "x.mp4")
	if out, err := exec.Command("ffmpeg", "-v", "error", "-f", "lavfi", "-i", "testsrc=s=64x64:r=30:d=3",
		"-vf", "settb=1/90000,setpts='floor(N*3003+1171*random(1))'", "-fps_mode", "vfr", "-enc_time_base", "1/90000",
		"-video_track_timescale", "90000", "-c:v", "libx264", "-preset", "ultrafast", "-bf", "0", made).CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg: %v: %s", err, out)
	}
	video, err := os.ReadFile(made)
	if err != nil {
		t.Fatal(err)
	}
	for _, library := range []string{"movie", "home_video"} {
		t.Run(library, func(t *testing.T) {
			f := newMissingFixture(t, library)
			path := filepath.Join(f.root, "Our Trip.mp4")
			writeOld(t, path, video)
			var left uuid.UUID
			if library == "home_video" {
				f.one(&left, `INSERT INTO media_items (library_id, type, title, sort_title, originally_available_at, created_at) VALUES ($1, 'home_video', 'Our Trip', 'Our Trip', $2, NOW() - INTERVAL '1 day') RETURNING id`,
					f.lib.ID, time.Now().Add(-time.Hour))
			}
			f.scan()
			row := f.row(path)
			fps, err := row.FrameRate.Float64Value()
			if err != nil || fps.Float64 < 29 || fps.Float64 > 31 {
				t.Errorf("%v frames a second (%v), want about 30", fps.Float64, err)
			}
			if left != uuid.Nil && row.MediaItemID != left {
				t.Error("the entry that had no file still has none")
			}
			f.wantListed("after the scan", f.lib.ID, "Our Trip [Our Trip.mp4]")
		})
	}
}

// A song whose tags have a value that can't be is still a song.
func TestIntegration_Comic_SongsWithOddTagsToo(t *testing.T) {
	f := newMissingFixture(t, "music")
	for i, tag := range []string{"REPLAYGAIN_TRACK_PEAK=32767", "REPLAYGAIN_TRACK_GAIN=99999 dB", "REPLAYGAIN_TRACK_GAIN=nan dB", "REPLAYGAIN_ALBUM_GAIN=-inf dB"} {
		f.put(fmt.Sprintf("Artist/Album/%d.flac", i+1), "ARTIST=Artist", "ALBUM=Album", fmt.Sprintf("TITLE=Song %d", i+1), fmt.Sprintf("TRACKNUMBER=%d", i+1), tag)
	}
	f.scan()
	var songs, odd int
	f.one(&songs, `SELECT count(*) FROM media_files`)
	f.one(&odd, `SELECT count(*) FROM media_files WHERE replaygain_track_gain IS NOT NULL OR replaygain_track_peak IS NOT NULL OR replaygain_album_gain IS NOT NULL`)
	if songs != 4 || odd != 0 {
		t.Errorf("%d songs, %d with such a value; want 4 and none", songs, odd)
	}
}
