//go:build integration

// A tagging program corrects the tags of an album and gives the files other names in one go, as
// MusicBrainz Picard does, against a real Postgres, through the production adapters, media
// service and scanner. By their names and by what is in them they are new files then. The songs
// stay on their entries, with plays, favourites and edits, and so do the album and the artist.
// Another album isn't taken for the one that is gone.
//
// Run with: go test -tags "dev integration" ./cmd/server/ -run Integration_RenamedSongs
package main

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"
)

// disc is an album in a folder. A song is "01 Tonight", or "2-01 Crazy Water" on the second
// disc, "01 Tonight 470" is so many seconds long, and "01 Tonight/Kate Bush" is by somebody else
// than the album.
type disc struct {
	folder, artist, album string
	songs                 []string
}

// files returns what the songs are called in the folder, as "%s.flac", and their tags.
func (d disc) files(name string) (files []taggedFile) {
	for _, song := range d.songs {
		song, by, guest := strings.Cut(song, "/")
		place, title, _ := strings.Cut(song, " ")
		tags := []string{"ARTIST=" + d.artist, "ALBUM=" + d.album}
		if guest {
			tags = []string{"ARTIST=" + by, "ALBUMARTIST=" + d.artist, "ALBUM=" + d.album}
		}
		if words := strings.Fields(title); len(words) > 1 {
			if seconds, err := strconv.Atoi(words[len(words)-1]); err == nil {
				title = strings.Join(words[:len(words)-1], " ")
				tags = append(tags, fmt.Sprint("LENGTH=", seconds))
			}
		}
		if number, second, ok := strings.Cut(place, "-"); ok {
			tags, place = append(tags, "DISCNUMBER="+number), second
		}
		tags = append(tags, "TRACKNUMBER="+place, "TITLE="+title)
		files = append(files, taggedFile{d.folder + "/" + fmt.Sprintf(name, place+" "+title), tags})
	}
	return files
}

func (f *missingFixture) putDiscs(name string, discs ...disc) (paths []string) {
	f.t.Helper()
	for _, d := range discs {
		paths = append(paths, f.putSongs(d.files(name))...)
	}
	return paths
}

// clear removes files, and the folders that are empty then.
func (f *missingFixture) clear(paths ...string) {
	f.t.Helper()
	f.removeAll(paths)
	for _, path := range paths {
		for dir := filepath.Dir(path); dir != f.root && os.Remove(dir) == nil; dir = filepath.Dir(dir) {
			continue
		}
	}
}

func (f *missingFixture) favourite(ids ...uuid.UUID) {
	f.t.Helper()
	for _, id := range ids {
		f.exec(`INSERT INTO user_favorites (user_id, media_id) VALUES ($1, $2) ON CONFLICT DO NOTHING`, f.user, id)
	}
}

func (f *missingFixture) isFavourite(id uuid.UUID) bool {
	f.t.Helper()
	var n int
	f.one(&n, `SELECT count(*) FROM user_favorites JOIN media_items mi ON mi.id = media_id AND mi.deleted_at IS NULL WHERE media_id = $1`, id)
	return n > 0
}

const oneSongAtATime = "one by one in a watched library"

var renamings = []struct {
	name string
	run  func(f *missingFixture, old, now []string, put func(i int))
}{
	{"in one go", func(f *missingFixture, old, now []string, put func(int)) {
		f.clear(old...)
		for i := range now {
			put(i)
		}
		f.scan()
	}},
	{"with a scan in between", func(f *missingFixture, old, now []string, put func(int)) {
		f.clear(old...)
		f.scan()
		for i := range now {
			put(i)
		}
		f.scan()
	}},
	{oneSongAtATime, func(f *missingFixture, old, now []string, put func(int)) {
		for i := range now {
			if i < len(old) {
				f.clear(old[i])
			}
			put(i)
			f.scanFolder(now[i])
		}
	}},
}

func TestIntegration_RenamedSongs_KeepTheirEntries(t *testing.T) {
	songs := []string{"01 Tonight", "02 Chameleon", "03 Cage"}
	const all = ": 01 Tonight, 02 Chameleon, 03 Cage"
	long := []string{"01 Tonight 47", "02 Chameleon 32", "03 Cage 20"}
	for _, tc := range []struct {
		name     string
		old, now []disc
		more     []disc // stay as they are
		as       func(f *missingFixture, artist, album uuid.UUID)
		want     []string
		lost     string // what doesn't stay of "album" and "artist"
		alone    string // what a scan says if it sees one song at a time: "too little", or "a bit less" until a full scan
	}{
		{name: "the album's title", old: []disc{{"Blue Moves", "Elton John", "Blue Moves [Remastered]", songs}},
			now:  []disc{{"Blue Moves (1976)", "Elton John", "Blue Moves", songs}},
			want: []string{"Elton John / Blue Moves" + all}},
		{name: "the album's title in the same folder", old: []disc{{"Blue Moves", "Elton John", "Blue Moves [Remastered]", songs}},
			now:  []disc{{"Blue Moves", "Elton John", "Blue Moves", songs}},
			want: []string{"Elton John / Blue Moves" + all}},
		{name: "the album's title, and there is another album with it", old: []disc{{"Blue Moves", "Elton John", "Blue Moves [Remastered]", songs}},
			more: []disc{{"Demos", "Elton John", "Blue Moves", []string{"01 Snow Queen", "02 Cry", "03 Planes"}}},
			now:  []disc{{"Blue Moves (1976)", "Elton John", "Blue Moves", songs}},
			want: []string{"Elton John / Blue Moves: 01 Snow Queen, 02 Cry, 03 Planes", "Elton John / Blue Moves" + all}},
		{name: "the artist's name", old: []disc{{"Elton Jon/Blue Moves", "Elton Jon", "Blue Moves", songs}},
			now:  []disc{{"Elton John/Blue Moves", "Elton John", "Blue Moves", songs}},
			want: []string{"Elton John / Blue Moves" + all}},
		{name: "the artist's name on two albums", old: []disc{{"Elton Jon/Blue Moves", "Elton Jon", "Blue Moves", songs}, {"Elton Jon/Madman", "Elton Jon", "Madman", []string{"01 Levon", "02 Goodbye"}}},
			now:  []disc{{"Elton John/Blue Moves", "Elton John", "Blue Moves", songs}, {"Elton John/Madman", "Elton John", "Madman", []string{"01 Levon", "02 Goodbye"}}},
			want: []string{"Elton John / Blue Moves" + all, "Elton John / Madman: 01 Levon, 02 Goodbye"}},
		{name: "the artist's name, and there is one with it", old: []disc{{"Elton Jon/Blue Moves", "Elton Jon", "Blue Moves", songs}},
			more: []disc{{"Elton John/Madman", "Elton John", "Madman", []string{"01 Levon"}}},
			now:  []disc{{"Elton John/Blue Moves", "Elton John", "Blue Moves", songs}},
			want: []string{"Elton John / Blue Moves" + all, "Elton John / Madman: 01 Levon"}, lost: "artist"},
		{name: "both names", old: []disc{{"Elton Jon/Blue", "Elton Jon", "Blue", long}},
			now:  []disc{{"Elton John/Blue Moves", "Elton John", "Blue Moves", long}},
			want: []string{"Elton John / Blue Moves" + all}, alone: "a bit less"},
		{name: "the titles of the songs", old: []disc{{"Blue Moves", "Elton John", "Blue Moves [Remastered]", []string{"01 Tonight (2014 Remaster) 47", "02 Chameleon (2014 Remaster) 32", "03 Track 03 20"}}},
			now:  []disc{{"Blue Moves (1976)", "Elton John", "Blue Moves", long}},
			want: []string{"Elton John / Blue Moves" + all}, alone: "too little"},
		{name: "the order of the songs", old: []disc{{"Blue Moves", "Elton John", "Blue Moves [Remastered]", long}},
			now:  []disc{{"Blue Moves (1976)", "Elton John", "Blue Moves", []string{"01 Tonight 47", "03 Chameleon 32", "02 Cage 20"}}},
			want: []string{"Elton John / Blue Moves: 01 Tonight, 02 Cage, 03 Chameleon"}},
		{name: "two discs become one album", old: []disc{{"Blue Moves (Disc 1)", "Elton John", "Blue Moves (Disc 1)", songs}, {"Blue Moves (Disc 2)", "Elton John", "Blue Moves (Disc 2)", []string{"01 Crazy Water", "02 Shoulder Holster"}}},
			now:  []disc{{"Elton John/Blue Moves", "Elton John", "Blue Moves", []string{"1-01 Tonight", "1-02 Chameleon", "1-03 Cage", "2-01 Crazy Water", "2-02 Shoulder Holster"}}},
			want: []string{"Elton John / Blue Moves: 1-01 Tonight, 1-02 Chameleon, 1-03 Cage, 2-01 Crazy Water, 2-02 Shoulder Holster"}},
		{name: "the songs of a compilation were by many artists", old: []disc{
			{"Now 1", "Kate Bush", "Now 1", songs[:1]}, {"Now 1", "Kiki Dee", "Now 1", songs[1:2]}, {"Now 1", "Elton John", "Now 1", songs[2:]},
		},
			now:  []disc{{"Now 1 (1983)", "Various Artists", "Now 1", []string{"01 Tonight/Kate Bush", "02 Chameleon/Kiki Dee", "03 Cage/Elton John"}}},
			want: []string{"Various Artists / Now 1" + all}, lost: "artist"}, // that is one of three
		{name: "a song comes with them", old: []disc{{"Blue Moves", "Elton John", "Blue Moves [Remastered]", long}},
			now:  []disc{{"Blue Moves (1976)", "Elton John", "Blue Moves", append(slices.Clone(long), "04 Your Starter For 80")}},
			want: []string{"Elton John / Blue Moves" + all + ", 04 Your Starter For"}},
		{name: "an admin has named the album", old: []disc{{"Blue Moves", "Elton John", "Blue Moves [Remastered]", songs}},
			as: func(f *missingFixture, _, album uuid.UUID) {
				f.exec(`UPDATE media_items SET title = 'The blue one', sort_title = 'blue one', locked_fields = '{title}' WHERE id = $1`, album)
			},
			now:  []disc{{"Blue Moves (1976)", "Elton John", "Blue Moves", songs}},
			want: []string{"Elton John / The blue one" + all}, alone: "too little"},
		{name: "an admin has named the artist", old: []disc{{"Elton Jon/Blue Moves", "Elton Jon", "Blue Moves", songs}},
			as: func(f *missingFixture, artist, _ uuid.UUID) {
				f.exec(`UPDATE media_items SET title = 'Sir Elton', sort_title = 'sir elton', locked_fields = '{title}' WHERE id = $1`, artist)
			},
			now:  []disc{{"Elton John/Blue Moves", "Elton John", "Blue Moves", songs}},
			want: []string{"Sir Elton / Blue Moves" + all}},
	} {
		for _, how := range renamings {
			if how.name == oneSongAtATime && tc.alone == "too little" {
				continue
			}
			t.Run(tc.name+", "+how.name, func(t *testing.T) {
				t.Parallel()
				lost := tc.lost
				f := newMissingFixture(t, "music")
				f.putDiscs("%s.flac", tc.more...)
				old := f.putDiscs("%s.flac", tc.old...)
				f.scan()
				entries := f.entriesOf(old)
				if above := f.above(entries[0]); tc.as != nil {
					tc.as(f, above[1], above[0])
				}
				for _, entry := range entries {
					f.use(entry)
					f.favourite(append(f.above(entry), entry)...)
				}

				var files []taggedFile
				var now []string
				for _, d := range tc.now {
					files = append(files, d.files("Elton John - %s.flac")...)
				}
				for _, file := range files {
					now = append(now, filepath.Join(f.root, filepath.FromSlash(file.name)))
				}
				how.run(f, old, now, func(i int) { f.putSongs(files[i : i+1]) })
				if how.name == oneSongAtATime && tc.alone != "" {
					f.scan()
					lost = "artist"
				}

				f.wantMusic("afterwards", tc.want...)
				f.wantEntriesOf("afterwards", now[:len(entries)], entries)
				for _, entry := range entries {
					f.wantUsed("afterwards", entry)
					if !f.isFavourite(entry) {
						t.Error("a song isn't a favourite any more")
					}
				}
				for i, id := range f.above(entries[0]) {
					if kind := []string{"album", "artist"}[i]; f.isFavourite(id) == strings.Contains(lost, kind) {
						t.Errorf("the %s is a favourite: %v", kind, f.isFavourite(id))
					}
				}
				before := fmt.Sprint(f.music())
				f.scan()
				if after := fmt.Sprint(f.music()); after != before {
					t.Errorf("one more scan changes the library from\n%s to\n%s", before, after)
				}
				f.wantEntriesOf("after one more scan", now[:len(entries)], entries)
			})
		}
	}
}

// The files of an album are gone, and there is another one that has something in common with it.
// It gets entries of its own.
func TestIntegration_RenamedSongs_AnotherAlbum(t *testing.T) {
	old := disc{"Drive/Blue Moves", "Elton John", "Blue Moves", []string{"01 Tonight 47", "02 Chameleon 32", "03 Cage 20"}}
	for _, tc := range []struct {
		name string
		old  disc
		now  disc
		away string // "drive": it is only offline, "": the files are deleted, "there": they aren't
		want string
	}{
		{name: "with some of the songs", now: disc{"Here and There", "Elton John", "Here and There", []string{"01 Tonight 47", "02 Skyline Pigeon 27", "03 Border Song 21"}},
			want: "Elton John / Here and There: 01 Tonight, 02 Skyline Pigeon, 03 Border Song"},
		{name: "with the songs in another recording", now: disc{"Live", "Elton John", "Blue Moves (Live)", []string{"01 Tonight 52", "02 Chameleon 35", "03 Cage 26"}},
			want: "Elton John / Blue Moves (Live): 01 Tonight, 02 Chameleon, 03 Cage"},
		{name: "with the songs by somebody else", now: disc{"Tribute", "Kiki Dee", "Tribute to Elton", []string{"01 Tonight 44", "02 Chameleon 30", "03 Cage 23"}},
			want: "Kiki Dee / Tribute to Elton: 01 Tonight, 02 Chameleon, 03 Cage"},
		{name: "a single with one of the songs", now: disc{"Chameleon", "Elton John", "Chameleon", []string{"01 Chameleon 32"}},
			want: "Elton John / Chameleon: 01 Chameleon"},
		{name: "an album with the song of a single", old: disc{"Drive/Tonight", "Elton John", "Tonight", []string{"01 Tonight 47"}},
			now:  disc{"Blue Moves", "Elton John", "Blue Moves", []string{"01 Your Starter For 13", "02 Tonight 47", "03 One Horse Town 55", "04 Chameleon 32"}},
			want: "Elton John / Blue Moves: 01 Your Starter For, 02 Tonight, 03 One Horse Town, 04 Chameleon"},
		{name: "a song of the same name by somebody else", old: disc{"Drive/Hello", "Adele", "25", []string{"01 Hello 49"}},
			now:  disc{"Hello", "Lionel Richie", "Truly", []string{"01 Hello 49"}},
			want: "Lionel Richie / Truly: 01 Hello"},
		{name: "a copy while the drive is away", now: disc{"Blue Moves (1976)", "Elton John", "Blue Moves (Deluxe)", old.songs}, away: "drive",
			want: "Elton John / Blue Moves (Deluxe): 01 Tonight, 02 Chameleon, 03 Cage"},
		{name: "a copy beside it", now: disc{"Blue Moves (1976)", "Elton John", "Blue Moves (Deluxe)", old.songs}, away: "there",
			want: "Elton John / Blue Moves (Deluxe): 01 Tonight, 02 Chameleon, 03 Cage"},
	} {
		for _, how := range renamings {
			t.Run(tc.name+", "+how.name, func(t *testing.T) {
				t.Parallel()
				f := newMissingFixture(t, "music")
				before := old
				if tc.old.songs != nil {
					before = tc.old
				}
				f.putDiscs("%s.flac", disc{"Other", "Kate Bush", "Aerial", []string{"01 Pi 15"}})
				rename := how.run
				if how.name == oneSongAtATime { // if the old ones go one by one too, nothing tells the first from a renamed one
					rename = func(f *missingFixture, old, now []string, put func(int)) {
						f.clear(old...)
						how.run(f, nil, now, put)
					}
				}
				paths := f.putDiscs("%s.flac", before)
				f.scan()
				entries := f.entriesOf(paths)
				all := append(slices.Clone(entries), f.above(entries[0])...)
				for _, entry := range entries {
					f.use(entry)
				}
				f.favourite(all...)
				there := f.music()

				files := tc.now.files("%s.flac")
				var now []string
				for _, file := range files {
					now = append(now, filepath.Join(f.root, filepath.FromSlash(file.name)))
				}
				var back []func()
				goes := paths
				switch tc.away {
				case "there":
					goes = nil
				case "drive":
					goes = nil
					for _, path := range paths {
						back = append(back, f.takeAway(path))
					}
					if err := os.Remove(filepath.Dir(paths[0])); err != nil {
						t.Fatal(err)
					}
				}
				rename(f, goes, now, func(i int) { f.putSongs(files[i : i+1]) })
				for _, entry := range f.entriesOf(now) {
					if slices.Contains(entries, entry) {
						t.Error("a song has the entry of another one")
					}
				}
				if !slices.Contains(f.music(), tc.want) {
					t.Errorf("the library has %q, want %q too", f.music(), tc.want)
				}
				if goes != nil {
					return
				}

				// The old one is there again, as it was.
				for _, file := range back {
					file()
				}
				f.scan()
				f.wantMusic("at the end", append(there, tc.want)...)
				f.wantEntriesOf("at the end", paths, entries)
				for _, entry := range entries {
					f.wantUsed("at the end", entry)
				}
				for _, id := range all {
					if !f.isFavourite(id) {
						t.Error("an entry of the old album is gone")
					}
				}
			})
		}
	}
}

// Another edition has taken the entries of an album whose files were gone, and then these are
// back. The songs are read again, and are an album of their own; the plays stay where they are.
func TestIntegration_RenamedSongs_OldFilesComeBack(t *testing.T) {
	f := newMissingFixture(t, "music")
	songs := []string{"01 Tonight 47", "02 Chameleon 32", "03 Cage 20"}
	const standard, deluxe = "Elton John / Blue Moves: 01 Tonight, 02 Chameleon, 03 Cage", "Elton John / Blue Moves (Deluxe): 01 Tonight, 02 Chameleon, 03 Cage, 04 Levon"
	old := f.putDiscs("%s.flac", disc{"Blue Moves", "Elton John", "Blue Moves", songs})
	f.scan()
	entries := f.entriesOf(old)
	f.use(entries[0])
	var back []func()
	for _, path := range old {
		back = append(back, f.takeAway(path))
	}
	now := f.putDiscs("%s.flac", disc{"Blue Moves (Deluxe)", "Elton John", "Blue Moves (Deluxe)", append(songs, "04 Levon 31")})
	f.scan()
	f.wantMusic("the other edition", deluxe)
	for _, file := range back {
		file()
	}
	f.scan() // two copies of one album
	for range 2 {
		f.scan()
		f.wantMusic("both", standard, deluxe)
		f.wantEntriesOf("both", now[:len(entries)], entries)
	}
	f.wantUsed("both", entries[0])
}
