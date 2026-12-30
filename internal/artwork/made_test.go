package artwork

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/jpeg"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func jpegOf(t *testing.T, img image.Image, quality int) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := jpeg.Encode(&b, img, &jpeg.Options{Quality: quality}); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func painted(size int) image.Image {
	img := image.NewRGBA(image.Rect(0, 0, size, size))
	for i := range size * size {
		img.Set(i%size, i/size, color.RGBA{uint8(i), uint8(i / 3), uint8(i / 7), 255})
	}
	return img
}

func TestMadeFrom(t *testing.T) {
	id, hash := uuid.New(), PictureHash([]byte("a picture"))
	jfif := []byte("\xFF\xD8\xFF\xE0\x00\x10JFIF\x00\x01\x02\x00\x00\x01\x00\x01\x00\x00")
	marked := Made{Of: id, Picture: hash}.Mark(jpegOf(t, painted(40), 90))
	comment := func(text string) []byte { return withComment(jpegOf(t, painted(8), 75), text) }
	for _, tc := range []struct {
		name  string
		file  []byte
		want  Made
		isOne bool
	}{
		{"with a mark", marked, Made{Of: id, Picture: hash}, true},
		{"with a mark, from beside the music", Made{Of: id, Beside: true, Picture: hash}.Mark(jpegOf(t, painted(40), 90)), Made{Of: id, Beside: true, Picture: hash}, true},
		{"of an older version", jpegOf(t, painted(40), 90), Made{}, true},
		{"of an older version, gray", jpegOf(t, image.NewGray(image.Rect(0, 0, 9, 9)), 90), Made{}, true},
		{"of another program", jfif, Made{}, false},
		{"of another program, by the same encoder", jpegOf(t, painted(40), 75), Made{}, false},
		{"with another comment", comment("made with love"), Made{}, false},
		{"with half a mark", comment("OnScreen cover " + id.String()), Made{}, false},
		{"with a mark for nothing", comment("OnScreen cover nobody inside " + hash), Made{}, false},
		{"cut off in the mark", marked[:60], Made{}, false},
		{"a comment that says it is shorter", []byte("\xFF\xD8\xFF\xFE\x00\x01OnScreen cover"), Made{}, false},
		{"text", []byte("a picture"), Made{}, false},
		{"empty", nil, Made{}, false},
	} {
		got, isOne := MadeFrom(tc.file[:min(len(tc.file), MadeHead)])
		if got != tc.want || isOne != tc.isOne {
			t.Errorf("%s: got %+v, %v, want %+v, %v", tc.name, got, isOne, tc.want, tc.isOne)
		}
	}
}

func TestMade_Mark(t *testing.T) {
	plain := jpegOf(t, painted(40), 90)
	first, second := Made{Of: uuid.New(), Picture: PictureHash([]byte("a"))}, Made{Of: uuid.New(), Beside: true, Picture: PictureHash([]byte("b"))}
	once := first.Mark(plain)
	twice := second.Mark(once)
	if got, _ := MadeFrom(twice); got != second || len(twice) != len(once) || !bytes.HasSuffix(twice, plain[2:]) {
		t.Errorf("marked again, it says %+v and has %d bytes, want %+v and %d", got, len(twice), second, len(once))
	}
	want, _ := jpeg.Decode(bytes.NewReader(plain))
	if got, err := jpeg.Decode(bytes.NewReader(twice)); err != nil || !slices.Equal(got.(*image.YCbCr).Y, want.(*image.YCbCr).Y) {
		t.Errorf("the picture is another one: %v", err)
	}
	if got := first.Mark([]byte("GIF89a")); string(got) != "GIF89a" {
		t.Errorf("a file that isn't a JPEG was changed: %q", got)
	}
}

// Somebody can choose a cover of this server for another album, or a picture that this server has
// made smaller. It is theirs then, and no scan replaces it.
func TestDownload_IsNotMade(t *testing.T) {
	other := Made{Of: uuid.New(), Picture: PictureHash([]byte("a"))}.Mark(jpegOf(t, painted(40), 90))
	resized, err := decodeResizeEncodeJPEG(bytes.NewReader(other), 20, 20, jpegQuality)
	if err != nil {
		t.Fatal(err)
	}
	for name, picture := range map[string][]byte{"a cover": other, "a smaller one": resized, "one of another program": jpegOf(t, painted(40), 75)} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(picture) }))
		m := New(t.TempDir()).WithHTTPClient(srv.Client())
		path, err := m.ReplacePoster(context.Background(), uuid.New(), srv.URL, t.TempDir())
		srv.Close()
		if err != nil {
			t.Fatal(err)
		}
		stored, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if got, made := MadeFrom(stored); made {
			t.Errorf("%s passes for one that was made: %+v", name, got)
		}
		if _, err := jpeg.Decode(bytes.NewReader(stored)); err != nil {
			t.Errorf("%s can't be read: %v", name, err)
		}
		if strings.HasPrefix(name, "one") && !bytes.Equal(stored, picture) {
			t.Errorf("%s was changed", name)
		}
	}
}
