package media

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
)

// filesIn are the songs of a folder: "1 My Name Is Jonas" is number 1, "2-1 Song" is on
// the second disc, and "- Song" has no number.
func filesIn(folder string, year int, songs ...string) (files []AlbumSong) {
	for _, song := range songs {
		place, title, _ := strings.Cut(song, " ")
		disc, number, ok := strings.Cut(place, "-")
		if !ok {
			disc, number = "", place
		}
		d, _ := strconv.Atoi(disc)
		n, _ := strconv.Atoi(number)
		files = append(files, AlbumSong{Path: folder + "/" + song + ".flac", Title: title, Disc: d, Number: n, Year: year})
	}
	return files
}

// lasting gives songs their lengths, in seconds. Each time that one is asked for counts.
func lasting(asked *int, files []AlbumSong, seconds ...int) []AlbumSong {
	for i := range files {
		files[i].Length = func() time.Duration { *asked++; return time.Duration(seconds[i%len(seconds)]) * time.Second }
	}
	return files
}

func ofGroup(group uuid.UUID, files []AlbumSong) []AlbumSong {
	for i := range files {
		files[i].ReleaseGroup = group
	}
	return files
}

func TestAlbumFolder(t *testing.T) {
	for path, want := range map[string]string{
		"/m/Artist/Album/01.flac":                 "/m/Artist/Album",
		"/m/Artist/Album/CD2/01.flac":             "/m/Artist/Album",
		"/m/Artist/Album/Disc 1 - Early/01.flac":  "/m/Artist/Album",
		"/m/Artist/Album (Disc 2)/01.flac":        "/m/Artist/Album",
		"/m/Artist/Album [CD 1] [FLAC]/01.flac":   "/m/Artist/Album",
		"/m/Artist/Album - disk_04/01.flac":       "/m/Artist/Album",
		"/m/Artist/Disco 2000/01.flac":            "/m/Artist/Disco 2000",
		"/m/Artist/Album (Bonus Disc)/01.flac":    "/m/Artist/Album (Bonus Disc)",
		"/m/Artist/Album (Deluxe) (CD1)/01.flac":  "/m/Artist/Album (Deluxe)",
		"/m/Artist/The CD 2 Collection/01.flac":   "/m/Artist/The",
		"/m/Artist/Album/CD2/Bonus/01 Track.flac": "/m/Artist/Album/CD2/Bonus",
	} {
		if got := filepath.ToSlash(AlbumFolder(path)); got != want {
			t.Errorf("%s: got %s, want %s", path, got, want)
		}
	}
	for name, want := range map[string]int{"CD2": 2, "Album (Disc 12)": 12, "Album": 0, "Disc": 0, "Disc 0": 0} {
		if _, disc := DiscFolder(name); disc != want {
			t.Errorf("%s: disc %d, want %d", name, disc, want)
		}
	}
}

func TestAlikeTitles(t *testing.T) {
	for _, tc := range []struct {
		a, b string
		want bool
	}{
		{"Come Together", "come together", true},
		{"Come Together", "Come Together (Remastered 2009)", true},
		{"Come Together", "01 Come Together", true},
		{"Come Together", "The Beatles - Come Together", true},
		{"Being for the Benefit of Mr. K", "Being for the Benefit of Mr. Kite!", true},
		{"Come Together", "03 Come Together.flac", true},
		{"Come Together", "Something", false},
		{"One", "One", true},
		{"One", "Someone", false},
		{"One", "One Headlight", false},
		{"桜", "桜", true},
		{"夜空ノムコウ", "夜空ノムコウ (Live)", true},
		{"桜 (Live)", "花火 (Live)", false},
		{"桜", "桜坂", false},
		{"桜 (Sakura)", "Sakura", true},
		{"???", "!!!", true},
		{"???", "Song", false},
	} {
		if got := AlikeTitles(tc.a, tc.b); got != tc.want {
			t.Errorf("%q and %q: %v, want %v", tc.a, tc.b, got, tc.want)
		}
		if got := AlikeTitles(tc.b, tc.a); got != tc.want {
			t.Errorf("%q and %q: %v, want %v", tc.b, tc.a, got, tc.want)
		}
	}
	for title, want := range map[string]bool{
		"Track 3": false, "Track 03": false, "03": false, "Titel 3": false, "Unknown": false, "": false, "???": false,
		"Track 4": true, "1979": true, "Variation 4": true, "桜": true, "Song": true, "99 Luftballons": true,
	} {
		song := AlbumSong{Title: title, Number: 3}
		if got := song.HasTitle(); got != want {
			t.Errorf("%q as number 3 says something: %v, want %v", title, got, want)
		}
	}
}

func TestSameAlbum(t *testing.T) {
	blue := []string{"1 My Name Is Jonas", "2 No One Else", "3 The World Has Turned", "4 Buddy Holly", "5 Undone"}
	green := []string{"1 Don't Let Go", "2 Photograph", "3 Hash Pipe", "4 Island in the Sun", "5 Crab"}
	group, other := uuid.New(), uuid.New()
	var asked int
	long := []int{205, 183, 255, 159, 305}
	for _, tc := range []struct {
		name  string
		a, b  []AlbumSong
		known int
		same  bool
		asks  bool // for the lengths
	}{
		{"the same songs", filesIn("/m/a", 1994, blue...), filesIn("/m/b", 1994, blue...), 5, true, false},
		{"other songs", filesIn("/m/a", 1994, blue...), filesIn("/m/b", 2001, green...), 0, false, true},
		{"other songs in one year", filesIn("/m/a", 2019, blue...), filesIn("/m/b", 2019, green...), 0, false, true},
		{"other songs in one folder", filesIn("/m/a", 1994, blue...), filesIn("/m/a", 2001, green...), 0, false, true},
		{"the same songs as those of another release group", ofGroup(group, filesIn("/m/a", 1994, blue...)), ofGroup(other, filesIn("/m/b", 1994, blue...)), 0, false, false},
		{"none in common with those of another release group", ofGroup(group, filesIn("/m/a", 1994, blue[:2]...)), ofGroup(other, filesIn("/m/a", 1994, green[2:]...)), 0, false, false},
		{"one release group, and one unknown", ofGroup(group, filesIn("/m/a", 1994, blue...)), filesIn("/m/b", 1994, blue...), 5, true, false},
		{"other songs in one release group", ofGroup(group, filesIn("/m/a", 1965, blue...)), ofGroup(group, filesIn("/m/b", 1965, green...)), 0, false, true},
		{"the same songs, with one that is called something else", filesIn("/m/a", 1994, append([]string{"1 Jonas's Name"}, blue[1:]...)...), filesIn("/m/b", 1994, blue...), 4, true, false},
		{"titles that differ, and names that don't", filesIn("/m/a", 1994, blue...), titled(filesIn("/m/a", 1994, blue...), "X"), 5, true, false},
		{"as many the same as others", filesIn("/m/a", 1994, "1 My Name Is Jonas", "2 Photograph"), filesIn("/m/b", 1994, blue...), 1, false, true},
		{"more songs", filesIn("/m/a", 1994, append(blue, "6 Surf Wax America")...), filesIn("/m/b", 1994, blue...), 5, true, false},
		{"nothing in common", filesIn("/m/a", 1994, blue[:2]...), filesIn("/m/b", 2001, green[2:]...), 0, true, false},
		{"another disc", filesIn("/m/a", 1994, blue...), filesIn("/m/b", 2001, "2-1 Don't Let Go", "2-2 Photograph"), 0, true, false},
		{"no disc is the first disc", filesIn("/m/a", 1994, blue...), filesIn("/m/b", 1994, "1-1 My Name Is Jonas", "1-2 No One Else"), 2, true, false},
		{"a song with another number", filesIn("/m/a", 1994, "1 Buddy Holly"), filesIn("/m/b", 1994, blue...), 1, true, false},
		{"a song with another number that is free", filesIn("/m/a", 1994, "9 Buddy Holly"), filesIn("/m/b", 1994, blue...), 1, true, false},
		{"a song with the number and title of another disc", filesIn("/m/a", 1994, "2-1 Buddy Holly"), filesIn("/m/b", 1994, append(filesOnly("2-1 Photograph"), "1-4 Buddy Holly")...), 0, false, true},
		{"another order, and nothing else", filesIn("/m/a", 1994, "1 No One Else", "2 My Name Is Jonas", "3 Buddy Holly"), filesIn("/m/b", 1994, blue...), 3, true, false},
		{"another order, with a song that isn't there", filesIn("/m/a", 1994, "1 Photograph", "2 My Name Is Jonas", "3 No One Else", "4 The World Has Turned"), filesIn("/m/b", 1994, blue...), 3, false, true},
		{"without numbers", filesIn("/m/a", 1994, "- Buddy Holly", "- Photograph"), filesIn("/m/b", 1994, blue...), 1, true, false},

		{"the same songs, years later", lasting(&asked, filesIn("/m/a", 2016, blue...), 206, 184, 257, 161, 306), lasting(&asked, filesIn("/m/b", 1994, blue...), long...), 5, true, true},
		{"the same songs in a new recording", lasting(&asked, filesIn("/m/a", 2016, blue...), 306, 284, 357, 261, 406), lasting(&asked, filesIn("/m/b", 1994, blue...), long...), 5, false, true},
		{"the same, and nothing says when", lasting(&asked, filesIn("/m/a", 0, blue...), 306, 284, 357, 261, 406), lasting(&asked, filesIn("/m/b", 0, blue...), long...), 5, false, true},
		{"the same, in one year", lasting(&asked, filesIn("/m/a", 1994, blue...), 306, 284, 357, 261, 406), lasting(&asked, filesIn("/m/b", 1994, blue...), long...), 5, true, false},
		{"two of five are as long", lasting(&asked, filesIn("/m/a", 2016, blue...), 205, 183, 357, 261, 406), lasting(&asked, filesIn("/m/b", 1994, blue...), long...), 5, false, true},
		{"two songs say too little", lasting(&asked, filesIn("/m/a", 2016, blue[:2]...), 306, 284), lasting(&asked, filesIn("/m/b", 1994, blue...), long...), 2, true, true},
		{"titles in another language", lasting(&asked, filesIn("/m/a", 1994, green...), 206, 184, 257, 161, 306), lasting(&asked, filesIn("/m/b", 1994, blue...), long...), 0, true, true},
		{"one song that is as long by accident", lasting(&asked, filesIn("/m/a", 1994, green[0]), 205), lasting(&asked, filesIn("/m/b", 1994, blue...), long...), 0, false, true},
		{"songs without titles", lasting(&asked, filesIn("/m/a", 0, "1 Track 1", "2 Track 2", "3 Track 3"), 206, 184, 257), lasting(&asked, filesIn("/m/b", 0, blue...), long...), 0, true, true},
		{"songs without titles that are others", lasting(&asked, filesIn("/m/a", 0, "1 Track 1", "2 Track 2", "3 Track 3"), 306, 284, 357), lasting(&asked, filesIn("/m/b", 0, "1 Track 1", "2 Track 2", "3 Track 3"), long...), 0, false, true},
		{"none", nil, filesIn("/m/b", 1994, blue...), 0, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			asked = 0
			known, same := sameAlbum(tc.a, tc.b)
			if same != tc.same || same && known != tc.known {
				t.Errorf("one album: %v with %d known songs, want %v with %d", same, known, tc.same, tc.known)
			}
			if asked > 0 && !tc.asks {
				t.Error("it asked for the lengths of songs")
			}
			if asked > 10*2 {
				t.Errorf("it asked %d times for a length", asked)
			}
		})
	}
}

func filesOnly(songs ...string) []string { return songs }

// titled gives songs other titles than their names have.
func titled(files []AlbumSong, title string) []AlbumSong {
	for i := range files {
		files[i].Title = fmt.Sprintf("%s %c", title, 'A'+i)
		files[i].Path = strings.TrimSuffix(files[i].Path, ".flac") + ".mp3"
	}
	return files
}

// namesIn describes albums by the names of their files.
func namesIn(albums [][]AlbumSong) (out []string) {
	for _, album := range albums {
		var names []string
		for _, s := range album {
			names = append(names, filepath.Base(filepath.Dir(s.Path))+"/"+strings.TrimSuffix(filepath.Base(s.Path), ".flac"))
		}
		out = append(out, strings.Join(names, ", "))
	}
	return out
}

func TestAlbumsIn(t *testing.T) {
	group, other := uuid.New(), uuid.New()
	for _, tc := range []struct {
		name  string
		songs []AlbumSong
		want  []string
	}{
		{"two albums in one folder", slices.Concat(filesIn("/m/x", 2001, "1 A", "2 B"), filesIn("/m/x", 1994, "1 C", "2 D")), []string{"x/1 A, x/2 B", "x/1 C, x/2 D"}},
		{"the same, one song at a time", slices.Concat(filesIn("/m/x", 2001, "1 A"), filesIn("/m/x", 1994, "1 C"), filesIn("/m/x", 2001, "2 B"), filesIn("/m/x", 1994, "2 D")), []string{"x/1 A, x/2 B", "x/1 C, x/2 D"}},
		{"the same, of one year", filesIn("/m/x", 2019, "1 A", "1 C", "2 B", "2 D"), []string{"x/1 A, x/1 C, x/2 B, x/2 D"}},
		{"by release groups, of one year", slices.Concat(ofGroup(group, filesIn("/m/x", 2019, "1 A", "2 B")), ofGroup(other, filesIn("/m/x", 2019, "1 C", "2 D"))), []string{"x/1 A, x/2 B", "x/1 C, x/2 D"}},
		{"songs of many years", slices.Concat(filesIn("/m/x", 1974, "1 A"), filesIn("/m/x", 1975, "2 B"), filesIn("/m/x", 1980, "3 C")), []string{"x/1 A, x/2 B, x/3 C"}},
		{"the same, and one in the way", slices.Concat(filesIn("/m/x", 1974, "1 A"), filesIn("/m/x", 1975, "2 B"), filesIn("/m/x", 1980, "2 C"), filesIn("/m/x", 1981, "3 D")), []string{"x/1 A, x/2 B, x/3 D", "x/2 C"}},
		{"a song of its own year goes to the nearest", slices.Concat(filesIn("/m/x", 1994, "1 A", "2 B"), filesIn("/m/x", 2001, "1 C", "2 D"), filesIn("/m/x", 2004, "3 E")), []string{"x/1 A, x/2 B", "x/1 C, x/2 D, x/3 E"}},
		{"three albums", slices.Concat(filesIn("/m/a", 1994, "1 A", "2 B"), filesIn("/m/b", 2001, "1 C", "2 D"), filesIn("/m/c", 2008, "1 E", "2 F")), []string{"a/1 A, a/2 B", "b/1 C, b/2 D", "c/1 E, c/2 F"}},
		{"two albums and a copy of one", slices.Concat(filesIn("/m/a", 1994, "1 A", "2 B"), filesIn("/m/b", 2001, "1 C", "2 D"), filesIn("/m/c", 2001, "1 C", "2 D")), []string{"a/1 A, a/2 B", "b/1 C, b/2 D, c/1 C, c/2 D"}},
		{"many years in two folders, with one odd title", slices.Concat(filesIn("/m/a", 1974, "1 A"), filesIn("/m/a", 1975, "2 B"), filesIn("/m/a", 1976, "3 C"), filesIn("/m/b", 1994, "1 A"), filesIn("/m/b", 1995, "2 Odd"), filesIn("/m/b", 1996, "3 C")), []string{"a/1 A, a/2 B, a/3 C, b/1 A, b/2 Odd, b/3 C"}},
		{"a disc in each folder", slices.Concat(filesIn("/m/Album/CD1", 1994, "1-1 A", "1-2 B"), filesIn("/m/Album/CD2", 2004, "2-1 C", "2-2 D")), []string{"CD1/1-1 A, CD1/1-2 B, CD2/2-1 C, CD2/2-2 D"}},
		{"none", nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := namesIn(AlbumsIn(tc.songs)); !slices.Equal(got, tc.want) {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}

// albumShelf is a library with one artist, whose albums have songs.
type albumShelf struct {
	*rememberingQuerier
	artist   uuid.UUID
	albums   []uuid.UUID // in their order
	songs    []AlbumTrack
	misfiled []AlbumSong
	songsErr error
	pairs    []DuplicatePair // that ListDuplicateChildItems returns
	merged   [][2]uuid.UUID  // the files of an album's songs went from one to another
}

func (q *albumShelf) ListDuplicateChildItems(context.Context, string, *uuid.UUID) ([]DuplicatePair, error) {
	return q.pairs, nil
}

func (q *albumShelf) ReparentMediaFilesByItem(_ context.Context, from, to uuid.UUID) error {
	q.merged = append(q.merged, [2]uuid.UUID{from, to})
	return nil
}

func (q *albumShelf) ListMediaItemChildren(context.Context, uuid.UUID) (out []Item, err error) {
	for _, id := range q.albums {
		if it, ok := q.items[id]; ok {
			out = append(out, it)
		}
	}
	return out, nil
}

func (q *albumShelf) CreateMediaItem(ctx context.Context, p CreateItemParams) (Item, error) {
	it, err := q.rememberingQuerier.CreateMediaItem(ctx, p)
	q.albums = append(q.albums, it.ID)
	return it, err
}

func (q *albumShelf) ListAlbumSongs(_ context.Context, albums []uuid.UUID) (out []AlbumTrack, err error) {
	for _, s := range q.songs {
		if slices.Contains(albums, s.AlbumID) {
			out = append(out, s)
		}
	}
	return out, q.songsErr
}

func (q *albumShelf) album(title string, year int, songs ...[]AlbumSong) uuid.UUID {
	id := uuid.New()
	q.items[id] = Item{ID: id, Type: "album", Title: title, ParentID: &q.artist, Year: &year}
	q.albums = append(q.albums, id)
	for _, s := range slices.Concat(songs...) {
		q.songs = append(q.songs, AlbumTrack{AlbumID: id, TrackID: uuid.New(), AlbumSong: s})
	}
	return id
}

func newAlbumShelf() (*albumShelf, *Service) {
	q := &albumShelf{rememberingQuerier: newRememberingQuerier(), artist: uuid.New()}
	return q, NewService(q, q, slog.Default())
}

// from is the lookup of an album for the first of these files, which lie beside each other.
func (q *albumShelf) from(title, key string, files []AlbumSong) CreateItemParams {
	return CreateItemParams{Type: "album", Title: title, ParentID: &q.artist, Year: &files[0].Year,
		Album: &AlbumFile{AlbumSong: files[0], Key: key, Beside: func() []AlbumSong { return files }}}
}

func TestFindAlbum(t *testing.T) {
	blue, green := filesIn("/m/Blue", 1994, "1 A", "2 B", "3 C"), filesIn("/m/Green", 2001, "1 D", "2 E", "3 F")
	const none = -1
	for _, tc := range []struct {
		name  string
		files []AlbumSong
		as    func(q *albumShelf, ids []uuid.UUID, p *CreateItemParams)
		want  int // 0: the blue album, 1: the green one
	}{
		{"a copy of the one", filesIn("/m/Blue MP3", 1994, "1 A", "2 B", "3 C"), nil, 0},
		{"a copy of the other", filesIn("/m/Green MP3", 2001, "1 D", "2 E", "3 F"), nil, 1},
		{"a third one", filesIn("/m/Red", 2008, "1 G", "2 H"), nil, none},
		{"a song beside those of the other", append(filesIn("/m/Green", 2001, "4 Another"), green...), nil, 1},
		{"a song that neither has, of about that year", filesIn("/m/New", 2002, "9 Another"), nil, 1},
		{"a song that neither has, of about the other year", filesIn("/m/New", 1995, "9 Another"), nil, 0},
		{"its files are on the entry of the other one", append(filesIn("/m/Green", 2001, "4 Another"), green...), func(q *albumShelf, ids []uuid.UUID, p *CreateItemParams) {
			q.misfiled = green
			q.songs = slices.DeleteFunc(q.songs, func(s AlbumTrack) bool { return s.AlbumID == ids[1] })
			delete(q.items, ids[1])
			for _, s := range green {
				q.songs = append(q.songs, AlbumTrack{AlbumID: ids[0], TrackID: uuid.New(), AlbumSong: s})
			}
		}, none},
		{"it has another title now", filesIn("/m/Green", 2001, "1 D", "2 E"), func(q *albumShelf, ids []uuid.UUID, p *CreateItemParams) {
			q.edit(ids[1], "The Green Album", FieldTitle)
			p.Album.Path = "/m/Green/1 D.mp3" // in another format
			p.Album.Beside = func() []AlbumSong {
				return []AlbumSong{{Path: "/m/Green/1 D.mp3", Title: "D", Number: 1, Year: 2001}, {Path: "/m/Green/2 E.mp3", Title: "E", Number: 2, Year: 2001}}
			}
		}, 1},
		{"it has another title now, and the files lie elsewhere", filesIn("/m/New", 2001, "1 D", "2 E"), func(q *albumShelf, ids []uuid.UUID, p *CreateItemParams) {
			q.edit(ids[1], "The Green Album", FieldTitle)
		}, none},
		{"the same, and its files still have the old one", filesIn("/m/New", 2001, "1 D", "2 E"), func(q *albumShelf, ids []uuid.UUID, p *CreateItemParams) {
			q.edit(ids[1], "The Green Album", FieldTitle)
			p.Album.TitleIn = func(path string) string { return map[string]string{green[1].Path: "WEEZER"}[path] } // the first is gone
		}, 1},
		{"its files have another title, and lie in that folder", filesIn("/m/Green", 2001, "1 D", "4 X"), func(q *albumShelf, ids []uuid.UUID, p *CreateItemParams) {
			q.edit(ids[1], "The Green Album", FieldTitle)
			p.Album.Path, p.FormerItem = "/m/Green/1 D.flac", &ids[1]
			p.Album.TitleIn = func(string) string { return "Pinkerton" }
			p.Album.Beside = func() []AlbumSong { return filesIn("/m/Green", 2001, "1 D") }
		}, none},
		{"the same, and the file is known", filesIn("/m/New", 2001, "1 D", "2 E"), func(q *albumShelf, ids []uuid.UUID, p *CreateItemParams) {
			q.edit(ids[1], "The Green Album", FieldTitle)
			p.FormerItem = &ids[1]
		}, 1},
		{"a known file whose folder has the songs of the other one", append(filesIn("/m/Blue", 1994, "1 A"), blue[1:]...), func(q *albumShelf, ids []uuid.UUID, p *CreateItemParams) {
			q.edit(ids[1], "The Green Album", FieldTitle)
			p.FormerItem = &ids[1]
			p.Album.TitleIn = func(string) string { return "Weezer" }
		}, 1},
		{"it has another title that nobody has given it", filesIn("/m/Green", 2001, "1 D", "2 E"), func(q *albumShelf, ids []uuid.UUID, p *CreateItemParams) {
			q.edit(ids[1], "The Green Album")
		}, none},
		{"another title, and other songs in that folder", filesIn("/m/Green", 2001, "1 X", "2 Y"), func(q *albumShelf, ids []uuid.UUID, p *CreateItemParams) {
			q.edit(ids[1], "The Green Album", FieldTitle)
		}, none},
		{"the songs can't be read", filesIn("/m/Red", 2008, "1 G", "2 H"), func(q *albumShelf, ids []uuid.UUID, p *CreateItemParams) { q.songsErr = errors.New("connection lost") }, 0},
		{"nothing says which file it is for", filesIn("/m/Red", 2008, "1 G"), func(q *albumShelf, ids []uuid.UUID, p *CreateItemParams) { p.Album = nil }, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q, svc := newAlbumShelf()
			ids := []uuid.UUID{q.album("Weezer", 1994, blue), q.album("weezer", 2001, green)}
			p := q.from("Weezer", "key", tc.files)
			if tc.as != nil {
				tc.as(q, ids, &p)
			}
			cache := NewScanCache(0)
			cache.Misfiled = func(path string) bool {
				return slices.ContainsFunc(q.misfiled, func(s AlbumSong) bool { return s.Path == path })
			}
			ctx := WithScanCache(context.Background(), cache)
			for range 2 { // from the database, and from the scan's cache
				got, err := svc.FindOrCreateHierarchyItem(ctx, p)
				if err != nil {
					t.Fatal(err)
				}
				if at := slices.Index(ids, got.ID); at != tc.want {
					t.Errorf("found album %d, want %d", at, tc.want)
				}
			}
		})
	}
}

func (q *albumShelf) edit(id uuid.UUID, title string, locked ...string) {
	it := q.items[id]
	it.Title, it.LockedFields = title, locked
	q.items[id] = it
}

// A scan reads files of both albums at the same time. What it knows of one that it is just
// adding is the whole folder, and not only the songs that are stored already.
func TestFindAlbum_InOneScan(t *testing.T) {
	q, svc := newAlbumShelf()
	ctx := WithScanCache(context.Background(), NewScanCache(0))
	blue, green := filesIn("/m/Blue", 1994, "1 A", "2 B", "3 C", "4 D"), filesIn("/m/Green", 2001, "1 E", "2 F", "3 G")
	for i := range blue {
		blue[i].Year = 1990 + i // the songs of one album can have several years
	}
	var wg sync.WaitGroup
	albums := make([]uuid.UUID, len(blue)+len(green))
	for i := range albums {
		p := q.from("Weezer", "green", green)
		if i < len(blue) {
			p = q.from("Weezer", "blue", blue)
			p.Year, p.Album.AlbumSong = &blue[i].Year, blue[i]
		} else {
			p.Album.AlbumSong = green[i-len(blue)]
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			it, err := svc.FindOrCreateHierarchyItem(ctx, p)
			if err != nil {
				t.Error(err)
				return
			}
			albums[i] = it.ID
		}()
	}
	wg.Wait()
	for i, id := range albums {
		if own := albums[0]; i < len(blue) && id != own {
			t.Errorf("song %d of the blue album is on another one", i+1)
		}
		if own := albums[len(blue)]; i >= len(blue) && id != own || id == albums[0] && i >= len(blue) {
			t.Errorf("song %d of the green album isn't on its album", i-len(blue)+1)
		}
	}
}

// An album that is hidden, as its files are missing, comes back for a copy of it.
func TestFindAlbum_Hidden(t *testing.T) {
	number := func(n int) *int { return &n }
	for _, tc := range []struct {
		name   string
		files  []AlbumSong
		title  string // that the hidden album has
		edited bool
		want   bool
	}{
		{"a copy", filesIn("/m/New", 2001, "1 D", "2 E"), "Weezer", false, true},
		{"another album", filesIn("/m/New", 2008, "1 G", "2 H"), "Weezer", false, false},
		{"a copy, and somebody has given it another title", filesIn("/m/Green", 2001, "1 D", "2 E"), "The Green Album", true, true},
		{"the same, in another folder", filesIn("/m/New", 2001, "1 D", "2 E"), "The Green Album", true, false},
		{"a copy, with a title that nobody has given it", filesIn("/m/Green", 2001, "1 D", "2 E"), "The Green Album", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q, svc := newAlbumShelf()
			q.album("Weezer", 1994, filesIn("/m/Blue", 1994, "1 A", "2 B"))
			hidden := q.remember(RememberedItem{Type: "album", ParentID: &q.artist, Title: tc.title, TitleEdited: tc.edited, FilePaths: []string{"/m/Green/1 D.mp3", "/m/Green/2 E.mp3"}})
			for i, title := range []string{"D", "E"} {
				q.remember(RememberedItem{Type: "track", ParentID: &hidden, Title: title, Index: number(i + 1), Year: number(2001), FilePaths: []string{fmt.Sprintf("/m/Green/%d %s.mp3", i+1, title)}})
			}
			ctx := WithScanCache(context.Background(), NewScanCache(0))
			got, err := svc.FindOrCreateHierarchyItem(ctx, q.from("Weezer", "key", tc.files))
			if err != nil {
				t.Fatal(err)
			}
			if (got.ID == hidden) != tc.want {
				t.Errorf("the hidden album is back: %v, want %v", got.ID == hidden, tc.want)
			}
		})
	}
}

// Most songs of an album can be hidden, as their files are missing. They still say which it is.
func TestFindAlbum_MostSongsHidden(t *testing.T) {
	number := func(n int) *int { return &n }
	for _, tc := range []struct {
		name  string
		files []AlbumSong
		want  bool
	}{
		{"the songs that are missing", filesIn("/m/New", 2016, "2 B", "3 C"), true},
		{"other songs", filesIn("/m/New", 2016, "2 X", "3 Y"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q, svc := newAlbumShelf()
			album := q.album("Weezer", 1994, filesIn("/m/Blue", 1994, "1 A"))
			for i, title := range []string{"B", "C"} {
				q.remember(RememberedItem{Type: "track", ParentID: &album, Title: title, Index: number(i + 2), Year: number(1994), FilePaths: []string{fmt.Sprintf("/m/Blue/%d %s.flac", i+2, title)}})
			}
			got, err := svc.FindOrCreateHierarchyItem(WithScanCache(context.Background(), NewScanCache(0)), q.from("Weezer", "key", tc.files))
			if err != nil {
				t.Fatal(err)
			}
			if (got.ID == album) != tc.want {
				t.Errorf("they are on that album: %v, want %v", got.ID == album, tc.want)
			}
		})
	}
}

func TestDedupeChildItems_Albums(t *testing.T) {
	blue, green := filesIn("/m/Blue", 1994, "1 A", "2 B", "3 C"), filesIn("/m/Green", 2001, "1 D", "2 E", "3 F")
	for _, tc := range []struct {
		name   string
		albums func(q *albumShelf) []uuid.UUID // the survivor first
		want   []string                        // "loser into survivor"
	}{
		{"two albums", func(q *albumShelf) []uuid.UUID {
			return []uuid.UUID{q.album("Weezer", 1994, blue), q.album("Weezer", 2001, green)}
		}, nil},
		{"two albums, of the same year in the metadata", func(q *albumShelf) []uuid.UUID {
			return []uuid.UUID{q.album("Weezer", 1994, blue), q.album("Weezer", 1994, green)}
		}, nil},
		{"one album", func(q *albumShelf) []uuid.UUID {
			return []uuid.UUID{q.album("Weezer", 1994, blue), q.album("weezer", 1994, filesIn("/m/x", 1994, "1 A", "2 B"))}
		}, []string{"1 into 0"}},
		{"one album, with other years", func(q *albumShelf) []uuid.UUID {
			return []uuid.UUID{q.album("Weezer", 1994, blue), q.album("Weezer", 2016, filesIn("/m/x", 2016, "1 A", "2 B"))}
		}, []string{"1 into 0"}},
		{"one album, with other years, and its songs in one folder", func(q *albumShelf) []uuid.UUID {
			return []uuid.UUID{q.album("Weezer", 1994, blue), q.album("Weezer", 2016, filesIn("/m/Blue", 2016, "4 X"))}
		}, []string{"1 into 0"}},
		{"nothing in common but the title", func(q *albumShelf) []uuid.UUID {
			return []uuid.UUID{q.album("Weezer", 1994, blue), q.album("Weezer", 2016, filesIn("/m/x", 2016, "4 X"))}
		}, nil},
		{"titles that aren't quite the same, with other years", func(q *albumShelf) []uuid.UUID {
			return []uuid.UUID{q.album("Live 1994", 1994, blue), q.album("Live 2016", 2016, filesIn("/m/x", 2016, "1 A", "2 B"))}
		}, nil},
		{"the same songs, with other numbers", func(q *albumShelf) []uuid.UUID {
			return []uuid.UUID{q.album("Weezer", 1994, blue), q.album("Weezer", 1994, filesIn("/m/x", 1994, "1 B", "2 A"))}
		}, nil},
		{"a copy of the second album", func(q *albumShelf) []uuid.UUID {
			return []uuid.UUID{q.album("Weezer", 1994, blue), q.album("Weezer", 2001, green), q.album("Weezer", 2001, filesIn("/m/x", 2001, "1 D", "2 E")), q.album("Weezer", 1994, filesIn("/m/y", 1994, "1 A"))}
		}, []string{"2 into 1", "3 into 0"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q, svc := newAlbumShelf()
			ids := tc.albums(q)
			for _, id := range ids[1:] {
				q.pairs = append(q.pairs, DuplicatePair{LoserID: id, SurvivorID: ids[0]})
			}
			res, err := svc.DedupeChildItems(context.Background(), "album", &q.artist)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, m := range q.merged {
				got = append(got, fmt.Sprintf("%d into %d", slices.Index(ids, m[0]), slices.Index(ids, m[1])))
				if _, live := q.items[m[0]]; live {
					t.Errorf("album %d is still there", slices.Index(ids, m[0]))
				}
			}
			if !slices.Equal(got, tc.want) || res.MergedItems != len(tc.want) {
				t.Errorf("merged %d, %q, want %q", res.MergedItems, got, tc.want)
			}
		})
	}
	q, svc := newAlbumShelf()
	q.pairs = []DuplicatePair{{LoserID: q.album("Weezer", 1994, blue), SurvivorID: q.album("Weezer", 1994, blue)}}
	q.songsErr = errors.New("connection lost")
	if _, err := svc.DedupeChildItems(context.Background(), "album", &q.artist); err == nil {
		t.Error("the songs can't be read, and nobody hears of it")
	}
}
