package scanner

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/onscreen/onscreen/internal/domain/media"
	"github.com/onscreen/onscreen/internal/mediastore"
)

// sidecarLink makes link a symbolic link to target, skipping the test where
// the OS refuses links.
func sidecarLink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
}

func writeSidecar(t *testing.T, path, body string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// B2: readLRCSidecar followed Track.lrc to any file under 1 MiB (the
// server's .env) and stored it as the track's lyrics, which the lyrics API
// returns to every viewer of the library. A sidecar is read through a link
// only when the link stays inside the library's roots or LIBRARY_LINK_ROOTS.
func TestReadLRCSidecar_LinkOutsideLibraryIsSkipped(t *testing.T) {
	t.Cleanup(func() { mediastore.SetLinkRoots(nil) })
	mediastore.SetLinkRoots(nil)
	root := t.TempDir()
	outside := t.TempDir()
	secret := writeSidecar(t, filepath.Join(outside, ".env"), "SECRET_KEY=0123456789abcdef")
	audio := writeSidecar(t, filepath.Join(root, "Artist", "Album", "01 - Song.flac"), "flac")
	sidecarLink(t, secret, filepath.Join(root, "Artist", "Album", "01 - Song.lrc"))

	if got := readLRCSidecar(audio, []string{root}); got != "" {
		t.Errorf("lyrics read through a link to %s: %q", secret, got)
	}
	if got := readLRCSidecar(audio, nil); got != "" {
		t.Errorf("no roots known: lyrics read through a link: %q", got)
	}

	// A link that stays inside the library is fine.
	shared := writeSidecar(t, filepath.Join(root, "Shared", "song.lrc"), "[00:01.00]la")
	audio2 := writeSidecar(t, filepath.Join(root, "Artist", "Album", "02 - Other.flac"), "flac")
	sidecarLink(t, shared, filepath.Join(root, "Artist", "Album", "02 - Other.lrc"))
	if got := readLRCSidecar(audio2, []string{root}); got != "[00:01.00]la" {
		t.Errorf("link inside the library: %q, want the lyrics", got)
	}

	// LIBRARY_LINK_ROOTS opts a directory in.
	mediastore.SetLinkRoots([]string{outside})
	if got := readLRCSidecar(audio, []string{root}); got == "" {
		t.Error("link into a LIBRARY_LINK_ROOTS directory was skipped")
	}
}

// Folder art read through a link was copied into the album's poster, which
// the artwork route then serves as a library file. A candidate linked
// outside the library is skipped like an unreadable one.
func TestFindArtOnDisk_LinkOutsideLibraryIsSkipped(t *testing.T) {
	t.Cleanup(func() { mediastore.SetLinkRoots(nil) })
	mediastore.SetLinkRoots(nil)
	root := t.TempDir()
	secret := writeSidecar(t, filepath.Join(t.TempDir(), "tls.key"), "-----BEGIN PRIVATE KEY-----")
	dir := filepath.Join(root, "Artist", "Album")
	sidecarLink(t, secret, filepath.Join(dir, "cover.jpg")) // the top candidate
	writeSidecar(t, filepath.Join(dir, "folder.jpg"), "folder-bytes")

	got, ok := findArtOnDisk(dir, albumArtFilenames, []string{root})
	if !ok || string(got) != "folder-bytes" {
		t.Errorf("findArtOnDisk = (%q, %v), want the regular folder.jpg, not the linked secret", got, ok)
	}
}

// A movie.nfo linked outside the library had its fields imported as the
// title's metadata.
func TestReadMovieNFO_LinkOutsideLibraryIsSkipped(t *testing.T) {
	t.Cleanup(func() { mediastore.SetLinkRoots(nil) })
	mediastore.SetLinkRoots(nil)
	root := t.TempDir()
	outside := t.TempDir()
	target := writeSidecar(t, filepath.Join(outside, "other.nfo"), "<movie><title>Leaked</title></movie>")
	movie := writeSidecar(t, filepath.Join(root, "Movies", "X (2024)", "X (2024).mkv"), "mkv")
	sidecarLink(t, target, filepath.Join(root, "Movies", "X (2024)", "movie.nfo"))

	e := &Enricher{
		logger:    slog.New(slog.NewTextHandler(io.Discard, nil)),
		scanPaths: func() []string { return []string{root, outside + "-not-a-root"} },
	}
	if m := e.readMovieNFO(context.Background(), &media.File{FilePath: movie}); m != nil {
		t.Errorf("NFO read through a link outside the library: %+v", m)
	}

	mediastore.SetLinkRoots([]string{outside})
	if m := e.readMovieNFO(context.Background(), &media.File{FilePath: movie}); m == nil || m.Title != "Leaked" {
		t.Errorf("NFO in a LIBRARY_LINK_ROOTS directory: %+v, want it read", m)
	}
}
