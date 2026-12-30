package media

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
)

// songsOf reads "1 Tonight 470": number 1, 470 seconds long. "2-1 Tonight" is on the second disc,
// and what has no length is of unknown length.
func songsOf(folder string, songs ...string) []AlbumSong {
	files := filesIn(folder, 0, songs...)
	for i := range files {
		words := strings.Fields(files[i].Title)
		if seconds, err := strconv.ParseFloat(words[len(words)-1], 64); err == nil && len(words) > 1 {
			files[i].Title = strings.Join(words[:len(words)-1], " ")
			files[i].Length = func() time.Duration { return time.Duration(seconds * float64(time.Second)) }
		}
		files[i].Path = fmt.Sprintf("%s/%d-%02d %s.flac", folder, files[i].Disc, files[i].Number, files[i].Title)
	}
	return files
}

// shelved is an album of the library. Two songs with one number are two files of one.
func shelved(artist, title string, songs ...string) KnownAlbum {
	album := KnownAlbum{ID: uuid.New(), ArtistID: uuid.New(), Artist: artist, Title: title}
	entries := map[songPlace]uuid.UUID{}
	for i, song := range songsOf("/old/"+title, songs...) {
		if entries[song.place()] == uuid.Nil || song.Number == 0 {
			entries[song.place()] = uuid.New()
		} else {
			song.Path += fmt.Sprint(".", i)
		}
		album.Songs = append(album.Songs, AlbumTrack{AlbumID: album.ID, TrackID: entries[song.place()], AlbumSong: song})
	}
	return album
}

func TestFormerSongs(t *testing.T) {
	three := []string{"1 Tonight 470", "2 Chameleon 320", "3 Cage 200"}
	plain := []string{"1 Tonight", "2 Chameleon", "3 Cage"}
	old := func(songs ...string) []KnownAlbum { return []KnownAlbum{shelved("Elton John", "Old", songs...)} }
	for _, tc := range []struct {
		name          string
		artist, title string   // "Elton John" and "New" if they are empty
		now           []string // a song that ends in "+" has an entry already, and one in "*" had another file before
		albums        []KnownAlbum
		there         string // files that aren't gone
		want          string // for each new song: what it was, only the album, or "-"
	}{
		{name: "the title of the album", now: three, albums: old(three...), want: "Old/Tonight Old/Chameleon Old/Cage"},
		{name: "the name of the artist", artist: "Reg Dwight", title: "Old", now: three, albums: old(three...), want: "Old/Tonight Old/Chameleon Old/Cage"},
		{name: "both", artist: "Reg Dwight", now: three, albums: old(three...), want: "Old/Tonight Old/Chameleon Old/Cage"},
		{name: "both, for two songs", artist: "Reg Dwight", now: three[:2], albums: old(three[:2]...)},
		{name: "both, and one is as long as before", artist: "Reg Dwight", now: append(slices.Clone(plain[:2]), three[2]), albums: old(three...)},
		{name: "nobody knows how long they are", now: plain, albums: old(three...), want: "Old/Tonight Old/Chameleon Old/Cage"},
		{name: "the same, and one is new", now: append(slices.Clone(plain), "4 Planes"), albums: old(three...)},
		{name: "the same, and one has another title", now: []string{"1 Tonight", "2 Chameleon (Live)", "3 Cage"}, albums: old(plain...)},
		{name: "the same, and one has another number", now: []string{"1 Tonight", "2 Chameleon", "4 Cage"}, albums: old(plain...)},
		{name: "a second longer", now: []string{"1 Tonight 471"}, albums: old("1 Tonight 470"), want: "Old/Tonight"},
		{name: "more than a second longer", now: []string{"1 Tonight 471.1"}, albums: old("1 Tonight 470")},
		{name: "another recording", now: []string{"1 Tonight 480", "2 Chameleon 330", "3 Cage 210"}, albums: old(three...)},

		{name: "the titles of the songs", now: three, albums: old("1 Tonight (2014 Remaster) 470", "2 02 Chameleon 320", "3 Cage 200"), want: "Old/Tonight_(2014_Remaster) Old/02_Chameleon Old/Cage"},
		{name: "one had another title altogether", now: three, albums: old("1 Tonight 470", "2 Kameleon 320", "3 Cage 200"), want: "Old/Tonight Old/Kameleon Old/Cage"},
		{name: "two of three had", now: three, albums: old("1 Tonite 470", "2 Kameleon 320", "3 Cage 200")},
		{name: "none had a title", now: three, albums: old("1 Track 01 470", "2 Track 02 320", "3 Track 03 200")},
		{name: "none has a title", now: []string{"1 Track 01 470", "2 Track 02 320"}, albums: old("1 Track 01 470", "2 Track 02 320")},
		{name: "the order of the songs", now: []string{"2 Tonight 470", "1 Chameleon 320", "3 Cage 200"}, albums: old(three...), want: "Old/Tonight Old/Chameleon Old/Cage"},
		{name: "they had no numbers", now: three, albums: old("0 Tonight 470", "0 Chameleon 320", "0 Cage 200"), want: "Old/Tonight Old/Chameleon Old/Cage"},

		{name: "the files are there", now: three, albums: old(three...), there: "Tonight Chameleon Cage"},
		{name: "the rest is still to come", now: three[:1], albums: old(three...), there: "Chameleon Cage", want: "Old/Tonight"},
		{name: "as many are gone", now: three[:1], albums: old(three...), there: "Cage", want: "Old/Tonight"},
		{name: "more are gone", now: three[:1], albums: old(three...)},
		{name: "one song of the album", now: []string{"1 Chameleon 320"}, albums: old(three...)},
		{name: "an album with the song of a single", now: append(slices.Clone(three), "4 Planes 270"), albums: old("1 Tonight 470")},
		{name: "one in four has come with them", now: append(slices.Clone(three), "4 Planes 270"), albums: old(three...), want: "Old/Tonight Old/Chameleon Old/Cage Old"},
		{name: "two have", now: append(slices.Clone(three), "4 Planes 270", "5 Levon 310"), albums: old(three...)},
		{name: "another file of the song is there", now: three, albums: old("1 Tonight 470", "1 Tonight 470", "2 Chameleon 320", "3 Cage 200"), there: ".1"},
		{name: "the song had two files", now: three, albums: old("1 Tonight 470", "1 Tonight 472", "2 Chameleon 320", "3 Cage 200"), want: "Old/Tonight Old/Chameleon Old/Cage"},
		{name: "a song has two files now", now: append([]string{"1 Tonight 470.2"}, three...), albums: old(three...), want: "Old/Tonight Old/Tonight Old/Chameleon Old/Cage"},
		{name: "two songs of one title", now: []string{"1 Reprise 60", "2 Reprise 60"}, albums: old("1 Reprise 60")},

		{name: "two discs that were two albums", now: []string{"1-1 Tonight 470", "1-2 Cage 200", "2-1 Planes 270", "2-2 Levon 310"},
			albums: []KnownAlbum{shelved("Elton John", "One", "1 Tonight 470", "2 Cage 200"), shelved("Elton John", "Two", "1 Planes 270", "2 Levon 310")},
			want:   "One/Tonight One/Cage Two/Planes Two/Levon"},
		{name: "a second disc has come with the first", now: []string{"1-1 Tonight 470", "1-2 Cage 200", "2-1 Planes 270", "2-2 Levon 310"},
			albums: old("1 Tonight 470", "2 Cage 200"), want: "Old/Tonight Old/Cage Old Old"},
		{name: "the second disc of an album", now: []string{"2-1 Planes 270"}, albums: old("1-1 Tonight 470", "1-2 Cage 200", "2-1 Planes 270"), want: "Old/Planes"},
		{name: "a song of that number on another disc", now: []string{"2-1 Tonight"}, albums: old("1-1 Tonight")},
		{name: "the songs of a compilation", artist: "Various Artists", title: "Now", now: three, albums: []KnownAlbum{
			shelved("Elton John", "Now", "1 Tonight 470"), shelved("Kiki Dee", "Now", "2 Chameleon 320"), shelved("Kate Bush", "Now", "3 Cage 200"),
		}, want: "Now/Tonight Now/Chameleon Now/Cage"},
		{name: "songs of three singles", artist: "Various Artists", title: "Now", now: three, albums: []KnownAlbum{
			shelved("Elton John", "Tonight", "1 Tonight 470"), shelved("Kiki Dee", "Chameleon", "2 Chameleon 320"), shelved("Kate Bush", "Cage", "3 Cage 200"),
		}},

		{name: "the one that is as long", now: three, albums: []KnownAlbum{
			shelved("Elton John", "Stereo", "1 Tonight 470.5", "2 Chameleon 320.5", "3 Cage 200.5"), shelved("Elton John", "Mono", three...),
		}, want: "Mono/Tonight Mono/Chameleon Mono/Cage"},
		{name: "the one with its names", now: three, albums: []KnownAlbum{shelved("Kiki Dee", "New", three...), shelved("Elton John", "new", three...)}, want: "new/Tonight new/Chameleon new/Cage"},
		{name: "the one that has more of them", now: three, albums: []KnownAlbum{shelved("Elton John", "New", three[:2]...), shelved("Elton John", "All", three...)}, want: "All/Tonight All/Chameleon All/Cage"},

		{name: "the first ones have come before", now: []string{"1 Tonight 470*", "2 Chameleon 320*", "3 Cage 200"}, albums: old("3 Cage 200"), want: "- - Old/Cage"},
		{name: "the first ones have come before, as new songs", artist: "Reg Dwight", now: []string{"1 Tonight 470+", "2 Chameleon 320+", "3 Cage 200"}, albums: old(three...), want: "- - Old/Cage"},
		{name: "all have come before", now: []string{"1 Tonight 470+", "2 Chameleon 320+"}, albums: old(three[:2]...)},
		{name: "none of the new ones is found", now: []string{"1 Tonight 470+", "2 Chameleon 320+", "3 Cage 200+", "4 Planes 270"}, albums: old(three...)},
		{name: "the others are of the new album", now: []string{"1 Planes 270+", "2 Chameleon 320", "3 Cage 200"}, albums: old(three[1:]...)},
		{name: "no album", now: three},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var songs []ScannedSong
			for _, song := range tc.now {
				name := strings.TrimRight(song, "+*")
				songs = append(songs, ScannedSong{AlbumSong: songsOf("/new", name)[0], Known: name != song, Renamed: strings.HasSuffix(song, "*")})
			}
			if tc.name == "a song has two files now" {
				songs[1].Path += ".mp3"
			}
			asked := 0
			gone := func(file AlbumTrack) bool {
				asked++
				return !slices.ContainsFunc(strings.Fields(tc.there), func(song string) bool {
					return strings.HasSuffix(strings.TrimSuffix(file.Path, ".flac"), song)
				})
			}
			artist, title := tc.artist, tc.title
			if artist == "" {
				artist = "Elton John"
			}
			if title == "" {
				title = "New"
			}
			was := FormerSongs(artist, title, songs, tc.albums, gone)
			var got []string
			for _, song := range songs {
				file, found := was[song.Path]
				name := "-"
				for _, album := range tc.albums {
					if album.ID == file.AlbumID && found {
						name = album.Title
					}
				}
				if file.TrackID != uuid.Nil {
					name += "/" + strings.ReplaceAll(file.Title, " ", "_")
				}
				got = append(got, name)
			}
			if len(was) == 0 {
				got = nil
			}
			if strings.Join(got, " ") != tc.want {
				t.Errorf("got %q, want %q", strings.Join(got, " "), tc.want)
			}
			if tc.name == "both, for two songs" && asked > 0 {
				t.Errorf("%d files were looked for, though it can't be sure", asked)
			}
		})
	}
}

// formerShelf has albums that ListAlbumsWithSongs finds, and says which files are known.
type formerShelf struct {
	*albumShelf
	found    []KnownAlbum
	titles   []string // that it was asked for
	foundErr error
	known    map[string]bool
	knownErr error
}

func (q *formerShelf) ListAlbumsWithSongs(_ context.Context, _ uuid.UUID, _, _ string, titles []string) ([]KnownAlbum, error) {
	q.titles = titles
	return slices.Clone(q.found), q.foundErr
}

func (q *formerShelf) ListKnownFiles(context.Context, []string) (map[string]bool, error) {
	return q.known, q.knownErr
}

func newFormerShelf() (*formerShelf, *Service) {
	shelf, _ := newAlbumShelf()
	q := &formerShelf{albumShelf: shelf}
	return q, NewService(q, q, nil)
}

// hide adds an item whose files are missing.
func (q *formerShelf) hide(kind, title string, parent *uuid.UUID, files ...string) uuid.UUID {
	length := int64(470_000)
	return q.remember(RememberedItem{Type: kind, Title: title, ParentID: parent, FilePaths: files, DurationMS: &length})
}

func TestListAlbumsWithSongs(t *testing.T) {
	q, svc := newFormerShelf()
	live := func(kind, title string, parent *uuid.UUID) uuid.UUID {
		id := uuid.New()
		q.items[id] = Item{ID: id, Type: kind, Title: title, ParentID: parent}
		return id
	}
	song := func(album uuid.UUID, title string) {
		q.songs = append(q.songs, AlbumTrack{AlbumID: album, TrackID: uuid.New(), AlbumSong: AlbumSong{Path: "/m/" + title, Title: title}})
	}
	elton := live("artist", "Elton John", nil)
	found := live("album", "Blue Moves", &elton)
	song(found, "Tonight")
	q.found = []KnownAlbum{{ID: found, Title: "Blue Moves", ArtistID: elton, Artist: "Elton John"}}
	q.hide("track", "Idol", &found, "/m/idol.flac", "/m/idol.mp3") // one that the live album has lost

	// Hidden with its artist.
	jon := q.hide("artist", "Elton Jon", nil)
	madman := q.hide("album", "Madman", &jon)
	q.hide("track", "Levon", &madman, "/m/levon.flac")
	// Hidden, of the artist, and with none of the songs.
	honky := q.hide("album", "Honky", &elton)
	q.hide("track", "Mellow", &honky, "/m/mellow.flac")
	// Live, and what is asked for is hidden.
	kiki := live("artist", "Kiki Dee", nil)
	loving := live("album", "Loving", &kiki)
	song(loving, "Free")
	q.hide("track", "levon!", &loving, "/m/kiki.flac")
	// Without any of the songs, without an artist, and deleted.
	q.hide("track", "Pi", &kiki, "/m/pi.flac")
	loose := q.hide("album", "Loose", nil)
	q.hide("track", "Levon", &loose, "/m/loose.flac")
	deleted := uuid.New()
	q.hide("track", "Levon", &deleted, "/m/deleted.flac")

	ctx := WithScanCache(context.Background(), NewScanCache(0))
	list := func() []string {
		t.Helper()
		albums, err := svc.ListAlbumsWithSongs(ctx, uuid.New(), "elton john", "Madman", songsOf("/m", "1 Tonight 470", "2 Levon 310", "3 Track 03 200"))
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, album := range albums {
			var songs []string
			for _, song := range album.Songs {
				if song.AlbumID != album.ID || song.TrackID == uuid.Nil {
					t.Errorf("%s of %s has no entry", song.Title, album.Title)
				}
				name := song.Title + " " + song.Path
				if song.Length != nil {
					name += fmt.Sprint(" ", song.Length())
				}
				songs = append(songs, name)
			}
			slices.Sort(songs)
			got = append(got, album.Artist+" / "+album.Title+": "+strings.Join(songs, ", "))
		}
		slices.Sort(got[1:]) // the ones from the database come first
		return got
	}
	want := []string{
		"Elton John / Blue Moves: Idol /m/idol.flac 7m50s, Idol /m/idol.mp3 7m50s, Tonight /m/Tonight",
		"Elton John / Honky: Mellow /m/mellow.flac 7m50s",
		"Elton Jon / Madman: Levon /m/levon.flac 7m50s",
		"Kiki Dee / Loving: Free /m/Free, levon! /m/kiki.flac 7m50s",
	}
	if got := list(); !slices.Equal(got, want) {
		t.Errorf("got\n  %q, want\n  %q", got, want)
	}
	if !slices.Equal(q.titles, []string{"Tonight", "Levon"}) {
		t.Errorf("asked for %q", q.titles)
	}

	// A hidden artist of that name has it too, and one that is back is live.
	john := q.hide("artist", "ELTON JOHN", nil)
	q.hide("track", "Skyline Pigeon", func() *uuid.UUID { id := q.hide("album", "Empty Sky", &john); return &id }(), "/m/sky.flac")
	ctx = WithScanCache(context.Background(), NewScanCache(0))
	if got := list(); !slices.Contains(got, "ELTON JOHN / Empty Sky: Skyline Pigeon /m/sky.flac 7m50s") {
		t.Errorf("got %q, want the album of the hidden artist too", got)
	}

	q.titles = nil
	if got, err := svc.ListAlbumsWithSongs(ctx, uuid.New(), "Elton John", "Rip", songsOf("/m", "1 Track 01 200", "2 Track 02 200")); err != nil || got != nil || q.titles != nil {
		t.Errorf("songs without titles: got %v, %v", got, err)
	}
	for _, broken := range []*error{&q.foundErr, &q.songsErr} {
		*broken = errors.New("connection lost")
		if _, err := svc.ListAlbumsWithSongs(ctx, uuid.New(), "Elton John", "Madman", songsOf("/m", "1 Levon")); !errors.Is(err, *broken) {
			t.Errorf("got %v, want the error", err)
		}
		*broken = nil
	}
}

func TestScannedSongs(t *testing.T) {
	q, svc := newFormerShelf()
	songs := songsOf("/m", "1 A", "2 B", "3 C")
	q.known = map[string]bool{songs[0].Path: false, songs[1].Path: true}
	got, err := svc.ScannedSongs(context.Background(), songs)
	if err != nil {
		t.Fatal(err)
	}
	for i, want := range [][2]bool{{true, false}, {true, true}, {false, false}} {
		if got[i].Path != songs[i].Path || got[i].Known != want[0] || got[i].Renamed != want[1] {
			t.Errorf("%s is known: %v, renamed: %v", got[i].Path, got[i].Known, got[i].Renamed)
		}
	}
	q.knownErr = errors.New("connection lost")
	if _, err := svc.ScannedSongs(context.Background(), songs); !errors.Is(err, q.knownErr) {
		t.Errorf("got %v, want the error", err)
	}
}

func TestRecallSong(t *testing.T) {
	q, svc := newFormerShelf()
	hidden := q.hide("track", "Tonight", nil, "/m/tonight.flac")
	deleted := uuid.New()
	live := uuid.New()
	q.items[live] = Item{ID: live, Type: "track"}
	recall := func(id uuid.UUID, path string) bool {
		t.Helper()
		there, err := svc.RecallSong(context.Background(), AlbumTrack{TrackID: id, AlbumSong: AlbumSong{Path: path}})
		if err != nil {
			t.Fatal(err)
		}
		return there
	}
	if !recall(live, "/m/live.flac") {
		t.Error("one that is there isn't")
	}
	if recall(deleted, "/m/deleted.flac") {
		t.Error("one that was deleted is back")
	}
	q.restoreErr = &pgconn.PgError{Code: "23505"}
	if recall(hidden, "/m/tonight.flac") {
		t.Error("one is back whose place another one has")
	}
	q.restoreErr = errors.New("connection lost")
	if _, err := svc.RecallSong(context.Background(), AlbumTrack{TrackID: hidden, AlbumSong: AlbumSong{Path: "/m/tonight.flac"}}); !errors.Is(err, q.restoreErr) {
		t.Errorf("got %v, want the error", err)
	}
	q.restoreErr = nil
	if !recall(hidden, "/m/tonight.flac") || q.items[hidden].Title != "Tonight" {
		t.Error("a hidden one isn't back")
	}
}

// numberShelf is an album whose songs can get other numbers. It is as strict as the database.
type numberShelf struct {
	*mockQuerier
	songs []Item
	err   error
}

func (q *numberShelf) ListMediaItemChildren(context.Context, uuid.UUID) ([]Item, error) {
	return slices.Clone(q.songs), nil
}

func (q *numberShelf) SetTrackNumber(_ context.Context, id uuid.UUID, number, disc *int) error {
	i := slices.IndexFunc(q.songs, func(song Item) bool { return song.ID == id })
	if i < 0 {
		return errors.New("the song is on another album")
	}
	q.songs[i].Index, q.songs[i].DiscNumber = number, disc
	taken := map[songPlace]bool{}
	for _, song := range q.songs {
		if song.Index == nil {
			continue
		}
		place := songPlace{TrackDisc(song.DiscNumber), *song.Index}
		if taken[place] {
			return errors.New("duplicate key value")
		}
		taken[place] = true
	}
	return q.err
}

func TestRenumberTracks(t *testing.T) {
	for _, tc := range []struct{ name, songs, to, want string }{
		{"one", "1 2 3", "3=5", "1 2 5"},
		{"two change places", "1 2 3", "1=2 2=1", "2 1 3"},
		{"all are one further on", "1 2 3", "1=2 2=3 3=4", "2 3 4"},
		{"on another disc", "1 2 3", "3=2-1", "1 2 2-1"},
		{"to the first disc", "1 2-1", "2-1=1-2", "1 2"},
		{"the number is another song's", "1 2 3", "3=2", "1 2 3"},
		{"so is that of the one that has it", "1 2 3", "1=2 2=3", "1 2 3"},
		{"two want one number", "1 2 3", "1=4 2=4", "4 2 3"},
		{"one has no number yet", "0 2 3", "3=1", "0 2 1"},
		{"it has left the album", "1 2", "9=5", "1 2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := &numberShelf{mockQuerier: newMockQuerier()}
			place := func(name string) (disc *int, number int) {
				d, n, ok := strings.Cut(name, "-")
				if !ok {
					d, n = "", name
				}
				if on, err := strconv.Atoi(d); err == nil {
					disc = &on
				}
				number, _ = strconv.Atoi(n)
				return disc, number
			}
			ids := map[string]uuid.UUID{}
			for _, name := range strings.Fields(tc.songs) {
				disc, number := place(name)
				song := Item{ID: uuid.New(), Type: "track", DiscNumber: disc}
				if number > 0 {
					song.Index = &number
				}
				q.songs, ids[name] = append(q.songs, song), song.ID
			}
			var numbers []TrackNumber
			for _, change := range strings.Fields(tc.to) {
				from, to, _ := strings.Cut(change, "=")
				disc, number := place(to)
				numbers = append(numbers, TrackNumber{ID: ids[from], Number: number, Disc: disc})
			}
			if err := NewService(q, q, nil).RenumberTracks(context.Background(), uuid.New(), numbers); err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, song := range q.songs {
				name := fmt.Sprint(valueOr(song.Index, 0))
				if TrackDisc(song.DiscNumber) > 1 {
					name = fmt.Sprintf("%d-%s", *song.DiscNumber, name)
				}
				got = append(got, name)
			}
			if strings.Join(got, " ") != tc.want {
				t.Errorf("the numbers are %q, want %q", strings.Join(got, " "), tc.want)
			}
		})
	}

	song := Item{ID: uuid.New(), Type: "track"}
	q := &numberShelf{mockQuerier: newMockQuerier(), songs: []Item{song}, err: errors.New("connection lost")}
	if err := NewService(q, q, nil).RenumberTracks(context.Background(), uuid.New(), []TrackNumber{{ID: song.ID, Number: 1}}); !errors.Is(err, q.err) {
		t.Errorf("got %v, want the error", err)
	}
}
