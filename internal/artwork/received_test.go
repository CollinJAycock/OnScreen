package artwork

import (
	"bytes"
	"image"
	"image/jpeg"
	"image/png"
	"strings"
	"testing"
)

func TestReceived(t *testing.T) {
	jpg := func(w, h int) []byte {
		var b bytes.Buffer
		if err := jpeg.Encode(&b, image.NewRGBA(image.Rect(0, 0, w, h)), nil); err != nil {
			t.Fatal(err)
		}
		return b.Bytes()
	}
	var transparent bytes.Buffer
	if err := png.Encode(&transparent, image.NewNRGBA(image.Rect(0, 0, 40, 20))); err != nil {
		t.Fatal(err)
	}

	got, err := Received(append(jpg(100, 150), "<script>"...), false, 100, 150)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(got, []byte("<script>")) {
		t.Error("what followed the picture was kept")
	}
	if cfg, format, err := image.DecodeConfig(bytes.NewReader(got)); err != nil || format != "jpeg" || cfg.Width != 100 || cfg.Height != 150 {
		t.Errorf("got %v %v %v", cfg, format, err)
	}
	got, err = Received(transparent.Bytes(), true, 800, 800)
	if err != nil {
		t.Fatal(err)
	}
	if img, err := png.Decode(bytes.NewReader(got)); err != nil {
		t.Error(err)
	} else if _, _, _, a := img.At(1, 1).RGBA(); a != 0 {
		t.Error("the transparency is gone")
	}

	whole := jpg(100, 150)
	for name, bad := range map[string][]byte{
		"too wide":       jpg(101, 150),
		"too high":       jpg(100, 151),
		"another format": transparent.Bytes(),
		"not a picture":  []byte("GIF89a, or so it says"),
		"cut off":        whole[:len(whole)/2],
		"empty":          nil,
	} {
		if _, err := Received(bad, false, 100, 150); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// A picture may hold thousands of tiny scans, each of which is a pass over all of
// it: a few kilobytes that take minutes to decode, and nothing stops a decoder.
func TestReceived_OneScanOnly(t *testing.T) {
	var b bytes.Buffer
	if err := jpeg.Encode(&b, image.NewRGBA(image.Rect(0, 0, 64, 64)), nil); err != nil {
		t.Fatal(err)
	}
	if _, err := Received(b.Bytes(), false, 100, 100); err != nil {
		t.Fatalf("an ordinary picture: %v", err)
	}
	end := bytes.LastIndex(b.Bytes(), []byte{0xFF, 0xD9})
	scan := []byte{0xFF, 0xDA, 0, 8, 1, 1, 0, 0, 63, 0, 0x7F}
	bad := append(append(bytes.Clone(b.Bytes()[:end]), scan...), 0xFF, 0xD9)
	if _, err := Received(bad, false, 100, 100); err == nil || !strings.Contains(err.Error(), "scan") {
		t.Errorf("a second scan: %v, want it refused before decoding", err)
	}
}
