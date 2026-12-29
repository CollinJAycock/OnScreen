//go:build integration

// Albums of one artist that have the same title, against a real Postgres, through the
// production adapters, media service and scanner:
//
//   - two albums are two, whatever folders they lie in, and none of their songs is a
//     version of another album's;
//   - one album is one, in two formats, on several discs, with songs of many years;
//   - albums that an older scanner has mixed are taken apart by a full scan, and the
//     plays stay where they were.
//
// Run with: go test -tags "dev integration" ./cmd/server/ -run Integration_Albums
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
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/artwork"
	"github.com/onscreen/onscreen/internal/db/gen"
	"github.com/onscreen/onscreen/internal/domain/media"
	"github.com/onscreen/onscreen/internal/metadata"
	"github.com/onscreen/onscreen/internal/scanner"
)

// songsIn are the files of an album: "01 My Name Is Jonas" is number 1, and what follows
// after a bar are tags of this file only. LENGTH is in seconds.
func songsIn(folder, tags string, songs ...string) (files []taggedFile) {
	return songsAs("%s.flac", folder, tags, songs...)
}

func songsAs(name, folder, tags string, songs ...string) (files []taggedFile) {
	for _, song := range songs {
		title, own, _ := strings.Cut(song, "|")
		all := []string{"ARTIST=Weezer", "ALBUM=Weezer", "TRACKNUMBER=" + title[:2], "TITLE=" + title[3:]}
		for _, tag := range strings.Split(tags+"|"+own, "|") {
			if tag != "" {
				all = append(all, tag)
			}
		}
		files = append(files, taggedFile{folder + "/" + fmt.Sprintf(name, title), all})
	}
	return files
}

// putSongs writes the files, with a length if they have one.
func (f *missingFixture) putSongs(files []taggedFile) (paths []string) {
	f.t.Helper()
	for _, file := range files {
		path := f.put(file.name, file.tags...)
		for _, tag := range file.tags {
			var seconds int
			if _, err := fmt.Sscanf(tag, "LENGTH=%d", &seconds); err == nil {
				f.setLength(path, seconds)
			}
		}
		paths = append(paths, path)
	}
	return paths
}

// setLength gives a file of writeVorbisFLAC the header that says how long it is.
func (f *missingFixture) setLength(path string, seconds int) {
	f.t.Helper()
	if _, err := exec.LookPath("ffprobe"); err != nil {
		f.t.Skip("ffprobe isn't installed")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		f.t.Fatal(err)
	}
	const rate = 44100
	header := append([]byte("fLaC\x00\x00\x00\x22"), 16, 0, 16, 0, 0, 0, 0, 0, 0, 0)
	header = binary.BigEndian.AppendUint64(header, rate<<44|1<<41|15<<36|uint64(rate*seconds))
	header = append(header, make([]byte, 16)...)
	padding := 130 * seconds // a file that is too small for its length isn't believed
	header = append(append(header, 1, byte(padding>>16), byte(padding>>8), byte(padding)), make([]byte, padding)...)
	writeOld(f.t, path, append(header, data[4:]...))
}

// albums returns the live albums with their songs: "01 My Name Is Jonas, 02 No One Else".
// A song that has two files is "x2", and a file that is called something else is named.
func (f *missingFixture) albums() (out []string) {
	f.t.Helper()
	rows, err := f.pool.Query(context.Background(), `
		SELECT al.id, CASE WHEN t.disc_number > 1 THEN t.disc_number || '-' ELSE '' END || COALESCE(lpad(t.index::text, 2, '0') || ' ', '') || t.title,
		       array_agg(regexp_replace(mf.file_path, '^.*[/\\]', '') ORDER BY mf.file_path)
		FROM media_items al
		JOIN media_items t ON t.parent_id = al.id AND t.deleted_at IS NULL
		JOIN media_files mf ON mf.media_item_id = t.id AND mf.status = 'active'
		WHERE al.library_id = $1 AND al.type = 'album' AND al.deleted_at IS NULL
		GROUP BY al.id, t.id
		ORDER BY al.id, COALESCE(t.disc_number, 1), t.index, t.title`, f.lib.ID)
	if err != nil {
		f.t.Fatal(err)
	}
	defer rows.Close()
	songs := map[uuid.UUID][]string{}
	for rows.Next() {
		var album uuid.UUID
		var song string
		var files []string
		if err := rows.Scan(&album, &song, &files); err != nil {
			f.t.Fatal(err)
		}
		for _, file := range files {
			if !strings.Contains(file, strings.TrimLeft(song[strings.Index(song, " ")+1:], " ")) {
				song += " [" + file + "]"
			}
		}
		if len(files) > 1 {
			song += fmt.Sprintf(" x%d", len(files))
		}
		songs[album] = append(songs[album], song)
	}
	if err := rows.Err(); err != nil {
		f.t.Fatal(err)
	}
	for _, album := range songs {
		out = append(out, strings.Join(album, ", "))
	}
	slices.Sort(out)
	return out
}

func (f *missingFixture) wantAlbums(when string, want ...string) {
	f.t.Helper()
	want = slices.Sorted(slices.Values(want))
	if got := f.albums(); !slices.Equal(got, want) {
		f.t.Errorf("%s: the albums are\n  %s\nwant\n  %s", when, strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
}

// numbersOnly leaves the titles out: of two files of one song, either can have come first.
func numbersOnly(albums []string) (out []string) {
	numbers := regexp.MustCompile(`(?:^|, )(?:\d-)?\d\d | x\d`)
	for _, album := range albums {
		out = append(out, strings.Join(numbers.FindAllString(album, -1), ""))
	}
	return out
}

const (
	blueGroup  = "MUSICBRAINZ_RELEASEGROUPID=6e335887-60ba-38f0-95af-fae7774336bf"
	greenGroup = "MUSICBRAINZ_RELEASEGROUPID=0f3d5bd2-2b1f-3a0c-9d1b-7d1d5f3f0c11"

	blueSongs  = "01 My Name Is Jonas, 02 No One Else, 03 The World Has Turned, 04 Buddy Holly"
	greenSongs = "01 Don't Let Go, 02 Photograph, 03 Hash Pipe, 04 Island in the Sun"
)

func blue(songs ...string) []string {
	return append(strings.Split(blueSongs, ", "), songs...)
}

func green(songs ...string) []string {
	return append(strings.Split(greenSongs, ", "), songs...)
}

func each(songs []string, tags ...string) (out []string) {
	for i, song := range songs {
		out = append(out, song+"|"+tags[i%len(tags)])
	}
	return out
}

// albumCases are files whose albums have one title.
var albumCases = []struct {
	name   string
	albums [][]taggedFile // a folder, or what comes at one time
	want   []string
}{
	// Two albums.
	{"two folders", [][]taggedFile{songsIn("Weezer/Blue", "DATE=1994", blue()...), songsIn("Weezer/Green", "DATE=2001", green()...)},
		[]string{blueSongs, greenSongs}},
	{"two folders, without years", [][]taggedFile{songsIn("Weezer/Blue", "", blue()...), songsIn("Weezer/Green", "", green()...)},
		[]string{blueSongs, greenSongs}},
	{"two folders, of one year", [][]taggedFile{songsIn("Weezer/Teal", "DATE=2019", blue()...), songsIn("Weezer/Black", "DATE=2019", green()...)},
		[]string{blueSongs, greenSongs}},
	{"two folders, one song more on each", [][]taggedFile{songsIn("Weezer/Blue", "DATE=1994", blue("05 Undone")...), songsIn("Weezer/Green", "DATE=2001", green("07 Smile")...)},
		[]string{blueSongs + ", 05 Undone", greenSongs + ", 07 Smile"}},
	{"release groups", [][]taggedFile{songsIn("Weezer/Blue", blueGroup, blue()...), songsIn("Weezer/Green", greenGroup, green()...)},
		[]string{blueSongs, greenSongs}},
	{"release groups, and other songs of each", [][]taggedFile{songsIn("Weezer/Blue", blueGroup, blue()[:2]...), songsIn("Weezer/Green", greenGroup, green()[2:]...)},
		[]string{"01 My Name Is Jonas, 02 No One Else", "03 Hash Pipe, 04 Island in the Sun"}},
	{"release groups, and the same songs", [][]taggedFile{
		songsIn("Weezer/Album", blueGroup, each(blue(), "LENGTH=205", "LENGTH=183", "LENGTH=255", "LENGTH=159")...),
		songsIn("Weezer/Demos", greenGroup, each(blue(), "LENGTH=245", "LENGTH=213", "LENGTH=225", "LENGTH=179")...)},
		[]string{blueSongs, blueSongs}},
	{"one folder", [][]taggedFile{songsIn("Weezer/Weezer", "DATE=1994", blue()...), songsIn("Weezer/Weezer", "DATE=2001", green()...)},
		[]string{blueSongs, greenSongs}},
	{"one folder, with release groups", [][]taggedFile{songsIn("Weezer/Weezer", blueGroup, blue()...), songsIn("Weezer/Weezer", greenGroup, green()...)},
		[]string{blueSongs, greenSongs}},
	{"one folder, with the number at the end", [][]taggedFile{
		songsAs("Weezer - %s.flac", "Weezer", "DATE=1994", blue()...), songsAs("Weezer - %s.flac", "Weezer", "DATE=2001", green()...)},
		[]string{blueSongs, greenSongs}},
	{"one that was completed later", [][]taggedFile{
		songsIn("Weezer/Blue", "DATE=1994", blue()[:2]...), songsIn("Weezer/Green", "DATE=2001", green()...), songsIn("Weezer/Blue", "DATE=1994", blue()[2:]...)},
		[]string{blueSongs, greenSongs}},
	{"two editions", [][]taggedFile{
		songsIn("Weezer/UK", "DATE=1965", "01 Drive My Car", "02 Norwegian Wood", "03 You Won't See Me", "04 Nowhere Man", "05 Think for Yourself", "06 The Word", "07 Michelle"),
		songsIn("Weezer/US", "DATE=1965", "01 I've Just Seen a Face", "02 Norwegian Wood", "03 You Won't See Me", "04 Think for Yourself", "05 The Word", "06 Michelle", "07 It's Only Love")},
		[]string{"01 Drive My Car, 02 Norwegian Wood, 03 You Won't See Me, 04 Nowhere Man, 05 Think for Yourself, 06 The Word, 07 Michelle",
			"01 I've Just Seen a Face, 02 Norwegian Wood, 03 You Won't See Me, 04 Think for Yourself, 05 The Word, 06 Michelle, 07 It's Only Love"}},
	{"a new recording", [][]taggedFile{
		songsIn("Gould/1955", "DATE=1955", each([]string{"01 Aria", "02 Variatio 1", "03 Variatio 2"}, "LENGTH=113", "LENGTH=45", "LENGTH=38")...),
		songsIn("Gould/1981", "DATE=1981", each([]string{"01 Aria", "02 Variatio 1", "03 Variatio 2"}, "LENGTH=185", "LENGTH=70", "LENGTH=50")...)},
		[]string{"01 Aria, 02 Variatio 1, 03 Variatio 2", "01 Aria, 02 Variatio 1, 03 Variatio 2"}},
	{"discs that nobody knew", [][]taggedFile{
		songsIn("Unknown Album (1)", "", each([]string{"01 Track 1", "02 Track 2", "03 Track 3"}, "LENGTH=200", "LENGTH=210", "LENGTH=220")...),
		songsIn("Unknown Album (2)", "", each([]string{"01 Track 1", "02 Track 2", "03 Track 3"}, "LENGTH=300", "LENGTH=310", "LENGTH=320")...)},
		[]string{"01 Track 1, 02 Track 2, 03 Track 3", "01 Track 1, 02 Track 2, 03 Track 3"}},

	// One album.
	{"two formats", [][]taggedFile{songsIn("FLAC/Weezer", "DATE=1994", blue()...), songsAs("%s.mp3", "MP3/Weezer", "DATE=1994", blue()...)},
		[]string{"01 My Name Is Jonas x2, 02 No One Else x2, 03 The World Has Turned x2, 04 Buddy Holly x2"}},
	{"two formats in one folder", [][]taggedFile{songsIn("Weezer", "DATE=1994", blue()...), songsAs("%s.mp3", "Weezer", "DATE=2016", blue()...)},
		[]string{"01 My Name Is Jonas x2, 02 No One Else x2, 03 The World Has Turned x2, 04 Buddy Holly x2"}},
	{"a new edition", [][]taggedFile{
		songsIn("Weezer (1994)", "DATE=1994", each(blue(), "LENGTH=205", "LENGTH=183", "LENGTH=255", "LENGTH=159")...),
		songsIn("Weezer (2016)", "DATE=2016", each(blue("05 Mykel and Carli"), "LENGTH=206", "LENGTH=184", "LENGTH=257", "LENGTH=161")...)},
		[]string{"01 My Name Is Jonas x2, 02 No One Else x2, 03 The World Has Turned x2, 04 Buddy Holly x2, 05 Mykel and Carli"}},
	{"titles that differ a bit", [][]taggedFile{songsIn("FLAC/Weezer", "DATE=1994", blue()...),
		songsIn("MP3/Weezer", "DATE=2016", "01 My Name Is Jonas (Remastered)", "02 No One Else - Remastered 2016", "03 The World Has Turned And Left Me Here", "04 Holly")},
		[]string{"01 My Name Is Jonas x2, 02 No One Else x2, 03 The World Has Turned x2, 04 Buddy Holly [04 Holly.flac] x2"}},
	{"titles in another language", [][]taggedFile{
		songsIn("FLAC/Weezer", "DATE=2004", each([]string{"01 上を向いて", "02 夜空", "03 桜", "04 花火"}, "LENGTH=205", "LENGTH=183", "LENGTH=255", "LENGTH=159")...),
		songsIn("MP3/Weezer", "DATE=2004", each([]string{"01 Ue o Muite", "02 Yozora", "03 Sakura", "04 Hanabi"}, "LENGTH=205", "LENGTH=183", "LENGTH=256", "LENGTH=160")...)},
		[]string{"01 上を向いて [01 Ue o Muite.flac] x2, 02 夜空 [02 Yozora.flac] x2, 03 桜 [03 Sakura.flac] x2, 04 花火 [04 Hanabi.flac] x2"}},
	{"songs of many years", [][]taggedFile{songsIn("Queen/Greatest Hits", "", each(append(blue(), "05 Undone", "06 Surf Wax America"), "DATE=1974", "DATE=1975", "DATE=1977", "DATE=1978", "DATE=1980", "DATE=1981")...)},
		[]string{blueSongs + ", 05 Undone, 06 Surf Wax America"}},
	{"songs of many years, in two formats", [][]taggedFile{
		songsIn("FLAC/Hits", "", each(blue(), "DATE=1974", "DATE=1975", "DATE=1977", "DATE=1978")...),
		songsAs("%s.mp3", "MP3/Hits", "", each(blue(), "DATE=1994", "DATE=1995", "DATE=1997", "DATE=1998")...)},
		[]string{"01 My Name Is Jonas x2, 02 No One Else x2, 03 The World Has Turned x2, 04 Buddy Holly x2"}},
	{"a compilation in the folders of its artists", [][]taggedFile{
		songsIn("ABBA", "ALBUMARTIST=Various Artists|DATE=1974", "03 Waterloo", "08 Honey, Honey"), songsIn("Queen", "ALBUMARTIST=Various Artists|DATE=1980", "05 Play the Game"),
		songsIn("Toto", "ALBUMARTIST=Various Artists|DATE=1982", "01 Rosanna", "06 Africa")},
		[]string{"01 Rosanna, 03 Waterloo, 05 Play the Game, 06 Africa, 08 Honey, Honey"}},
	{"discs in their tags", [][]taggedFile{songsIn("Weezer/One", "DATE=1994|DISCNUMBER=1/2", blue()...), songsIn("Weezer/Two", "DATE=2004|DISCNUMBER=2/2", green()...)},
		[]string{blueSongs + ", 2-01 Don't Let Go, 2-02 Photograph, 2-03 Hash Pipe, 2-04 Island in the Sun"}},
	{"discs in their folders", [][]taggedFile{songsIn("Weezer/CD1", "DATE=1994", blue()...), songsIn("Weezer/CD2", "DATE=2004", green()...)},
		[]string{blueSongs + ", 2-01 Don't Let Go, 2-02 Photograph, 2-03 Hash Pipe, 2-04 Island in the Sun"}},
	{"discs that are folders of their own", [][]taggedFile{songsIn("Weezer (Disc 1)", "DATE=1994", blue()...), songsIn("Weezer (Disc 2)", "DATE=2004", green()...)},
		[]string{blueSongs + ", 2-01 Don't Let Go, 2-02 Photograph, 2-03 Hash Pipe, 2-04 Island in the Sun"}},
	{"the songs that were missing", [][]taggedFile{songsIn("Weezer", "DATE=1994", "01 My Name Is Jonas", "03 The World Has Turned"), songsIn("New", "DATE=2016", "02 No One Else", "04 Buddy Holly")},
		[]string{blueSongs}},
	{"release groups on some songs only", [][]taggedFile{songsIn("Weezer", "DATE=1994", each(blue(), blueGroup, "", "", blueGroup)...)},
		[]string{blueSongs}},
}

// Each album has its songs, whichever way they come.
func TestIntegration_Albums_OfOneTitle(t *testing.T) {
	for _, tc := range albumCases {
		all := slices.Concat(tc.albums...)
		backwards := slices.Clone(tc.albums)
		slices.Reverse(backwards)
		for _, way := range []struct {
			name string
			conc scanner.ConcurrencyProvider
			come [][]taggedFile
		}{
			{"at once", oneByOne{}, [][]taggedFile{all}},
			{"at once, with many readers", manyReaders{}, [][]taggedFile{all}},
			{"one after the other", trackTestConc{}, tc.albums},
			{"the last one first", trackTestConc{}, backwards},
		} {
			t.Run(tc.name+", "+way.name, func(t *testing.T) {
				f := newMissingFixture(t, "music")
				f.sc = f.newScanner(nil, way.conc)
				var paths []string
				for _, files := range way.come {
					paths = append(paths, f.putSongs(files)...)
					f.scan()
				}
				check := func(when string) {
					t.Helper()
					if got := numbersOnly(f.albums()); len(tc.want) > 1 || way.name == "one after the other" {
						f.wantAlbums(when, tc.want...)
					} else if !slices.Equal(got, numbersOnly(tc.want)) {
						t.Errorf("%s: the albums have %q, want %q", when, got, numbersOnly(tc.want))
					}
				}
				check("after the scan")
				entries := map[string]uuid.UUID{}
				for _, path := range paths {
					entries[path] = f.row(path).MediaItemID
				}
				f.sc = f.newScanner(nil, way.conc) // a restart: some files are read again then
				f.scan()
				check("after another scan")
				for _, path := range paths {
					if f.row(path).MediaItemID != entries[path] {
						t.Errorf("after another scan, %s is on another entry", filepath.Base(path))
					}
				}
			})
		}
	}
}

// mixAlbums puts all songs on the oldest album, as an older scanner did, which went by the
// title alone: those with one number become versions of one song. The entry is that of the
// oldest file.
func (f *missingFixture) mixAlbums() {
	f.t.Helper()
	f.exec(`UPDATE media_files mf SET created_at = now() - interval '1 day' + n * interval '1 second'
		FROM (SELECT id, row_number() OVER (ORDER BY created_at, file_path) AS n FROM media_files) o WHERE o.id = mf.id`)
	f.exec(`
		CREATE TEMP TABLE mixed AS
		SELECT t.id, mf.id AS file_id,
		       first_value(t.id)        OVER (PARTITION BY COALESCE(t.disc_number, 1), t.index ORDER BY mf.created_at) AS entry,
		       first_value(t.parent_id) OVER (ORDER BY mf.created_at) AS album
		FROM media_items t JOIN media_files mf ON mf.media_item_id = t.id
		WHERE t.type = 'track'`)
	f.exec(`UPDATE media_files mf SET media_item_id = mixed.entry FROM mixed WHERE mixed.file_id = mf.id`)
	f.exec(`DELETE FROM media_items WHERE type = 'track' AND id NOT IN (SELECT entry FROM mixed)`)
	f.exec(`UPDATE media_items t SET parent_id = mixed.album FROM mixed WHERE t.id = mixed.entry`)
	f.exec(`DELETE FROM media_items WHERE type = 'album' AND id NOT IN (SELECT album FROM mixed)`)
	f.exec(`DROP TABLE mixed`)
	if got := f.albums(); len(got) != 1 {
		f.t.Fatalf("the albums are %q, want one for the test", got)
	}
}

// A full scan takes albums apart that an older scanner has mixed. The entries stay with
// their oldest files, and so do the plays and the edits.
func TestIntegration_Albums_TakenApart(t *testing.T) {
	for _, tc := range albumCases {
		for _, conc := range []scanner.ConcurrencyProvider{oneByOne{}, manyReaders{}} {
			t.Run(fmt.Sprintf("%s, %d readers", tc.name, conc.ScanFileConcurrency()), func(t *testing.T) {
				f := newMissingFixture(t, "music")
				f.sc = f.newScanner(nil, oneByOne{})
				var paths []string
				for _, files := range tc.albums {
					paths = append(paths, f.putSongs(files)...)
					f.scan()
				}
				f.wantAlbums("for the test", tc.want...)
				f.mixAlbums()

				entries := map[uuid.UUID]string{} // with their oldest files
				for _, path := range paths {
					if id := f.row(path).MediaItemID; entries[id] == "" {
						entries[id] = path
						f.use(id)
					}
				}
				f.sc = f.newScanner(nil, conc) // the server was updated, and so restarted
				f.scanFolder(paths[0])
				f.scan()
				f.wantAlbums("after the scan", tc.want...)
				for id, path := range entries {
					if got := f.row(path).MediaItemID; got != id {
						t.Errorf("%s has left its entry", filepath.Base(path))
					}
					f.wantUsed(filepath.Base(path), id)
				}
				f.scan()
				f.wantAlbums("after another scan", tc.want...)
			})
		}
	}
}

// newAlbums is a library with both albums, in folders of their own.
func newAlbums(t *testing.T) (f *missingFixture, bluePaths, greenPaths []string) {
	f = newMissingFixture(t, "music")
	bluePaths = f.putSongs(songsIn("Weezer/Blue", "DATE=1994", blue()...))
	greenPaths = f.putSongs(songsIn("Weezer/Green", "DATE=2001", green()...))
	f.scan()
	f.wantAlbums("for the test", blueSongs, greenSongs)
	return f, bluePaths, greenPaths
}

func (f *missingFixture) entriesOf(paths []string) (ids []uuid.UUID) {
	f.t.Helper()
	for _, path := range paths {
		ids = append(ids, f.row(path).MediaItemID)
	}
	return ids
}

func (f *missingFixture) wantEntriesOf(when string, paths []string, want []uuid.UUID) {
	f.t.Helper()
	for i, id := range f.entriesOf(paths) {
		if id != want[i] {
			f.t.Errorf("%s: %s is on another entry", when, filepath.Base(paths[i]))
		}
	}
}

func (f *missingFixture) removeAll(paths []string) {
	f.t.Helper()
	for _, path := range paths {
		if err := os.Remove(path); err != nil {
			f.t.Fatal(err)
		}
	}
}

// Somebody gives one of the albums another title, to tell them apart. Its files still have
// the old one, and stay its own.
func TestIntegration_Albums_Renamed(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(f *missingFixture, files []string) (now []string) // of the blue album: what the files are called now
		want   string
	}{
		{"a file has new tags", func(f *missingFixture, files []string) []string {
			f.putSongs(songsIn("Weezer/Blue", "DATE=1994|REPLAYGAIN_TRACK_GAIN=-3.10 dB", blue()[:1]...))
			return files
		}, blueSongs},
		{"a song is added", func(f *missingFixture, files []string) []string {
			f.putSongs(songsIn("Weezer/Blue", "DATE=1994", "05 Undone"))
			return files
		}, blueSongs + ", 05 Undone"},
		{"the files are in another format", func(f *missingFixture, files []string) []string {
			f.removeAll(files)
			return f.putSongs(songsAs("%s.mp3", "Weezer/Blue", "DATE=1994", blue()...))
		}, blueSongs},
		{"the files are in another format, a scan later", func(f *missingFixture, files []string) []string {
			f.removeAll(files)
			f.scan()
			f.wantAlbums("without the blue album", greenSongs)
			return f.putSongs(songsAs("%s.mp3", "Weezer/Blue", "DATE=1994", blue()...))
		}, blueSongs},
		{"there is a copy in another folder", func(f *missingFixture, files []string) []string {
			f.putSongs(songsAs("%s.mp3", "New", "DATE=2016", blue()...))
			return files
		}, "01 My Name Is Jonas x2, 02 No One Else x2, 03 The World Has Turned x2, 04 Buddy Holly x2"},
		{"the folder has another name", func(f *missingFixture, files []string) (now []string) {
			for _, path := range files {
				to := filepath.Join(f.root, "Weezer", "The Blue Album", filepath.Base(path))
				f.move(path, to)
				now = append(now, to)
			}
			return now
		}, blueSongs},
	} {
		for _, renamed := range []string{"blue", "green", "both"} {
			t.Run(tc.name+", "+renamed+" renamed", func(t *testing.T) {
				f, files, others := newAlbums(t)
				entries, otherEntries := f.entriesOf(files), f.entriesOf(others)
				titles := map[uuid.UUID]string{f.above(entries[0])[0]: "Weezer", f.above(otherEntries[0])[0]: "Weezer"}
				for album := range titles {
					if isBlue := album == f.above(entries[0])[0]; renamed == "both" || isBlue == (renamed == "blue") {
						titles[album] = fmt.Sprintf("Called blue: %v", isBlue)
						f.exec(`UPDATE media_items SET title = $2, sort_title = $2, locked_fields = '{title}' WHERE id = $1`, album, titles[album])
					}
				}
				f.use(entries[0])
				files = tc.change(f, files)
				f.scan()
				f.wantAlbums("after the scan", tc.want, greenSongs)
				f.wantEntriesOf("after the scan", files, entries)
				f.wantEntriesOf("after the scan", others, otherEntries)
				f.wantUsed("after the scan", entries[0])
				for album, title := range titles {
					var got string
					f.one(&got, `SELECT title FROM media_items WHERE id = $1 AND deleted_at IS NULL`, album)
					if got != title {
						t.Errorf("an album is called %q, want %q", got, title)
					}
				}
			})
		}
	}
}

// The songs of an album are copied one after the other, and the library is watched.
func TestIntegration_Albums_OneSongAtATime(t *testing.T) {
	for _, tc := range []struct {
		name  string
		first []string
		order []int
	}{
		{"beside a whole album", blue(), []int{2, 0, 3, 1}},
		{"beside an album that lacks the first of them", blue()[:2], []int{3, 2, 0, 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newMissingFixture(t, "music")
			f.putSongs(songsIn("Weezer/Blue", "DATE=1994", tc.first...))
			f.scan()
			for _, i := range tc.order {
				f.scanFolder(f.putSongs(songsIn("Weezer/Green", "DATE=2001", green()[i]))[0])
			}
			if len(tc.first) == len(blue()) {
				f.wantAlbums("after the last one", blueSongs, greenSongs)
			}
			f.scan() // the first ones say too little, and a full scan puts it right
			f.wantAlbums("after a full scan", strings.Join(tc.first, ", "), greenSongs)
		})
	}
}

// An album whose files are gone is back for another copy of it, and not for another album.
func TestIntegration_Albums_ComesBack(t *testing.T) {
	f, bluePaths, greenPaths := newAlbums(t)
	entries := f.entriesOf(greenPaths)
	f.use(entries[0])
	f.removeAll(greenPaths)
	f.scan()
	f.wantAlbums("without the green album", blueSongs)

	const redSongs = "01 Troublemaker, 02 Pork and Beans"
	red := f.putSongs(songsIn("Weezer/Red", "DATE=2008", strings.Split(redSongs, ", ")...))
	f.scan()
	f.wantAlbums("with a new album", blueSongs, redSongs)

	copies := f.putSongs(songsAs("%s.mp3", "New", "DATE=2001", green()...))
	f.scan()
	f.wantAlbums("with a copy of the green album", blueSongs, redSongs, greenSongs)
	f.wantEntriesOf("with a copy of the green album", copies, entries)
	f.wantUsed("with a copy of the green album", entries[0])
	if f.above(f.row(red[0]).MediaItemID)[0] == f.above(entries[0])[0] || f.above(f.row(bluePaths[0]).MediaItemID)[0] == f.above(entries[0])[0] {
		t.Error("two albums are one entry")
	}
}

// cover puts a picture of one colour into the folder of an album.
func (f *missingFixture) cover(folder string, colour color.RGBA) {
	f.t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 40, 40))
	draw.Draw(img, img.Bounds(), image.NewUniform(colour), image.Point{}, draw.Src)
	var data bytes.Buffer
	if err := jpeg.Encode(&data, img, nil); err != nil {
		f.t.Fatal(err)
	}
	writeOld(f.t, filepath.Join(f.root, filepath.FromSlash(folder), "cover.jpg"), data.Bytes())
}

// Each album has its own cover after they were taken apart: also if all its songs only
// change their album, and none is read again.
func TestIntegration_Albums_Covers(t *testing.T) {
	for _, tc := range []struct {
		name  string
		files [2][]string
	}{
		{"with the same numbers", [2][]string{blue(), green()}},
		{"with other numbers", [2][]string{blue()[:2], green()[2:]}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newMissingFixture(t, "music")
			f.sc = f.newScanner(nil, oneByOne{})
			f.cover("Weezer/Blue", color.RGBA{B: 200, A: 255})
			f.cover("Weezer/Green", color.RGBA{G: 200, A: 255})
			bluePaths := f.putSongs(songsIn("Weezer/Blue", blueGroup, tc.files[0]...))
			f.scan()
			greenPaths := f.putSongs(songsIn("Weezer/Green", greenGroup, tc.files[1]...))
			f.scan()
			check := func(when string) {
				t.Helper()
				for path, want := range map[string]string{bluePaths[0]: "blue", greenPaths[0]: "green"} {
					var poster *string
					f.one(&poster, `SELECT poster_path FROM media_items WHERE id = $1`, f.above(f.row(path).MediaItemID)[0])
					if poster == nil {
						t.Errorf("%s: the %s album has no cover", when, want)
						continue
					}
					file, err := os.Open(filepath.Join(f.root, filepath.FromSlash(*poster)))
					if err != nil {
						t.Fatal(err)
					}
					img, err := jpeg.Decode(file)
					_ = file.Close()
					if err != nil {
						t.Fatal(err)
					}
					if _, g, b, _ := img.At(1, 1).RGBA(); (b > g) != (want == "blue") {
						t.Errorf("%s: the %s album has the other one's cover", when, want)
					}
				}
			}
			check("for the test")

			// The old scanner gave the one album the cover of the file it had read last.
			album := f.above(f.row(bluePaths[0]).MediaItemID)[0]
			f.mixAlbums()
			f.cover("Weezer/Green", color.RGBA{G: 200, A: 255})
			picture, err := os.ReadFile(filepath.Join(f.root, "Weezer", "Green", "cover.jpg"))
			if err != nil {
				t.Fatal(err)
			}
			writeOld(t, filepath.Join(f.root, "Weezer", "Green", album.String()+"-poster.jpg"), picture)
			f.exec(`UPDATE media_items SET poster_path = $2 WHERE id = $1`, album, "Weezer/Green/"+album.String()+"-poster.jpg")
			f.sc = f.newScanner(nil, oneByOne{})
			f.scan()
			f.wantAlbums("after the scan", strings.Join(tc.files[0], ", "), strings.Join(tc.files[1], ", "))
			check("after the scan")
		})
	}
}

// Up to v3.2.1, songs of two years that were read at the same time could make two entries
// of one album. A scan puts them together. Two albums it leaves alone.
func TestIntegration_Albums_PutTogether(t *testing.T) {
	f := newMissingFixture(t, "music")
	paths := f.putSongs(songsIn("Weezer/Weezer", "", each(blue(), "DATE=1994", "DATE=2004")...))
	f.scan()
	album, second := f.above(f.row(paths[0]).MediaItemID)[0], uuid.New()
	entries := f.entriesOf(paths)
	f.exec(`INSERT INTO media_items (id, library_id, type, title, sort_title, year, parent_id)
		SELECT $2, library_id, type, title, sort_title, 2004, parent_id FROM media_items WHERE id = $1`, album, second)
	f.exec(`UPDATE media_items SET parent_id = $1 WHERE id = ANY($2)`, second, []uuid.UUID{entries[1], entries[3]})
	if got := f.albums(); len(got) != 2 {
		t.Fatalf("the albums are %q, want two for the test", got)
	}
	f.scan()
	f.wantAlbums("after the scan", blueSongs)
	f.wantEntriesOf("after the scan", paths, entries)
}

// onlyBlue is a provider that knows one album of the title, as TheAudioDB does.
type onlyBlue struct{ provider }

func (onlyBlue) SearchArtist(context.Context, string) (*metadata.ArtistResult, error) {
	return nil, nil
}
func (onlyBlue) SearchAlbums(context.Context, string, string) ([]metadata.AlbumResult, error) {
	return []metadata.AlbumResult{{ThumbURL: "http://pictures/the blue cover", Description: "The first one.", Year: 1994,
		ReleaseGroupID: uuid.MustParse(strings.TrimPrefix(blueGroup, "MUSICBRAINZ_RELEASEGROUPID="))}}, nil
}

// What a provider says about one album is only for that one. An album that has got it for
// another one's gets its own year and cover back.
func TestIntegration_Albums_Metadata(t *testing.T) {
	blueFiles, greenFiles := songsIn("Weezer/Blue", "DATE=1994", blue()...), songsIn("Weezer/Green", "DATE=2001", green()...)
	const itsOwn, theirs = "1994, the blue cover, The first one.", "2001, the green cover, "
	for _, tc := range []struct {
		name        string
		come        [][]taggedFile
		cover       string // beside the songs of the green album
		before      func(f *missingFixture, green uuid.UUID)
		mixed       bool
		blue, green string
	}{
		{name: "both at once", come: [][]taggedFile{slices.Concat(greenFiles, blueFiles)}, cover: "the green cover", blue: itsOwn, green: theirs},
		{name: "the green one first", come: [][]taggedFile{greenFiles, blueFiles}, cover: "the green cover", blue: itsOwn, green: theirs},
		{name: "the green one first, without a cover", come: [][]taggedFile{greenFiles, blueFiles}, blue: itsOwn, green: "2001, , "},
		{name: "the green one first, and somebody has chosen a cover", come: [][]taggedFile{greenFiles, blueFiles}, before: func(f *missingFixture, green uuid.UUID) {
			writeOld(f.t, filepath.Join(f.root, "Weezer", "Green", green.String()+"-poster.jpg"), []byte("a chosen cover"))
		}, blue: itsOwn, green: "2001, a chosen cover, "},
		{name: "the green one first, and somebody has edited it", come: [][]taggedFile{greenFiles, blueFiles}, before: func(f *missingFixture, green uuid.UUID) {
			f.exec(`UPDATE media_items SET summary = 'edited', year = 2002, locked_fields = '{summary,year}' WHERE id = $1`, green)
		}, blue: itsOwn, green: "2002, the blue cover, edited"},
		{name: "the green one alone, with its release group", come: [][]taggedFile{songsIn("Weezer/Green", "DATE=2001|"+greenGroup, green()...)}, cover: "the green cover", green: theirs},
		{name: "the green one had the year of the blue one", come: [][]taggedFile{blueFiles, songsIn("Weezer/Green", "DATE=1994|NOTE=wrong", green()...), greenFiles},
			cover: "the green cover", blue: itsOwn, green: theirs},
		{name: "the green one had the year of the blue one, without a cover", come: [][]taggedFile{blueFiles, songsIn("Weezer/Green", "DATE=1994|NOTE=wrong", green()...), greenFiles},
			blue: itsOwn, green: "2001, , "},
		{name: "one that an older scanner has mixed, the green one first", come: [][]taggedFile{greenFiles, blueFiles}, cover: "the green cover", mixed: true, blue: itsOwn, green: theirs},
		{name: "one that an older scanner has mixed", come: [][]taggedFile{blueFiles, greenFiles}, cover: "the green cover", mixed: true, blue: itsOwn, green: theirs},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newMissingFixture(t, "music")
			logger := slog.New(slog.NewTextHandler(io.Discard, nil))
			svc := media.NewService(&mediaAdapter{q: f.q}, &mediaAdapter{q: f.q}, logger)
			restart := func() {
				enricher := scanner.NewEnricher(func() metadata.Agent { return onlyBlue{} },
					artwork.New(t.TempDir()).WithHTTPClient(&http.Client{Transport: named{}}), svc, func() []string { return []string{f.root} }, logger)
				enricher.SetMusicAgentFn(func() metadata.MusicAgent { return onlyBlue{} })
				f.sc = scanner.New(svc, enricher, oneByOne{}, logger)
			}
			restart()
			if tc.cover != "" {
				writeOld(t, filepath.Join(f.root, "Weezer", "Green", "cover.jpg"), []byte(tc.cover))
			}
			first := map[string]string{}
			for i, files := range tc.come {
				for _, path := range f.putSongs(files) {
					folder := filepath.Base(filepath.Dir(path))
					if first[folder] == "" {
						first[folder] = path
					}
				}
				f.scan()
				if i == 0 && tc.before != nil {
					tc.before(f, f.above(f.row(first["Green"]).MediaItemID)[0])
				}
			}
			if tc.mixed {
				f.mixAlbums()
				album := f.above(f.row(first["Green"]).MediaItemID)[0]
				f.exec(`UPDATE media_items SET year = 1994, summary = 'The first one.' WHERE id = $1`, album)
				var poster string
				f.one(&poster, `SELECT poster_path FROM media_items WHERE id = $1`, album)
				writeOld(t, filepath.Join(f.root, filepath.FromSlash(poster)), []byte("the blue cover"))
				restart()
			}
			f.scan()
			f.scan() // an album that has lost its cover is looked up again
			for folder, want := range map[string]string{"Blue": tc.blue, "Green": tc.green} {
				if want == "" {
					continue
				}
				var year *int
				var poster, summary string
				id := f.above(f.row(first[folder]).MediaItemID)[0]
				f.one(&year, `SELECT year FROM media_items WHERE id = $1`, id)
				f.one(&poster, `SELECT COALESCE(poster_path, '') FROM media_items WHERE id = $1`, id)
				f.one(&summary, `SELECT COALESCE(summary, '') FROM media_items WHERE id = $1`, id)
				if poster != "" {
					data, err := os.ReadFile(filepath.Join(f.root, filepath.FromSlash(poster)))
					if err != nil {
						t.Error(err)
					}
					poster = string(data)
				}
				if got := fmt.Sprintf("%d, %s, %s", valueOrZero(year), poster, summary); got != want {
					t.Errorf("the album in %s has %q, want %q", folder, got, want)
				}
			}
		})
	}
}

func valueOrZero(n *int) int {
	if n == nil {
		return 0
	}
	return *n
}

// Somebody has renamed the artist. The songs that the library knows stay with it, when they
// are read again and when its albums are taken apart.
func TestIntegration_Albums_OfARenamedArtist(t *testing.T) {
	for _, mixed := range []bool{false, true} {
		t.Run(fmt.Sprintf("mixed %v", mixed), func(t *testing.T) {
			f, bluePaths, greenPaths := newAlbums(t)
			bluePaths = append(bluePaths, f.putSongs(songsAs("%s.mp3", "MP3/Weezer", "DATE=1994", blue()...))...) // these are read again after a restart
			f.scan()
			if mixed {
				f.mixAlbums()
			}
			entries := f.entriesOf(bluePaths)
			artist := f.above(entries[0])[1]
			f.exec(`UPDATE media_items SET title = 'Our Weezer', sort_title = 'Our Weezer', locked_fields = '{title}' WHERE id = $1`, artist)
			f.use(entries[0])
			f.sc = f.newScanner(nil, manyReaders{})
			f.putSongs(songsIn("Weezer/Blue", "DATE=1994|GENRE=Rock", blue()[1:2]...)) // has new tags
			f.scan()
			f.wantAlbums("after the scan", "01 My Name Is Jonas x2, 02 No One Else x2, 03 The World Has Turned x2, 04 Buddy Holly x2", greenSongs)
			f.wantEntriesOf("after the scan", bluePaths, entries)
			f.wantUsed("after the scan", entries[0])
			for _, path := range append(bluePaths, greenPaths...) {
				if got := f.above(f.row(path).MediaItemID)[1]; got != artist {
					t.Errorf("%s has another artist", filepath.Base(path))
				}
			}
		})
	}
}

// The gain of an album is worked out from all its songs, so it is worked out again for each.
func TestIntegration_Albums_Loudness(t *testing.T) {
	f, bluePaths, greenPaths := newAlbums(t)
	f.exec(`INSERT INTO media_file_loudness (file_id, file_size, file_hash) SELECT id, file_size, file_hash FROM media_files`)
	f.exec(`UPDATE media_files SET replaygain_source = 'analyzed'`)
	needed := func() (albums []uuid.UUID) {
		t.Helper()
		albums, err := f.q.ListAlbumsNeedingLoudness(context.Background(), gen.ListAlbumsNeedingLoudnessParams{ToolFailurePattern: "tool: %", ToolRetryHours: 1, Lim: 10})
		if err != nil {
			t.Fatal(err)
		}
		return albums
	}
	f.sc = f.newScanner(nil, oneByOne{})
	f.scan()
	if got := needed(); len(got) != 0 {
		t.Fatalf("%d albums are to be measured, want none for the test", len(got))
	}
	f.mixAlbums()
	f.sc = f.newScanner(nil, oneByOne{})
	f.scan()
	f.wantAlbums("after the scan", blueSongs, greenSongs)
	want := []uuid.UUID{f.above(f.row(bluePaths[0]).MediaItemID)[0], f.above(f.row(greenPaths[0]).MediaItemID)[0]}
	if got := needed(); len(got) != 2 || !slices.Contains(got, want[0]) || !slices.Contains(got, want[1]) {
		t.Errorf("the albums %v are to be measured, want %v", got, want)
	}
}

// The tags of a song say another album now. It goes there, whatever its old one is called.
func TestIntegration_Albums_RetaggedSong(t *testing.T) {
	for _, renamed := range []bool{false, true} {
		t.Run(fmt.Sprintf("its album was renamed %v", renamed), func(t *testing.T) {
			f, bluePaths, _ := newAlbums(t)
			if renamed {
				f.exec(`UPDATE media_items SET title = 'The Blue Album', locked_fields = '{title}' WHERE id = $1`, f.above(f.row(bluePaths[0]).MediaItemID)[0])
			}
			f.putSongs(songsIn("Weezer/Blue", "DATE=1996|ALBUM=Pinkerton", blue()[3]))
			f.scan()
			f.wantAlbums("after the scan", "01 My Name Is Jonas, 02 No One Else, 03 The World Has Turned", "04 Buddy Holly", greenSongs)
		})
	}
}
