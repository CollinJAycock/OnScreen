package artwork

import (
	"bytes"
	"context"
	"encoding/base64"
	"image/jpeg"
	"os"
	"path/filepath"
	"testing"
)

// webpPixel is a WebP with one pixel.
func webpPixel(t *testing.T) []byte {
	t.Helper()
	data, err := base64.StdEncoding.DecodeString("UklGRiIAAABXRUJQVlA4IBYAAAAwAQCdASoBAAEADsD+JaQAA3AAAAAA")
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// The cover of a comic is its first page, and that is often a WebP. It is stored as it is by older
// versions, under the name of a JPEG.
func TestResize_WebP(t *testing.T) {
	path := filepath.Join(t.TempDir(), "poster.jpg")
	if err := os.WriteFile(path, webpPixel(t), 0o644); err != nil {
		t.Fatal(err)
	}
	var small bytes.Buffer
	if err := New(t.TempDir()).Resize(context.Background(), &small, path, 300, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := jpeg.Decode(&small); err != nil {
		t.Error(err)
	}
}
