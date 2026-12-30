package scanner

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"image"
	"image/jpeg"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/domain/media"
)

// writeComic writes a comic with this many pages, which are JPEGs and not compressed
// any further, as most programs make them.
func writeComic(t *testing.T, path string, pages int) {
	t.Helper()
	img, r := image.NewRGBA(image.Rect(0, 0, 400, 600)), rand.New(rand.NewSource(1))
	for i := range img.Pix {
		img.Pix[i] = byte(r.Intn(256))
	}
	var page, comic bytes.Buffer
	if err := jpeg.Encode(&page, img, &jpeg.Options{Quality: 60}); err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(&comic)
	for i := range pages {
		w, err := zw.CreateHeader(&zip.FileHeader{Name: string(rune('a'+i)) + ".jpg", Method: zip.Store})
		if err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write(page.Bytes())
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, comic.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
}

// ffprobe takes the pages of such a comic for a video, often with 1,200,000 frames a
// second. That can't be stored, and the comic had no file then. So it isn't asked.
func TestProcessFile_BooksHaveNoStreams(t *testing.T) {
	for _, name := range []string{"Comic.cbz", "Comic.CBR", "Book.epub"} {
		for _, library := range []string{"book", "manga", "movie"} {
			t.Run(name+" in a "+library+" library", func(t *testing.T) {
				root, svc := t.TempDir(), newMockMediaService()
				path := filepath.Join(root, name)
				writeComic(t, path, 1)
				s := newTestScanner(svc)
				s.probeFile = func(context.Context, string) (*ProbeResult, error) {
					t.Error("ffprobe was asked")
					return &ProbeResult{}, nil
				}
				if _, _, _, err := s.processFile(context.Background(), uuid.New(), library, path, []string{root}); err != nil {
					t.Fatal(err)
				}
				if f := svc.fileCalls[0]; f.Container != nil || f.VideoCodec != nil || f.ResolutionW != nil || f.FrameRate != nil {
					t.Errorf("it has streams: %+v", f)
				}
			})
		}
	}
	t.Run("a playlist is still refused", func(t *testing.T) {
		dir, path := writePlaylistAs(t, "Comic.cbz")
		svc := &missingRecorder{mockMediaService: newMockMediaService()}
		old := &media.File{ID: uuid.New(), MediaItemID: uuid.New(), FilePath: path, Status: "active", ScannedAt: time.Now()}
		svc.fileByPath[path] = old
		if _, _, _, err := New(svc, nil, nil, newTestScanner(svc.mockMediaService).logger).processFile(context.Background(), uuid.New(), "book", path, []string{dir}); !errors.Is(err, ErrUnsafeContainer) {
			t.Errorf("got %v, want ErrUnsafeContainer", err)
		}
		if len(svc.missing) != 1 || len(svc.fileCalls) > 0 {
			t.Errorf("marked %v missing, stored %d files", svc.missing, len(svc.fileCalls))
		}
	})
}

// What an older scan has stored of a book's pages goes with the next scan, and nothing
// else is asked or read for it.
func TestProcessFile_KnownBookLosesItsStreams(t *testing.T) {
	codec, width := "mjpeg", 400
	for _, tc := range []struct {
		name, library, file string
		stored              media.File
		cleared             bool
	}{
		{"comic read as a video", "book", "Comic.cbz", media.File{VideoCodec: &codec, ResolutionW: &width}, true},
		{"book with the size of a page only", "manga", "Book.epub", media.File{ResolutionW: &width}, true},
		{"comic without streams", "book", "Comic.cbz", media.File{}, false},
		{"film", "movie", "Film (2020).mkv", media.File{VideoCodec: &codec, ResolutionW: &width}, false},
	} {
		for _, full := range []bool{true, false} {
			t.Run(tc.name+map[bool]string{true: ", full scan", false: ", folder scan"}[full], func(t *testing.T) {
				root, library, svc := t.TempDir(), uuid.New(), newMockMediaService()
				path := filepath.Join(root, tc.file)
				writeComic(t, path, 2)
				past := time.Now().Add(-time.Hour)
				if err := os.Chtimes(path, past, past); err != nil {
					t.Fatal(err)
				}
				info, err := os.Stat(path)
				if err != nil {
					t.Fatal(err)
				}
				item := svc.itemWith(fileTypeForLibrary(tc.library), "x", path)
				poster := "poster.jpg"
				item.LibraryID, item.PosterPath = library, &poster
				hash, file := "unchanged", tc.stored
				file.ID, file.MediaItemID, file.FilePath, file.FileSize, file.FileHash, file.Status, file.ScannedAt = uuid.New(), item.ID, path, info.Size(), &hash, "active", time.Now()
				svc.fileByPath[path] = &file

				s := New(svc, nil, serialConc{}, newTestScanner(svc).logger)
				if full {
					_, err = s.ScanLibrary(context.Background(), library, tc.library, []string{root})
				} else {
					_, err = s.ScanDirectory(context.Background(), library, tc.library, root, []string{root})
				}
				if err != nil {
					t.Fatal(err)
				}
				if len(svc.fileCalls) > 0 {
					t.Error("the file was read again")
				}
				if !tc.cleared {
					if len(svc.clearedStreams) > 0 {
						t.Error("the file lost its streams")
					}
					return
				}
				if len(svc.clearedStreams) != 1 {
					t.Fatalf("cleared %d files, want this one", len(svc.clearedStreams))
				}
				if got := svc.clearedStreams[0]; got.ID != file.ID || got.FileSize != file.FileSize || got.FileHash == nil || *got.FileHash != hash {
					t.Errorf("cleared %+v, want the row with its size and hash", got)
				}
			})
		}
	}
}

// The readers go as far as the page count says.
func TestProcessBook_PageCount(t *testing.T) {
	n := func(i int64) *int64 { return &i }
	for _, tc := range []struct {
		name   string
		stored *int64
		pages  int // of the file now; 0: it can't be read
		others []string
		want   *int64
	}{
		{"replaced by a longer one", n(3), 5, nil, n(5)},
		{"half copied when it was first read", n(0), 5, nil, n(5)},
		{"half copied now", n(3), 0, nil, n(0)},
		{"never counted", nil, 5, nil, n(5)},
		{"the same", n(5), 5, nil, n(5)},
		{"with another file", n(3), 5, []string{"/other.cbz"}, n(3)},
		{"with another file, and never counted", n(0), 5, []string{"/other.cbz"}, n(5)},
		{"with another file, and it can't be read", n(3), 0, []string{"/other.cbz"}, n(3)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, svc := t.TempDir(), newMockMediaService()
			path := filepath.Join(root, "Comic.cbz")
			if writeComic(t, path, tc.pages); tc.pages == 0 {
				touchFile(t, path)
			}
			item := svc.itemWith("book", "Comic", append([]string{path}, tc.others...)...)
			item.DurationMS = tc.stored
			got, err := newTestScanner(svc).processBook(context.Background(), item.LibraryID, path, []string{root}, &item.ID)
			if err != nil || got.ID != item.ID {
				t.Fatalf("got %+v, %v", got, err)
			}
			if stored := svc.items[item.ID].DurationMS; stored == nil || *stored != *tc.want {
				t.Errorf("the page count is %v, want %d", stored, *tc.want)
			}
		})
	}
}

// A book without a page count gets it once its file can be read, and with it the cover.
func TestHealPageCount(t *testing.T) {
	n := func(i int64) *int64 { return &i }
	for _, tc := range []struct {
		name     string
		stored   *int64
		pages    int
		itemType string
		file     string
		want     *int64
	}{
		{"half copied when it was read", n(0), 4, "book", "Comic.cbz", n(4)},
		{"never counted", nil, 4, "book", "Comic.cbz", n(4)},
		{"counted", n(3), 4, "book", "Comic.cbz", n(3)}, // unchanged: the count is right
		{"it can't be read", n(0), 0, "book", "Comic.cbz", n(0)},
		{"a comic in another library", nil, 4, "movie", "Comic.cbz", nil},
		{"something else in a book library", nil, 4, "book", "Song.mp3", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, svc := t.TempDir(), newMockMediaService()
			path := filepath.Join(root, tc.file)
			if writeComic(t, path, tc.pages); tc.pages == 0 {
				touchFile(t, path)
			}
			item, file := svc.itemWith(tc.itemType, "Comic", path), &media.File{ID: uuid.New()}
			item.DurationMS = tc.stored
			s := newTestScanner(svc)
			for range 2 {
				s.healPageCount(context.Background(), item, file, path, []string{root})
			}
			got := svc.items[item.ID].DurationMS
			if (got == nil) != (tc.want == nil) || got != nil && *got != *tc.want {
				t.Errorf("the page count is %v, want %v", got, tc.want)
			}
			healed := tc.want != nil && (tc.stored == nil || *tc.stored != *tc.want)
			if (item.PosterPath != nil) != healed {
				t.Errorf("the cover is %v, want one: %v", item.PosterPath, healed)
			}
			if tc.pages == 0 { // it is looked into again only after a restart
				writeComic(t, path, 4)
				s.healPageCount(context.Background(), item, file, path, []string{root})
				if *item.DurationMS != 0 {
					t.Error("a file that can't be read is opened by every scan")
				}
			}
		})
	}
}

// ffprobe itself, with a comic and with a video whose frames come at uneven times.
func TestProbeFile_FrameRate(t *testing.T) {
	for _, tool := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s isn't installed", tool)
		}
	}
	dir := t.TempDir()
	uneven := filepath.Join(dir, "uneven.mp4")
	if out, err := exec.Command("ffmpeg", "-v", "error", "-f", "lavfi", "-i", "testsrc=s=64x64:r=30:d=3",
		"-vf", "settb=1/90000,setpts='floor(N*3003+1171*random(1))'", "-fps_mode", "vfr", "-enc_time_base", "1/90000",
		"-video_track_timescale", "90000", "-c:v", "libx264", "-preset", "ultrafast", "-bf", "0", uneven).CombinedOutput(); err != nil {
		t.Skipf("ffmpeg can't make the video: %v: %s", err, out)
	}
	comic := filepath.Join(dir, "comic.cbz")
	writeComic(t, comic, 1)
	for _, path := range []string{uneven, comic} {
		probe, err := ProbeFile(context.Background(), path)
		if err != nil {
			t.Fatal(err)
		}
		if probe.FrameRate != nil && *probe.FrameRate > maxFrameRate {
			t.Errorf("%s has %v frames a second", filepath.Base(path), *probe.FrameRate)
		}
		if path == uneven && (probe.FrameRate == nil || *probe.FrameRate < 29 || *probe.FrameRate > 31) {
			t.Errorf("the video has %v frames a second, want about 30", probe.FrameRate)
		}
	}
}
