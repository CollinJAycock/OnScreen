//go:build integration

// Which files share an entry, against a real Postgres, through the production
// adapters, media service and scanner:
//
//   - shows that lie in one folder, home videos, comics, songs, chapters and
//     episodes that only have a title in common are entries of their own;
//   - two copies of one film, episode, song or video are still one entry, and a
//     show that has another title in the metadata still gets its new episodes;
//   - entries that an older scanner has mixed are taken apart by a full scan.
//
// Run with: go test -tags "dev integration" ./cmd/server/ -run Integration_SharedEntry
package main

import (
	"archive/zip"
	"bytes"
	"context"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
)

// entries returns the live items that have files, with those above them:
// "Show / Season 1 / Episode 1 [file, file]".
func (f *missingFixture) entries() (out []string) {
	f.t.Helper()
	rows, err := f.pool.Query(context.Background(), `
		SELECT concat_ws(' / ', top.title, parent.title, mi.title) || ' [' ||
		       string_agg(regexp_replace(mf.file_path, '^.*[/\\]', ''), ', ' ORDER BY regexp_replace(mf.file_path, '^.*[/\\]', ''), mf.file_path) || ']'
		FROM media_items mi
		JOIN media_files mf ON mf.media_item_id = mi.id AND mf.status = 'active'
		LEFT JOIN media_items parent ON parent.id = mi.parent_id
		LEFT JOIN media_items top ON top.id = parent.parent_id
		WHERE mi.library_id = $1 AND mi.deleted_at IS NULL
		GROUP BY mi.id, parent.title, top.title
		ORDER BY 1`, f.lib.ID)
	if err != nil {
		f.t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			f.t.Fatal(err)
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		f.t.Fatal(err)
	}
	slices.Sort(out)
	return out
}

func (f *missingFixture) wantEntries(when string, want ...string) {
	f.t.Helper()
	want = slices.Sorted(slices.Values(want))
	if got := f.entries(); !slices.Equal(got, want) {
		f.t.Errorf("%s: the library has\n  %q, want\n  %q", when, got, want)
	}
}

// put writes a file; one of a music or audiobook library with these tags.
func (f *missingFixture) put(name string, tags ...string) string {
	f.t.Helper()
	path := filepath.Join(f.root, filepath.FromSlash(name))
	switch {
	case len(tags) > 0:
		writeVorbisFLAC(f.t, path, append(tags, "COMMENT="+name)...)
	case filepath.Ext(path) == ".cbz":
		writeOld(f.t, path, comic(f.t, len(name)))
	default:
		writeOld(f.t, path, []byte(name))
	}
	return path
}

type taggedFile struct {
	name string
	tags []string
}

func plain(names ...string) (out []taggedFile) {
	for _, name := range names {
		out = append(out, taggedFile{name: name})
	}
	return out
}

func song(name, title string, number int) taggedFile {
	return taggedFile{name, []string{"ARTIST=Artist", "ALBUM=Album", "TITLE=" + title, fmt.Sprintf("TRACKNUMBER=%d", number)}}
}

func chapter(name, title string, number int) taggedFile {
	tags := []string{"ARTIST=Author", "ALBUM=Book", "TITLE=" + title}
	if number > 0 {
		tags = append(tags, fmt.Sprintf("TRACKNUMBER=%d", number))
	}
	return taggedFile{name, tags}
}

// sharedEntryCases are files that an older scanner has filed under one entry.
var sharedEntryCases = []struct {
	name, library string
	files         []taggedFile
	want          []string
}{
	{"shows in one folder", "show",
		plain("incoming/Show A - S01E01.mkv", "incoming/Show B - S01E01.mkv"),
		[]string{"Show A / Season 1 / Episode 1 [Show A - S01E01.mkv]", "Show B / Season 1 / Episode 1 [Show B - S01E01.mkv]"}},
	{"shows in one folder, named after none of them", "show",
		plain("Stargate/Stargate SG-1 - S01E01.mkv", "Stargate/Stargate Atlantis - S01E01.mkv"),
		[]string{"Stargate Atlantis / Season 1 / Episode 1 [Stargate Atlantis - S01E01.mkv]", "Stargate SG-1 / Season 1 / Episode 1 [Stargate SG-1 - S01E01.mkv]"}},
	{"shows in one folder, named after the first of them", "show",
		plain("Star Trek/Star Trek - S01E01.mkv", "Star Trek/Star Trek The Next Generation - S01E01.mkv"),
		[]string{"Star Trek / Season 1 / Episode 1 [Star Trek - S01E01.mkv]", "Star Trek The Next Generation / Season 1 / Episode 1 [Star Trek The Next Generation - S01E01.mkv]"}},
	{"anime in one folder", "anime",
		plain("Naruto/[Group] Naruto - 001 [720p].mkv", "Naruto/[Group] Naruto Shippuden - 001 [720p].mkv"),
		[]string{"Naruto / Season 1 / Episode 1 [[Group] Naruto - 001 [720p].mkv]", "Naruto Shippuden / Season 1 / Episode 1 [[Group] Naruto Shippuden - 001 [720p].mkv]"}},
	{"home videos of two years", "home_video",
		plain("2023-12-24 Christmas.mp4", "2024-12-24 Christmas.mp4"),
		[]string{"Christmas [2023-12-24 Christmas.mp4]", "Christmas · 2024-12-24 [2024-12-24 Christmas.mp4]"}},
	{"home videos that only have a date", "home_video",
		plain("2024-05-01.mp4", "2024-05-02.mp4", "20240503.mp4"),
		[]string{"Home Video [2024-05-01.mp4]", "Home Video · 2024-05-02 [2024-05-02.mp4]", "Home Video · 2024-05-03 [20240503.mp4]"}},
	{"home videos in two folders", "home_video",
		plain("Grand Canyon 2023/Day 1.mp4", "Yellowstone 2024/Day 1.mp4"),
		[]string{"Day 1 [Day 1.mp4]", "Day 1 · Yellowstone 2024 [Day 1.mp4]"}},
	{"comics with nothing but a number", "book",
		plain("Batman/01.cbz", "Superman/01.cbz", "One Piece/Volume 01.cbz", "One Piece/Volume 02/Chapter 12.cbz"),
		[]string{"Batman 01 [01.cbz]", "Superman 01 [01.cbz]", "One Piece Volume 01 [Volume 01.cbz]", "One Piece Volume 02 Chapter 12 [Chapter 12.cbz]"}},
	{"songs of one title", "music",
		[]taggedFile{song("Artist/Album/03.flac", "Interlude", 3), song("Artist/Album/07.flac", "Interlude", 7)},
		[]string{"Artist / Album / Interlude [03.flac]", "Artist / Album / Interlude [07.flac]"}},
	{"chapters that have the book's title", "audiobook",
		[]taggedFile{chapter("Author/Book/01 Prologue.flac", "Book", 0), chapter("Author/Book/02 The Road.flac", "Book", 0), chapter("Author/Book/The End.flac", "book", 0)},
		[]string{"Author / Book / 01 Prologue [01 Prologue.flac]", "Author / Book / 02 The Road [02 The Road.flac]", "Author / Book / The End [The End.flac]"}},
	{"chapters of one title", "audiobook",
		[]taggedFile{chapter("Author/Book/a.flac", "Book (Unabridged)", 1), chapter("Author/Book/b.flac", "Book (Unabridged)", 2)},
		[]string{"Author / Book / Book (Unabridged) [a.flac]", "Author / Book / Book (Unabridged) [b.flac]"}},
}

func newSharedEntryFixture(t *testing.T, library string) *missingFixture {
	f := newMissingFixture(t, library)
	if library == "audiobook" {
		f.noCoverLookups("Author", "Book")
	}
	return f
}

// Each gets an entry of its own, whether they come at once or one by one.
func TestIntegration_SharedEntry_OneEach(t *testing.T) {
	for _, tc := range sharedEntryCases {
		for _, atOnce := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, at once %v", tc.name, atOnce), func(t *testing.T) {
				f := newSharedEntryFixture(t, tc.library)
				f.sc = f.newScanner(nil, oneByOne{})
				for _, file := range tc.files {
					f.put(file.name, file.tags...)
					if !atOnce {
						f.scan()
					}
				}
				f.scan()
				f.wantEntries("after the scan", tc.want...)
				f.scan()
				f.wantEntries("after another scan", tc.want...)
			})
		}
	}
}

// An older scanner has filed the files of each case under the entry of the first
// one. A full scan takes them apart. The entry stays with the first file, and so
// do the watch progress and the edits.
func TestIntegration_SharedEntry_TakenApart(t *testing.T) {
	for _, tc := range sharedEntryCases {
		t.Run(tc.name, func(t *testing.T) {
			f := newSharedEntryFixture(t, tc.library)
			f.sc = f.newScanner(nil, oneByOne{})
			var paths []string
			for _, file := range tc.files {
				paths = append(paths, f.put(file.name, file.tags...))
				f.scan()
			}
			first := f.row(paths[0]).MediaItemID
			f.mix(first, paths[1:]...)
			if got := f.entries(); len(got) != 1 {
				t.Fatalf("the library has %q, want one entry for the test", got)
			}
			f.use(first)
			f.sc = f.newScanner(nil, oneByOne{}) // the server was updated, and so restarted

			f.scanFolder(paths[0])
			f.scan()
			f.wantEntries("after the scan", tc.want...)
			if got := f.row(paths[0]).MediaItemID; got != first {
				t.Error("the first file has left its entry")
			}
			f.wantUsed("after the scan", first)
			f.scan()
			f.wantEntries("after another scan", tc.want...)
		})
	}
}

// mix files other files under an item, and removes the items they had, as an
// older scanner has never made these.
func (f *missingFixture) mix(into uuid.UUID, paths ...string) {
	f.t.Helper()
	var title string
	f.one(&title, `SELECT title FROM media_items WHERE id = $1`, into)
	stay := append(f.above(into), into)
	for _, path := range paths {
		row := f.row(path)
		f.exec(`UPDATE media_files SET media_item_id = $1 WHERE id = $2`, into, row.ID)
		for _, id := range append(f.above(row.MediaItemID), row.MediaItemID) {
			if !slices.Contains(stay, id) {
				f.exec(`DELETE FROM media_items WHERE id = $1`, id)
			}
		}
	}
	switch f.lib.Type { // the titles as they were
	case "book":
		f.exec(`UPDATE media_items SET title = '01', sort_title = '01' WHERE id = $1`, into)
	case "audiobook":
		if title == "01 Prologue" {
			f.exec(`UPDATE media_items SET title = 'Book', sort_title = 'Book' WHERE id = $1`, into)
		}
	}
}

// The picture of a comic or home video is made from its file. An entry that others
// were mixed into can have the picture of one of those: it gets its own then.
func TestIntegration_SharedEntry_Pictures(t *testing.T) {
	colours := map[string]color.RGBA{"red": {200, 0, 0, 255}, "blue": {0, 0, 200, 255}}
	for _, library := range []string{"book", "home_video"} {
		t.Run(library, func(t *testing.T) {
			f := newMissingFixture(t, library)
			f.sc = f.newScanner(nil, oneByOne{})
			add := func(name, colour string) string {
				path := filepath.Join(f.root, filepath.FromSlash(name))
				if library == "home_video" {
					if _, err := exec.LookPath("ffmpeg"); err != nil {
						t.Skip("ffmpeg isn't installed")
					}
					if out, err := exec.Command("ffmpeg", "-y", "-f", "lavfi", "-i", fmt.Sprintf("color=0x%02x%02x%02x:size=64x64:duration=1", colours[colour].R, colours[colour].G, colours[colour].B), path).CombinedOutput(); err != nil {
						t.Fatalf("ffmpeg: %v: %s", err, out)
					}
					past := time.Now().Add(-time.Hour)
					if err := os.Chtimes(path, past, past); err != nil {
						t.Fatal(err)
					}
				} else {
					img := image.NewRGBA(image.Rect(0, 0, 40, 60))
					draw.Draw(img, img.Bounds(), image.NewUniform(colours[colour]), image.Point{}, draw.Src)
					var archive bytes.Buffer
					zw := zip.NewWriter(&archive)
					for i := range 3 {
						w, err := zw.CreateHeader(&zip.FileHeader{Name: fmt.Sprintf("%03d.jpg", i), Method: zip.Deflate})
						if err != nil {
							t.Fatal(err)
						}
						if err := jpeg.Encode(w, img, nil); err != nil {
							t.Fatal(err)
						}
					}
					if err := zw.Close(); err != nil {
						t.Fatal(err)
					}
					writeOld(t, path, archive.Bytes())
				}
				f.scan()
				return path
			}
			names := map[string][2]string{"book": {"Batman/01.cbz", "Superman/01.cbz"}, "home_video": {"2023-12-24 Christmas.mp4", "2024-12-24 Christmas.mp4"}}[library]
			first, second := add(names[0], "red"), add(names[1], "blue")
			wantPicture := func(path, colour string) {
				t.Helper()
				var poster *string
				f.one(&poster, `SELECT poster_path FROM media_items WHERE id = $1`, f.row(path).MediaItemID)
				if poster == nil {
					t.Errorf("%s has no picture", filepath.Base(path))
					return
				}
				data, err := os.Open(filepath.Join(f.root, filepath.FromSlash(*poster)))
				if err != nil {
					t.Error(err)
					return
				}
				defer data.Close()
				img, err := jpeg.Decode(data)
				if err != nil {
					t.Fatal(err)
				}
				if r, _, b, _ := img.At(1, 1).RGBA(); (r > b) != (colour == "red") {
					t.Errorf("%s has another picture than its own", filepath.Base(path))
				}
			}
			wantPicture(first, "red")
			wantPicture(second, "blue")

			// The old scanner made it from the file it had read last.
			item := f.row(first).MediaItemID
			var from string
			f.one(&from, `SELECT poster_path FROM media_items WHERE id = $1`, f.row(second).MediaItemID)
			mixed := filepath.ToSlash(filepath.Join(filepath.Dir(filepath.FromSlash(from)), item.String()+"-poster.jpg"))
			if err := os.Rename(filepath.Join(f.root, filepath.FromSlash(from)), filepath.Join(f.root, filepath.FromSlash(mixed))); err != nil {
				t.Fatal(err)
			}
			f.exec(`UPDATE media_items SET poster_path = $2 WHERE id = $1`, item, mixed)
			f.mix(item, second)
			f.sc = f.newScanner(nil, oneByOne{})
			f.scan()
			if f.row(second).MediaItemID == item {
				t.Fatal("they still share an entry")
			}
			wantPicture(first, "red")
			wantPicture(second, "blue")
		})
	}
}

// What is one thing stays one entry.
func TestIntegration_SharedEntry_CopiesStillShare(t *testing.T) {
	for _, tc := range []struct {
		name, library string
		files         []taggedFile
		want          []string
	}{
		{"film", "movie", plain("Film (2020)/Film (2020) 720p.mkv", "Film (2020)/Film (2020) 1080p.mkv", "4k/Film.2020.2160p.mkv"),
			[]string{"Film [Film (2020) 1080p.mkv, Film (2020) 720p.mkv, Film.2020.2160p.mkv]"}},
		{"episode", "show", plain("Show/Season 01/Show - S01E01.mkv", "incoming/Show - S01E01 1080p.mkv"),
			[]string{"Show / Season 1 / Episode 1 [Show - S01E01 1080p.mkv, Show - S01E01.mkv]"}},
		{"song", "music", []taggedFile{song("Artist/Album/03.flac", "Song", 3), song("other/03 Song.flac", "Song", 3)},
			[]string{"Artist / Album / Song [03 Song.flac, 03.flac]"}},
		{"song without a number", "music", []taggedFile{song("Artist/Album/a.flac", "Song", 3), {"other/a.flac", []string{"ARTIST=Artist", "ALBUM=Album", "TITLE=Song"}}},
			[]string{"Artist / Album / Song [a.flac, a.flac]"}},
		{"chapter", "audiobook", []taggedFile{chapter("Author/Book/01.flac", "The Road", 1), chapter("Author/Book/1 - The Road.flac", "The Road", 1)},
			[]string{"Author / Book / The Road [01.flac, 1 - The Road.flac]"}},
		{"home video in two formats", "home_video", plain("Trip/Day 1.mp4", "Trip/Day 1.mkv"),
			[]string{"Day 1 [Day 1.mkv, Day 1.mp4]"}},
		{"home video with its date, in another folder", "home_video", plain("2024-05-01 Birthday.mp4", "smaller/2024-05-01 Birthday.mp4"),
			[]string{"Birthday [2024-05-01 Birthday.mp4, 2024-05-01 Birthday.mp4]"}},
		{"comic in two formats", "book", plain("Batman/01.cbz", "Batman/01.cbr", "smaller/Batman/01.cbz"),
			[]string{"Batman 01 [01.cbr, 01.cbz, 01.cbz]"}},
		{"comic with a title", "book", plain("DC/Watchmen.cbz", "smaller/Watchmen.cbz"),
			[]string{"Watchmen [Watchmen.cbz, Watchmen.cbz]"}},
	} {
		for _, atOnce := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, at once %v", tc.name, atOnce), func(t *testing.T) {
				f := newSharedEntryFixture(t, tc.library)
				for _, file := range tc.files {
					f.put(file.name, file.tags...)
					if !atOnce {
						f.scan()
					}
				}
				f.scan()
				f.wantEntries("after the scan", tc.want...)
				f.sc = f.newScanner(nil, trackTestConc{})
				f.scan()
				f.wantEntries("after a scan by a server that was restarted", tc.want...)
			})
		}
	}
	t.Run("home video, the same file twice", func(t *testing.T) {
		f := newMissingFixture(t, "home_video")
		for _, name := range []string{"Trip/Day 1.mp4", "backup/Trip/Day 1.mp4"} {
			writeOld(t, filepath.Join(f.root, filepath.FromSlash(name)), []byte("the same"))
			f.scan()
		}
		f.wantEntries("after the scan", "Day 1 [Day 1.mp4, Day 1.mp4]")
	})
}

// A show that has another title in the metadata than in its files' names gets its
// new episodes, also if they are named another way.
func TestIntegration_SharedEntry_RenamedShowsGetTheirEpisodes(t *testing.T) {
	for _, tc := range []struct{ name, library, old, title, next, want string }{
		{"in a season's folder", "show", "The Floor US/Season 01/The Floor US - S01E01.mkv", "The Floor", "The Floor US/Season 01/The Floor US - S01E02.mkv", "Season 1 / Episode 2"},
		{"in the next season's folder", "show", "The Floor US/Season 01/The Floor US - S01E01.mkv", "The Floor", "The Floor US/Season 02/Floor.S02E01.mkv", "Season 2 / Episode 1"},
		{"a special", "show", "Show/Season 01/Show - S01E01.mkv", "The Show", "Show/Specials/Making Of - S00E01.mkv", "Season 0 / Episode 1"},
		{"in the show's folder", "show", "The Floor US/The Floor US - S01E01.mkv", "The Floor", "The Floor US/the.floor.us.s01e02.mkv", "Season 1 / Episode 2"},
		{"in a folder for anything", "show", "incoming/The Floor US - S01E01.mkv", "The Floor", "incoming/The Floor US - S01E02.mkv", "Season 1 / Episode 2"},
		{"with another name, in the show's folder", "anime", "Attack on Titan/[A] Attack on Titan - 01.mkv", "Shingeki no Kyojin", "Attack on Titan/[B] SnK - 02.mkv", "Season 1 / Episode 2"},
		{"with another name, in a folder named after the title in the metadata", "anime", "Attack on Titan [1080p]/[A] SnK - 01.mkv", "Attack on Titan", "Attack on Titan [1080p]/[B] Shingeki no Kyojin - 02.mkv", "Season 1 / Episode 2"},
		{"with the country in the name", "show", "The Office/The.Office.S01E01.mkv", "The Office: An American Workplace", "The Office/The.Office.US.S01E02.mkv", "Season 1 / Episode 2"},
		{"a sequel in the season's folder", "anime", "Clannad/Season 1/Clannad.S01E01.mkv", "CLANNAD", "Clannad/Season 2/[M] Clannad After Story-20 [BD].mkv", "Season 2 / Episode 20"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newMissingFixture(t, tc.library)
			old := f.put(tc.old)
			f.scan()
			show := f.above(f.row(old).MediaItemID)[1]
			f.rename(show, tc.title, 2020)
			next := f.put(tc.next)
			f.scanFolder(next)
			f.scan()
			if got := f.above(f.row(next).MediaItemID)[1]; got != show {
				t.Errorf("the new episode is in another show; the library has %q", f.entries())
			}
			f.wantEntries("after the scan", tc.title+" / Season 1 / Episode 1 ["+filepath.Base(old)+"]", tc.title+" / "+tc.want+" ["+filepath.Base(next)+"]")
		})
	}
}

// Files that carry an alias of the show, and none of whose episodes is there under
// both names, may well belong together. They stay.
func TestIntegration_SharedEntry_AliasesStay(t *testing.T) {
	f := newMissingFixture(t, "anime")
	old := f.put("Attack on Titan/[A] Attack on Titan - 01.mkv")
	f.scan()
	show := f.above(f.row(old).MediaItemID)[1]
	alias, third := f.put("Attack on Titan/[B] Shingeki no Kyojin - 01v2.mkv"), f.put("mixed/[A] Attack on Titan - 03.mkv")
	f.scan()
	next := f.put("mixed/[C] SnK - 04.mkv")
	f.scan()
	season := f.above(f.row(third).MediaItemID)[0]
	f.exec(`UPDATE media_items SET parent_id = $2 WHERE id = $1`, f.row(next).MediaItemID, season) // as an older scanner filed it
	f.sc = f.newScanner(nil, oneByOne{})
	f.scan()
	for _, path := range []string{old, alias, third, next} {
		if got := f.above(f.row(path).MediaItemID)[1]; got != show {
			t.Errorf("%s has left its show; the library has %q", filepath.Base(path), f.entries())
		}
	}
}

// An episode belongs to its number, whatever its neighbours are called.
func TestIntegration_SharedEntry_EpisodeWithANeighboursNumberInItsTitle(t *testing.T) {
	f := newMissingFixture(t, "show")
	first := f.put("Show/Season 01/Show - S01E01.mkv")
	f.scan()
	f.rename(f.row(first).MediaItemID, "Episode 3", nil)
	third := f.put("Show/Season 01/Show - S01E03.mkv")
	f.scan()
	want := []string{"Show / Season 1 / Episode 3 [Show - S01E01.mkv]", "Show / Season 1 / Episode 3 [Show - S01E03.mkv]"}
	f.wantEntries("after the scan", want...)

	f.exec(`UPDATE media_files SET media_item_id = $1 WHERE file_path = $2`, f.row(first).MediaItemID, third)
	f.sc = f.newScanner(nil, oneByOne{})
	f.scan()
	f.wantEntries("when an older scanner had mixed them", want...)
}

// Of a show that was mixed with another one, some episodes have an entry of the
// first one to themselves. That goes along, with the watch progress and the edits,
// and gets rid of what it had from the other show's metadata.
func TestIntegration_SharedEntry_EpisodesTakeTheirEntryAlong(t *testing.T) {
	f := newMissingFixture(t, "show")
	a1, b1 := f.put("incoming/Show A - S01E01.mkv"), f.put("incoming/Show B - S01E01.mkv")
	b2, b3 := f.put("incoming/Show B - S01E02.mkv"), f.put("incoming/Show B - S01E03.mkv")
	f.scan()
	copyOfB2 := f.put("incoming/Show B - S01E02 1080p.mkv") // the first by name, and not the oldest
	f.scan()
	first, second, third := f.row(a1).MediaItemID, f.row(b2).MediaItemID, f.row(b3).MediaItemID
	for _, id := range []uuid.UUID{second, third} {
		f.exec(`UPDATE media_items SET parent_id = $2, title = 'Of Show A', sort_title = 'Of Show A', summary = 'About Show A', rating = 7,
			originally_available_at = '2020-01-01', thumb_path = $3, last_enrich_attempted_at = now() WHERE id = $1`,
			id, f.above(first)[0], "incoming/"+id.String()+".jpg")
		writeOld(t, filepath.Join(f.root, "incoming", id.String()+".jpg"), []byte("a picture of Show A"))
	}
	f.exec(`UPDATE media_items SET title = 'Our favourite', locked_fields = '{title}' WHERE id = $1`, third)
	f.mix(first, b1)
	f.use(second)
	f.use(third)
	f.exec(`UPDATE media_items SET summary = 'About Show A', locked_fields = '{}' WHERE id = $1`, second) // only the progress
	f.sc = f.newScanner(nil, trackTestConc{})
	f.scan()
	want := []string{
		"Show A / Season 1 / Episode 1 [Show A - S01E01.mkv]",
		"Show B / Season 1 / Episode 1 [Show B - S01E01.mkv]",
		"Show B / Season 1 / Episode 2 [Show B - S01E02 1080p.mkv, Show B - S01E02.mkv]",
		"Show B / Season 1 / Our favourite [Show B - S01E03.mkv]",
	}
	f.wantEntries("after the scan", want...)
	for path, item := range map[string]uuid.UUID{a1: first, b2: second, copyOfB2: second, b3: third} {
		if got := f.row(path).MediaItemID; got != item {
			t.Errorf("%s has another entry", filepath.Base(path))
		}
	}
	f.wantUsed("after the scan", third)
	for id, want := range map[uuid.UUID]string{second: "- - - - -", third: "edited - - - -"} {
		var progress int
		f.one(&progress, `SELECT count(*) FROM user_watch_state WHERE user_id = $1 AND media_id = $2 AND position_ms > 0`, f.user, id)
		if progress != 1 {
			t.Error("the watch progress is lost")
		}
		var left string
		f.one(&left, `SELECT concat_ws(' ', COALESCE(summary, '-'), COALESCE(rating::text, '-'), COALESCE(originally_available_at::text, '-'),
			COALESCE(thumb_path, '-'), COALESCE(last_enrich_attempted_at::text, '-')) FROM media_items WHERE id = $1`, id)
		if left != want {
			t.Errorf("of the other show's metadata, the entry has %q, want %q", left, want)
		}
		if _, err := os.Stat(filepath.Join(f.root, "incoming", id.String()+".jpg")); !os.IsNotExist(err) {
			t.Errorf("the other show's picture is still there (%v)", err)
		}
	}
	f.scan()
	f.wantEntries("after another scan", want...)
}

// A song whose number was corrected in its tags is still the same song, also if
// another one had that number. The same goes for a chapter.
func TestIntegration_SharedEntry_RetaggedSongStays(t *testing.T) {
	for _, tc := range []struct {
		name, library string
		before, after []taggedFile
	}{
		{"song", "music", []taggedFile{song("Artist/Album/a.flac", "Song", 5)}, []taggedFile{song("Artist/Album/a.flac", "Song", 6)}},
		{"songs that swap their numbers", "music", []taggedFile{song("Artist/Album/a.flac", "Song", 5), song("Artist/Album/b.flac", "Another", 6)},
			[]taggedFile{song("Artist/Album/a.flac", "Song", 6), song("Artist/Album/b.flac", "Another", 5)}},
		{"chapter", "audiobook", []taggedFile{chapter("Author/Book/a.flac", "The Road", 5), chapter("Author/Book/b.flac", "Home", 6)},
			[]taggedFile{chapter("Author/Book/a.flac", "The Road", 7), chapter("Author/Book/b.flac", "Home", 6)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSharedEntryFixture(t, tc.library)
			items := map[string]uuid.UUID{}
			for _, file := range tc.before {
				f.put(file.name, file.tags...)
			}
			f.scan()
			for _, file := range tc.before {
				path := filepath.Join(f.root, filepath.FromSlash(file.name))
				items[path] = f.row(path).MediaItemID
				f.use(items[path])
			}
			before := f.entries()
			for _, file := range tc.after {
				f.put(file.name, append(file.tags, "COMMENT=corrected")...)
			}
			f.scan()
			f.wantEntries("with another number", before...)
			for path, item := range items {
				if got := f.row(path).MediaItemID; got != item {
					t.Errorf("%s has another entry", filepath.Base(path))
				}
				f.wantUsed("with another number", item)
			}
		})
	}
}

// Two editions of an album can have the same songs in another order.
func TestIntegration_SharedEntry_TwoEditionsOfAnAlbum(t *testing.T) {
	want := []string{"Artist / Album / Alpha [01.flac, B.flac]", "Artist / Album / Beta [02.flac, A.flac]"}
	f := newMissingFixture(t, "music")
	f.sc = f.newScanner(nil, oneByOne{})
	for _, file := range []taggedFile{song("Artist/Album/01.flac", "Alpha", 1), song("Artist/Album/02.flac", "Beta", 2),
		song("Artist/Album (Japan)/A.flac", "Beta", 1), song("Artist/Album (Japan)/B.flac", "Alpha", 2)} {
		f.put(file.name, file.tags...)
		f.scan()
	}
	f.wantEntries("after the scan", want...)
	f.sc = f.newScanner(nil, trackTestConc{})
	f.scan()
	f.wantEntries("after a scan by a server that was restarted", want...)
}

// An entry that has its name from an older scanner is still the file's when that
// changes before a scan has given it the new name.
func TestIntegration_SharedEntry_ChangedFilesStay(t *testing.T) {
	for _, tc := range []struct {
		name, library string
		file, other   taggedFile
		title, want   string // before and after
	}{
		{"comic", "book", taggedFile{name: "Batman/01.cbz"}, taggedFile{name: "Batman/02.cbz"}, "01", "Batman 01"},
		{"chapter", "audiobook", chapter("Author/Book/Part 1.flac", "Book", 0), chapter("Author/Book/Part 2.flac", "Book", 0), "Book", "Part 1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSharedEntryFixture(t, tc.library)
			path := f.put(tc.file.name, tc.file.tags...)
			f.scan()
			item := f.row(path).MediaItemID
			f.exec(`UPDATE media_items SET title = $2, sort_title = $2 WHERE id = $1`, item, tc.title)
			f.use(item)

			f.put(tc.other.name, tc.other.tags...)
			if len(tc.file.tags) > 0 {
				f.put(tc.file.name, append(tc.file.tags, "COMMENT=changed")...)
			} else {
				writeOld(t, path, comic(t, 77))
			}
			for range 2 {
				f.scanFolder(path)
				f.scan()
			}
			if got := f.row(path).MediaItemID; got != item {
				t.Errorf("the file has another entry; the library has %q", f.entries())
			}
			f.wantUsed("after the change", item)
			var title string
			f.one(&title, `SELECT title FROM media_items WHERE id = $1`, item)
			if title != tc.want {
				t.Errorf("the entry is called %q, want %q", title, tc.want)
			}
		})
	}
}

// The name of a home video or a photo is all that says what it is. When the file
// is renamed, the entry is called like it, unless somebody has given it a title.
func TestIntegration_SharedEntry_RenamedVideoIsCalledLikeItsFile(t *testing.T) {
	for _, tc := range []struct {
		name, library, old, renamed string
		title                       string // edited
		want                        string
	}{
		{"home video", "home_video", "MVI_0001.mp4", "Emma's first steps.mp4", "", "Emma's first steps"},
		{"home video, in another folder", "home_video", "Trip/MVI_0001.mp4", "Yellowstone 2024/MVI_0001.mp4", "", "MVI 0001"},
		{"home video with an edited title", "home_video", "MVI_0001.mp4", "Emma's first steps.mp4", "Our girl", "Our girl"},
		{"photo", "photo", "IMG_0001.jpg", "Beach.jpg", "", "Beach"},
		{"photo with an edited title", "photo", "IMG_0001.jpg", "Beach.jpg", "Our girl", "Our girl"},
	} {
		for _, missed := range []bool{false, true} { // by a scan in between
			t.Run(fmt.Sprintf("%s, missed by a scan %v", tc.name, missed), func(t *testing.T) {
				f := newMissingFixture(t, tc.library)
				old := f.write(tc.old)
				f.write("other" + filepath.Ext(tc.old))
				f.scan()
				item := f.row(old).MediaItemID
				f.use(item)
				if tc.title != "" {
					f.rename(item, tc.title, nil)
					f.exec(`UPDATE media_items SET locked_fields = '{summary,title}' WHERE id = $1`, item)
				}
				renamed := filepath.Join(f.root, filepath.FromSlash(tc.renamed))
				if missed {
					away := filepath.Join(f.away, "x")
					f.move(old, away)
					f.scan()
					f.move(away, renamed)
				} else {
					f.move(old, renamed)
				}
				f.scan()
				if got := f.row(renamed).MediaItemID; got != item {
					t.Errorf("the file has another entry; the library has %q", f.entries())
				}
				f.wantUsed("after the rename", item)
				var title string
				f.one(&title, `SELECT title FROM media_items WHERE id = $1`, item)
				if title != tc.want {
					t.Errorf("the entry is called %q, want %q", title, tc.want)
				}
			})
		}
	}
}

// An event's folder has its own videos, and not those that were mixed with them.
func TestIntegration_SharedEntry_EventFolders(t *testing.T) {
	f := newMissingFixture(t, "home_video")
	f.sc = f.newScanner(nil, oneByOne{})
	paths := []string{f.put("Grand Canyon 2023/Day 1.mp4"), f.put("Yellowstone 2024/Day 1.mp4")}
	f.scan()
	in := func(event string) (titles string) {
		f.one(&titles, `SELECT COALESCE(string_agg(mi.title, ', ' ORDER BY mi.title), '') FROM collections c
			JOIN collection_items ci ON ci.collection_id = c.id JOIN media_items mi ON mi.id = ci.media_item_id AND mi.deleted_at IS NULL
			WHERE c.type = 'event_folder' AND c.name = $1`, event)
		return titles
	}
	want := func(when string) {
		t.Helper()
		if a, b := in("Grand Canyon 2023"), in("Yellowstone 2024"); a != "Day 1" || b != "Day 1 · Yellowstone 2024" {
			t.Errorf("%s: the events have %q and %q", when, a, b)
		}
	}
	want("after the scan")
	first, second := f.row(paths[0]).MediaItemID, f.row(paths[1]).MediaItemID
	f.exec(`UPDATE collection_items SET media_item_id = $1 WHERE media_item_id = $2`, first, second)
	f.mix(first, paths[1])
	f.sc = f.newScanner(nil, oneByOne{})
	f.scan()
	want("when an older scanner had mixed them")
}
