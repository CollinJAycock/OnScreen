package scanner

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestIsTitleArt(t *testing.T) {
	for name, want := range map[string]bool{
		"poster.jpg": true, "Poster.JPG": true, "fanart.png": true, "Film (2020)-poster.jpeg": true, "clearlogo.png": true, "logo.png": true, "banner.jpg": true, "disc.png": true, "cdart.png": true,
		"season01-poster.jpg": true, // Kodi has that. It costs nothing if no item shows it.
		"poster.txt":          false, "poster": false, "posters.jpg": false, "Film.jpg": false, "S01E01-thumb.jpg": false, "poster.tbn": false,
		uuid.NewString() + "-poster.jpg": false, uuid.NewString() + "-fanart.jpg": false,
	} {
		if got := isTitleArt(name); got != want {
			t.Errorf("%s: got %v, want %v", name, got, want)
		}
	}
}

func TestSeenArt_Replaced(t *testing.T) {
	now := time.Now()
	ago := func(d time.Duration) time.Time { return now.Add(-d) }
	seen := &seenArt{seen: map[uint64]seenPicture{1: {sum: 7, at: ago(time.Hour).UnixNano()}}}
	for _, tc := range []struct {
		name      string
		path, sum uint64
		written   time.Time
		since     time.Time // the zero time if it is the same one
	}{
		{"as it was", 1, 7, ago(time.Minute), time.Time{}},
		{"another one", 1, 8, ago(time.Minute), ago(time.Minute)},
		{"another one with an old date", 1, 8, ago(1000 * time.Hour), now},
		{"another one, and the clocks differ", 1, 8, now.Add(5 * time.Minute), now.Add(5 * time.Minute)},
		{"a new one", 2, 7, ago(time.Minute), ago(time.Minute)},
		{"a new one of last week", 2, 7, ago(7 * 24 * time.Hour), ago(7 * 24 * time.Hour)},
		{"a new one that is older than any client keeps", 2, 7, ago(9 * 24 * time.Hour), time.Time{}},
		{"a new one, and the clocks differ", 2, 7, now.Add(5 * time.Minute), now.Add(5 * time.Minute)},
		{"a new one with a date to come", 2, 7, now.Add(48 * time.Hour), time.Time{}},
	} {
		since, replaced := seen.replaced(tc.path, tc.sum, tc.written, now)
		if replaced == tc.since.IsZero() || replaced && !since.Equal(tc.since) {
			t.Errorf("%s: got %v, %v, want %v", tc.name, since, replaced, tc.since)
		}
	}
}

// A picture is another one if its size or its date is, and its path is the one that items have.
func TestArtWalk(t *testing.T) {
	svc, root, library := newMockMediaService(), t.TempDir(), uuid.New()
	s, path, old := newTestScanner(svc), filepath.Join(root, "Alpha (2020)", "poster.jpg"), time.Now().Add(-1000*time.Hour)
	for _, step := range []struct {
		name    string
		size    int64
		written time.Time
		want    bool
	}{
		{"at first", 1, old, false}, {"the same", 1, old, false}, {"another size", 2, old, true}, {"another one, with other slashes", 3, old, true}, {"another date", 2, old.Add(time.Second), true}, {"the same again", 2, old.Add(time.Second), false},
	} {
		svc.replacedPictures = nil
		walk, path := s.walkArt(library, "movie"), path
		if step.name == "another one, with other slashes" {
			path = filepath.ToSlash(filepath.Dir(path)) + "//poster.jpg"
		}
		walk.see(path, step.size, step.written, []string{root})
		s.showReplacedArt(context.Background(), library, &scanState{titleArt: walk})
		if got := len(svc.replacedPictures) == 1 && svc.replacedPictures[0].Path == "Alpha (2020)/poster.jpg"; got != step.want {
			t.Errorf("%s: got %+v, want it replaced: %v", step.name, svc.replacedPictures, step.want)
		}
	}
}

// artOnDisk is a library of films and shows with pictures beside them.
type artOnDisk struct {
	*mockMediaService
	t    *testing.T
	id   uuid.UUID
	root string
	kind string
	s    *Scanner
}

func newArtOnDisk(t *testing.T, kind string, files ...string) *artOnDisk {
	d := &artOnDisk{mockMediaService: newMockMediaService(), t: t, id: uuid.New(), root: t.TempDir(), kind: kind}
	d.restart()
	for _, name := range files {
		d.write(name, "x", 30*24*time.Hour)
	}
	return d
}

func (d *artOnDisk) restart() {
	d.s = New(d.mockMediaService, nil, serialConc{}, slog.New(slog.DiscardHandler))
	d.s.probeFile = func(context.Context, string) (*ProbeResult, error) { return &ProbeResult{}, nil }
}

func (d *artOnDisk) path(name string) string { return filepath.Join(d.root, filepath.FromSlash(name)) }

// write puts a file there that is as old as that.
func (d *artOnDisk) write(name, content string, age time.Duration) {
	d.t.Helper()
	if err := os.MkdirAll(filepath.Dir(d.path(name)), 0o755); err != nil {
		d.t.Fatal(err)
	}
	if err := os.WriteFile(d.path(name), []byte(content), 0o644); err != nil {
		d.t.Fatal(err)
	}
	at := time.Now().Add(-age)
	if err := os.Chtimes(d.path(name), at, at); err != nil {
		d.t.Fatal(err)
	}
}

// want scans the library, or one folder of it, and checks which pictures have been replaced. A name with a "!" at
// the end counts for all items that show it, whenever these were changed.
func (d *artOnDisk) want(when, folder string, want ...string) {
	d.t.Helper()
	d.replacedPictures = nil
	started := time.Now()
	var err error
	if folder == "" {
		_, err = d.s.ScanLibrary(context.Background(), d.id, d.kind, []string{d.root})
	} else {
		_, err = d.s.ScanDirectory(context.Background(), d.id, d.kind, d.path(folder), []string{d.root})
	}
	if err != nil {
		d.t.Fatal(err)
	}
	var got []string
	for _, picture := range d.replacedPictures {
		name := picture.Path
		if !picture.Written.Before(started.Add(-time.Second)) {
			name += "!"
		}
		got = append(got, name)
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		d.t.Errorf("%s, these count as replaced: %q, want %q", when, got, want)
	}
}

func TestScan_ReplacedPictures(t *testing.T) {
	for _, tc := range []struct{ kind, file, picture, other string }{
		{"movie", "Alpha (2020)/Alpha (2020).mkv", "Alpha (2020)/poster.jpg", "Alpha (2020)/fanart.jpg"},
		{"movie", "Films/Alpha (2020).mkv", "Films/Alpha (2020)-poster.jpg", "Films/Alpha (2020)-fanart.jpg"},
		{"show", "Alpha/Season 01/Alpha - S01E01.mkv", "Alpha/Season 01/poster.jpg", "Alpha/fanart.jpg"},
		{"podcast", "Alpha/2024-05-01 One.mp3", "Alpha/poster.jpg", "Alpha/banner.jpg"},
		{"music", "Alpha/Album/01 One.flac", "Alpha/clearlogo.png", "Alpha/banner.jpg"}, // of an artist
	} {
		t.Run(tc.kind+", "+tc.picture, func(t *testing.T) {
			const day = 24 * time.Hour
			d := newArtOnDisk(t, tc.kind, tc.file, tc.picture, tc.other, filepath.ToSlash(filepath.Dir(tc.picture))+"/"+uuid.NewString()+"-poster.jpg")
			d.want("at first", "")
			d.want("scanned again", "")
			d.write(tc.picture, "another one", time.Hour/2)
			d.want("with another picture", "", tc.picture+"!") // it is older than the last scan
			d.want("scanned again", "")
			d.write(tc.picture, "one of last year", 400*day)
			d.write(tc.other, "and this one", 400*day)
			d.want("with others that have old dates", "", tc.picture+"!", tc.other+"!")
			d.write(tc.picture, "from a folder scan", time.Hour)
			d.want("in a scan of the folder", filepath.ToSlash(filepath.Dir(tc.file)), map[bool][]string{true: {tc.picture + "!"}}[filepath.Dir(tc.picture) == filepath.Dir(tc.file)]...)
			d.want("in a full scan after that", "", map[bool][]string{false: {tc.picture + "!"}}[filepath.Dir(tc.picture) == filepath.Dir(tc.file)]...)

			// What was there isn't known any more. One that was written since then counts, if it is newer than its item.
			d.restart()
			d.want("after a restart", "", tc.picture)
			d.want("scanned again", "")
			d.write(tc.picture, "old", 400*day)
			d.restart()
			d.want("after a restart, with one that has an old date", "")

			// If the items can't be changed, the next scan has to do it.
			d.write(tc.picture, "another one again", 300*day)
			d.replacedErr = errors.New("connection lost")
			d.want("while the database is away", "", tc.picture+"!")
			d.replacedErr = nil
			d.want("when it is back", "", tc.picture+"!")
			d.want("and after that", "")
		})
	}
}

// A library of photos has no pictures but its items. And a link counts as the picture that it leads to.
func TestScan_ReplacedPictures_PhotosAndLinks(t *testing.T) {
	d := newArtOnDisk(t, "photo", "2024/poster.jpg")
	d.want("at first", "")
	d.write("2024/poster.jpg", "another one", 300*24*time.Hour)
	d.want("with another photo", "")

	d = newArtOnDisk(t, "movie", "Alpha (2020)/Alpha (2020).mkv", "Alpha (2020)/fanart.jpg")
	elsewhere := filepath.Join(t.TempDir(), "mine.jpg")
	for _, content := range []string{"one", "two, which is longer"} {
		if err := os.WriteFile(elsewhere, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		old := time.Now().Add(-1000 * time.Hour)
		if err := os.Chtimes(elsewhere, old, old); err != nil {
			t.Fatal(err)
		}
		if content == "one" {
			if err := os.Symlink(elsewhere, d.path("Alpha (2020)/poster.jpg")); err != nil {
				t.Skip("no links here:", err)
			}
			d.want("with a link", "")
		}
	}
	d.want("when the picture that it leads to is another one", "", "Alpha (2020)/poster.jpg!")
	if err := os.Remove(elsewhere); err != nil {
		t.Fatal(err)
	}
	d.want("when it leads to nothing", "")
}

// In object storage, the list of the files says it.
func TestScan_ReplacedPictures_Remote(t *testing.T) {
	l := newCoverLibrary(t).moveAway()
	l.kind = "movie"
	l.write(l.path("Alpha (2020)/Alpha (2020).mkv"), []byte("x"))
	l.write(l.path("Alpha (2020)/poster.jpg"), []byte("one"))
	l.date(l.path("Alpha (2020)/poster.jpg"), time.Now().Add(-1000*time.Hour))
	l.scan("")
	l.write(l.path("Alpha (2020)/poster.jpg"), []byte("another one"))
	l.scan("")
	var got []string
	for _, picture := range l.replacedPictures {
		got = append(got, picture.Path)
	}
	if want := "Alpha (2020)/poster.jpg"; strings.Join(got, ", ") != want {
		t.Errorf("these count as replaced: %q, want %q", got, want)
	}
}
