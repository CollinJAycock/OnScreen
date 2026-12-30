package artwork

import (
	"bytes"
	"context"
	"image/jpeg"
	"os"
	"path/filepath"
	"regexp"
	"testing"
	"time"

	"github.com/onscreen/onscreen/internal/mediastore"
)

// heightAt40 is how high a picture comes out if it is 40 pixels wide: it tells the test's
// pictures apart.
func heightAt40(t *testing.T, m *Manager, path string) int {
	t.Helper()
	var out bytes.Buffer
	if err := m.Resize(context.Background(), &out, path, 40, 0); err != nil {
		t.Fatal(err)
	}
	picture, err := jpeg.Decode(&out)
	if err != nil {
		t.Fatal(err)
	}
	return picture.Bounds().Dy()
}

// A replaced picture is shown whatever the date of the new file is. One that was copied brings
// its own, which can be older than what the cache has of the picture before it.
func TestResize_Replaced(t *testing.T) {
	const path = "/library/Film/poster.jpg"
	day := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	for name, date := range map[string]time.Time{
		"by a newer file":            day.Add(time.Hour),
		"by an older file":           day.Add(-time.Hour),
		"by one with the same date":  day,
		"by one that is from later":  time.Now().Add(24 * time.Hour),
		"by one that has no date":    {},
		"by one from just before it": day.Add(-time.Microsecond),
	} {
		t.Run(name, func(t *testing.T) {
			store := &memArtStore{data: makeJPEG(t, 100, 50), modTime: day}
			m := New(t.TempDir()).WithMediaStore(store)
			if got := heightAt40(t, m, path); got != 20 {
				t.Fatalf("height %d of the first picture, want 20", got)
			}
			store.data, store.modTime = makeJPEG(t, 100, 100), date
			for range 2 {
				if got := heightAt40(t, m, path); got != 40 {
					t.Errorf("height %d, want 40: the new picture", got)
				}
			}
			if store.opens != 2 {
				t.Errorf("read %d times, want once for each picture", store.opens)
			}
		})
	}
}

// What a version of OnScreen has in the cache that didn't note what it was made from can be the
// picture before the current one. It is made again, in its place.
func TestResize_EntryWithoutVersion(t *testing.T) {
	const path = "/library/Film/poster.jpg"
	cache := t.TempDir()
	entry := filepath.Join(cache, cacheKeyFor(path, 40, 0)+".jpg")
	if err := os.WriteFile(entry, makeJPEG(t, 40, 20), 0o644); err != nil {
		t.Fatal(err)
	}
	store := &memArtStore{data: makeJPEG(t, 100, 100), modTime: time.Now().Add(-time.Hour)}
	m := New(cache).WithMediaStore(store)
	for range 2 {
		if got := heightAt40(t, m, path); got != 40 {
			t.Errorf("height %d, want 40: made from the picture as it is", got)
		}
	}
	if entries, err := os.ReadDir(cache); err != nil || len(entries) != 1 || store.opens != 1 {
		t.Errorf("%d entries, read %d times (%v), want one entry that is used again", len(entries), store.opens, err)
	}
}

func TestVersion(t *testing.T) {
	file := mediastore.FileInfo{Size: 1000, ModTime: time.Date(2026, 5, 1, 12, 0, 0, 5000, time.UTC)}
	other := func(change func(*mediastore.FileInfo)) mediastore.FileInfo {
		f := file
		change(&f)
		return f
	}
	version := Version("/m/a.jpg", file, 300, 0)
	if again := Version("/m/a.jpg", file, 300, 0); again != version {
		t.Errorf("%s and %s for the same picture", version, again)
	}
	if !regexp.MustCompile(`^[0-9a-f]{32}$`).MatchString(version) {
		t.Errorf("%q can't be a part of a header, or says more than it should", version)
	}
	seen := map[string]string{version: "the picture"}
	for what, v := range map[string]string{
		"another path":        Version("/m/b.jpg", file, 300, 0),
		"another width":       Version("/m/a.jpg", file, 450, 0),
		"another height":      Version("/m/a.jpg", file, 300, 450),
		"height for width":    Version("/m/a.jpg", file, 0, 300),
		"another size":        Version("/m/a.jpg", other(func(f *mediastore.FileInfo) { f.Size++ }), 300, 0),
		"a slightly newer":    Version("/m/a.jpg", other(func(f *mediastore.FileInfo) { f.ModTime = f.ModTime.Add(100) }), 300, 0),
		"an older one":        Version("/m/a.jpg", other(func(f *mediastore.FileInfo) { f.ModTime = f.ModTime.Add(-time.Hour) }), 300, 0),
		"one without a date":  Version("/m/a.jpg", other(func(f *mediastore.FileInfo) { f.ModTime = time.Time{} }), 300, 0),
		"digits in its place": Version("/m/a.jpg|1", mediastore.FileInfo{Size: 0, ModTime: file.ModTime}, 300, 0),
	} {
		if same, ok := seen[v]; ok {
			t.Errorf("%s has the version of %s", what, same)
		}
		seen[v] = what
	}
}
