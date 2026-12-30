package artwork

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/gif"
	"image/jpeg"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
)

// A picture that somebody has chosen for an item says so, whatever kind it is, and whatever it said
// before. What can't be read as one isn't stored.
func TestChoosePoster(t *testing.T) {
	encoded := func(encode func(b *bytes.Buffer, img image.Image) error) []byte {
		var b bytes.Buffer
		if err := encode(&b, painted(40)); err != nil {
			t.Fatal(err)
		}
		return b.Bytes()
	}
	plain := jpegOf(t, painted(40), 75)
	for _, tc := range []struct {
		name  string
		file  []byte
		width int // 0 if it can't be read
	}{
		{"a JPEG", plain, 40},
		{"a cover that a scan has made", Made{Of: uuid.New(), Picture: PictureHash(nil)}.Mark(jpegOf(t, painted(40), 90)), 40},
		{"a cover of an older version", jpegOf(t, painted(40), 90), 40},
		{"a picture that was chosen before", withComment(plain, chosenText), 40},
		{"a PNG", encoded(func(b *bytes.Buffer, img image.Image) error { return png.Encode(b, img) }), 40},
		{"a GIF", encoded(func(b *bytes.Buffer, img image.Image) error { return gif.Encode(b, img, nil) }), 40},
		{"a WebP", webpPixel(t), 1},
		{"a web page", []byte("<!doctype html><title>Blue Moves</title>"), 0},
		{"half a JPEG", plain[:len(plain)/2], 0},
		{"nothing", nil, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, id, dir := New(t.TempDir()), uuid.New(), t.TempDir()
			path, err := m.ChoosePoster(context.Background(), id, tc.file, dir)
			if tc.width == 0 {
				if files, _ := os.ReadDir(dir); !errors.Is(err, ErrNotAPicture) || len(files) != 0 {
					t.Errorf("%v, and %d files were written", err, len(files))
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if want := filepath.Join(dir, id.String()+"-poster.jpg"); filepath.FromSlash(path) != want {
				t.Errorf("it is in %s, want %s", path, want)
			}
			stored, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if img, err := jpeg.Decode(bytes.NewReader(stored)); err != nil || img.Bounds().Dx() != tc.width {
				t.Errorf("it can't be read: %v", err)
			}
			if !m.IsChosen(context.Background(), path) {
				t.Error("it doesn't say that it was chosen")
			}
			if made, isMade := MadeFrom(stored); isMade {
				t.Errorf("it passes for one that a scan has made: %+v", made)
			}
			if tc.file[0] == 0xFF && !bytes.HasSuffix(stored, tc.file[2:]) {
				t.Error("the JPEG was encoded again")
			}
		})
	}
}

// What is looked up isn't chosen, also if it comes from a server on which it was.
func TestIsChosen_Not(t *testing.T) {
	m, dir := New(t.TempDir()), t.TempDir()
	chosen := withComment(jpegOf(t, painted(40), 75), chosenText)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(chosen) }))
	defer srv.Close()
	looked, err := m.WithHTTPClient(srv.Client()).ReplacePoster(context.Background(), uuid.New(), srv.URL, dir)
	if err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string][]byte{"made.jpg": Made{Of: uuid.New()}.Mark(jpegOf(t, painted(40), 90)), "short.jpg": chosen[:12], "empty.jpg": nil} {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, path := range []string{looked, filepath.Join(dir, "made.jpg"), filepath.Join(dir, "short.jpg"), filepath.Join(dir, "empty.jpg"), filepath.Join(dir, "gone.jpg")} {
		if m.IsChosen(context.Background(), path) {
			t.Errorf("%s passes for a chosen one", filepath.Base(path))
		}
	}
}
