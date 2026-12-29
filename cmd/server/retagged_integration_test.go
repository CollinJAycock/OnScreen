//go:build integration

// Somebody corrects the title of an album, or the name of an artist, against a real Postgres,
// through the production adapters, media service and scanner:
//
//   - in the tags: the entries of the songs stay with them, with plays, favourites and
//     edits, and so do those of the album and the artist if all of their files say so. A
//     year and genres are taken over too;
//   - in OnScreen: new files find an artist by the name that the old ones have.
//
// Run with: go test -tags "dev integration" ./cmd/server/ -run Integration_Retagged
package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/onscreen/onscreen/internal/artwork"
	"github.com/onscreen/onscreen/internal/domain/media"
	"github.com/onscreen/onscreen/internal/metadata"
	"github.com/onscreen/onscreen/internal/scanner"
)

// putAlbum writes an album's songs into a folder: "01 Tonight". A name with a format, as
// "01 Tonight.mp3", has that one.
func (f *missingFixture) putAlbum(folder, artist, album string, songs ...string) (paths []string) {
	f.t.Helper()
	for _, song := range songs {
		name, title := song, strings.TrimSuffix(song, filepath.Ext(song))
		if name == title {
			name += ".flac"
		}
		paths = append(paths, f.put(folder+"/"+name, "ARTIST="+artist, "ALBUM="+album, "TRACKNUMBER="+title[:2], "TITLE="+title[3:]))
	}
	return paths
}

// music lists the library: "Elton John / Blue Moves: 01 Tonight, 02 Chameleon x2".
func (f *missingFixture) music() (out []string) {
	f.t.Helper()
	rows, err := f.pool.Query(context.Background(), `
		SELECT a.title || ' / ' || al.title || ': ' || string_agg(t.song, ', ' ORDER BY t.song)
		FROM media_items al
		JOIN media_items a ON a.id = al.parent_id AND a.deleted_at IS NULL
		JOIN LATERAL (
			SELECT COALESCE(s.disc_number || '-', '') || COALESCE(lpad(s.index::text, 2, '0') || ' ', '') || s.title ||
			       CASE WHEN count(*) > 1 THEN ' x' || count(*) ELSE '' END AS song
			FROM media_items s JOIN media_files mf ON mf.media_item_id = s.id AND mf.status = 'active'
			WHERE s.parent_id = al.id AND s.deleted_at IS NULL
			GROUP BY s.id) t ON true
		WHERE al.library_id = $1 AND al.type = 'album' AND al.deleted_at IS NULL
		GROUP BY a.id, al.id`, f.lib.ID)
	if err != nil {
		f.t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var album string
		if err := rows.Scan(&album); err != nil {
			f.t.Fatal(err)
		}
		out = append(out, album)
	}
	slices.Sort(out)
	return out
}

func (f *missingFixture) wantMusic(when string, want ...string) {
	f.t.Helper()
	want = slices.Sorted(slices.Values(want))
	if got := f.music(); !slices.Equal(got, want) {
		f.t.Errorf("%s: the library has\n  %q, want\n  %q", when, got, want)
	}
	// Nothing is left of an album or artist without songs, unless the artist is a guest.
	var empty int
	f.one(&empty, `SELECT count(*) FROM media_items p WHERE library_id = $1 AND type IN ('artist', 'album') AND deleted_at IS NULL
		AND NOT EXISTS (SELECT 1 FROM media_items c WHERE c.parent_id = p.id AND c.deleted_at IS NULL)
		AND NOT EXISTS (SELECT 1 FROM track_artists WHERE artist_id = p.id)`, f.lib.ID)
	if empty > 0 {
		f.t.Errorf("%s: %d albums or artists are empty", when, empty)
	}
}

func TestIntegration_Retagged_KeepsTheEntries(t *testing.T) {
	songs := []string{"01 Tonight", "02 Chameleon", "03 Cage"}
	const old, corrected = "Blue Moves [Remastered]", "Blue Moves"
	const all = ": 01 Tonight, 02 Chameleon, 03 Cage"
	type step func(f *missingFixture)
	retag := func(folder, artist, album string, songs ...string) step {
		return func(f *missingFixture) { f.putAlbum(folder, artist, album, songs...) }
	}
	for _, tc := range []struct {
		name  string
		more  step   // what else is in the library
		steps []step // each followed by a scan
		want  []string
		lost  string // what doesn't stay of "songs", "album" and "artist"
	}{
		{name: "the album's title", steps: []step{retag("Blue Moves", "Elton Jon", corrected, songs...)},
			want: []string{"Elton Jon / Blue Moves" + all}},
		{name: "the album's title, on two discs", more: retag("Blue Moves/CD2", "Elton Jon", old, "11 Crazy Water"),
			steps: []step{func(f *missingFixture) {
				f.putAlbum("Blue Moves", "Elton Jon", corrected, songs...)
				f.putAlbum("Blue Moves/CD2", "Elton Jon", corrected, "11 Crazy Water")
			}},
			want: []string{"Elton Jon / Blue Moves: 01 Tonight, 02 Chameleon, 03 Cage, 2-11 Crazy Water"}},
		{name: "the album's title, in two formats", more: retag("MP3", "Elton Jon", old, "01 Tonight.mp3", "02 Chameleon.mp3", "03 Cage.mp3"),
			steps: []step{func(f *missingFixture) {
				f.putAlbum("Blue Moves", "Elton Jon", corrected, songs...)
				f.putAlbum("MP3", "Elton Jon", corrected, "01 Tonight.mp3", "02 Chameleon.mp3", "03 Cage.mp3")
			}},
			want: []string{"Elton Jon / Blue Moves: 01 Tonight x2, 02 Chameleon x2, 03 Cage x2"}},
		{name: "the album's title, in one format after the other", more: retag("MP3", "Elton Jon", old, "01 Tonight.mp3", "02 Chameleon.mp3", "03 Cage.mp3"),
			steps: []step{retag("MP3", "Elton Jon", corrected, "01 Tonight.mp3", "02 Chameleon.mp3", "03 Cage.mp3"), retag("Blue Moves", "Elton Jon", corrected, songs...)},
			want:  []string{"Elton Jon / Blue Moves: 01 Tonight x2, 02 Chameleon x2, 03 Cage x2"}},
		{name: "the album's title, for some of the songs", steps: []step{retag("Blue Moves", "Elton Jon", corrected, songs[1:]...)},
			want: []string{"Elton Jon / Blue Moves: 02 Chameleon, 03 Cage", "Elton Jon / Blue Moves [Remastered]: 01 Tonight"}},
		{name: "the album's title, and a scan comes in between", steps: []step{retag("Blue Moves", "Elton Jon", corrected, songs[:2]...), retag("Blue Moves", "Elton Jon", corrected, songs...)},
			want: []string{"Elton Jon / Blue Moves" + all}},
		{name: "the album's title, and there is another album with it", more: retag("Demos", "Elton Jon", corrected, "01 Snow Queen", "02 Cry", "03 Planes"),
			steps: []step{retag("Blue Moves", "Elton Jon", corrected, songs...)},
			want:  []string{"Elton Jon / Blue Moves: 01 Snow Queen, 02 Cry, 03 Planes", "Elton Jon / Blue Moves" + all}},
		{name: "the artist's name", steps: []step{retag("Blue Moves", "Elton John", old, songs...)},
			want: []string{"Elton John / Blue Moves [Remastered]" + all}},
		{name: "the artist's name on two albums", more: retag("Madman", "Elton Jon", "Madman", "01 Levon"),
			steps: []step{func(f *missingFixture) {
				f.putAlbum("Blue Moves", "Elton John", old, songs...)
				f.putAlbum("Madman", "Elton John", "Madman", "01 Levon")
			}},
			want: []string{"Elton John / Blue Moves [Remastered]" + all, "Elton John / Madman: 01 Levon"}},
		{name: "the artist's name on one of two albums", more: retag("Madman", "Elton Jon", "Madman", "01 Levon"),
			steps: []step{retag("Blue Moves", "Elton John", old, songs...)},
			want:  []string{"Elton John / Blue Moves [Remastered]" + all, "Elton Jon / Madman: 01 Levon"}, lost: "artist"},
		{name: "the artist's name, and there is one with it", more: retag("Madman", "Elton John", "Madman", "01 Levon"),
			steps: []step{retag("Blue Moves", "Elton John", old, songs...)},
			want:  []string{"Elton John / Blue Moves [Remastered]" + all, "Elton John / Madman: 01 Levon"}, lost: "artist"},
		{name: "the artist's name and the album's title", steps: []step{retag("Blue Moves", "Elton John", corrected, songs...)},
			want: []string{"Elton John / Blue Moves" + all}},
		{name: "the artist's name on some of the songs", steps: []step{retag("Blue Moves", "Elton John", old, songs[1:]...)},
			want: []string{"Elton John / Blue Moves [Remastered]: 02 Chameleon, 03 Cage", "Elton Jon / Blue Moves [Remastered]: 01 Tonight"}},
		{name: "other songs in the place of these", steps: []step{func(f *missingFixture) {
			for i, title := range []string{"Pi", "Bertie", "Joanni"} {
				f.put("Blue Moves/"+songs[i]+".flac", "ARTIST=Kate Bush", "ALBUM=Aerial", fmt.Sprint("TRACKNUMBER=", i+1), "TITLE="+title)
			}
		}},
			want: []string{"Kate Bush / Aerial: 01 Pi, 02 Bertie, 03 Joanni"}, lost: "songs, album, artist"},
	} {
		for _, folders := range []bool{false, true} {
			name := tc.name
			if folders {
				name += ", in a watched library"
			}
			t.Run(name, func(t *testing.T) {
				f := newMissingFixture(t, "music")
				paths := f.putAlbum("Blue Moves", "Elton Jon", old, songs...)
				f.scan()
				entries := f.entriesOf(paths)
				above := f.above(entries[0])
				if tc.more != nil {
					tc.more(f)
					f.scan()
				}
				for _, entry := range entries {
					f.use(entry)
				}
				for _, id := range slices.Concat(entries, above) {
					f.exec(`INSERT INTO user_favorites (user_id, media_id) VALUES ($1, $2)`, f.user, id)
				}
				for _, step := range tc.steps {
					step(f)
					if folders {
						for _, dir := range []string{"Blue Moves", "Blue Moves/CD2", "MP3", "Demos", "Madman", "Unknown"} {
							if _, err := os.Stat(filepath.Join(f.root, dir)); err == nil {
								f.scanFolder(filepath.Join(f.root, dir, "any"))
							}
						}
					} else {
						f.scan()
					}
				}
				f.wantMusic("after the scans", tc.want...)
				if strings.Contains(tc.lost, "songs") {
					for i, entry := range f.entriesOf(paths) {
						if slices.Contains(entries, entry) {
							t.Errorf("%s has the plays of another song", filepath.Base(paths[i]))
						}
					}
				} else {
					f.wantEntriesOf("after the scans", paths, entries)
					for _, entry := range entries {
						f.wantUsed("after the scans", entry)
					}
				}
				for i, kind := range []string{"album", "artist"} {
					var favourite int
					f.one(&favourite, `SELECT count(*) FROM user_favorites JOIN media_items mi ON mi.id = media_id AND mi.deleted_at IS NULL WHERE media_id = $1`, above[i])
					if favourite == 0 && !strings.Contains(tc.lost, kind) {
						t.Errorf("the entry of the %s is gone", kind)
					}
				}
				before := fmt.Sprint(f.music())
				f.scan()
				if after := fmt.Sprint(f.music()); after != before {
					t.Errorf("one more scan changes the library from\n%s to\n%s", before, after)
				}
			})
		}
	}
}

// Two discs were two albums by their titles, "Blue Moves (Disc 1)" and "(Disc 2)", and get one
// title. That is one album, if the tags have the numbers of the discs. If not, the songs say
// that they are two.
func TestIntegration_Retagged_TwoDiscs(t *testing.T) {
	first, second := []string{"01 Tonight", "02 Chameleon"}, []string{"01 Crazy Water", "02 Shoulder Holster"}
	for _, numbered := range []bool{true, false} {
		t.Run(fmt.Sprintf("numbered %v", numbered), func(t *testing.T) {
			f := newMissingFixture(t, "music")
			tag := func(titles [2]string) (paths []string) {
				for disc, songs := range [][]string{first, second} {
					for _, song := range songs {
						tags := []string{"ARTIST=Elton John", "ALBUM=" + titles[disc], "TRACKNUMBER=" + song[:2], "TITLE=" + song[3:]}
						if numbered {
							tags = append(tags, fmt.Sprint("DISCNUMBER=", disc+1))
						}
						paths = append(paths, f.put(fmt.Sprintf("Blue Moves/%c/%s.flac", 'A'+disc, song), tags...))
					}
				}
				return paths
			}
			paths := tag([2]string{"Blue Moves (Disc 1)", "Blue Moves (Disc 2)"})
			f.scan()
			entries := f.entriesOf(paths)
			f.use(entries[0])
			f.use(entries[2])
			tag([2]string{"Blue Moves", "Blue Moves"})
			f.scan()
			want := []string{"Elton John / Blue Moves: 1-01 Tonight, 1-02 Chameleon, 2-01 Crazy Water, 2-02 Shoulder Holster"}
			if !numbered {
				want = []string{"Elton John / Blue Moves: 01 Tonight, 02 Chameleon", "Elton John / Blue Moves: 01 Crazy Water, 02 Shoulder Holster"}
			}
			f.wantMusic("with one title", want...)
			f.wantEntriesOf("with one title", paths, entries)
			f.wantUsed("with one title", entries[0])
			f.wantUsed("with one title", entries[2])
		})
	}
}

// The library is watched, and each album of an artist gets the corrected name on its own. The
// first scan makes a new artist for it. When the last album has the name, the old one takes it
// back: that has the favourite, and what an admin has edited.
func TestIntegration_Retagged_AlbumAfterAlbum(t *testing.T) {
	f := newMissingFixture(t, "music")
	albums := []string{"Blue Moves", "Madman", "Honky Chateau"}
	tag := func(album, artist string) []string {
		return f.putAlbum(album, artist, album, "01 First of "+album, "02 Second")
	}
	var paths []string
	for _, album := range albums {
		paths = append(paths, tag(album, "Elton Jon")...)
	}
	f.scan()
	entries := f.entriesOf(paths)
	artist := f.above(entries[0])[1]
	f.use(artist)
	f.favourite(artist)
	for i, album := range albums {
		f.scanFolder(tag(album, "Elton John")[0])
		if isNew := f.above(f.entriesOf(paths)[0])[1] != artist; isNew != (i < len(albums)-1) {
			t.Errorf("%s: a new artist: %v", album, isNew)
		}
		f.wantEntriesOf(album, paths, entries)
	}
	var want []string
	for _, album := range albums {
		want = append(want, "Elton John / "+album+": 01 First of "+album+", 02 Second")
	}
	f.wantMusic("at the end", want...)
	if !f.isFavourite(artist) {
		t.Error("the artist isn't a favourite any more")
	}
	f.wantUsed("at the end", artist)
	f.scan()
	f.wantMusic("after a full scan", want...)
}

// Somebody corrects the order of the songs.
func TestIntegration_Retagged_Numbers(t *testing.T) {
	const before = "Elton John / Blue Moves: 01 Tonight, 02 Chameleon, 03 Cage, 04 Boogie Pilgrim x2"
	for _, tc := range []struct {
		name string
		now  []string // "02 Cage" is the number that this song has now
		want string
	}{
		{"two have changed places", []string{"03 Chameleon", "02 Cage"}, "01 Tonight, 02 Cage, 03 Chameleon, 04 Boogie Pilgrim x2"},
		{"all are one further on", []string{"02 Tonight", "03 Chameleon", "04 Cage", "05 Boogie Pilgrim", "05 Boogie Pilgrim.mp3"}, "02 Tonight, 03 Chameleon, 04 Cage, 05 Boogie Pilgrim x2"},
		{"one is on the second disc", []string{"2-01 Cage"}, "01 Tonight, 02 Chameleon, 04 Boogie Pilgrim x2, 2-01 Cage"},
		{"another song has the number", []string{"01 Cage"}, "01 Tonight, 02 Chameleon, 03 Cage, 04 Boogie Pilgrim x2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newMissingFixture(t, "music")
			paths := f.putAlbum("Blue Moves", "Elton John", "Blue Moves", "01 Tonight", "02 Chameleon", "03 Cage", "04 Boogie Pilgrim", "04 Boogie Pilgrim.mp3")
			f.scan()
			f.wantMusic("before", before)
			entries := f.entriesOf(paths)
			for _, entry := range entries[:4] {
				f.use(entry)
			}
			for _, song := range tc.now {
				number, name, _ := strings.Cut(song, " ")
				ext := filepath.Ext(name)
				for i, path := range paths {
					if was := filepath.Base(path)[3:]; was == name || ext == "" && was == name+".flac" {
						tags := []string{"ARTIST=Elton John", "ALBUM=Blue Moves", "TITLE=" + strings.TrimSuffix(name, ext), "GENRE=Rock"}
						if disc, on, ok := strings.Cut(number, "-"); ok {
							tags, number = append(tags, "DISCNUMBER="+disc), on
						}
						f.put("Blue Moves/"+filepath.Base(paths[i]), append(tags, "TRACKNUMBER="+number)...)
					}
				}
			}
			for _, when := range []string{"with other numbers", "after one more scan"} {
				f.scan()
				f.wantMusic(when, "Elton John / Blue Moves: "+tc.want)
				f.wantEntriesOf(when, paths, entries)
			}
			for _, entry := range entries[:4] {
				f.wantUsed("with other numbers", entry)
			}
		})
	}
}

// yearsAndGenres lists the albums with theirs, and those of their songs in brackets.
func (f *missingFixture) yearsAndGenres() (out []string) {
	f.t.Helper()
	const values = `COALESCE(%[1]s.year::text, '-') || ' ' || COALESCE(NULLIF(array_to_string(%[1]s.genres, '+'), ''), '-')`
	rows, err := f.pool.Query(context.Background(), fmt.Sprintf(`
		SELECT al.title || ': ' || %s || ' (' || string_agg(%s, ', ' ORDER BY t.index) || ')'
		FROM media_items al JOIN media_items t ON t.parent_id = al.id AND t.deleted_at IS NULL
		WHERE al.library_id = $1 AND al.type = 'album' AND al.deleted_at IS NULL
		GROUP BY al.id ORDER BY 1`, fmt.Sprintf(values, "al"), fmt.Sprintf(values, "t")), f.lib.ID)
	if err != nil {
		f.t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var album string
		if err := rows.Scan(&album); err != nil {
			f.t.Fatal(err)
		}
		out = append(out, album)
	}
	return out
}

// asBefore is for a song that isn't tagged this time.
const asBefore = "as before"

// tagSongs writes three songs. Each value has the year and the genres of one, as "1976 Rock+Pop",
// or of all three if it is the only one.
func (f *missingFixture) tagSongs(folder, album string, values ...string) (paths []string) {
	f.t.Helper()
	f.tagged++
	for i, song := range []string{"01 Tonight", "02 Chameleon", "03 Cage"} {
		value := values[i%len(values)]
		if value == asBefore {
			continue
		}
		year, genres, _ := strings.Cut(value, " ")
		// The size says that a file is another one. The time doesn't, here.
		tags := []string{"ARTIST=Elton John", "ALBUM=" + album, "TRACKNUMBER=" + song[:2], "TITLE=" + song[3:], "NOTE=" + strings.Repeat("x", f.tagged)}
		if year != "" {
			tags = append(tags, "DATE="+year)
		}
		for _, genre := range strings.Split(genres, "+") {
			tags = append(tags, "GENRE="+genre)
		}
		paths = append(paths, f.put(folder+"/"+song+".flac", tags...))
	}
	return paths
}

// Somebody corrects the year and the genres. A song has those of its files, and an album follows
// its songs, but for what an admin has edited.
func TestIntegration_Retagged_YearAndGenres(t *testing.T) {
	const old, corrected, none = "2014 Pop", "1976 Soft Rock", ""
	const all = "Blue Moves: 1976 Soft Rock (1976 Soft Rock, 1976 Soft Rock, 1976 Soft Rock)"
	type step func(f *missingFixture)
	tag := func(values ...string) step {
		return func(f *missingFixture) { f.tagSongs("Blue Moves", "Blue Moves", values...) }
	}
	copies := func(values ...string) step { // in another format, say
		return func(f *missingFixture) { f.tagSongs("Copies", "Blue Moves", values...) }
	}
	edit := func(kind string) step {
		return func(f *missingFixture) {
			f.exec(`UPDATE media_items SET year = 1999, genres = '{Mine}', locked_fields = '{genres,year}'
				WHERE library_id = $1 AND type = $2 AND COALESCE(index, 2) = 2`, f.lib.ID, kind)
		}
	}
	for _, tc := range []struct {
		name  string
		old   []string // nil: "2014 Pop"
		more  step     // before the tags are corrected
		steps []step   // each followed by a scan
		want  []string
	}{
		{name: "on all songs", steps: []step{tag(corrected)}, want: []string{all}},
		{name: "on one song", steps: []step{tag(asBefore, corrected, asBefore)},
			want: []string{"Blue Moves: 2014 Pop (2014 Pop, 1976 Soft Rock, 2014 Pop)"}},
		{name: "on one song after the other", want: []string{all},
			steps: []step{tag(corrected, asBefore, asBefore), tag(asBefore, corrected, asBefore), tag(asBefore, asBefore, corrected)}},
		{name: "on one song after the other, and each had its own", old: []string{old, "1999 Disco", "1998 Funk"}, want: []string{all},
			steps: []step{tag(corrected, asBefore, asBefore), tag(asBefore, corrected, asBefore), tag(asBefore, asBefore, corrected)}},
		{name: "the year only", steps: []step{tag("1976 Pop")}, want: []string{"Blue Moves: 1976 Pop (1976 Pop, 1976 Pop, 1976 Pop)"}},
		{name: "the genres only", steps: []step{tag("2014 Rock+Pop")}, want: []string{"Blue Moves: 2014 Rock+Pop (2014 Rock+Pop, 2014 Rock+Pop, 2014 Rock+Pop)"}},
		{name: "a year for each song", steps: []step{tag("1974 Pop", "1975 Pop", "1976 Pop")},
			want: []string{"Blue Moves: 2014 Pop (1974 Pop, 1975 Pop, 1976 Pop)"}},
		{name: "genres for each song", steps: []step{tag("2014 Rock+Soul", "2014 Rock", "2014 Rock")},
			want: []string{"Blue Moves: 2014 Rock (2014 Rock+Soul, 2014 Rock, 2014 Rock)"}},
		{name: "there weren't any", old: []string{none}, steps: []step{tag(corrected)}, want: []string{all}},
		{name: "there aren't any now", steps: []step{tag(none)}, want: []string{"Blue Moves: 2014 Pop (2014 Pop, 2014 Pop, 2014 Pop)"}},
		{name: "a song is edited", more: edit("track"), steps: []step{tag(corrected)},
			want: []string{"Blue Moves: 1976 Soft Rock (1976 Soft Rock, 1999 Mine, 1976 Soft Rock)"}},
		{name: "the album is edited", more: edit("album"), steps: []step{tag(corrected)},
			want: []string{"Blue Moves: 1999 Mine (1976 Soft Rock, 1976 Soft Rock, 1976 Soft Rock)"}},
		{name: "with the title of the album", want: []string{strings.Replace(all, "Moves", "Moves II", 1)},
			steps: []step{func(f *missingFixture) { f.tagSongs("Blue Moves", "Blue Moves II", corrected) }}},
		{name: "with the title of the album, on one song after the other", want: []string{strings.Replace(all, "Moves", "Moves II", 1)}, steps: []step{
			func(f *missingFixture) { f.tagSongs("Blue Moves", "Blue Moves II", corrected, asBefore, asBefore) },
			func(f *missingFixture) { f.tagSongs("Blue Moves", "Blue Moves II", asBefore, corrected, asBefore) },
			func(f *missingFixture) { f.tagSongs("Blue Moves", "Blue Moves II", asBefore, asBefore, corrected) },
		}},
		{name: "one song is from another album", want: []string{"Blue Moves: 2014 Pop (2014 Pop, 2014 Pop)", "Madman: 1971 Rock (1971 Rock)"},
			steps: []step{func(f *missingFixture) { f.tagSongs("Blue Moves", "Madman", asBefore, asBefore, "1971 Rock") }}},
		{name: "one of two files of a song", more: copies(asBefore, asBefore, old), steps: []step{tag(corrected)},
			want: []string{"Blue Moves: 2014 Pop (1976 Soft Rock, 1976 Soft Rock, 2014 Pop)"}},
		{name: "both files of a song, one after the other", more: copies(asBefore, asBefore, old), want: []string{all},
			steps: []step{tag(corrected), copies(asBefore, asBefore, corrected)}},
		{name: "both files of a song, and one has none", more: copies(asBefore, asBefore, none), steps: []step{tag(corrected)}, want: []string{all}},
		{name: "with other names of the files", want: []string{all}, steps: []step{func(f *missingFixture) {
			if err := os.RemoveAll(filepath.Join(f.root, "Blue Moves")); err != nil {
				f.t.Fatal(err)
			}
			for _, path := range f.tagSongs("Blue Moves", "Blue Moves", corrected) {
				f.move(path, filepath.Join(f.root, "Blue Moves", "Elton John - "+filepath.Base(path)))
			}
		}}},
	} {
		for _, folders := range []bool{false, true} {
			name := tc.name
			if folders {
				name += ", in a watched library"
			}
			t.Run(name, func(t *testing.T) {
				f := newMissingFixture(t, "music")
				f.sc = f.newScanner(nil, oneByOne{}) // so the album has the values of the first song
				values := tc.old
				if values == nil {
					values = []string{old}
				}
				entry := f.entriesOf(f.tagSongsAndScan(values...))[0]
				album := f.above(entry)[0]
				if tc.more != nil {
					tc.more(f)
					f.scan()
				}
				f.use(entry)
				for _, step := range tc.steps {
					step(f)
					if folders {
						for _, dir := range []string{"Blue Moves", "Copies"} {
							if _, err := os.Stat(filepath.Join(f.root, dir)); err == nil {
								f.scanFolder(filepath.Join(f.root, dir, "any"))
							}
						}
					} else {
						f.scan()
					}
				}
				if got := f.yearsAndGenres(); !slices.Equal(got, tc.want) {
					t.Errorf("the library has\n  %q, want\n  %q", got, tc.want)
				}
				f.wantUsed("after the scans", entry)
				if now := f.above(entry)[0]; now != album {
					t.Error("the album has another entry")
				}
				f.scan()
				if got := f.yearsAndGenres(); !slices.Equal(got, tc.want) {
					t.Errorf("one more scan makes it\n  %q", got)
				}
			})
		}
	}
}

func (f *missingFixture) tagSongsAndScan(values ...string) []string {
	f.t.Helper()
	paths := f.tagSongs("Blue Moves", "Blue Moves", values...)
	f.scan()
	return paths
}

// The tags were corrected when an older version didn't take that over. It does when an admin has
// all files read again ("Re-probe technical metadata").
func TestIntegration_Retagged_CorrectedEarlier(t *testing.T) {
	f := newMissingFixture(t, "music")
	paths := f.tagSongsAndScan("1976 Soft Rock")
	entry := f.entriesOf(paths)[0]
	f.use(entry)
	f.exec(`UPDATE media_items SET year = 2014, genres = '{Pop}' WHERE library_id = $1 AND type IN ('album', 'track')`, f.lib.ID)
	want := func(when, want string) {
		t.Helper()
		if got := f.yearsAndGenres(); !slices.Equal(got, []string{want}) {
			t.Errorf("%s: the library has %q, want %q", when, got, want)
		}
	}
	f.scan()
	want("after a scan", "Blue Moves: 2014 Pop (2014 Pop, 2014 Pop, 2014 Pop)")
	if _, err := f.q.ClearActiveFileHashesForReprobe(context.Background(), pgtype.UUID{Bytes: f.lib.ID, Valid: true}); err != nil {
		t.Fatal(err)
	}
	f.scan()
	want("read again", "Blue Moves: 1976 Soft Rock (1976 Soft Rock, 1976 Soft Rock, 1976 Soft Rock)")
	f.wantUsed("read again", entry)
}

// Files are read again, and have the same year and genres. Nobody has to hear of that.
func TestIntegration_Retagged_NothingNew(t *testing.T) {
	f := newMissingFixture(t, "music")
	f.tagSongsAndScan("1976 Rock+Pop")
	changed := func() (at string) {
		f.one(&at, `SELECT string_agg(updated_at::text, ', ' ORDER BY id) FROM media_items WHERE library_id = $1 AND type IN ('album', 'track')`, f.lib.ID)
		return at
	}
	before := changed()
	f.tagSongsAndScan("1976 Rock+Pop")
	if after := changed(); after != before {
		t.Errorf("an entry was written:\n%s\n%s", before, after)
	}
}

// knowsAlbum is a provider that says the same about each album.
type knowsAlbum struct {
	provider
	says metadata.AlbumResult
}

func (knowsAlbum) SearchArtist(context.Context, string) (*metadata.ArtistResult, error) {
	return nil, nil
}
func (k knowsAlbum) SearchAlbums(context.Context, string, string) ([]metadata.AlbumResult, error) {
	return []metadata.AlbumResult{k.says}, nil
}

// What was looked up for an album isn't from its songs, and stays.
func TestIntegration_Retagged_LookedUp(t *testing.T) {
	const songs = " (1976 Soft Rock, 1976 Soft Rock, 1976 Soft Rock)"
	for _, tc := range []struct {
		name string
		says metadata.AlbumResult
		want string
	}{
		{"the year and genres", metadata.AlbumResult{Description: "A double album.", Year: 1977, Genres: []string{"Art Rock"}}, "1977 Art Rock"},
		{"the year", metadata.AlbumResult{Description: "A double album.", Year: 1977}, "1977 Soft Rock"},
		{"the genres", metadata.AlbumResult{Description: "A double album.", Genres: []string{"Art Rock"}}, "1976 Art Rock"},
		{"neither", metadata.AlbumResult{Description: "A double album."}, "1976 Soft Rock"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newMissingFixture(t, "music")
			logger := slog.New(slog.NewTextHandler(io.Discard, nil))
			svc := media.NewService(&mediaAdapter{q: f.q}, &mediaAdapter{q: f.q}, logger)
			enricher := scanner.NewEnricher(func() metadata.Agent { return nil }, artwork.New(t.TempDir()), svc, func() []string { return []string{f.root} }, logger)
			enricher.SetMusicAgentFn(func() metadata.MusicAgent { return knowsAlbum{says: tc.says} })
			f.sc = scanner.New(svc, enricher, manyReaders{}, logger)
			f.tagSongsAndScan("2014 Pop")
			f.tagSongsAndScan("1976 Soft Rock")
			if got, want := f.yearsAndGenres(), []string{"Blue Moves: " + tc.want + songs}; !slices.Equal(got, want) {
				t.Errorf("the library has\n  %q, want\n  %q", got, want)
			}
		})
	}
}

// A CD was ripped without titles, and gets them later.
func TestIntegration_Retagged_FirstTitles(t *testing.T) {
	f := newMissingFixture(t, "music")
	paths := f.putAlbum("Rip", "Unknown Artist", "Unknown Album (1 May 2009)", "01 Track 01", "02 Track 02")
	f.scan()
	entries := f.entriesOf(paths)
	entries = append(entries, f.above(entries[0])...)
	f.use(entries[0])
	for i, title := range []string{"King of the Mountain", "Pi"} {
		f.put("Rip/"+filepath.Base(paths[i]), "ARTIST=Kate Bush", "ALBUM=Aerial", "TITLE="+title, fmt.Sprint("TRACKNUMBER=", i+1))
	}
	f.scan()
	f.wantMusic("with titles", "Kate Bush / Aerial: 01 King of the Mountain, 02 Pi")
	f.wantEntriesOf("with titles", paths, entries)
	f.wantUsed("with titles", entries[0])
	if above := f.above(entries[0]); !slices.Equal(above, entries[2:]) {
		t.Error("the album and the artist have other entries")
	}
}

// An admin gives an artist another name in OnScreen. New files still have the old one.
func TestIntegration_Retagged_RenamedInOnScreen(t *testing.T) {
	const old = "Elton John / Blue Moves: 01 Tonight, 02 Chameleon"
	const renamed = "Sir Elton / Blue Moves: 01 Tonight, 02 Chameleon"
	for _, tc := range []struct {
		name   string
		rename string // "" for the artist's own name
		come   func(f *missingFixture)
		want   []string
	}{
		{"a new album", "Sir Elton", func(f *missingFixture) { f.putAlbum("New", "Elton John", "Madman", "01 Levon", "02 Tiny Dancer") },
			[]string{renamed, "Sir Elton / Madman: 01 Levon, 02 Tiny Dancer"}},
		{"a new song", "Sir Elton", func(f *missingFixture) { f.putAlbum("Blue Moves", "Elton John", "Blue Moves", "03 Cage") },
			[]string{renamed + ", 03 Cage"}},
		{"an album with a guest", "Sir Elton", func(f *missingFixture) {
			f.putAlbum("New", "Elton John feat. Kiki Dee", "Duets", "01 Don't Go")
			f.putAlbum("New", "Elton John & Dua Lipa", "Duets", "02 Cold Heart")
		}, []string{renamed, "Sir Elton / Duets: 01 Don't Go, 02 Cold Heart"}},
		{"an artist whose name is only like it", "Sir Elton", func(f *missingFixture) {
			f.putAlbum("New", "Elton Johnson", "Madman", "01 Levon")
			f.putAlbum("Newer", "Elton", "Madman", "01 Levon")
		}, []string{renamed, "Elton Johnson / Madman: 01 Levon", "Elton / Madman: 01 Levon"}},
		{"an artist with the new name", "Sir Elton", func(f *missingFixture) { f.putAlbum("New", "Sir Elton", "Madman", "01 Levon") },
			[]string{renamed, "Sir Elton / Madman: 01 Levon"}},
		{"a new album, and nobody was renamed", "", func(f *missingFixture) { f.putAlbum("New", "Elton Jon", "Madman", "01 Levon") },
			[]string{old, "Elton Jon / Madman: 01 Levon"}},
		{"the old files have the right name now", "Sir Elton", func(f *missingFixture) {
			f.putAlbum("Blue Moves", "Elton Hercules John", "Blue Moves", "01 Tonight", "02 Chameleon")
			f.putAlbum("New", "Elton Hercules John", "Madman", "01 Levon")
		}, []string{renamed, "Sir Elton / Madman: 01 Levon"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newMissingFixture(t, "music")
			paths := f.putAlbum("Blue Moves", "Elton John", "Blue Moves", "01 Tonight", "02 Chameleon")
			f.scan()
			entries := f.entriesOf(paths)
			artist := f.above(entries[0])[1]
			f.use(entries[0])
			if tc.rename != "" {
				f.exec(`UPDATE media_items SET title = $2, sort_title = $2, locked_fields = '{title}' WHERE id = $1`, artist, tc.rename)
			}
			tc.come(f)
			f.scan()
			f.wantMusic("after the scan", tc.want...)
			f.wantEntriesOf("after the scan", paths, entries)
			f.wantUsed("after the scan", entries[0])
			if now := f.above(entries[0])[1]; now != artist {
				t.Error("the songs are on another artist")
			}
		})
	}
}

// What an admin has named stays so, and the tags are corrected.
func TestIntegration_Retagged_KeepsEditedNames(t *testing.T) {
	songs := []string{"01 Tonight", "02 Chameleon"}
	for _, tc := range []struct {
		name          string
		album, artist string // edited
		retag         func(f *missingFixture)
		want          string
	}{
		{"the album is edited, and its title corrected", "The blue one", "", func(f *missingFixture) { f.putAlbum("Blue Moves", "Elton Jon", "Blue Moves", songs...) },
			"Elton Jon / The blue one: 01 Tonight, 02 Chameleon"},
		{"the album is edited, and the artist corrected", "The blue one", "", func(f *missingFixture) {
			f.putAlbum("Blue Moves", "Elton John", "Blue Moves [Remastered]", songs...)
		}, "Elton John / The blue one: 01 Tonight, 02 Chameleon"},
		{"the artist is edited, and the name corrected", "", "Sir Elton", func(f *missingFixture) {
			f.putAlbum("Blue Moves", "Elton John", "Blue Moves [Remastered]", songs...)
		}, "Sir Elton / Blue Moves [Remastered]: 01 Tonight, 02 Chameleon"},
		{"the artist is edited, and the album's title corrected", "", "Sir Elton", func(f *missingFixture) { f.putAlbum("Blue Moves", "Elton Jon", "Blue Moves", songs...) },
			"Sir Elton / Blue Moves: 01 Tonight, 02 Chameleon"},
		{"both are edited, and all is corrected", "The blue one", "Sir Elton", func(f *missingFixture) { f.putAlbum("Blue Moves", "Elton John", "Blue Moves", songs...) },
			"Sir Elton / The blue one: 01 Tonight, 02 Chameleon"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newMissingFixture(t, "music")
			paths := f.putAlbum("Blue Moves", "Elton Jon", "Blue Moves [Remastered]", songs...)
			f.scan()
			entries := f.entriesOf(paths)
			above := f.above(entries[0])
			f.use(entries[0])
			for i, name := range []string{tc.album, tc.artist} {
				if name != "" {
					f.exec(`UPDATE media_items SET title = $2, sort_title = $2, locked_fields = '{title}' WHERE id = $1`, above[i], name)
				}
			}
			tc.retag(f)
			f.scan()
			f.wantMusic("after the scan", tc.want)
			f.wantEntriesOf("after the scan", paths, entries)
			f.wantUsed("after the scan", entries[0])
			if now := f.above(entries[0]); !slices.Equal(now, above) {
				t.Errorf("the album or the artist has another entry: %v, want %v", now, above)
			}
		})
	}
}

// An artist whom others' songs name too stays with the old name: their tags have that.
func TestIntegration_Retagged_NamedOnAnothersSong(t *testing.T) {
	f := newMissingFixture(t, "music")
	f.sc.WithArtistCredits(musicCreditStore{q: f.q})
	paths := f.putAlbum("Blue Moves", "Elton Jon", "Blue Moves", "01 Tonight", "02 Chameleon")
	f.put("Kiki/01 Loving.flac", "ARTIST=Kiki Dee feat. Elton Jon", "ALBUMARTIST=Kiki Dee", "ALBUM=Loving", "TITLE=Loving", "TRACKNUMBER=1")
	f.scan()
	entries := f.entriesOf(paths)
	above := f.above(entries[0])
	f.putAlbum("Blue Moves", "Elton John", "Blue Moves", "01 Tonight", "02 Chameleon")
	f.scan()
	f.wantMusic("after the scan", "Elton John / Blue Moves: 01 Tonight, 02 Chameleon", "Kiki Dee / Loving: 01 Loving")
	f.wantEntriesOf("after the scan", paths, entries)
	if now := f.above(entries[0]); now[0] != above[0] || now[1] == above[1] {
		t.Error("the album should have moved to a new artist")
	}
	var guest string
	f.one(&guest, `SELECT a.title FROM track_artists ta JOIN media_items a ON a.id = ta.artist_id JOIN media_items t ON t.id = ta.track_id WHERE t.title = 'Loving'`)
	if guest != "Elton Jon" {
		t.Errorf("the guest is %q now", guest)
	}

	// And a guest whom an admin has renamed is found by the name in the tags.
	f.exec(`UPDATE media_items SET title = 'Sir Elton', locked_fields = '{title}' WHERE id = $1`, f.above(entries[0])[1])
	f.put("Dua/01 Cold Heart.flac", "ARTIST=Dua Lipa feat. Elton John", "ALBUMARTIST=Dua Lipa", "ALBUM=Cold Heart", "TITLE=Cold Heart", "TRACKNUMBER=1")
	f.scan()
	f.one(&guest, `SELECT a.title FROM track_artists ta JOIN media_items a ON a.id = ta.artist_id JOIN media_items t ON t.id = ta.track_id WHERE t.title = 'Cold Heart'`)
	if guest != "Sir Elton" {
		t.Errorf("the guest on a new song is %q", guest)
	}
}
