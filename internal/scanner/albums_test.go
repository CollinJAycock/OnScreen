package scanner

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/artwork"
	"github.com/onscreen/onscreen/internal/domain/media"
	"github.com/onscreen/onscreen/internal/metadata"
)

func TestSongsNumberedOnce(t *testing.T) {
	for _, tc := range []struct {
		name  string
		files string
		want  bool
	}{
		{"an album", "01 A.flac|02 B.flac|cover.jpg|album.cue", true},
		{"in two formats", "01 A.flac|01 A.mp3|02 B.flac|02 - b.mp3", true},
		{"two songs with one number", "01 A.flac|01 B.flac", false},
		{"discs", "1-01 A.flac|2-01 B.flac", true},
		{"a song without a number", "01 A.flac|B.flac", false},
		{"nothing", "", true},
	} {
		if got := songsNumberedOnce(strings.Split(tc.files, "|")); got != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}

// putSongs writes a file for each song, "01 Title", with these tags besides.
func putSongs(t *testing.T, dir string, tags []string, songs ...string) (paths []string) {
	t.Helper()
	for _, song := range songs {
		path := filepath.Join(dir, song+".flac")
		writeTaggedFLAC(t, path, append([]string{"ARTIST=Weezer", "ALBUM=Weezer", "TRACKNUMBER=" + song[:2], "TITLE=" + song[3:]}, tags...)...)
		paths = append(paths, path)
	}
	return paths
}

func TestAlbumFile(t *testing.T) {
	groupA, groupB := "MUSICBRAINZ_RELEASEGROUPID="+uuid.NewString(), "MUSICBRAINZ_RELEASEGROUPID="+uuid.NewString()
	for _, tc := range []struct {
		name  string
		files func(t *testing.T, root string) [][]string // by album
		keys  int
		reads bool // the songs beside a file, already for its key
	}{
		{"one album", func(t *testing.T, root string) [][]string {
			return [][]string{putSongs(t, filepath.Join(root, "Weezer"), []string{"DATE=1994"}, "01 A", "02 B")}
		}, 1, false},
		{"one album on two discs", func(t *testing.T, root string) [][]string {
			return [][]string{append(putSongs(t, filepath.Join(root, "Weezer", "CD1"), nil, "01 A"), putSongs(t, filepath.Join(root, "Weezer", "CD2"), nil, "01 B")...)}
		}, 1, false},
		{"two albums in one folder", func(t *testing.T, root string) [][]string {
			return [][]string{putSongs(t, root, []string{"DATE=1994"}, "01 A", "02 B"), putSongs(t, root, []string{"DATE=2001"}, "01 C", "02 D")}
		}, 2, true},
		{"two albums in one folder, by their release groups", func(t *testing.T, root string) [][]string {
			return [][]string{putSongs(t, root, []string{groupA}, "01 A", "02 B"), putSongs(t, root, []string{groupB}, "03 C", "04 D")}
		}, 2, false},
		{"an album with songs of many years, and one without a number in the name", func(t *testing.T, root string) [][]string {
			writeTaggedFLAC(t, filepath.Join(root, "Another.flac"), "ARTIST=Weezer", "ALBUM=Weezer", "TITLE=Another", "TRACKNUMBER=9", "DATE=1999")
			return [][]string{slices.Concat(putSongs(t, root, []string{"DATE=1994"}, "01 A"), putSongs(t, root, []string{"DATE=2001"}, "02 B"), []string{filepath.Join(root, "Another.flac")})}
		}, 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, st, root := newTestScanner(newMockMediaService()), &scanState{}, t.TempDir()
			ctx := withScanState(context.Background(), st)
			albums := tc.files(t, root)
			// None of these is on the album.
			writeTaggedFLAC(t, filepath.Join(filepath.Dir(albums[0][0]), "07 Other album.flac"), "ARTIST=Weezer", "ALBUM=Pinkerton", "TITLE=Other", "TRACKNUMBER=7")
			writeTaggedFLAC(t, filepath.Join(filepath.Dir(albums[0][0]), "08 Other artist.flac"), "ARTIST=Other", "ALBUM=Weezer", "TITLE=Other", "TRACKNUMBER=8")
			if err := os.WriteFile(filepath.Join(filepath.Dir(albums[0][0]), "09 Broken.flac"), []byte("fLaC"), 0o644); err != nil {
				t.Fatal(err)
			}

			keys := map[string]int{}
			var files []*media.AlbumFile
			for i, paths := range albums {
				for _, path := range paths {
					tags, err := ReadMusicTagsStore(ctx, s.mediaStore(), path)
					if err != nil {
						t.Fatal(err)
					}
					file := s.albumFile(ctx, path, tags)
					if of, known := keys[file.Key]; known && of != i {
						t.Errorf("%s has the key of another album", filepath.Base(path))
					}
					keys[file.Key], files = i, append(files, file)
				}
			}
			if len(keys) != tc.keys {
				t.Errorf("got the keys %q, want %d", slices.Collect(maps.Keys(keys)), tc.keys)
			}
			if _, read := st.folderSongs.Load(filepath.Dir(albums[0][0])); read != tc.reads {
				t.Errorf("read the songs beside it: %v, want %v", read, tc.reads)
			}
			for _, file := range files {
				var want []string
				for _, paths := range albums {
					if slices.Contains(paths, file.Path) {
						for _, path := range paths {
							if filepath.Dir(path) == filepath.Dir(file.Path) {
								want = append(want, path)
							}
						}
					}
				}
				var got []string
				for _, song := range file.Beside() {
					got = append(got, song.Path)
				}
				slices.Sort(got)
				slices.Sort(want)
				if !slices.Equal(got, want) {
					t.Errorf("beside %s are %q, want %q", filepath.Base(file.Path), got, want)
				}
				if title, gone := file.TitleIn(file.Path), file.TitleIn(file.Path+".gone"); title != "Weezer" || gone != "" {
					t.Errorf("the album is called %q in its file, and %q in one that is gone", title, gone)
				}
			}
		})
	}
}

// A folder with everything in it isn't read for one album: the year has to do.
func TestAlbumFile_FolderForEverything(t *testing.T) {
	s, st, root := newTestScanner(newMockMediaService()), &scanState{}, t.TempDir()
	ctx := withScanState(context.Background(), st)
	for i := range maxFolderSongs + 1 {
		if err := os.WriteFile(filepath.Join(root, fmt.Sprintf("Song %d.flac", i)), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	keys := map[string]bool{}
	for i, year := range []int{1994, 2001, 1994} {
		file := s.albumFile(ctx, filepath.Join(root, fmt.Sprintf("Song %d.flac", i)), &MusicTags{AlbumArtist: "Weezer", Album: "Weezer", Title: "Song", Year: year})
		if songs := file.Beside(); len(songs) != 1 || songs[0].Path != file.Path {
			t.Errorf("beside it are %d songs, want none", len(songs)-1)
		}
		keys[file.Key] = true
	}
	if len(keys) != 2 {
		t.Errorf("the songs of two years have %d keys, want 2", len(keys))
	}
}

func TestSongLength(t *testing.T) {
	s := newTestScanner(newMockMediaService())
	ms := int64(1500)
	for _, tc := range []struct {
		result *ProbeResult
		err    error
		want   time.Duration
	}{{&ProbeResult{DurationMs: &ms}, nil, 1500 * time.Millisecond}, {&ProbeResult{}, nil, 0}, {nil, errors.New("no ffprobe"), 0}} {
		s.probeFile = func(context.Context, string) (*ProbeResult, error) { return tc.result, tc.err }
		if got := s.songLength(context.Background(), "/m/a.flac"); got != tc.want {
			t.Errorf("got %v, want %v", got, tc.want)
		}
	}
}

func TestMayBeTwoAlbums(t *testing.T) {
	seconds := func(n int) func() time.Duration {
		return func() time.Duration { return time.Duration(n) * time.Second }
	}
	entry := func(id int, path, title string, number, length int) media.AlbumTrack {
		return media.AlbumTrack{TrackID: uuid.UUID{byte(id)}, AlbumSong: media.AlbumSong{Path: path, Title: title, Number: number, Length: seconds(length)}}
	}
	inGroup := func(t media.AlbumTrack, group byte) media.AlbumTrack { t.ReleaseGroup = uuid.UUID{group}; return t }
	for _, tc := range []struct {
		name  string
		files []media.AlbumTrack
		want  bool
	}{
		{"one file for each song", []media.AlbumTrack{entry(1, "/m/a/01 A.flac", "A", 1, 200), entry(2, "/m/a/02 B.flac", "B", 2, 200)}, false},
		{"two formats", []media.AlbumTrack{entry(1, "/m/a/01 A.flac", "A", 1, 200), entry(1, "/m/b/1. A.mp3", "A", 1, 201)}, false},
		{"two formats, and somebody has edited the title", []media.AlbumTrack{entry(1, "/m/a/01 A.flac", "My favourite", 1, 200), entry(1, "/m/b/01 A.mp3", "My favourite", 1, 201)}, false},
		{"two songs", []media.AlbumTrack{entry(1, "/m/a/01 First.flac", "First", 1, 200), entry(1, "/m/b/01 Second.flac", "First", 1, 200)}, true},
		{"names that say nothing", []media.AlbumTrack{entry(1, "/m/a/01.flac", "A", 1, 200), entry(1, "/m/b/01.mp3", "A", 1, 200)}, true},
		{"two recordings", []media.AlbumTrack{entry(1, "/m/a/01 Aria.flac", "Aria", 1, 113), entry(1, "/m/b/01 Aria.flac", "Aria", 1, 185)}, true},
		{"a length that isn't known", []media.AlbumTrack{entry(1, "/m/a/01 Aria.flac", "Aria", 1, 113), entry(1, "/m/b/01 Aria.flac", "Aria", 1, 0)}, false},
		{"two release groups", []media.AlbumTrack{inGroup(entry(1, "/m/a/01 A.flac", "A", 1, 200), 1), inGroup(entry(2, "/m/b/02 B.flac", "B", 2, 200), 2)}, true},
	} {
		if got := mayBeTwoAlbums(tc.files); got != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestAlbumChanged(t *testing.T) {
	s, id := newTestScanner(newMockMediaService()), uuid.New()
	files := func(paths ...string) (out []media.AlbumTrack) {
		for _, path := range paths {
			out = append(out, media.AlbumTrack{AlbumSong: media.AlbumSong{Path: path}})
		}
		return out
	}
	for i, tc := range []struct {
		id    uuid.UUID
		files []media.AlbumTrack
		want  bool
	}{{id, files("a", "b"), true}, {id, files("a", "b"), false}, {uuid.New(), files("a", "b"), true}, {id, files("a", "b", "c"), true}, {id, files("a", "bc"), true}, {id, files("a", "bc"), false}} {
		if got := s.albumChanged(tc.id, tc.files); got != tc.want {
			t.Errorf("%d: %v, want %v", i, got, tc.want)
		}
	}
	// Somebody has corrected the tags of the same files.
	dated := files("a", "bc")
	dated[0].Year = 1994
	grouped := slices.Clone(dated)
	grouped[1].ReleaseGroup = uuid.New()
	for what, now := range [][]media.AlbumTrack{dated, grouped} {
		if !s.albumChanged(id, now) || s.albumChanged(id, now) {
			t.Errorf("%d: with other tags, it has to be looked at once", what)
		}
	}
}

// An album that is two: the files of the other one leave the entries that aren't theirs,
// and an entry that is theirs goes along. The album gets the IDs of those that stay.
func TestTakeAlbumsApart(t *testing.T) {
	root := t.TempDir()
	group := func(name string) string { return "MUSICBRAINZ_RELEASEGROUPID=" + mbid(name).String() }
	blue := putSongs(t, filepath.Join(root, "Blue"), []string{"DATE=1994", group("blue")}, "01 Jonas", "02 No One Else", "03 The World", "04 Buddy Holly")
	green := putSongs(t, filepath.Join(root, "Green"), []string{"DATE=2001", group("green")}, "01 Don't Let Go", "02 Photograph", "03 Hash Pipe", "05 Crab")
	entries := []uuid.UUID{{1}, {2}, {3}, {4}, {5}}
	for _, tc := range []struct {
		name  string
		files []string // the oldest first, with the entry of each
		on    []int
		err   error // of the move
		moved []int // entries
		wrong []string
	}{
		{"every number twice", slices.Concat(blue, green[:3]), []int{1, 2, 3, 4, 1, 2, 3}, nil, nil, green[:3]},
		{"and a song that only the other one has", slices.Concat(blue, green), []int{1, 2, 3, 4, 1, 2, 3, 5}, nil, []int{5}, green[:3]},
		{"the other one was there first with a song", slices.Concat(blue[:2], green, blue[2:]), []int{1, 2, 1, 2, 3, 5, 3, 4}, nil, []int{3, 5}, append(slices.Clone(green[:2]), blue[2])},
		{"the number is taken", slices.Concat(blue, green), []int{1, 2, 3, 4, 1, 2, 3, 5}, media.ErrConflict, []int{5}, green},
		{"one album", blue, []int{1, 2, 3, 4}, nil, nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, album, other := newMockMediaService(), uuid.New(), &media.Item{ID: uuid.New(), Type: "album"}
			svc.unevenAlbums, svc.moveErr = []uuid.UUID{album}, tc.err
			for i, path := range tc.files {
				song := parseMusicPath(path)
				svc.albumSongs = append(svc.albumSongs, media.AlbumTrack{AlbumID: album, TrackID: entries[tc.on[i]-1], AlbumSong: media.AlbumSong{Path: path, Title: song.Title, Number: song.Track}})
			}
			svc.hierarchyFind = func(p media.CreateItemParams) *media.Item {
				if p.Type == "album" {
					return other
				}
				return nil
			}
			// Its cover lies with the songs of the other album. None of them has one itself.
			cover := "Green/" + album.String() + "-poster.jpg"
			svc.items[album] = &media.Item{ID: album, Type: "album", PosterPath: &cover}
			s, st := newTestScanner(svc), &scanState{misfiled: map[string]uuid.UUID{}}
			ctx := withScanState(context.Background(), st)
			s.takeAlbumsApart(ctx, uuid.New(), st, []string{root})
			wrong := slices.Sorted(maps.Keys(st.misfiled))
			slices.Sort(tc.wrong)
			if !slices.Equal(wrong, tc.wrong) {
				t.Errorf("on a wrong entry are\n %q, want\n %q", wrong, tc.wrong)
			}
			var moved []int
			for _, move := range svc.trackMoves {
				if move[1] != other.ID {
					t.Error("a song went to another album")
				}
				moved = append(moved, slices.Index(entries, move[0])+1)
			}
			if !slices.Equal(moved, tc.moved) {
				t.Errorf("the entries %v went along, want %v", moved, tc.moved)
			}
			if apart := len(st.apart); (apart == 0) != (len(tc.wrong) == 0) || apart > 0 && apart != len(tc.files) {
				t.Errorf("the albums of %d files are to be measured again, want %d or none", apart, len(tc.files))
			}
			if left := svc.items[album].PosterPath != nil; left != (len(tc.wrong) == 0) {
				t.Errorf("the album has the cover of the other one: %v", left)
			}
			if got := svc.tagged[album].ReleaseGroupID; (got == mbid("blue")) != (len(tc.wrong) > 0) {
				t.Errorf("the album has the release group %v", got)
			}
			moves := len(svc.trackMoves)
			s.takeAlbumsApart(ctx, uuid.New(), st, []string{root}) // nothing has changed
			if len(svc.trackMoves) != moves {
				t.Error("the album was read again")
			}
		})
	}
	svc := newMockMediaService()
	svc.unevenAlbums, svc.mixedErr = []uuid.UUID{uuid.New()}, errors.New("connection lost")
	st := &scanState{misfiled: map[string]uuid.UUID{}}
	newTestScanner(svc).takeAlbumsApart(context.Background(), uuid.New(), st, nil)
	if len(st.misfiled) != 0 {
		t.Error("files are on a wrong entry when the database is away")
	}
}

func TestAlbumResult(t *testing.T) {
	n := func(year int) *int { return &year }
	blue, green := uuid.New(), uuid.New()
	first, second := metadata.AlbumResult{Name: "first", Year: 1994, ReleaseGroupID: blue}, metadata.AlbumResult{Name: "second", Year: 2001, ReleaseGroupID: green}
	unknown := metadata.AlbumResult{Name: "unknown"}
	for _, tc := range []struct {
		name     string
		album    media.Item
		namesake bool
		results  []metadata.AlbumResult
		want     string
	}{
		{"nothing found", media.Item{Year: n(1994)}, false, nil, ""},
		{"the year", media.Item{Year: n(2001)}, false, []metadata.AlbumResult{first, second}, "second"},
		{"the first year of a new edition", media.Item{Year: n(2016), OriginalYear: n(2001)}, false, []metadata.AlbumResult{first, second}, "second"},
		{"the release group", media.Item{Year: n(1994), MusicBrainzReleaseGroupID: &green}, true, []metadata.AlbumResult{first, second}, "second"},
		{"another year, and the only album of the title", media.Item{Year: n(2016)}, false, []metadata.AlbumResult{first}, "first"},
		{"another year, and one of two", media.Item{Year: n(2001)}, true, []metadata.AlbumResult{first}, ""},
		{"no year, and one of two", media.Item{}, true, []metadata.AlbumResult{first}, ""},
		{"no year, and the only album of the title", media.Item{}, false, []metadata.AlbumResult{first}, "first"},
		{"the year, and one of two", media.Item{Year: n(1994)}, true, []metadata.AlbumResult{first}, "first"},
		{"two of that year, and one of two", media.Item{Year: n(1994)}, true, []metadata.AlbumResult{first, {Name: "x", Year: 1994}}, ""},
		{"another release group and year", media.Item{Year: n(2001), MusicBrainzReleaseGroupID: &green}, false, []metadata.AlbumResult{first}, ""},
		{"another release group, and the year", media.Item{Year: n(1994), MusicBrainzReleaseGroupID: &green}, false, []metadata.AlbumResult{first}, "first"},
		{"the same, and one of two", media.Item{Year: n(1994), MusicBrainzReleaseGroupID: &green}, true, []metadata.AlbumResult{first}, ""},
		{"a result that says nothing", media.Item{Year: n(1994), MusicBrainzReleaseGroupID: &green}, false, []metadata.AlbumResult{unknown}, "unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			updater := newMockUpdater()
			artist := uuid.New()
			tc.album.ID, tc.album.Type, tc.album.Title, tc.album.ParentID = uuid.New(), "album", "Weezer", &artist
			updater.children = map[uuid.UUID][]media.Item{artist: {tc.album, {ID: uuid.New(), Type: "album", Title: "Pinkerton"}}}
			if tc.namesake {
				updater.children[artist] = append(updater.children[artist], media.Item{ID: uuid.New(), Type: "album", Title: "weezer"})
			}
			e := NewEnricher(nil, nil, updater, nil, slog.Default())
			got := ""
			if r := e.albumResult(context.Background(), &tc.album, tc.results); r != nil {
				got = r.Name
			}
			if got != tc.want {
				t.Errorf("took %q, want %q", got, tc.want)
			}
		})
	}
}

// The metadata of another album with the same title goes: the year, the description, and
// the cover, unless somebody can have chosen it.
func TestGiveOwnMetadata(t *testing.T) {
	path, err := artwork.New(t.TempDir()).ChoosePoster(context.Background(), uuid.New(), coloured(t, "red", 90), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	chosen, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		files map[string]string // beside the song
		cover string            // that the album has
		want  string
	}{
		{"a cover beside the songs", map[string]string{"cover.jpg": "its own"}, "the other one's", "its own"},
		{"none of its own", nil, "the other one's", ""},
		{"none of its own, and another one than the other album has", nil, "a chosen one", "a chosen one"},
		{"a cover beside the songs, and one that an admin has chosen", map[string]string{"cover.jpg": "its own"}, string(chosen), string(chosen)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, root, year := newMockMediaService(), t.TempDir(), 1994
			paths := putSongs(t, filepath.Join(root, "Green"), []string{"DATE=2001", "GENRE=Rock"}, "01 A")
			write := func(name, content string) *string {
				t.Helper()
				path := filepath.Join(root, filepath.FromSlash(name))
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
					t.Fatal(err)
				}
				return &name
			}
			for name, content := range tc.files {
				write("Green/"+name, content)
			}
			about := "About the other one"
			album, other := &media.Item{ID: uuid.New(), Type: "album", Title: "Weezer", Year: &year, Summary: &about}, &media.Item{ID: uuid.New(), Type: "album", Title: "Weezer", Year: &year}
			album.PosterPath = write("Green/"+album.ID.String()+"-poster.jpg", tc.cover)
			other.PosterPath = write("Blue/"+other.ID.String()+"-poster.jpg", "the other one's")
			svc.items[album.ID], svc.items[other.ID] = album, other
			svc.datedLikeAnother = []media.AlbumPair{{ID: album.ID, OtherID: other.ID}}
			svc.albumSongs = []media.AlbumTrack{{AlbumID: album.ID, AlbumSong: media.AlbumSong{Path: paths[0]}}}
			newTestScanner(svc).giveOwnMetadata(context.Background(), uuid.New(), []string{root})
			if album.Year == nil || *album.Year != 2001 || album.Summary != nil {
				t.Errorf("the album has the year %v and the description %v, want 2001 and none", album.Year, album.Summary)
			}
			got := ""
			if album.PosterPath != nil {
				data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(*album.PosterPath)))
				if err != nil {
					t.Fatal(err)
				}
				got = string(data)
			}
			if got != tc.want {
				t.Errorf("its cover is %q, want %q", got, tc.want)
			}
		})
	}
}

// A song that the library knows stays with its artist and album, also if somebody has given
// them other titles.
func TestAlbumOf_KnownSong(t *testing.T) {
	for _, tc := range []struct {
		name          string
		artist, album string   // what they are called
		edited        []string // "artist", "album"
		others        []string // other artists
		misfiled      bool
		sameArtist    bool
		sameAlbum     bool
	}{
		{name: "nothing has changed", artist: "Weezer", album: "Weezer", sameArtist: true, sameAlbum: true},
		{name: "the artist was renamed", artist: "Our Weezer", album: "Weezer", edited: []string{"artist"}, sameArtist: true, sameAlbum: true},
		{name: "the tags have another artist now", artist: "Pixies", album: "Weezer"},
		{name: "the artist was renamed, and there is one with the title in the tags", artist: "Our Weezer", album: "Weezer", edited: []string{"artist"}, others: []string{"Weezer"}},
		{name: "the tags have another album now", artist: "Weezer", album: "Pinkerton", sameArtist: true},
		{name: "it is on a wrong entry", artist: "Our Weezer", album: "Weezer", edited: []string{"artist"}, misfiled: true, sameArtist: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, library := newMockMediaService(), uuid.New()
			locked := func(kind string) []string {
				if slices.Contains(tc.edited, kind) {
					return []string{media.FieldTitle}
				}
				return nil
			}
			artist := &media.Item{ID: uuid.New(), LibraryID: library, Type: "artist", Title: tc.artist, LockedFields: locked("artist")}
			album := &media.Item{ID: uuid.New(), LibraryID: library, Type: "album", Title: tc.album, ParentID: &artist.ID, LockedFields: locked("album")}
			song := &media.Item{ID: uuid.New(), LibraryID: library, Type: "track", Title: "A", ParentID: &album.ID}
			svc.items[artist.ID], svc.items[album.ID], svc.items[song.ID] = artist, album, song
			for _, title := range tc.others {
				id := uuid.New()
				svc.items[id] = &media.Item{ID: id, LibraryID: library, Type: "artist", Title: title}
			}
			st := &scanState{misfiled: map[string]uuid.UUID{}}
			if tc.misfiled {
				st.misfiled["/m/a/01 A.flac"] = uuid.Nil
			}
			gotArtist, gotAlbum, err := newTestScanner(svc).albumOf(withScanState(context.Background(), st), library, "/m/a/01 A.flac", &MusicTags{AlbumArtist: "Weezer", Album: "Weezer", Title: "A", Track: 1}, album, nil)
			if err != nil {
				t.Fatal(err)
			}
			if (gotArtist.ID == artist.ID) != tc.sameArtist || (gotAlbum.ID == album.ID) != tc.sameAlbum {
				t.Errorf("same artist %v, same album %v; want %v and %v", gotArtist.ID == artist.ID, gotAlbum.ID == album.ID, tc.sameArtist, tc.sameAlbum)
			}
		})
	}
}
