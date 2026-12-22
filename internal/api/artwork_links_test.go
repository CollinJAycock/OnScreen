package api

import (
	"bytes"
	"image"
	"image/jpeg"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/onscreen/onscreen/internal/mediastore"
)

// artworkLinkFixture builds a library root holding a real poster, a link to
// a secret file outside the library named like artwork, and a link to a real
// image outside the library. It returns the root and the secret's content.
func artworkLinkFixture(t *testing.T) (root, outside, secret string) {
	t.Helper()
	root = t.TempDir()
	outside = t.TempDir()
	secret = "SECRET_KEY=0123456789abcdef0123456789abcdef"
	if err := os.WriteFile(filepath.Join(outside, ".env"), []byte(secret), 0o600); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 32, 32)), nil); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "shared.jpg"), buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "Movies", "X")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "poster.jpg"), buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, ".env"), filepath.Join(dir, "fanart.jpg")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if err := os.Symlink(filepath.Join(outside, "shared.jpg"), filepath.Join(dir, "banner.jpg")); err != nil {
		t.Fatal(err)
	}
	return root, outside, secret
}

// B2: /artwork/* checked only the extension. A link planted under a library
// root (Movies/X/fanart.jpg → /opt/onscreen/.env) went through Local.Stat /
// Open, which follow links to any regular file, and with no w/h the original
// was served verbatim. A link that leaves the library's roots is now served
// only decoded and re-encoded, so a non-image is a 404.
func TestRouter_ArtworkLinkOutsideRootsIsReencodedOnly(t *testing.T) {
	t.Cleanup(func() { mediastore.SetLinkRoots(nil) })
	mediastore.SetLinkRoots(nil)
	root, outside, secret := artworkLinkFixture(t)
	router, _, tok := newTestRouter(t, root)

	for _, path := range []string{
		"/artwork/Movies/X/fanart.jpg",
		"/artwork/Movies/X/fanart.jpg?w=200",
	} {
		rec := artworkGet(t, router, tok, path)
		if strings.Contains(rec.Body.String(), "SECRET_KEY") || rec.Code != http.StatusNotFound {
			t.Errorf("%s: status %d body %q, want a 404 without the secret", path, rec.Code, rec.Body.String())
		}
	}

	// A real image behind a link outside the roots is still served, as a
	// re-encoded JPEG rather than the original bytes.
	rec := artworkGet(t, router, tok, "/artwork/Movies/X/banner.jpg")
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "image/jpeg" || rec.Body.Len() == 0 {
		t.Errorf("linked image: status %d type %q len %d, want a 200 JPEG", rec.Code, rec.Header().Get("Content-Type"), rec.Body.Len())
	}

	// The library's own poster is served as is.
	rec = artworkGet(t, router, tok, "/artwork/Movies/X/poster.jpg")
	if rec.Code != http.StatusOK || rec.Body.Len() == 0 {
		t.Errorf("regular poster: status %d len %d", rec.Code, rec.Body.Len())
	}

	// LIBRARY_LINK_ROOTS opts a directory in: its files are served as they are.
	mediastore.SetLinkRoots([]string{outside})
	rec = artworkGet(t, router, tok, "/artwork/Movies/X/fanart.jpg")
	if rec.Code != http.StatusOK || rec.Body.String() != secret {
		t.Errorf("allowlisted link: status %d body %q, want the file as is", rec.Code, rec.Body.String())
	}
}

// Local.Stat answers for a directory again (the refresh-art sweep's folder
// probe needs it), so the route stats through mediastore.StatFile: a
// directory named like artwork, or a link to one, is still a 404 rather than
// an empty 200 from a Serve that refused it.
func TestRouter_ArtworkDirectoryIsNotServed(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "Movies", "X")
	if err := os.MkdirAll(filepath.Join(dir, "poster.jpg"), 0o755); err != nil {
		t.Fatal(err)
	}
	router, _, tok := newTestRouter(t, root)
	paths := []string{"/artwork/Movies/X/poster.jpg", "/artwork/Movies/X/poster.jpg?w=200"}
	if err := os.Symlink(t.TempDir(), filepath.Join(dir, "fanart.jpg")); err == nil {
		paths = append(paths, "/artwork/Movies/X/fanart.jpg", "/artwork/Movies/X/fanart.jpg?w=200")
	} else {
		t.Logf("symlinks unavailable, link case skipped: %v", err)
	}
	for _, path := range paths {
		if rec := artworkGet(t, router, tok, path); rec.Code != http.StatusNotFound {
			t.Errorf("%s: status %d (%d body bytes), want 404", path, rec.Code, rec.Body.Len())
		}
	}
}
