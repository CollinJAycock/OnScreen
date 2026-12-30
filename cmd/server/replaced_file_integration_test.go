//go:build integration

// A file is missing, and a different copy of the same film or episode turns up,
// against a real Postgres, through the production adapters, media service and
// scanner:
//
//   - the item that the library still remembers is back for it, with the watch
//     progress and what an admin has changed, also when the metadata or an edit
//     has given it another title since;
//   - only that item: not the show's other seasons, not one that merely has the
//     same title, and none that was deleted in the app.
//
// Run with: go test -tags "dev integration" ./cmd/server/ -run Integration_ReplacedFile
package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/artwork"
	"github.com/onscreen/onscreen/internal/domain/media"
	"github.com/onscreen/onscreen/internal/metadata"
	"github.com/onscreen/onscreen/internal/scanner"
)

// copyOf puts another copy into the library: a file that differs from the one
// that write leaves under that name.
func (f *missingFixture) copyOf(name string) string {
	f.t.Helper()
	path := filepath.Join(f.root, filepath.FromSlash(name))
	switch filepath.Ext(path) {
	case ".cbz":
		writeOld(f.t, path, comic(f.t, 3))
	case ".jpg":
		writeOld(f.t, path, append(photoTestJPEG(f.t, 16, 8), "another copy"...))
	default:
		writeOld(f.t, path, []byte("another copy, "+name))
	}
	return path
}

// track writes a FLAC with these tags. The comment makes each file another one.
func (f *missingFixture) track(name, artist, album, title, number, disc string) string {
	f.t.Helper()
	path := filepath.Join(f.root, filepath.FromSlash(name))
	writeVorbisFLAC(f.t, path, "TITLE="+title, "ARTIST="+artist, "ALBUM="+album, "TRACKNUMBER="+number, "DISCNUMBER="+disc, "COMMENT="+name)
	return path
}

// above returns the items above one: its season and show, say.
func (f *missingFixture) above(item uuid.UUID) (ids []uuid.UUID) {
	f.t.Helper()
	for {
		var parent *uuid.UUID
		f.one(&parent, `SELECT parent_id FROM media_items WHERE id = $1`, item)
		if parent == nil {
			return ids
		}
		ids, item = append(ids, *parent), *parent
	}
}

// rename gives an item the title and year that the metadata or an admin has for it.
func (f *missingFixture) rename(item uuid.UUID, title string, year any) {
	f.t.Helper()
	f.exec(`UPDATE media_items SET title = $2, sort_title = $2, year = $3 WHERE id = $1`, item, title, year)
}

func (f *missingFixture) scanFolder(path string) {
	f.t.Helper()
	if _, err := f.sc.ScanDirectory(context.Background(), f.lib.ID, f.lib.Type, filepath.Dir(path), []string{f.root}); err != nil {
		f.t.Fatal(err)
	}
}

func TestIntegration_ReplacedFile_KeepsItsEntry(t *testing.T) {
	type made struct{ item, top uuid.UUID } // top: its show, say
	edited := func(f *missingFixture, m made) { f.rename(m.item, "Edited", nil) }
	for _, tc := range []struct {
		name, library string
		old           string
		with          []string // go away with it
		other         string   // stays
		as            func(f *missingFixture, m made)
		replacement   string
		folderScan    bool
	}{
		{name: "film", library: "movie",
			old: "Film (2020).mkv", other: "Other (2021).mkv", replacement: "Film (2020) 1080p.mkv"},
		{name: "film, found by the watcher", library: "movie", folderScan: true,
			old: "Film (2020)/Film (2020).mkv", other: "Other (2021).mkv", replacement: "Film.2020.2160p.WEB-DL/Film.2020.2160p.WEB-DL.mkv"},
		{name: "film with punctuation in its title", library: "movie",
			old: "whatever (2024).mkv", other: "Other (2021).mkv", replacement: "Dune.Part.Two.2024.mkv",
			as: func(f *missingFixture, m made) { f.rename(m.item, "Dune: Part Two", 2024) }},
		{name: "film with another title and year in the metadata", library: "movie",
			old: "Film (2020).mkv", other: "Other (2021).mkv", replacement: "Film (2020) 1080p.mkv",
			as: func(f *missingFixture, m made) { f.rename(m.item, "The Movie of the Film", 2019) }},
		{name: "film with an edited title", library: "movie",
			old: "Film (2020).mkv", other: "Other (2021).mkv", replacement: "Film (2020) 1080p.mkv",
			as: func(f *missingFixture, m made) {
				f.rename(m.item, "Our favourite", 2020)
				f.exec(`UPDATE media_items SET locked_fields = '{title}' WHERE id = $1`, m.item)
			}},
		{name: "film named by its original title", library: "movie",
			old: "whatever (2001).mkv", other: "Other (2021).mkv", replacement: "Sen to Chihiro (2001).mkv",
			as: func(f *missingFixture, m made) {
				f.rename(m.item, "Spirited Away", 2001)
				f.exec(`UPDATE media_items SET original_title = 'Sen to Chihiro' WHERE id = $1`, m.item)
			}},
		{name: "film without a year in its names", library: "movie",
			old: "Film.mkv", other: "Other.mkv", replacement: "copy/Film.avi",
			as: func(f *missingFixture, m made) { f.rename(m.item, "Film", 2020) }},
		{name: "film with a name that says nothing, in its own folder", library: "movie",
			old: "Film/movie.avi", other: "Other.mkv", replacement: "Film/movie.mkv",
			as: func(f *missingFixture, m made) { f.rename(m.item, "Film", 2020) }},
		{name: "film with its TMDB id in the folder", library: "movie",
			old: "whatever (2020).mkv", other: "Other (2021).mkv", replacement: "Le Film (2020) {tmdb-42}/Le Film (2020).mkv",
			as: func(f *missingFixture, m made) {
				f.rename(m.item, "The Film", 2020)
				f.exec(`UPDATE media_items SET tmdb_id = 42 WHERE id = $1`, m.item)
			}},
		{name: "episode", library: "show",
			old: "Show/Season 01/Show - S01E01.mkv", other: "Show/Season 01/Show - S01E02.mkv", replacement: "Show/Season 01/Show - S01E01 720p.mkv",
			as: func(f *missingFixture, m made) { f.rename(m.item, "Pilot", nil) }},
		{name: "episode, found by the watcher", library: "show", folderScan: true,
			old: "Show/Season 01/Show - S01E01.mkv", other: "Show/Season 01/Show - S01E02.mkv", replacement: "Show/Season 01/Show.S01E01.720p.mkv"},
		{name: "episode of a show that is gone", library: "show",
			old: "Show/Season 01/Show - S01E01.mkv", with: []string{"Show/Season 02/Show - S02E01.mkv"},
			other: "Other/Season 01/Other - S01E01.mkv", replacement: "Show/Season 01/Show - S01E01 720p.mkv"},
		{name: "episode of a show that is gone, with another title in the metadata", library: "show",
			old: "The Floor US/Season 01/The Floor US - S01E01.mkv", with: []string{"The Floor US/Season 01/The Floor US - S01E02.mkv"},
			other: "Other/Season 01/Other - S01E01.mkv", replacement: "new/The Floor US/The.Floor.US.S01E01.720p.mkv",
			as: func(f *missingFixture, m made) { f.rename(m.top, "The Floor", 2024) }},
		{name: "episode of a show that is gone, with another name for the file", library: "show", folderScan: true,
			old: "Shingeki/Season 01/Shingeki no Kyojin - S01E01.mkv", with: []string{"Shingeki/Season 01/Shingeki no Kyojin - S01E02.mkv"},
			other: "Other/Season 01/Other - S01E01.mkv", replacement: "AoT/Attack.on.Titan.S01E01.720p.mkv",
			as: func(f *missingFixture, m made) { f.rename(m.top, "Attack on Titan", 2013) }},
		{name: "anime episode of a show that is gone", library: "anime",
			old: "[Group] Mushishi-01 [BD].mkv", with: []string{"[Group] Mushishi-02 [BD].mkv"},
			other: "[Group] Other-01 [BD].mkv", replacement: "Mushishi/Mushishi - 01 [720p].mkv",
			as: func(f *missingFixture, m made) { f.rename(m.top, "Mushi-Shi", 2005) }},
		{name: "music video", library: "music",
			old: "Artist/Artist - Video.mp4", other: "Other/Other - Video.mp4", replacement: "new/Artist/Artist - Video.mkv"},
		{name: "music video in another format", library: "music",
			old: "Artist/Artist - Video.mp4", other: "Other/Other - Video.mp4", replacement: "Artist/Artist - Video.mkv", as: edited},
		{name: "track in another format", library: "music",
			old: "Artist/Album/01 Track.flac", other: "Other/Album/01 Track 1.flac", replacement: "Artist/Album/01 Track.mp3"},
		{name: "audiobook in one file", library: "audiobook",
			old: "Author/Book.m4b", other: "Other/Other Book.m4b", replacement: "Author/Book.mp3", as: edited},
		{name: "audiobook in chapters", library: "audiobook",
			old: "Author/Book/01.mp3", with: []string{"Author/Book/02.mp3"}, other: "Other/Other Book/01 .mp3", replacement: "Author/Book/01.m4a", as: edited},
		{name: "podcast episode", library: "podcast",
			old: "Cast/2024-05-01 Episode.mp3", other: "Other/2024-05-02 Episode.mp3", replacement: "Cast/2024-05-01 Episode.m4a", as: edited},
		{name: "comic", library: "book",
			old: "Comic 01.cbz", other: "Another Comic 02.cbz", replacement: "comics/Comic_01.cbz"},
		{name: "comic in another format", library: "book",
			old: "Comic 01.cbz", other: "Another Comic 02.cbz", replacement: "Comic 01.cbr", as: edited},
		{name: "home video, encoded again", library: "home_video",
			old: "2024-05-01 Birthday.mp4", other: "2024-05-02 Beach.mp4", replacement: "2024-05-01 Birthday.mkv", as: edited},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newMissingFixture(t, tc.library)
			if tc.library == "audiobook" {
				f.noCoverLookups("Author", "Book", "Other", "Other Book")
			}
			old := f.write(tc.old)
			for _, name := range tc.with {
				f.write(name)
			}
			f.write(tc.other)
			f.scan()
			f.scan()
			item := f.row(old).MediaItemID
			parents := f.above(item)
			m := made{item: item, top: item}
			if len(parents) > 0 {
				m.top = parents[len(parents)-1]
			}
			if tc.as != nil {
				tc.as(f, m)
			}
			f.use(item)
			for _, id := range parents {
				f.exec(`UPDATE media_items SET summary = 'edited' WHERE id = $1`, id)
			}

			back := f.takeAway(old)
			for _, name := range tc.with {
				f.takeAway(filepath.Join(f.root, filepath.FromSlash(name)))
			}
			f.scan()
			if got := f.listed(f.lib.ID); len(got) != 1 {
				t.Fatalf("while the file is away the library has %q, want one item", got)
			}
			replacement := f.copyOf(tc.replacement)
			if tc.folderScan {
				f.scanFolder(replacement)
			} else {
				f.scan()
			}
			if got := f.row(replacement).MediaItemID; got != item {
				t.Errorf("the new copy is on item %v, want %v; the library has %q", got, item, f.listed(f.lib.ID))
			}
			f.wantUsed("with the new copy", item)
			if got := f.above(f.row(replacement).MediaItemID); !slices.Equal(got, parents) {
				t.Errorf("the new copy is below %v, want %v", got, parents)
			}
			for _, id := range parents {
				var live bool
				f.one(&live, `SELECT deleted_at IS NULL AND summary = 'edited' FROM media_items WHERE id = $1`, id)
				if !live {
					t.Errorf("item %v above it isn't back as it was", id)
				}
			}
			if got := f.listed(f.lib.ID); len(got) != 2 {
				t.Errorf("the library has %q, want the new copy and the other one", got)
			}
			f.scan()
			f.wantUsed("after another scan", item)

			// The old file is a second version when it turns up after all.
			back()
			f.scan()
			if a, b := f.row(old), f.row(replacement); a.MediaItemID != item || b.MediaItemID != item || a.Status != "active" || b.Status != "active" {
				t.Errorf("with both files there, the old one is on %v (%s) and the new one on %v (%s), want both on %v",
					a.MediaItemID, a.Status, b.MediaItemID, b.Status, item)
			}
			f.wantUsed("with both files", item)
			if got := f.listed(f.lib.ID); len(got) != 2 {
				t.Errorf("with both files the library has %q, want two items", got)
			}
		})
	}
}

// Another file that merely resembles a missing one is a new item, and the
// missing one's stays where it is: hidden, and as it was.
func TestIntegration_ReplacedFile_IsSomethingElse(t *testing.T) {
	for _, tc := range []struct {
		name, library string
		old, other    string
		as            func(f *missingFixture, item uuid.UUID)
		gone          func(f *missingFixture, item uuid.UUID) // once it is missing
		next          string
		apart         bool // it is another show
	}{
		{name: "film with that title, of another year", library: "movie",
			old: "Film (2020).mkv", other: "Other (2021).mkv", next: "Film (1984).mkv"},
		{name: "film with that title and year, but another TMDB id", library: "movie",
			old: "Film (2020).mkv", other: "Other (2021).mkv", next: "Film (2020) {tmdb-7}/Film (2020).mkv",
			as: func(f *missingFixture, item uuid.UUID) {
				f.exec(`UPDATE media_items SET tmdb_id = 42 WHERE id = $1`, item)
			}},
		{name: "film with a name that says nothing", library: "movie",
			old: "Film/movie.mkv", other: "Other (2021).mkv", next: "Another Film/movie.mkv",
			as: func(f *missingFixture, item uuid.UUID) { f.rename(item, "Film", 2020) }},
		{name: "film deleted in the app", library: "movie",
			old: "Film (2020).mkv", other: "Other (2021).mkv", next: "Film (2020) 1080p.mkv",
			as: func(f *missingFixture, item uuid.UUID) { f.deleteInApp(item) }},
		{name: "film that has been missing for too long", library: "movie",
			old: "Film (2020).mkv", other: "Other (2021).mkv", next: "Film (2020) 1080p.mkv",
			gone: func(f *missingFixture, _ uuid.UUID) {
				f.exec(`UPDATE media_files SET missing_since = missing_since - INTERVAL '31 days' WHERE status = 'missing'`)
				f.scan()
			}},
		{name: "episode with another number and the same title", library: "show",
			old: "Show/Season 01/Show - S01E01.mkv", other: "Show/Season 01/Show - S01E02.mkv", next: "Show/Season 01/Show - S01E03.mkv",
			as: func(f *missingFixture, item uuid.UUID) { f.rename(item, "Episode 3", nil) }},
		{name: "episode with that number in another season", library: "show",
			old: "Show/Season 01/Show - S01E01.mkv", other: "Show/Season 02/Show - S02E02.mkv", next: "Show/Season 02/Show - S02E01.mkv"},
		{name: "show in a folder for everything new", library: "show",
			old: "incoming/Show - S01E01.mkv", other: "Other/Season 01/Other - S01E01.mkv", next: "incoming/Another Show - S01E01.mkv", apart: true},
		{name: "home video of another year", library: "home_video",
			old: "2023-05-01 Birthday.mp4", other: "2024-05-02 Beach.mp4", next: "2024-05-01 Birthday.mp4"},
		{name: "home video with the camera's name for it", library: "home_video",
			old: "2023/MVI_0001.mp4", other: "2024/Beach.mp4", next: "2024/MVI_0001.mkv"},
		{name: "photo with the camera's name for it", library: "photo",
			old: "2023/IMG_0001.jpg", other: "2024/IMG_0002.jpg", next: "2024/IMG_0001.jpg"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newMissingFixture(t, tc.library)
			old := f.write(tc.old)
			f.write(tc.other)
			f.scan()
			item := f.row(old).MediaItemID
			f.use(item)
			f.takeAway(old)
			if tc.as != nil {
				tc.as(f, item)
			}
			f.scan()
			if tc.gone != nil {
				tc.gone(f, item)
			}
			next := f.copyOf(tc.next)
			f.scan()
			if got := f.row(next).MediaItemID; got == item {
				t.Errorf("the new file is on the item of the missing one; the library has %q", f.listed(f.lib.ID))
			}
			for _, id := range append(f.above(item), item) {
				var kind string
				var live, alone bool
				f.one(&kind, `SELECT type FROM media_items WHERE id = $1`, id)
				f.one(&live, `SELECT deleted_at IS NULL FROM media_items WHERE id = $1`, id)
				f.one(&alone, `SELECT NOT EXISTS (SELECT 1 FROM media_items WHERE parent_id = $1 AND deleted_at IS NULL)`, id)
				if live && alone {
					t.Errorf("the %s of the missing file is back; the library has %q", kind, f.listed(f.lib.ID))
				}
			}
			if slices.Contains(f.above(f.row(next).MediaItemID), item) {
				t.Error("the new file is below the missing one's item")
			}
			if tc.apart && f.above(f.row(next).MediaItemID)[1] == f.above(item)[1] {
				t.Errorf("the new file is in the missing one's show; the library has %q", f.listed(f.lib.ID))
			}
		})
	}
}

// deleteInApp does what Delete does in the app.
func (f *missingFixture) deleteInApp(item uuid.UUID) {
	f.t.Helper()
	if err := (&subtreeDeleter{q: f.q}).SoftDeleteSubtree(context.Background(), item); err != nil {
		f.t.Fatal(err)
	}
}

func TestIntegration_ReplacedFile_Tracks(t *testing.T) {
	const artist, album = "Artist", "Album"
	f := newMissingFixture(t, "music")
	var songs []string
	for _, s := range [][3]string{{"First", "1", "1"}, {"Interlude", "2", "1"}, {"Third", "3", "1"}, {"Interlude", "4", "1"}, {"First", "1", "2"}, {"Edited", "5", "1"}} {
		songs = append(songs, f.track("Artist/Album/"+s[2]+"-0"+s[1]+".flac", artist, album, s[0]+" "+s[1], s[1], s[2]))
	}
	for i := range 6 {
		f.track("Other/Other/"+string(rune('1'+i))+".flac", "Other", "Other", "Song "+string(rune('A'+i)), string(rune('1'+i)), "1")
	}
	f.scan()
	items := make([]uuid.UUID, len(songs))
	for i, path := range songs {
		items[i] = f.row(path).MediaItemID
		if slices.Contains(items[:i], items[i]) {
			t.Fatalf("two of the songs are one item already: %q", f.listed(f.lib.ID))
		}
		f.use(items[i])
	}
	above := f.above(items[0])
	f.rename(items[5], "My favourite", nil)
	for _, path := range songs {
		f.takeAway(path)
	}
	f.scan()

	is := func(what, path string, want int) {
		t.Helper()
		if got := slices.Index(items, f.row(path).MediaItemID); got != want {
			t.Errorf("%s is on item %d, want %d", what, got, want)
		}
	}
	// Disc 2 comes first, so that nothing else is there yet.
	disc2 := f.track("new/d2t1.flac", artist, album, "First 1", "1", "2")
	f.scan()
	is("track 1 of disc 2", disc2, 4)
	disc1 := f.track("new/d1t1.flac", artist, album, "First 1", "1", "1")
	third := f.track("new/d1t3.flac", artist, album, "Bonus", "3", "1")
	named := f.track("Artist/Album/1-05.mp3.flac", artist, album, "Edited 5", "5", "1")
	f.scan()
	is("track 1 of disc 1", disc1, 0)
	is("another song with the number of a missing one", third, -1)
	is("a song whose title was edited, under another name", named, -1)
	if got := f.above(f.row(disc1).MediaItemID); !slices.Equal(got, above) {
		t.Errorf("the tracks are below %v, want the album and artist they had, %v", got, above)
	}
	f.wantUsed("track 1 of disc 1", items[0])
	f.wantUsed("track 1 of disc 2", items[4])
}

// A show that is back for one episode doesn't bring the others along.
func TestIntegration_ReplacedFile_OthersStayHidden(t *testing.T) {
	f := newMissingFixture(t, "show")
	names := []string{"Show/Season 01/Show - S01E01.mkv", "Show/Season 01/Show - S01E02.mkv", "Show/Season 02/Show - S02E01.mkv"}
	for _, name := range names {
		f.write(name)
	}
	for _, name := range []string{"S01E01", "S01E02", "S01E03", "S01E04"} {
		f.write("Other/Season 01/Other - " + name + ".mkv")
	}
	f.scan()
	show := f.above(f.row(filepath.Join(f.root, filepath.FromSlash(names[0]))).MediaItemID)[1]
	f.exec(`UPDATE media_items SET summary = 'edited' WHERE id = $1`, show)
	var backs []func()
	for _, name := range names {
		backs = append(backs, f.takeAway(filepath.Join(f.root, filepath.FromSlash(name))))
	}
	f.scan()

	others := []string{"Episode 1 [Other - S01E01.mkv]", "Episode 2 [Other - S01E02.mkv]", "Episode 3 [Other - S01E03.mkv]", "Episode 4 [Other - S01E04.mkv]"}
	want := func(when string, more ...string) {
		t.Helper()
		f.wantListed(when, f.lib.ID, slices.Sorted(slices.Values(append(more, others...)))...)
		var below int
		f.one(&below, `SELECT count(*) FROM media_items WHERE parent_id = $1 AND deleted_at IS NULL`, show)
		if below != 1 {
			t.Errorf("%s: the show has %d seasons, want one", when, below)
		}
	}
	// Also for one that the library never had.
	fourth := f.copyOf("Show/Season 01/Show - S01E04.mkv")
	f.scan()
	want("with an episode that is new", "Episode 4 [Show - S01E04.mkv]")
	if got := f.above(f.row(fourth).MediaItemID)[1]; got != show {
		t.Errorf("the new episode is below show %v, want %v", got, show)
	}
	f.copyOf("Show/Season 01/Show - S01E02 720p.mkv")
	f.scan()
	want("with another copy of one episode", "Episode 2 [Show - S01E02 720p.mkv]", "Episode 4 [Show - S01E04.mkv]")

	// The rest is still remembered.
	for _, back := range backs {
		back()
	}
	f.scan()
	f.wantListed("with the old files too", f.lib.ID, slices.Sorted(slices.Values(append([]string{
		"Episode 1 [Show - S01E01.mkv]", "Episode 2 [Show - S01E02 720p.mkv, Show - S01E02.mkv]", "Episode 4 [Show - S01E04.mkv]", "Episode 1 [Show - S02E01.mkv]"}, others...)))...)
}

// Only the library that had the file remembers its item.
func TestIntegration_ReplacedFile_InAnotherLibrary(t *testing.T) {
	f := newMissingFixture(t, "movie")
	old := f.write("Film (2020).mkv")
	f.write("Other (2021).mkv")
	f.scan()
	item := f.row(old).MediaItemID
	f.takeAway(old)
	f.scan()
	other := f.library("Kids", t.TempDir())
	next := filepath.Join(other.ScanPaths[0], "Film (2020).mkv")
	writeOld(t, next, []byte("another copy"))
	f.scanAs(other, other.ScanPaths...)
	if f.row(next).MediaItemID == item {
		t.Error("the film in the new library is on the old library's item")
	}
	f.wantListed("the old library", f.lib.ID, "Other [Other (2021).mkv]")
	f.wantListed("the new library", other.ID, "Film [Film (2020).mkv]")
}

// Another "News" is another recording, and a file that somebody puts into the
// recordings' folder isn't one.
func TestIntegration_ReplacedFile_Recordings(t *testing.T) {
	f := newDVRLibraryFixture(t)
	news, quiz := f.record("News", "", 0, 0, evening(0)), f.record("Quiz", "", 0, 0, evening(0))
	f.finish(news)
	f.finish(quiz)
	settle(t, news, quiz)
	f.scan()
	item := f.linked(news)
	m := &missingFixture{sizeFixture: f.sizeFixture, away: t.TempDir()}
	back := m.takeAway(news.path)
	f.scan()
	put := m.copyOf("News.mkv")
	f.scan()
	if f.row(put).MediaItemID == item {
		t.Error("the missing recording's item is back for a file that was put there")
	}
	m.takeAway(put)
	f.scan()
	next := f.record("News", "", 0, 0, evening(1))
	f.finish(next)
	settle(t, next)
	f.scan()
	if f.linked(next) == item {
		t.Error("the missing recording's item is back for the next recording")
	}
	back()
	f.scan()
	f.wantOwnItems("with the recording back", news, quiz, next)
}

// provider is a metadata provider that finds something for every title, and has
// a picture for everything.
type provider struct {
	metadata.Agent
	titles *[]string // by id
}

// titlesMu guards the titles of all providers: a scan looks several up at once.
var titlesMu sync.Mutex

func (p provider) id(title string) int {
	titlesMu.Lock()
	defer titlesMu.Unlock()
	if i := slices.Index(*p.titles, title); i >= 0 {
		return i
	}
	*p.titles = append(*p.titles, title)
	return len(*p.titles) - 1
}
func (p provider) SearchMovie(ctx context.Context, title string, _ int) (*metadata.MovieResult, error) {
	return p.RefreshMovie(ctx, p.id(title))
}
func (p provider) title(id int) string {
	titlesMu.Lock()
	defer titlesMu.Unlock()
	if id < 0 || id >= len(*p.titles) {
		return ""
	}
	return (*p.titles)[id]
}
func (p provider) RefreshMovie(_ context.Context, id int) (*metadata.MovieResult, error) {
	title := p.title(id)
	if title == "" {
		return nil, fmt.Errorf("movie %d: 404", id)
	}
	return &metadata.MovieResult{TMDBID: id, Title: title, Year: 2020, Summary: "about " + title, PosterURL: "poster", FanartURL: "fanart"}, nil
}
func (p provider) SearchTV(ctx context.Context, title string, _ int) (*metadata.TVShowResult, error) {
	return p.RefreshTV(ctx, p.id(title))
}
func (p provider) RefreshTV(_ context.Context, id int) (*metadata.TVShowResult, error) {
	title := p.title(id)
	if title == "" {
		return nil, fmt.Errorf("show %d: 404", id)
	}
	return &metadata.TVShowResult{TMDBID: id, Title: title, Summary: "about " + title, PosterURL: "poster", FanartURL: "fanart"}, nil
}
func (provider) GetSeason(_ context.Context, _, season int) (*metadata.SeasonResult, error) {
	return &metadata.SeasonResult{Number: season, Name: fmt.Sprintf("Season %d", season), PosterURL: "poster"}, nil
}
func (provider) GetEpisode(_ context.Context, _, season, episode int) (*metadata.EpisodeResult, error) {
	return &metadata.EpisodeResult{SeasonNum: season, EpisodeNum: episode, Title: fmt.Sprintf("Episode %d", episode), Summary: "s", ThumbURL: "thumb"}, nil
}
func (provider) SearchArtist(context.Context, string) (*metadata.ArtistResult, error) {
	return &metadata.ArtistResult{ThumbURL: "poster"}, nil
}
func (provider) SearchAlbums(context.Context, string, string) ([]metadata.AlbumResult, error) {
	return []metadata.AlbumResult{{ThumbURL: "poster", Description: "d"}}, nil
}

// pictures answers each download with a picture.
type pictures struct{}

func (pictures) RoundTrip(r *http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("a picture")), Request: r}, nil
}

// The pictures lie beside the files, so they went with the drive. The items that
// are back get new ones: those of the film that they are, also if an admin has
// given it another title.
func TestIntegration_ReplacedFile_PicturesAreGoneToo(t *testing.T) {
	for _, tc := range []struct {
		library, old, other, replacement string
		itself                           bool // the old file is back, but elsewhere
	}{
		{"movie", "Film (2020)/Film (2020).mkv", "Other (2021)/Other (2021).mkv", "new/Film (2020)/Film (2020) 720p.mkv", false},
		{"show", "Show/Season 01/Show - S01E01.mkv", "Other/Season 01/Other - S01E01.mkv", "new/Show/Season 01/Show - S01E01 720p.mkv", false},
		{"music", "Artist/Album/01 Track.flac", "Other/Album/01 Track 1.flac", "new/Artist/Album/1.flac", false},
		{"movie", "Film (2020)/Film (2020).mkv", "Other (2021)/Other (2021).mkv", "new/Film (2020)/Film (2020).mkv", true},
		{"show", "Show/Season 01/Show - S01E01.mkv", "Other/Season 01/Other - S01E01.mkv", "new/Show/Season 01/Show - S01E01.mkv", true},
		{"music", "Artist/Album/01 Track.flac", "Other/Album/01 Track 1.flac", "new/Artist/Album/1.flac", true},
	} {
		t.Run(fmt.Sprintf("%s, the old file itself %v", tc.library, tc.itself), func(t *testing.T) {
			f := newMissingFixture(t, tc.library)
			logger := slog.New(slog.NewTextHandler(io.Discard, nil))
			svc := media.NewService(&mediaAdapter{q: f.q}, &mediaAdapter{q: f.q}, logger)
			tmdb := provider{titles: &[]string{"no id"}}
			enricher := scanner.NewEnricher(func() metadata.Agent { return tmdb },
				artwork.New(t.TempDir()).WithHTTPClient(&http.Client{Transport: pictures{}}), svc, func() []string { return []string{f.root} }, logger)
			enricher.SetMusicAgentFn(func() metadata.MusicAgent { return tmdb })
			f.sc = scanner.New(svc, enricher, oneByOne{}, logger)

			old := f.write(tc.old)
			f.write(tc.other)
			f.scan()
			item := f.row(old).MediaItemID
			items := append(f.above(item), item)
			want := func(when string) {
				t.Helper()
				for _, id := range items {
					var kind string
					var paths []*string
					f.one(&kind, `SELECT type FROM media_items WHERE id = $1`, id)
					f.one(&paths, `SELECT ARRAY[poster_path, fanart_path, thumb_path] FROM media_items WHERE id = $1`, id)
					has := 0
					for _, rel := range paths {
						if rel == nil {
							continue
						}
						if _, err := os.Stat(filepath.Join(f.root, filepath.FromSlash(*rel))); err != nil {
							t.Errorf("%s: a picture of the %s isn't there: %s", when, kind, *rel)
						}
						has++
					}
					if has == 0 && kind != "track" {
						t.Errorf("%s: the %s has no picture", when, kind)
					}
				}
			}
			want("at first")
			top := items[max(0, len(items)-2)]
			if tc.library != "music" { // tags say which album it is
				f.exec(`UPDATE media_items SET title = 'Our favourite', locked_fields = '{title}' WHERE id = $1`, top)
			}
			about := func() (s string) {
				f.one(&s, `SELECT concat_ws(' ', title, tmdb_id, summary) FROM media_items WHERE id = $1`, top)
				return s
			}
			before := about()

			// The drive, as it were.
			drive := filepath.Join(f.root, strings.Split(tc.old, "/")[0])
			f.move(drive, filepath.Join(f.away, "drive"))
			f.scan()
			// Long after these items were looked up, as it usually is.
			f.exec(`UPDATE media_items SET last_enrich_attempted_at = NOW() - INTERVAL '30 days'`)
			switch {
			case tc.itself:
				name := strings.TrimPrefix(tc.old, filepath.Base(drive))
				f.move(filepath.Join(f.away, "drive", filepath.FromSlash(name)), filepath.Join(f.root, filepath.FromSlash(tc.replacement)))
			case tc.library == "music":
				f.track(tc.replacement, "Artist", "Album", "01 Track.flac", "1", "1")
			default:
				f.copyOf(tc.replacement)
			}
			f.scan()
			if got := f.row(filepath.Join(f.root, filepath.FromSlash(tc.replacement))).MediaItemID; got != item {
				t.Fatalf("the new copy is on item %v, want %v", got, item)
			}
			want("with the new copy")
			if after := about(); after != before {
				t.Errorf("with the new copy the item is %q, want %q", after, before)
			}
		})
	}
}

// oneByOne has a scan go through the files in order.
type oneByOne struct{}

func (oneByOne) ScanFileConcurrency() int    { return 1 }
func (oneByOne) ScanLibraryConcurrency() int { return 1 }

// A whole library is there again at once, as other copies, some of them twice.
func TestIntegration_ReplacedFile_ManyAtOnce(t *testing.T) {
	f := newMissingFixture(t, "show")
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	svc := media.NewService(&mediaAdapter{q: f.q}, &mediaAdapter{q: f.q}, logger)
	f.sc = scanner.New(svc, nil, manyReaders{}, logger)
	const shows, seasons, episodes = 4, 2, 8
	each := func(fn func(show, season, episode int)) {
		for sh := range shows {
			for se := range seasons {
				for ep := range episodes {
					fn(sh+1, se+1, ep+1)
				}
			}
		}
	}
	name := func(show, season, episode int, more string) string {
		return fmt.Sprintf("Show %c/Season %02d/Show %c - S%02dE%02d%s.mkv", 'A'+show, season, 'A'+show, season, episode, more)
	}
	items := map[string]uuid.UUID{}
	each(func(sh, se, ep int) { f.write(name(sh, se, ep, "")) })
	for i := range 2 * shows * seasons * episodes { // so that the scan doesn't take it for a drive that is away
		f.write(fmt.Sprintf("Other/Season 01/Other - S01E%03d.mkv", i+1))
	}
	f.scan()
	each(func(sh, se, ep int) {
		n := name(sh, se, ep, "")
		items[n] = f.row(filepath.Join(f.root, filepath.FromSlash(n))).MediaItemID
	})
	// Two of the shows have another title in the metadata.
	for sh := 1; sh <= 2; sh++ {
		f.rename(f.above(items[name(sh, 1, 1, "")])[1], fmt.Sprintf("Renamed %d", sh), 2020)
	}
	var live int
	count := func() (n int) {
		f.one(&n, `SELECT count(*) FROM media_items WHERE deleted_at IS NULL`)
		return n
	}
	live = count()
	for round := range 3 {
		each(func(sh, se, ep int) {
			for _, more := range []string{"", fmt.Sprintf(" copy %d", round-1), fmt.Sprintf(" copy %d b", round-1)} {
				path := filepath.Join(f.root, filepath.FromSlash(name(sh, se, ep, more)))
				if _, err := os.Stat(path); err == nil {
					f.takeAway(path)
				}
			}
		})
		f.scan()
		if got := count(); got != live-shows*(1+seasons*(1+episodes)) {
			t.Fatalf("round %d: %d items are left, want the other show's", round, got)
		}
		each(func(sh, se, ep int) {
			f.copyOf(name(sh, se, ep, fmt.Sprintf(" copy %d", round)))
			if ep%2 == 0 {
				f.copyOf(name(sh, se, ep, fmt.Sprintf(" copy %d b", round)))
			}
		})
		f.scan()
		if got := count(); got != live {
			t.Errorf("round %d: %d items, want %d", round, got, live)
		}
		wrong := 0
		each(func(sh, se, ep int) {
			path := filepath.Join(f.root, filepath.FromSlash(name(sh, se, ep, fmt.Sprintf(" copy %d", round))))
			if f.row(path).MediaItemID != items[name(sh, se, ep, "")] {
				wrong++
			}
		})
		if wrong != 0 {
			t.Errorf("round %d: %d of %d episodes have another item", round, wrong, len(items))
		}
	}
}

type manyReaders struct{}

func (manyReaders) ScanFileConcurrency() int    { return 32 }
func (manyReaders) ScanLibraryConcurrency() int { return 1 }

// Once the grace period is over the old file is forgotten, and the item goes on
// with the new one.
func TestIntegration_ReplacedFile_OldFileIsForgotten(t *testing.T) {
	f := newMissingFixture(t, "movie")
	old := f.write("Film (2020).mkv")
	f.write("Other (2021).mkv")
	f.scan()
	item := f.row(old).MediaItemID
	f.use(item)
	f.takeAway(old)
	f.scan()
	f.copyOf("Film (2020) 1080p.mkv")
	f.scan()
	f.exec(`UPDATE media_files SET missing_since = missing_since - INTERVAL '31 days' WHERE status = 'missing'`)
	f.scan()
	if f.known(old) {
		t.Error("the old file is still known")
	}
	f.wantUsed("with the new copy", item)
	f.wantListed("with the new copy", f.lib.ID, "Film [Film (2020) 1080p.mkv]", "Other [Other (2021).mkv]")
}

// A file is renamed or replaced between two scans, as Radarr does it with a
// better copy, and no scan has seen it missing. The entry stays, also when it
// has another title than the file's name says.
func TestIntegration_ReplacedFile_BetweenTwoScans(t *testing.T) {
	other := func(title string, year any) func(f *missingFixture, top uuid.UUID) {
		return func(f *missingFixture, top uuid.UUID) { f.rename(top, title, year) }
	}
	for _, tc := range []struct {
		name, library string
		old           []string
		replacement   []string
		stays         string
		as            func(f *missingFixture, top uuid.UUID)
	}{
		{name: "film", library: "movie", as: other("Film", 2020),
			old: []string{"Film (2020)/Film (2020) 720p.mkv"}, replacement: []string{"Film (2020)/Film (2020) 1080p.mkv"}, stays: "Other (2021).mkv"},
		{name: "film with an edited title", library: "movie", as: other("Our favourite", 2020),
			old: []string{"Film (2020)/Film (2020) 720p.mkv"}, replacement: []string{"Film (2020)/Film (2020) 1080p.mkv"}, stays: "Other (2021).mkv"},
		{name: "film with another year in the metadata, in a new folder", library: "movie", as: other("The Movie of the Film", 2019),
			old: []string{"Film (2020) 720p/Film (2020) 720p.mkv"}, replacement: []string{"Film (2020) 1080p/Film.2020.1080p.mkv"}, stays: "Other (2021).mkv"},
		{name: "film with a name that says nothing", library: "movie", as: other("Film", 2020),
			old: []string{"Film/movie.avi"}, replacement: []string{"Film/movie.mkv"}, stays: "Other (2021).mkv"},
		{name: "show with another title in the metadata, in a new folder", library: "show", as: other("The Floor", 2024),
			old:         []string{"The Floor US/Season 01/The Floor US - S01E01.mkv", "The Floor US/Season 01/The Floor US - S01E02.mkv"},
			replacement: []string{"new/The Floor US/The.Floor.US.S01E01.1080p.mkv", "new/The Floor US/The.Floor.US.S01E02.1080p.mkv"}, stays: "Other/Season 01/Other - S01E01.mkv"},
		{name: "home video with an edited title", library: "home_video", as: other("Emma is five", nil),
			old: []string{"2024-05-01 Birthday.avi"}, replacement: []string{"2024-05-01 Birthday.mp4"}, stays: "2024-05-02 Beach.mp4"},
		{name: "comic with an edited title", library: "book", as: other("The first one", nil),
			old: []string{"Comic 01.cbr"}, replacement: []string{"Comic 01.cbz"}, stays: "Another Comic 02.cbz"},
	} {
		for _, itself := range []bool{false, true} { // renamed, or another copy
			for _, folderScan := range []bool{false, true} {
				if itself && filepath.Ext(tc.old[0]) != filepath.Ext(tc.replacement[0]) {
					continue
				}
				t.Run(fmt.Sprintf("%s, renamed %v, folder scan %v", tc.name, itself, folderScan), func(t *testing.T) {
					f := newMissingFixture(t, tc.library)
					at := func(name string) string { return filepath.Join(f.root, filepath.FromSlash(name)) }
					f.write(tc.stays)
					for _, name := range tc.old {
						f.write(name)
					}
					f.scan()
					var items, files []uuid.UUID
					for _, name := range tc.old {
						row := f.row(at(name))
						items, files = append(items, row.MediaItemID), append(files, row.ID)
						f.use(row.MediaItemID)
					}
					top := items[0]
					if above := f.above(top); len(above) > 0 {
						top = above[len(above)-1]
					}
					tc.as(f, top)

					for i, name := range tc.old {
						if itself {
							f.move(at(name), at(tc.replacement[i]))
							continue
						}
						f.takeAway(at(name))
						f.copyOf(tc.replacement[i])
					}
					check := func(when string) {
						t.Helper()
						for i, name := range tc.replacement {
							row := f.row(at(name))
							if row.MediaItemID != items[i] {
								t.Errorf("%s: %s is on item %v, want %v; the library has %q", when, name, row.MediaItemID, items[i], f.listed(f.lib.ID))
							}
							if itself && row.ID != files[i] {
								t.Errorf("%s: the renamed file has a new row", when)
							}
							f.wantUsed(when, items[i])
							var versions int
							f.one(&versions, `SELECT count(*) FROM media_files WHERE media_item_id = $1 AND status = 'active'`, items[i])
							if versions != 1 {
								t.Errorf("%s: %d versions to play, want the new one", when, versions)
							}
						}
						if above := f.above(f.row(at(tc.replacement[0])).MediaItemID); len(above) > 0 && above[len(above)-1] != top {
							t.Errorf("%s: the episodes are in another show; the library has %q", when, f.listed(f.lib.ID))
						}
					}
					if folderScan {
						for _, name := range tc.replacement {
							f.scanFolder(at(name))
						}
						check("after the folder scan")
					}
					f.scan()
					check("after the full scan")
					if got := f.listed(f.lib.ID); len(got) != len(tc.old)+1 {
						t.Errorf("the library has %q", got)
					}
				})
			}
		}
	}
}

// A file is replaced under its own name, or an admin has all files read again. It
// stays on its entry, whatever that and those above it are called by now, in every
// type of library.
func TestIntegration_ReplacedFile_UnderItsName(t *testing.T) {
	edit := func(level int, title string) func(f *missingFixture, chain []uuid.UUID) {
		return func(f *missingFixture, chain []uuid.UUID) {
			f.rename(chain[level], title, nil)
			f.exec(`UPDATE media_items SET locked_fields = '{title}' WHERE id = $1`, chain[level])
		}
	}
	matched := func(title string, year any, id string) func(f *missingFixture, chain []uuid.UUID) {
		return func(f *missingFixture, chain []uuid.UUID) {
			f.rename(chain[0], title, year)
			f.exec(`UPDATE media_items SET `+id+` = 42 WHERE id = $1`, chain[0])
		}
	}
	for _, tc := range []struct {
		name, library string
		file          taggedFile
		as            func(f *missingFixture, chain []uuid.UUID) // the item and those above it
	}{
		{"film with an edited title", "movie", plain("Film (2020)/Film (2020).mkv")[0], edit(0, "Our favourite")},
		{"film with another title and year in the metadata", "movie", plain("Film (2020)/Film (2020).mkv")[0], matched("The Movie of the Film", 2019, "tmdb_id")},
		{"film with another year in the metadata", "movie", plain("Film (2020)/Film (2020).mkv")[0], matched("Film", 2019, "tmdb_id")},
		{"comic with an edited title", "book", plain("Batman/01.cbz")[0], edit(0, "The first one")},
		{"manga with its title in the metadata", "manga", plain("Shingeki/Shingeki v01.cbz")[0], matched("Attack on Titan", nil, "anilist_id")},
		{"home video", "home_video", plain("2024-05-01 Birthday.mp4")[0], edit(0, "Emma is five")},
		{"episode", "show", plain("Show/Season 01/Show - S01E01.mkv")[0], edit(0, "Pilot")},
		{"episode of a show with an edited title", "show", plain("Show/Season 01/Show - S01E01.mkv")[0], edit(2, "Our show")},
		{"video without a number in a show library", "show", plain("Making of.mkv")[0], edit(0, "Behind the scenes")},
		{"podcast episode with a title from a feed", "podcast", plain("Cast/2024-05-01 e1.mp3")[0], func(f *missingFixture, chain []uuid.UUID) { f.rename(chain[0], "The first one", nil) }},
		{"podcast with an edited title", "podcast", plain("Cast/2024-05-01 e1.mp3")[0], edit(1, "Our podcast")},
		{"music video", "music", plain("Artist/Artist - Video.mp4")[0], edit(0, "Live in Berlin")},
		{"music video of an artist with an edited name", "music", plain("Artist/Artist - Video.mp4")[0], edit(1, "The Artist")},
		{"song", "music", song("Artist/Album/03.flac", "Song", 3), edit(0, "Our song")},
		{"song without a number", "music", taggedFile{"Artist/Album/a.flac", []string{"ARTIST=Artist", "ALBUM=Album", "TITLE=Song"}}, edit(0, "Our song")},
		{"audiobook in one file", "audiobook", chapter("Author/Book.flac", "Book", 0), edit(0, "Our book")},
		{"audiobook in one file, of an author with an edited name", "audiobook", chapter("Author/Book.flac", "Book", 0), edit(1, "The Author")},
		{"chapter", "audiobook", chapter("Author/Book/01.flac", "The Road", 1), edit(0, "On the road")},
		{"chapter of a book with an edited title", "audiobook", chapter("Author/Book/01.flac", "The Road", 1), edit(1, "Our book")},
		{"chapter of a book in a series, of an author with an edited name", "audiobook", chapter("Author/Series/Book/01.flac", "The Road", 1), edit(3, "The Author")},
	} {
		for _, how := range []string{"full scan", "folder scan", "all read again"} {
			t.Run(tc.name+", "+how, func(t *testing.T) {
				f := newMissingFixture(t, tc.library)
				if tc.library == "audiobook" {
					f.noCoverLookups("Author", "Book")
				}
				path := f.put(tc.file.name, tc.file.tags...)
				f.scan()
				row := f.row(path)
				chain := append([]uuid.UUID{row.MediaItemID}, f.above(row.MediaItemID)...)
				tc.as(f, chain)
				f.use(chain[0])
				before := f.entries()

				if how == "all read again" {
					if _, err := (&mediaAdapter{q: f.q}).ClearActiveFileHashesForReprobe(context.Background(), nil); err != nil {
						t.Fatal(err)
					}
				} else if len(tc.file.tags) > 0 {
					writeVorbisFLAC(t, path, append(tc.file.tags, "COMMENT=another copy")...)
				} else {
					f.copyOf(tc.file.name)
				}
				if how == "folder scan" {
					f.scanFolder(path)
				} else {
					f.scan()
				}
				if after := f.row(path); after.ID != row.ID || after.FileHash == nil || (*after.FileHash == *row.FileHash) != (how == "all read again") {
					t.Fatal("the file wasn't read again")
				}
				if got := append([]uuid.UUID{f.row(path).MediaItemID}, f.above(f.row(path).MediaItemID)...); !slices.Equal(got, chain) {
					t.Error("the file is on another entry")
				}
				f.wantEntries("afterwards", before...)
				f.wantUsed("afterwards", chain[0])
			})
		}
	}
}

// The tags have another title now. The entry takes that one on and stays, unless
// somebody has edited its title.
func TestIntegration_ReplacedFile_WithACorrectedTitle(t *testing.T) {
	for _, tc := range []struct {
		name, library, file string
		tags                []string
		want                string
	}{
		{"song without a number", "music", "Artist/Album/a.flac", []string{"ARTIST=Artist", "ALBUM=Album"}, "Artist / Album / Right [a.flac]"},
		{"audiobook in one file", "audiobook", "Author/x.flac", []string{"ARTIST=Author"}, "Author / Right [x.flac]"},
		{"chapter", "audiobook", "Author/Book/01.flac", []string{"ARTIST=Author", "ALBUM=Book"}, "Author / Book / Right [01.flac]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSharedEntryFixture(t, tc.library)
			path := f.put(tc.file, append(tc.tags, "TITLE=Mispelt")...)
			f.scan()
			item := f.row(path).MediaItemID
			f.use(item)
			f.put(tc.file, append(tc.tags, "TITLE=Right")...)
			f.scan()
			if f.row(path).MediaItemID != item {
				t.Error("the file is on another entry")
			}
			f.wantEntries("after the correction", tc.want)
			f.wantUsed("after the correction", item)
		})
	}
}

// But a title that nobody has edited, and that isn't from the metadata either, was
// made of the name by an older scanner. Then the file goes by its name, as before.
func TestIntegration_ReplacedFile_FiledUnderAWrongTitle(t *testing.T) {
	f := newMissingFixture(t, "movie")
	path := f.write("Film (2020) 1080p.mkv")
	f.scan()
	f.rename(f.row(path).MediaItemID, "Film (2020) 1080p", nil)
	f.copyOf("Film (2020) 1080p.mkv")
	f.scan()
	f.wantEntries("after the scan", "Film [Film (2020) 1080p.mkv]")
}

// A renamed file keeps its row, with all that hangs on it, in every type of
// library. Its item is the one that its new name or its tags say.
func TestIntegration_ReplacedFile_RenamedKeepsItsRow(t *testing.T) {
	for _, tc := range []struct {
		library, old, stays, renamed string
		sameItem                     bool
	}{
		{"movie", "Film (2020).mkv", "Other (2021).mkv", "Film (2020)/Film (2020) [1080p].mkv", true},
		{"movie", "Flim (2002).mkv", "Other (2021).mkv", "Film (2020).mkv", false}, // it was wrong
		{"show", "Show/Season 01/Show - S01E01.mkv", "Other/Season 01/Other - S01E01.mkv", "Show/Season 01/S01E01 - Pilot.mkv", true},
		{"show", "Wrong/Season 01/Wrong - S01E01.mkv", "Other/Season 01/Other - S01E01.mkv", "Right/Season 01/Right - S01E01.mkv", false},
		{"music", "Artist/Album/01 Track.flac", "Other/Album/01 Track 1.flac", "Artist/The Album/Track.flac", true},
		{"audiobook", "Author/Book.m4b", "Other/Other Book.m4b", "Author/The Book.m4b", true},
		{"audiobook", "Author/Book.m4b", "Other/Other Book.m4b", "Author/Another Title.m4b", false},
		{"podcast", "Cast/2024-05-01 Episode.mp3", "Other/2024-05-02 Episode.mp3", "new/Cast/2024-05-01 Episode.mp3", true},
		{"home_video", "2024-05-01 Birthday.mp4", "2024-05-02 Beach.mp4", "2024/2024-05-01 Birthday.mp4", true},
		{"book", "Comic 01.cbz", "Another Comic 02.cbz", "comics/Comic_01.cbz", true},
		{"photo", "2024/IMG_1.jpg", "2024/IMG_02.jpg", "2024/Beach.jpg", true},
	} {
		t.Run(tc.library+", "+filepath.Base(tc.renamed), func(t *testing.T) {
			f := newMissingFixture(t, tc.library)
			if tc.library == "audiobook" {
				f.noCoverLookups("Author", "Book", "Other", "Other Book")
			}
			old := f.write(tc.old)
			f.write(tc.stays)
			f.scan()
			f.exec(`INSERT INTO media_items (library_id, type, title, sort_title, parent_id, poster_path)
				SELECT library_id, type, 'Another Title', 'Another Title', parent_id, poster_path FROM media_items WHERE title = 'Book' AND type = 'audiobook'`)
			if tc.renamed == "Author/Another Title.m4b" { // that is there, in another format
				f.write("Author/Another Title.mp3")
				f.scan()
			}
			before := f.row(old)
			f.use(before.MediaItemID)
			f.exec(`INSERT INTO external_subtitles (file_id, language, storage_path, source) VALUES ($1, 'en', 'x.srt', 'test')`, before.ID)
			renamed := filepath.Join(f.root, filepath.FromSlash(tc.renamed))
			f.move(old, renamed)
			f.scan()
			after := f.row(renamed)
			if after.ID != before.ID || after.Status != "active" || f.known(old) {
				t.Errorf("the file has row %v (%s), want %v; the old name is still known: %v", after.ID, after.Status, before.ID, f.known(old))
			}
			var subtitles int
			f.one(&subtitles, `SELECT count(*) FROM external_subtitles WHERE file_id = $1`, after.ID)
			if subtitles != 1 {
				t.Errorf("the file has %d subtitles, want its one", subtitles)
			}
			if same := after.MediaItemID == before.MediaItemID; same != tc.sameItem {
				t.Errorf("on the same item: %v, want %v; the library has %q", same, tc.sameItem, f.listed(f.lib.ID))
			} else if same {
				f.wantUsed("after the rename", after.MediaItemID)
			}
			if got := f.listed(f.lib.ID); len(got) != 2 {
				t.Errorf("the library has %q, want two items", got)
			}
		})
	}
}

// A copy isn't a rename, and the old file stays where it is.
func TestIntegration_ReplacedFile_ACopyHasItsOwnRow(t *testing.T) {
	f := newMissingFixture(t, "movie")
	old := f.write("Film (2020)/Film (2020).mkv")
	f.write("Other (2021).mkv")
	f.scan()
	before := f.row(old)
	data, err := os.ReadFile(old)
	if err != nil {
		t.Fatal(err)
	}
	next := filepath.Join(f.root, "copy", "Film (2020).mkv")
	writeOld(t, next, data)
	f.scan()
	if a, b := f.row(old), f.row(next); a.ID != before.ID || b.ID == a.ID || a.MediaItemID != b.MediaItemID {
		t.Errorf("rows %v and %v on %v and %v, want two rows on one item", a.ID, b.ID, a.MediaItemID, b.MediaItemID)
	}
}

// The library's folder was changed for another one, to which its files were
// copied. The entries stay.
func TestIntegration_ReplacedFile_InAnotherFolderOfTheLibrary(t *testing.T) {
	f := newMissingFixture(t, "movie")
	old := f.write("Film (2020).mkv")
	f.write("Other (2021).mkv")
	f.scan()
	before := f.row(old)
	f.use(before.MediaItemID)
	f.rename(before.MediaItemID, "Our favourite", 2020)
	root := t.TempDir()
	for _, name := range []string{"Film (2020).mkv", "Other (2021).mkv"} {
		data, err := os.ReadFile(filepath.Join(f.root, name))
		if err != nil {
			t.Fatal(err)
		}
		writeOld(t, filepath.Join(root, name), data)
	}
	for range 2 {
		f.scanAs(f.lib, root)
		if after := f.row(filepath.Join(root, "Film (2020).mkv")); after.ID != before.ID || after.MediaItemID != before.MediaItemID {
			t.Errorf("the film has row %v on item %v, want %v on %v", after.ID, after.MediaItemID, before.ID, before.MediaItemID)
		}
		f.wantUsed("in the new folder", before.MediaItemID)
		f.wantListed("in the new folder", f.lib.ID, "Other [Other (2021).mkv]", "Our favourite [Film (2020).mkv]")
	}
}

// As long as the old file is there, it hasn't been replaced: the new one is what
// its name says.
func TestIntegration_ReplacedFile_TheOldOneIsStillThere(t *testing.T) {
	for _, tc := range []struct{ library, old, stays, next string }{
		{"movie", "Film (2020)/Film (2020) 720p.mkv", "Other (2021).mkv", "Film (2020)/Film (2020) 1080p.mkv"},
		{"show", "The Office/The Office - S01E01.mkv", "Other/Season 01/Other - S01E01.mkv", "The Office US/The Office - S01E01.mkv"},
	} {
		t.Run(tc.library, func(t *testing.T) {
			f := newMissingFixture(t, tc.library)
			old := f.write(tc.old)
			f.write(tc.stays)
			f.scan()
			item := f.row(old).MediaItemID
			top := item
			if above := f.above(item); len(above) > 0 {
				top = above[len(above)-1]
			}
			f.rename(top, "Something else", 1999)
			next := f.copyOf(tc.next)
			f.scan()
			if got := f.row(next).MediaItemID; got == item {
				t.Errorf("the new file is on the old one's entry; the library has %q", f.listed(f.lib.ID))
			}
			if f.row(old).MediaItemID != item || len(f.listed(f.lib.ID)) != 3 {
				t.Errorf("the library has %q, want both and the other one", f.listed(f.lib.ID))
			}
		})
	}
}
