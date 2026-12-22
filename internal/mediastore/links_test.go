package mediastore

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// writeAt writes body to path, creating its directory.
func writeAt(t *testing.T, path, body string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// B2: a link planted in a library folder can point at any file the server
// can read. Artwork and sidecars are read through a link only when it
// resolves inside the library's roots or a LIBRARY_LINK_ROOTS directory.
func TestWithinRoots(t *testing.T) {
	t.Cleanup(func() { SetLinkRoots(nil) })
	root := t.TempDir()
	outside := t.TempDir()
	secret := writeAt(t, filepath.Join(outside, ".env"), "SECRET_KEY=x")
	inRoot := writeAt(t, filepath.Join(root, "Shared", "poster.jpg"), "img")
	plain := writeAt(t, filepath.Join(root, "Movies", "X", "poster.jpg"), "img")

	toSecret := filepath.Join(root, "Movies", "X", "fanart.jpg")
	symlinkOrSkip(t, secret, toSecret)
	toInRoot := filepath.Join(root, "Movies", "X", "banner.jpg")
	symlinkOrSkip(t, inRoot, toInRoot)
	dangling := filepath.Join(root, "Movies", "X", "logo.png")
	symlinkOrSkip(t, filepath.Join(outside, "gone.png"), dangling)

	// A root that is itself a link (/media → /mnt/media).
	linkedRoot := filepath.Join(t.TempDir(), "media")
	symlinkOrSkip(t, root, linkedRoot)

	SetLinkRoots(nil)
	for _, c := range []struct {
		name  string
		path  string
		roots []string
		want  bool
	}{
		{"regular file", plain, []string{root}, true},
		{"regular file, no roots known", plain, nil, true},
		{"link inside the root", toInRoot, []string{root}, true},
		{"link to a secret outside", toSecret, []string{root}, false},
		{"link to a secret, no roots known", toSecret, nil, false},
		{"dangling link", dangling, []string{root}, false},
		{"file under a linked root", filepath.Join(linkedRoot, "Movies", "X", "poster.jpg"), []string{linkedRoot}, true},
		{"link inside a linked root", filepath.Join(linkedRoot, "Movies", "X", "banner.jpg"), []string{linkedRoot}, true},
		{"link to a secret, under a linked root", filepath.Join(linkedRoot, "Movies", "X", "fanart.jpg"), []string{linkedRoot}, false},
		{"another library's root is not this one's", toSecret, []string{root, filepath.Join(outside, "elsewhere")}, false},
	} {
		if got := WithinRoots(c.path, c.roots); got != c.want {
			t.Errorf("%s: WithinRoots = %v, want %v", c.name, got, c.want)
		}
	}

	// The operator allowlist widens it.
	if ignored := SetLinkRoots([]string{outside, "relative/dir", " "}); len(ignored) != 1 || ignored[0] != "relative/dir" {
		t.Errorf("SetLinkRoots ignored %q, want only the relative entry", ignored)
	}
	if !WithinRoots(toSecret, []string{root}) {
		t.Error("a link into a LIBRARY_LINK_ROOTS directory was refused")
	}
}

func TestStaysInRoots(t *testing.T) {
	t.Cleanup(func() { SetLinkRoots(nil) })
	SetLinkRoots(nil)
	primary := filepath.Join(t.TempDir(), "primary") // the path the database carries
	standby := t.TempDir()                           // this site's mount
	outside := t.TempDir()
	secret := writeAt(t, filepath.Join(outside, ".env"), "SECRET_KEY=x")
	writeAt(t, filepath.Join(standby, "Movies", "X", "poster.jpg"), "img")
	symlinkOrSkip(t, secret, filepath.Join(standby, "Movies", "X", "fanart.jpg"))

	l := Local{Remap: []PathMapping{{From: primary, To: standby}}}
	roots := []string{primary}
	for _, store := range []Store{l, NewProvider(l)} {
		if !StaysInRoots(store, filepath.Join(primary, "Movies", "X", "poster.jpg"), roots) {
			t.Errorf("%T: remapped regular file refused", store)
		}
		if StaysInRoots(store, filepath.Join(primary, "Movies", "X", "fanart.jpg"), roots) {
			t.Errorf("%T: remapped link to a secret allowed", store)
		}
	}
	// Object storage has no links.
	if !StaysInRoots(offloadStore{}, "/media/Movies/X/fanart.jpg", roots) {
		t.Error("object storage: StaysInRoots = false")
	}
}

// OpenInLibrary, the one open every sidecar read goes through, applies the
// link policy and opens only regular files.
func TestOpenInLibrary(t *testing.T) {
	t.Cleanup(func() { SetLinkRoots(nil) })
	root := t.TempDir()
	outside := t.TempDir()
	secret := writeAt(t, filepath.Join(outside, ".env"), "SECRET_KEY=x")
	shared := writeAt(t, filepath.Join(root, "Shared", "movie.nfo"), "<movie/>")
	plain := writeAt(t, filepath.Join(root, "Movies", "X", "X.nfo"), "<movie/>")
	toSecret := filepath.Join(root, "Movies", "X", "movie.nfo")
	symlinkOrSkip(t, secret, toSecret)
	toShared := filepath.Join(root, "Movies", "Y", "movie.nfo")
	if err := os.MkdirAll(filepath.Dir(toShared), 0o755); err != nil {
		t.Fatal(err)
	}
	symlinkOrSkip(t, shared, toShared)

	SetLinkRoots(nil)
	for _, c := range []struct {
		name string
		path string
		want error
	}{
		{"regular file", plain, nil},
		{"link inside the library", toShared, nil},
		{"link outside the library", toSecret, ErrOutsideLibrary},
		{"directory", filepath.Join(root, "Movies"), ErrNotRegular},
		{"missing file", filepath.Join(root, "gone.nfo"), ErrNotFound},
	} {
		f, err := OpenInLibrary(c.path, []string{root})
		if f != nil {
			f.Close()
		}
		if (c.want == nil) != (err == nil) || (c.want != nil && !errors.Is(err, c.want)) {
			t.Errorf("%s: err %v, want %v", c.name, err, c.want)
		}
	}

	SetLinkRoots([]string{outside})
	f, err := OpenInLibrary(toSecret, []string{root})
	if err != nil {
		t.Fatalf("link into LIBRARY_LINK_ROOTS: %v", err)
	}
	f.Close()
}
