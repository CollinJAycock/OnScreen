package nfo

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// An NFO sits in a library folder and can be anything: encoding/xml buffers a
// whole character-data token, so a huge <plot> was read into memory on every
// scan. Decoding now stops at maxNFOBytes.
func TestParse_StopsAtTheSizeCap(t *testing.T) {
	old := maxNFOBytes
	maxNFOBytes = 1 << 10
	t.Cleanup(func() { maxNFOBytes = old })

	huge := io.MultiReader(
		strings.NewReader("<movie><title>Big</title><plot>"),
		strings.NewReader(strings.Repeat("a", 4<<10)),
		strings.NewReader("</plot></movie>"),
	)
	if _, err := ParseMovie(huge); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("movie past the cap: err = %v, want ErrTooLarge", err)
	}
	if _, err := ParseShow(strings.NewReader("<tvshow><plot>" + strings.Repeat("b", 4<<10) + "</plot></tvshow>")); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("show past the cap: err = %v, want ErrTooLarge", err)
	}
	if _, err := ParseEpisode(strings.NewReader("<episodedetails><plot>" + strings.Repeat("c", 4<<10))); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("episode past the cap: err = %v, want ErrTooLarge", err)
	}

	// Under the cap, and a file whose root closes within it (trailing junk
	// past the cap is never read), still parse.
	m, err := ParseMovie(strings.NewReader("<movie><title>Small</title></movie>" + strings.Repeat(" ", 4<<10)))
	if err != nil || m.Title != "Small" {
		t.Fatalf("small movie: %+v, %v", m, err)
	}
	// A malformed file under the cap keeps its own error.
	if _, err := ParseMovie(strings.NewReader("<movie><title>x")); err == nil || errors.Is(err, ErrTooLarge) {
		t.Fatalf("truncated small file: err = %v, want a syntax error", err)
	}
}

// WriteFile compares against the file already there without reading all of
// it, and still tells "unchanged", "ours but different" and "not ours" apart.
func TestWriteFile_BoundedReadOfExisting(t *testing.T) {
	dir := t.TempDir()
	ours, _ := MarshalMovie(&Movie{Title: "One"})
	p := filepath.Join(dir, "movie.nfo")

	// Ours, but our content followed by a lot more: not equal, replaced.
	longer := append(append([]byte{}, ours...), bytes.Repeat([]byte(" "), 1<<20)...)
	if err := os.WriteFile(p, longer, 0o644); err != nil {
		t.Fatal(err)
	}
	if w, err := WriteFile(p, ours); err != nil || !w {
		t.Fatalf("ours with a longer body: written=%v err=%v", w, err)
	}
	if w, err := WriteFile(p, ours); err != nil || w {
		t.Fatalf("unchanged: written=%v err=%v", w, err)
	}

	// A big file that isn't ours is left alone.
	theirs := filepath.Join(dir, "other.nfo")
	if err := os.WriteFile(theirs, bytes.Repeat([]byte("x"), 1<<20), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := WriteFile(theirs, ours); !errors.Is(err, ErrNotOurs) {
		t.Fatalf("someone else's big file: err = %v, want ErrNotOurs", err)
	}
	// An empty file that isn't ours is left alone too.
	empty := filepath.Join(dir, "empty.nfo")
	if err := os.WriteFile(empty, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := WriteFile(empty, ours); !errors.Is(err, ErrNotOurs) {
		t.Fatalf("empty foreign file: err = %v, want ErrNotOurs", err)
	}
}
