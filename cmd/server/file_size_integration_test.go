//go:build integration

// The stored size of a library file (media_files.file_size) against a real
// Postgres, through the production media adapter, media service, scanner and
// stream route. Up to v3.2.1 only the first scan of a file wrote it:
//
//   - a file replaced under its path takes the new size at the next scan; the
//     one after that confirms the content, and later ones skip the file as
//     unchanged;
//   - a file, new or replaced, that a scan catches half-way through a copy is
//     read again when the copy is done;
//   - a row an older release left with the wrong size is put right by the next
//     scan, without the file being probed again;
//   - a library file that is a symbolic link plays again after either;
//   - a replaced track keeps the loudness measured for it.
//
// Run with: go test -tags "dev integration" ./cmd/server/ -run Integration_FileSize
package main

import (
	"archive/zip"
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/onscreen/onscreen/internal/api/middleware"
	v1 "github.com/onscreen/onscreen/internal/api/v1"
	"github.com/onscreen/onscreen/internal/auth"
	"github.com/onscreen/onscreen/internal/db/gen"
	"github.com/onscreen/onscreen/internal/domain/media"
	"github.com/onscreen/onscreen/internal/loudness"
	"github.com/onscreen/onscreen/internal/scanner"
	"github.com/onscreen/onscreen/internal/scheduler"
	"github.com/onscreen/onscreen/internal/testdb"
)

type sizeFixture struct {
	t      *testing.T
	pool   *pgxpool.Pool
	q      *gen.Queries
	lib    gen.Library
	root   string
	sc     *scanner.Scanner
	stream http.Handler
}

func newSizeFixture(t *testing.T, libraryType string) *sizeFixture {
	t.Helper()
	pool := testdb.New(t)
	q := gen.New(pool)
	root := t.TempDir()
	lib, err := q.CreateLibrary(context.Background(), gen.CreateLibraryParams{
		Name: "Sizes-" + uuid.NewString()[:6], Type: libraryType, ScanPaths: []string{root},
		Agent: "tmdb", Language: "en", ScanInterval: time.Hour, MetadataRefreshInterval: 24 * time.Hour,
	})
	if err != nil {
		t.Fatalf("create library: %v", err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	a := &mediaAdapter{q: q}
	svc := media.NewService(a, a, logger)
	r := chi.NewRouter()
	r.Get("/media/stream/{id}", v1.NewItemHandler(svc, nil, nil, nil, nil, nil, nil, nil, logger).StreamFile)
	return &sizeFixture{t: t, pool: pool, q: q, lib: lib, root: root,
		sc: scanner.New(svc, nil, trackTestConc{}, logger), stream: r}
}

func (f *sizeFixture) scan() {
	f.t.Helper()
	if _, err := f.sc.ScanLibrary(context.Background(), f.lib.ID, f.lib.Type, []string{f.root}); err != nil {
		f.t.Fatalf("scan: %v", err)
	}
}

func (f *sizeFixture) row(path string) gen.MediaFile {
	f.t.Helper()
	row, err := f.q.GetMediaFileByPath(context.Background(), path)
	if err != nil {
		f.t.Fatalf("row of %s: %v", path, err)
	}
	return row
}

func (f *sizeFixture) exec(sql string, args ...any) {
	f.t.Helper()
	if _, err := f.pool.Exec(context.Background(), sql, args...); err != nil {
		f.t.Fatal(err)
	}
}

// play requests the file at path from the stream route and returns the status
// and how many bytes were served.
func (f *sizeFixture) play(path string) (status int, served int64) {
	f.t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/media/stream/"+f.row(path).ID.String(), nil)
	req = req.WithContext(middleware.WithClaims(req.Context(), &auth.Claims{UserID: uuid.New(), IsAdmin: true}))
	rec := httptest.NewRecorder()
	f.stream.ServeHTTP(rec, req)
	return rec.Code, int64(rec.Body.Len())
}

// writeOld writes data to path as a copy that kept its original's date: older
// than any scan, so an unchanged file is one the mtime + size skip passes over.
func writeOld(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-time.Hour)
	if err := os.Chtimes(path, past, past); err != nil {
		t.Fatal(err)
	}
}

// writeNow writes data to path as something that is still writing it leaves it:
// dated now.
func writeNow(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func fileSize(t *testing.T, path string) int64 {
	t.Helper()
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return fi.Size()
}

// The file is replaced by one of another size, or was first scanned while it
// was still being copied in: to the scan it is the same thing. home_video has
// no hash fast path, so there a wrong size meant a full probe on every scan.
func TestIntegration_FileSize_ReplacedFile(t *testing.T) {
	for _, libraryType := range []string{"movie", "home_video"} {
		t.Run(libraryType, func(t *testing.T) {
			f := newSizeFixture(t, libraryType)
			path := filepath.Join(f.root, "X (2024)", "X (2024).mkv")
			writeOld(t, path, bytes.Repeat([]byte("a"), 1000))
			f.scan()
			before := f.row(path)
			if before.FileSize != 1000 || before.FileHash == nil {
				t.Fatalf("first scan: size %d, hash %v", before.FileSize, before.FileHash)
			}

			writeOld(t, path, bytes.Repeat([]byte("b"), 5000))
			f.scan()
			after := f.row(path)
			if after.ID != before.ID {
				t.Fatalf("the replaced file got a new row")
			}
			if after.FileSize != 5000 {
				t.Errorf("size after the rescan = %d, want 5000", after.FileSize)
			}
			if after.FileHash == nil || *after.FileHash == *before.FileHash {
				t.Errorf("hash after the rescan = %v, want the new file's", after.FileHash)
			}
			libs, err := f.q.GetLibraryAnalytics(context.Background())
			if err != nil || len(libs) != 1 || libs[0].TotalSizeBytes != 5000 {
				t.Errorf("library size in the analytics = %+v (err %v), want 5000 bytes", libs, err)
			}

			f.scan()
			confirmed := f.row(path)
			f.scan()
			if again := f.row(path); !again.ScannedAt.Time.Equal(confirmed.ScannedAt.Time) {
				t.Errorf("the unchanged file is still read by every scan (scanned_at moved)")
			}
		})
	}
}

// A copy can reserve the full size before it writes the content, and set the
// original's date when it is done (Windows Explorer does, on a share). A scan
// half-way through it then stores a hash and streams that were never the
// file's, and the finished file has the size and an older date than that scan:
// it must not be skipped as unchanged. Two scans find the copy at the same
// point, as when it stalls.
func TestIntegration_FileSize_HalfCopiedFileIsReadAgain(t *testing.T) {
	for _, tc := range []struct {
		name, libraryType, file string
		replaces                bool
	}{
		{"new film", "movie", "X (2024)/X (2024).mkv", false},
		{"film replacing another", "movie", "X (2024)/X (2024).mkv", true},
		{"new home video", "home_video", "Trip.mkv", false},
		{"new track", "music", "Artist/Album/01 - Song.flac", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSizeFixture(t, tc.libraryType)
			path := filepath.Join(f.root, filepath.FromSlash(tc.file))
			if tc.replaces {
				writeOld(t, path, bytes.Repeat([]byte("a"), 1000))
				f.scan()
			}
			full := bytes.Repeat([]byte("b"), 5000)
			want, err := scanner.HashReader(context.Background(), bytes.NewReader(full), 5000)
			if err != nil {
				t.Fatal(err)
			}

			writeNow(t, path, append(bytes.Repeat([]byte("b"), 2500), make([]byte, 2500)...))
			f.scan()
			f.scan()
			if half := f.row(path); half.FileSize != 5000 || half.FileHash == nil || *half.FileHash == want {
				t.Fatalf("half-way: size %d, hash %v; want the full size and the half's hash", half.FileSize, half.FileHash)
			}
			writeOld(t, path, full)
			f.scan()
			if row := f.row(path); row.FileHash == nil || *row.FileHash != want {
				t.Error("the finished copy was taken for the half-written one")
			}
		})
	}
}

// Reading a file twice is for the ones that may have been caught in a copy.
// One with an older date is skipped from the second scan on, or a large music
// library would be probed twice; and the second read of a fresh one compares
// its content and doesn't probe it again.
func TestIntegration_FileSize_SecondReadOnlyForFreshFiles(t *testing.T) {
	for _, tc := range []struct{ libraryType, file string }{
		{"movie", "X (2024)/X (2024).mkv"},
		{"home_video", "Trip.mkv"},
		{"music", "Artist/Album/01 - Song.flac"},
	} {
		t.Run(tc.libraryType, func(t *testing.T) {
			f := newSizeFixture(t, tc.libraryType)
			path := filepath.Join(f.root, filepath.FromSlash(tc.file))
			read := func() time.Time { f.t.Helper(); f.scan(); return f.row(path).ScannedAt.Time }

			writeOld(t, path, bytes.Repeat([]byte("a"), 5000))
			first := read()
			if again := read(); !again.Equal(first) || first.Unix() == 0 {
				t.Errorf("a new file with an old date was read by the second scan too (%v, then %v)", first, again)
			}

			writeNow(t, path, bytes.Repeat([]byte("b"), 5000))
			read()
			// What a probe of a real file would have stored: this one has nothing
			// to probe, so another probe would show by clearing it.
			f.exec(`UPDATE media_files SET audio_codec = 'flac', duration_ms = 1000 WHERE file_path = $1`, path)
			for i := 0; i < 2; i++ {
				if at := read(); at.Unix() != 0 {
					t.Errorf("a scan vouches for a file written moments ago")
				}
			}
			past := time.Now().Add(-time.Hour)
			if err := os.Chtimes(path, past, past); err != nil {
				t.Fatal(err)
			}
			settled := read()
			if again := read(); !again.Equal(settled) || settled.Unix() == 0 {
				t.Errorf("the file is still read by every scan (%v, then %v)", settled, again)
			}
			if row := f.row(path); row.AudioCodec == nil {
				t.Error("the unchanged file was probed again")
			}
		})
	}
}

// staleSize makes path's row what a release up to 3.2.1 left behind for a
// replaced film: the current file's own hash and streams, the old file's size.
// The streams are made up, since the test's file isn't a real film.
func (f *sizeFixture) staleSize(path string, size int64) {
	f.exec(`
		UPDATE media_files
		SET file_size = $2, video_codec = 'h264', duration_ms = 5400000,
		    integrity_status = 'ok', integrity_checked_at = NOW()
		WHERE file_path = $1`, path, size)
}

func TestIntegration_FileSize_WrongRowIsCorrected(t *testing.T) {
	f := newSizeFixture(t, "movie")
	path := filepath.Join(f.root, "X (2024)", "X (2024).mkv")
	writeOld(t, path, bytes.Repeat([]byte("b"), 5000))
	f.scan()
	f.staleSize(path, 1000)

	f.scan()
	row := f.row(path)
	if row.FileSize != 5000 {
		t.Errorf("size after the next scan = %d, want 5000", row.FileSize)
	}
	// A new probe would have found no video in these bytes, and reset the verdict.
	if row.VideoCodec == nil || *row.VideoCodec != "h264" || row.IntegrityStatus != "ok" {
		t.Errorf("the file was probed again: codec %v, integrity %q", row.VideoCodec, row.IntegrityStatus)
	}
	f.scan()
	if again := f.row(path); !again.ScannedAt.Time.Equal(row.ScannedAt.Time) {
		t.Errorf("the scan after that read the unchanged file again (scanned_at moved)")
	}
}

// comic returns a CBZ of n pages: media the scan can read without ffprobe.
func comic(t *testing.T, n int) []byte {
	t.Helper()
	var buf bytes.Buffer
	z := zip.NewWriter(&buf)
	for i := 1; i <= n; i++ {
		w, err := z.Create(fmt.Sprintf("%03d.jpg", i))
		if err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write([]byte("page"))
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// film writes seconds of real video to path.
func film(t *testing.T, path string, seconds int) {
	t.Helper()
	for _, tool := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not on PATH", tool)
		}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("ffmpeg", "-hide_banner", "-loglevel", "error", "-y",
		"-f", "lavfi", "-i", fmt.Sprintf("testsrc=size=64x64:rate=5:duration=%d", seconds),
		"-c:v", "mpeg4", path).CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg: %v %s", err, out)
	}
	past := time.Now().Add(-time.Hour)
	if err := os.Chtimes(path, past, past); err != nil {
		t.Fatal(err)
	}
}

// Since v3.2.0 the stream route serves a library file reached through a link
// only when it has the size and hash the scan recorded, so with a size that
// was never updated a replaced one was refused for good.
func TestIntegration_FileSize_LinkPlaysAgainAfterRescan(t *testing.T) {
	// link puts a library file at name that leads out of the library, as in a
	// debrid or rclone one, and returns its path and the file it leads to.
	link := func(t *testing.T, f *sizeFixture, name string) (path, target string) {
		t.Helper()
		target = filepath.Join(t.TempDir(), "mount", filepath.Base(name))
		path = filepath.Join(f.root, filepath.FromSlash(name))
		for _, dir := range []string{filepath.Dir(target), filepath.Dir(path)} {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Symlink(target, path); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		return path, target
	}
	wantPlays := func(t *testing.T, f *sizeFixture, path, target, when string) {
		t.Helper()
		want := fileSize(t, target)
		if status, n := f.play(path); status != http.StatusOK || n != want {
			t.Errorf("%s: status %d, %d bytes; want 200 and the file's %d", when, status, n, want)
		}
	}
	wantRefused := func(t *testing.T, f *sizeFixture, path, when string) {
		t.Helper()
		if status, _ := f.play(path); status != http.StatusNotFound {
			t.Errorf("%s: status %d, want 404", when, status)
		}
	}

	t.Run("replaced film", func(t *testing.T) {
		f := newSizeFixture(t, "movie")
		path, target := link(t, f, "X (2024)/X (2024).mkv")
		film(t, target, 1)
		f.scan()
		wantPlays(t, f, path, target, "first film")
		film(t, target, 5)
		wantRefused(t, f, path, "replaced, not scanned yet")
		f.scan()
		wantPlays(t, f, path, target, "replaced and rescanned")
	})
	t.Run("replaced comic", func(t *testing.T) {
		f := newSizeFixture(t, "book")
		path, target := link(t, f, "X 01.cbz")
		writeOld(t, target, comic(t, 2))
		f.scan()
		wantPlays(t, f, path, target, "first file")
		writeOld(t, target, comic(t, 30))
		wantRefused(t, f, path, "replaced, not scanned yet")
		f.scan()
		wantPlays(t, f, path, target, "replaced and rescanned")
	})
	t.Run("row left wrong by an older release", func(t *testing.T) {
		f := newSizeFixture(t, "movie")
		path, target := link(t, f, "X (2024)/X (2024).mkv")
		writeOld(t, target, bytes.Repeat([]byte("b"), 5000))
		f.scan()
		f.staleSize(path, 1000)
		wantRefused(t, f, path, "wrong size, not scanned yet")
		f.scan()
		wantPlays(t, f, path, target, "rescanned")
	})
}

// The scan drops a measured ReplayGain when the file's size isn't the row's:
// the measurement is of other audio. With a size that was never updated it did
// so on every scan, and the loudness task, whose record had the row's own
// (old) size, took the track for measured and left it without values.
func TestIntegration_FileSize_ReplacedTrackKeepsMeasuredLoudness(t *testing.T) {
	f := newSizeFixture(t, "music")
	ctx := context.Background()
	path := filepath.Join(f.root, "Artist", "Album", "01 - Song.flac")
	tags := []string{"ARTIST=Artist", "ALBUM=Album", "TITLE=Song", "TRACKNUMBER=1"}
	gain := func() float64 {
		t.Helper()
		row := f.row(path)
		if row.ReplaygainSource == nil || *row.ReplaygainSource != media.ReplayGainAnalyzed {
			return 0
		}
		v, _ := row.ReplaygainTrackGain.Float64Value()
		return v.Float64
	}
	measure := func(lufs float64) {
		t.Helper()
		h := scheduler.NewLoudnessAnalysisHandler(loudnessStore{q: f.q}, func(context.Context, string) (loudness.Measurement, error) {
			peak := 0.5
			return loudness.Measurement{IntegratedLUFS: &lufs, TruePeak: &peak}, nil
		}, slog.New(slog.NewTextHandler(io.Discard, nil)))
		if _, err := h.Run(ctx, nil); err != nil {
			t.Fatal(err)
		}
	}

	writeVorbisFLAC(t, path, tags...)
	f.scan()
	measure(-14)
	if g := gain(); g != -4 {
		t.Fatalf("first file's gain = %v, want -4", g)
	}

	writeVorbisFLAC(t, path, append(tags, "COMMENT=another, louder release")...)
	f.scan()
	if g := gain(); g != 0 {
		t.Fatalf("the replaced track kept the old file's gain %v", g)
	}
	measure(-10)
	if g := gain(); g != -8 {
		t.Fatalf("new file's gain = %v, want -8", g)
	}
	f.scan()
	if g := gain(); g != -8 {
		t.Errorf("a scan of the unchanged track dropped its gain (now %v, want -8)", g)
	}

	// A track an older release left that way gets its values back: with its
	// size put right it no longer passes for measured.
	f.exec(`
		UPDATE media_files
		SET file_size = 1, replaygain_track_gain = NULL, replaygain_track_peak = NULL,
		    replaygain_album_gain = NULL, replaygain_album_peak = NULL, replaygain_source = NULL
		WHERE file_path = $1`, path)
	f.exec(`UPDATE media_file_loudness SET file_size = 1`)
	measure(-10)
	if g := gain(); g != 0 {
		t.Fatalf("the track was measured before its size was put right (gain %v)", g)
	}
	f.scan()
	measure(-10)
	if g := gain(); g != -8 {
		t.Errorf("gain after its size was put right = %v, want -8", g)
	}
}
