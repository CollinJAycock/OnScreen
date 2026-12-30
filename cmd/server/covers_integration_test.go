//go:build integration

// Somebody puts a new picture into music files, or beside them, against a real Postgres, through
// the production adapters, media service and scanner: the album takes it over, unless its cover
// was chosen or looked up. The same goes for the picture of an artist.
//
// Run with: go test -tags "dev integration" ./cmd/server/ -run Integration_Covers
package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/onscreen/onscreen/internal/artwork"
	"github.com/onscreen/onscreen/internal/domain/media"
	"github.com/onscreen/onscreen/internal/metadata"
	"github.com/onscreen/onscreen/internal/scanner"
)

var colours = map[string]color.RGBA{"red": {R: 255, A: 255}, "green": {G: 255, A: 255}, "blue": {B: 255, A: 255}}

// plate is a picture of one colour.
func plate(t *testing.T, colour string, quality int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 40, 40))
	draw.Draw(img, img.Bounds(), image.NewUniform(colours[colour]), image.Point{}, draw.Src)
	var data bytes.Buffer
	if err := jpeg.Encode(&data, img, &jpeg.Options{Quality: quality}); err != nil {
		t.Fatal(err)
	}
	return data.Bytes()
}

// putPictured writes a song, "Blue Moves/01 Tonight", with a picture in it, or "" for none.
func (f *missingFixture) putPictured(song, colour string) string {
	f.t.Helper()
	path := f.putWith(song, "ALBUM="+strings.TrimPrefix(filepath.Base(filepath.Dir(song)), "1976 - "))
	if colour == "" {
		return path
	}
	be := func(n int) []byte { return binary.BigEndian.AppendUint32(nil, uint32(n)) }
	picture := plate(f.t, colour, 75)
	block := slices.Concat(be(3), be(len("image/jpeg")), []byte("image/jpeg"), be(0), be(40), be(40), be(24), be(0), be(len(picture)), picture)
	data, err := os.ReadFile(path)
	if err != nil {
		f.t.Fatal(err)
	}
	writeOld(f.t, path, slices.Concat(data[:4], []byte{6, byte(len(block) >> 16), byte(len(block) >> 8), byte(len(block))}, block, data[4:]))
	return path
}

// besides puts a picture into a folder: cover.jpg, or artist.jpg.
func (f *missingFixture) besides(name, colour string) string {
	f.t.Helper()
	path := filepath.Join(f.root, filepath.FromSlash(name))
	writeOld(f.t, path, plate(f.t, colour, 75))
	return path
}

// posterFile is where the picture of an album or artist lies; "" if it has none.
func (f *missingFixture) posterFile(item uuid.UUID) string {
	f.t.Helper()
	var poster string
	f.one(&poster, `SELECT COALESCE(poster_path, '') FROM media_items WHERE id = $1`, item)
	if poster == "" {
		return ""
	}
	return filepath.Join(f.root, filepath.FromSlash(poster))
}

// shown is the colour of the picture that an album or artist has, or what is in the file instead.
func (f *missingFixture) shown(item uuid.UUID) string {
	f.t.Helper()
	path := f.posterFile(item)
	if path == "" {
		return "none"
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "gone"
	}
	img, err := jpeg.Decode(bytes.NewReader(data))
	if err != nil {
		return string(data)
	}
	r, g, b, _ := img.At(4, 4).RGBA()
	return map[uint32]string{r: "red", g: "green", b: "blue"}[max(r, g, b)]
}

// choose stores a picture as an admin's choice is stored, or as a looked up one.
func (f *missingFixture) choose(item uuid.UUID) {
	f.t.Helper()
	path := f.posterFile(item)
	if path == "" {
		f.t.Fatal("there is no cover to replace")
	}
	writeOld(f.t, path, []byte("chosen"))
	f.exec(`UPDATE media_items SET updated_at = NOW() WHERE id = $1`, item)
}

func TestIntegration_Covers(t *testing.T) {
	const keep = "as it is" // for a song that isn't written
	type step func(f *missingFixture, album uuid.UUID)
	in := func(colours ...string) step { // the pictures in the three songs, or one for all
		return func(f *missingFixture, _ uuid.UUID) {
			for i, song := range []string{"01 Tonight", "02 Cage", "03 Chameleon"} {
				if colour := colours[i%len(colours)]; colour != keep {
					f.putPictured("Blue Moves/"+song, colour)
				}
			}
		}
	}
	beside := func(colour string) step {
		return func(f *missingFixture, _ uuid.UUID) { f.besides("Blue Moves/cover.jpg", colour) }
	}
	older := func(colour string) step { // an older version has made the cover
		return func(f *missingFixture, album uuid.UUID) { writeOld(f.t, f.posterFile(album), plate(f.t, colour, 90)) }
	}
	all := func(steps ...step) step {
		return func(f *missingFixture, album uuid.UUID) {
			for _, s := range steps {
				s(f, album)
			}
		}
	}
	// There are more of them in internal/scanner/covers_test.go, without a database.
	for _, tc := range []struct {
		name  string
		steps []step   // each followed by a scan; the first one adds the album
		want  []string // the cover after each
	}{
		{"in one song after the other", []step{in("red"), in("blue", keep, keep), in(keep, "blue", keep), in(keep, keep, "blue")}, []string{"red", "red", "red", "blue"}},
		{"beside the songs", []step{all(in(""), beside("red")), beside("blue"), beside("green")}, []string{"red", "blue", "green"}},
		{"in all songs, and the album has the one beside them", []step{all(in(""), beside("red")), in("blue"), beside("green")}, []string{"red", "blue", "blue"}},
		{"none in the songs now", []step{in("red"), in("")}, []string{"red", "red"}},
		{"there wasn't any", []step{in(""), beside("blue")}, []string{"none", "blue"}},
		{"one for each song", []step{in("red", "green", "blue"), in("red", "green", "blue"), in("red", keep, keep)}, []string{"red", "red", "red"}},
		{"an older version made it", []step{in("red"), older("red"), in("red"), in("blue")}, []string{"red", "red", "red", "blue"}},
		{"an older version made it, from the one beside them", []step{all(in(""), beside("red")), older("red"), beside("blue")}, []string{"red", "red", "blue"}},
	} {
		for _, folders := range []bool{false, true} {
			name := tc.name
			if folders {
				name += ", in a watched library"
			}
			t.Run(name, func(t *testing.T) {
				f := newMissingFixture(t, "music")
				f.sc = f.newScanner(nil, oneByOne{})
				var album uuid.UUID
				var changed string
				for i, step := range tc.steps {
					step(f, album)
					f.one(&changed, `SELECT COALESCE(max(updated_at)::text, '') FROM media_items WHERE id = $1`, album)
					before := "none"
					if i > 0 {
						before = f.shown(album)
					}
					if folders && i > 0 {
						f.scanFolder(filepath.Join(f.root, "Blue Moves", "any"))
					} else {
						f.scan()
					}
					if i == 0 {
						album = f.above(f.row(filepath.Join(f.root, "Blue Moves", "01 Tonight.flac")).MediaItemID)[0]
					}
					if got := f.shown(album); got != tc.want[i] {
						t.Fatalf("after step %d, the cover is %s, want %s", i+1, got, tc.want[i])
					}
					// Clients have the old picture in their caches until the album has changed.
					var now string
					f.one(&now, `SELECT updated_at::text FROM media_items WHERE id = $1`, album)
					if (now != changed) != (before != tc.want[i]) && i > 0 {
						t.Errorf("after step %d, the album was changed: %v", i+1, now != changed)
					}
				}
				f.scan()
				if got := f.shown(album); got != tc.want[len(tc.want)-1] {
					t.Errorf("one more scan makes the cover %s", got)
				}
			})
		}
	}
}

// plates is a provider of pictures, "http://pictures/green". They look as if OnScreen had made them.
type plates struct{ t *testing.T }

func (p plates) RoundTrip(r *http.Request) (*http.Response, error) {
	picture := plate(p.t, strings.TrimPrefix(r.URL.Path, "/"), 90)
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(picture)), Request: r}, nil
}

type greenArchive struct{}

func (greenArchive) FrontCoverURL(context.Context, uuid.UUID, uuid.UUID) (string, error) {
	return "http://pictures/green", nil
}

// A cover that was looked up stays, whatever the files have, and so does one that an admin has
// chosen in the app.
func TestIntegration_Covers_Loaded(t *testing.T) {
	for _, chosen := range []bool{false, true} {
		t.Run(fmt.Sprintf("chosen %v", chosen), func(t *testing.T) {
			f := newMissingFixture(t, "music")
			logger := slog.New(slog.NewTextHandler(io.Discard, nil))
			svc := media.NewService(&mediaAdapter{q: f.q}, &mediaAdapter{q: f.q}, logger)
			enricher := scanner.NewEnricher(func() metadata.Agent { return nil },
				artwork.New(t.TempDir()).WithHTTPClient(&http.Client{Transport: plates{t}}), svc, func() []string { return []string{f.root} }, logger)
			enricher.SetMusicAgentFn(func() metadata.MusicAgent { return knowsNothing{} })
			enricher.SetAlbumCoverByMBIDFn(func() scanner.AlbumCoverByMBIDAgent { return greenArchive{} })
			f.sc = scanner.New(svc, enricher, manyReaders{}, logger)

			var ids []string // to look it up by
			if chosen {
				f.besides("Blue Moves/cover.jpg", "red")
			} else {
				ids = pressing("A1", "tonight", "elton")
			}
			song := f.putWith("Blue Moves/01 Tonight", ids...)
			f.scan()
			album := f.above(f.row(song).MediaItemID)[0]
			if chosen {
				if got := f.shown(album); got != "red" {
					t.Fatalf("the cover is %s at first", got)
				}
				if err := enricher.SetItemPoster(context.Background(), album, "http://pictures/green"); err != nil {
					t.Fatal(err)
				}
			} else if _, err := enricher.LookUpMusic(context.Background()); err != nil {
				t.Fatal(err)
			}
			for i, change := range []func(){
				func() { f.besides("Blue Moves/cover.jpg", "blue") },
				func() { f.putPictured("Blue Moves/01 Tonight", "red") },
				f.forgetHashes,
			} {
				change()
				f.scan()
				if got := f.shown(album); got != "green" {
					t.Errorf("after change %d in the files, the cover is %s", i+1, got)
				}
			}
		})
	}
}

// The server was off, or is a new version. What tells is that cover.jpg is newer than the cover.
func TestIntegration_Covers_AfterARestart(t *testing.T) {
	for _, newer := range []bool{true, false} {
		f := newMissingFixture(t, "music")
		song := f.putPictured("Blue Moves/01 Tonight", "")
		f.besides("Blue Moves/cover.jpg", "red")
		f.scan()
		album := f.above(f.row(song).MediaItemID)[0]
		cover, want := f.besides("Blue Moves/cover.jpg", "blue"), "red"
		if newer {
			at := time.Now().Add(time.Minute)
			if err := os.Chtimes(cover, at, at); err != nil {
				t.Fatal(err)
			}
			want = "blue"
		}
		f.sc = f.newScanner(nil, manyReaders{})
		f.scan()
		if got := f.shown(album); got != want {
			t.Errorf("newer: %v, the cover is %s, want %s", newer, got, want)
		}
		// An admin can have everything read again.
		f.reprobe()
		if got := f.shown(album); got != "blue" {
			t.Errorf("newer: %v, read again, the cover is %s", newer, got)
		}
	}
}

// reprobe is "Re-probe technical metadata".
func (f *missingFixture) reprobe() {
	f.t.Helper()
	f.forgetHashes()
	f.scan()
}

func (f *missingFixture) forgetHashes() {
	f.t.Helper()
	if _, err := f.q.ClearActiveFileHashesForReprobe(context.Background(), pgtype.UUID{Bytes: f.lib.ID, Valid: true}); err != nil {
		f.t.Fatal(err)
	}
}

// An album has one cover, and the folder of its second disc doesn't change that.
func TestIntegration_Covers_TwoFolders(t *testing.T) {
	for _, chosen := range []bool{false, true} {
		t.Run(fmt.Sprintf("chosen %v", chosen), func(t *testing.T) {
			f := newMissingFixture(t, "music")
			f.sc = f.newScanner(nil, oneByOne{})
			put := func(first, second string) (paths []string) {
				f.besides("Blue Moves/CD1/cover.jpg", first)
				f.besides("Blue Moves/CD2/cover.jpg", second)
				for i, song := range []string{"CD1/01 Tonight", "CD1/02 Cage", "CD2/01 Chameleon", "CD2/02 Pilgrim"} {
					paths = append(paths, f.putWith("Blue Moves/"+song, "ALBUM=Blue Moves", fmt.Sprint("DISCNUMBER=", 1+i/2)))
				}
				return paths
			}
			paths := put("red", "green")
			f.scan()
			album := f.above(f.row(paths[0]).MediaItemID)[0]
			want := "red"
			if chosen { // the first folder is the one that it is stored in
				file := "Blue Moves/CD1/" + album.String() + "-poster.jpg"
				writeOld(t, filepath.Join(f.root, filepath.FromSlash(file)), []byte("chosen"))
				f.exec(`UPDATE media_items SET poster_path = $2 WHERE id = $1`, album, file)
				want = "chosen"
			}
			for _, again := range []func(){f.reprobe, func() { put("red", "green"); f.scan() }, func() { f.scanFolder(paths[3]) }, func() { put("red", "blue"); f.scanFolder(paths[3]) }} {
				again()
				if got := f.shown(album); got != want {
					t.Fatalf("the cover is %s, want %s", got, want)
				}
			}
			if !chosen {
				want = "blue"
			}
			put("blue", "blue")
			f.scan()
			if got := f.shown(album); got != want {
				t.Errorf("with a new picture in both folders, the cover is %s, want %s", got, want)
			}
		})
	}
}

// The files of an album get another folder. Its cover goes along, and nothing is left behind.
func TestIntegration_Covers_Moved(t *testing.T) {
	for _, tc := range []struct {
		name  string
		how   func(f *missingFixture, album uuid.UUID)
		left  bool // one song stays in the old folder for now
		want  string
		moved bool
	}{
		{"made from the files", func(*missingFixture, uuid.UUID) {}, false, "red", true},
		{"chosen", func(f *missingFixture, album uuid.UUID) { f.choose(album) }, false, "chosen", true},
		{"chosen, and one song is left", func(f *missingFixture, album uuid.UUID) { f.choose(album) }, true, "chosen", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newMissingFixture(t, "music")
			paths := []string{f.putPictured("Blue Moves/01 Tonight", "red"), f.putPictured("Blue Moves/02 Cage", "red"), f.putPictured("Blue Moves/03 Chameleon", "red")}
			f.scan()
			entries := f.entriesOf(paths)
			album := f.above(entries[0])[0]
			tc.how(f, album)
			old := f.posterFile(album)
			move := func(songs []string) {
				for _, path := range songs {
					f.move(path, filepath.Join(f.root, "1976 - Blue Moves", filepath.Base(path)))
				}
			}
			if tc.left {
				move(paths[1:])
			} else {
				move(paths)
			}
			f.scan()
			check := func(when string, moved bool) {
				t.Helper()
				if got := f.shown(album); got != tc.want {
					t.Errorf("%s: the cover is %s, want %s", when, got, tc.want)
				}
				if got := filepath.Base(filepath.Dir(f.posterFile(album))) == "1976 - Blue Moves"; got != moved {
					t.Errorf("%s: the cover lies in %s", when, filepath.Dir(f.posterFile(album)))
				}
				if _, err := os.Stat(old); (err != nil) != moved {
					t.Errorf("%s: the old file: %v", when, err)
				}
			}
			check("after the move", tc.moved)
			if tc.left {
				move(paths[:1])
				f.scan()
				check("after the last one", true)
			}
			for i, path := range paths {
				paths[i] = filepath.Join(f.root, "1976 - Blue Moves", filepath.Base(path))
			}
			f.wantEntriesOf("after the move", paths, entries)
		})
	}
}

// Two albums lie in one folder, with their own pictures in the songs.
func TestIntegration_Covers_OneFolder(t *testing.T) {
	f := newMissingFixture(t, "music")
	put := func(album, song, colour string) uuid.UUID {
		path := f.putPictured("Elton John/"+song, colour)
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		old := "ALBUM=Elton John"
		if len(album) != len("Elton John") || !bytes.Contains(data, []byte(old)) {
			t.Fatal("the title has to be as long as the folder's name")
		}
		writeOld(t, path, bytes.Replace(data, []byte(old), []byte("ALBUM="+album), 1))
		f.scanFolder(path)
		return f.above(f.row(path).MediaItemID)[0]
	}
	first, second := put("Blue Moves", "01 Tonight", "red"), put("Rock Moves", "02 Levon", "green")
	put("Rock Moves", "02 Levon", "blue")
	if a, b := f.shown(first), f.shown(second); first == second || a != "red" || b != "blue" {
		t.Errorf("the covers are %s and %s, want red and blue", a, b)
	}
}

func TestIntegration_Covers_Artist(t *testing.T) {
	for _, folders := range []bool{false, true} {
		t.Run(fmt.Sprintf("in a watched library %v", folders), func(t *testing.T) {
			f := newMissingFixture(t, "music")
			song := f.putPictured("Elton John/Blue Moves/01 Tonight", "green")
			picture := f.besides("Elton John/artist.jpg", "red")
			f.scan()
			artist := f.above(f.row(song).MediaItemID)[1]
			scan := func(when, want string) {
				t.Helper()
				if folders {
					f.scanFolder(picture)
				} else {
					f.scan()
				}
				if got := f.shown(artist); got != want {
					t.Errorf("%s: the artist's picture is %s, want %s", when, got, want)
				}
				if got := f.shown(f.above(f.row(song).MediaItemID)[0]); got != "green" {
					t.Errorf("%s: the album's cover is %s", when, got)
				}
			}
			scan("at first", "red")
			f.besides("Elton John/artist.jpg", "blue")
			scan("with another one", "blue")
			f.removeAll([]string{picture})
			f.putPictured("Elton John/Blue Moves/01 Tonight", "green")
			scan("without one", "blue")
			f.choose(artist)
			f.besides("Elton John/artist.jpg", "red")
			f.putPictured("Elton John/Blue Moves/01 Tonight", "green")
			scan("after an admin has chosen one", "chosen")
		})
	}
}
