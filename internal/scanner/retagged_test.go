package scanner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/artwork"
	"github.com/onscreen/onscreen/internal/domain/media"
	"github.com/onscreen/onscreen/internal/mediastore"
)

// taggedLibrary is a small music library, whose files may have other tags now than when they
// were added. It finds items by their titles, and moves those that were corrected.
type taggedLibrary struct {
	*mockMediaService
	t       *testing.T
	id      uuid.UUID
	root    string
	songs   []media.AlbumTrack
	files   map[uuid.UUID][]media.File
	named   []media.RetitledArtist
	listed  int // the songs of an album or artist
	asked   int // the artists with another name
	refuses bool
	forgot  []uuid.UUID
	formers []uuid.UUID // the ones that artists were looked up with
	locked  string      // files with this in their paths can't be read
}

func newTaggedLibrary(t *testing.T) *taggedLibrary {
	return &taggedLibrary{mockMediaService: newMockMediaService(), t: t, id: uuid.New(), root: t.TempDir(), files: map[uuid.UUID][]media.File{}}
}

func (l *taggedLibrary) scanner() *Scanner {
	s := New(l, l, nil, slog.New(slog.DiscardHandler))
	if l.locked != "" {
		s.WithMediaStore(lockedStore{s.mediaStore(), l.locked})
	}
	return s
}

// Enrich and Forget make it the scanner's metadata agent.
func (l *taggedLibrary) Enrich(context.Context, *media.Item, *media.File) error { return nil }
func (l *taggedLibrary) Forget(_ context.Context, item *media.Item) {
	l.forgot = append(l.forgot, item.ID)
}

func (l *taggedLibrary) add(kind, title string, parent *media.Item) *media.Item {
	item := &media.Item{ID: uuid.New(), LibraryID: l.id, Type: kind, Title: title}
	if parent != nil {
		item.ParentID = &parent.ID
	}
	l.items[item.ID] = item
	return item
}

// song adds one with a file, "Blue Moves/01 Tonight.flac". The tags that it has now are
// "artist|album|title"; "" if it is gone, and "?" if it can't be read.
func (l *taggedLibrary) song(album *media.Item, file, now string) (*media.Item, string) {
	l.t.Helper()
	path := filepath.Join(l.root, filepath.FromSlash(file))
	name := parseMusicPath(path)
	song := l.add("track", name.Title, album)
	song.Index = &name.Track
	l.songs = append(l.songs, media.AlbumTrack{AlbumID: album.ID, TrackID: song.ID, AlbumSong: media.AlbumSong{Path: path, Title: name.Title, Number: name.Track}})
	l.files[song.ID] = append(l.files[song.ID], media.File{MediaItemID: song.ID, FilePath: path, Status: "active"})
	l.tag(path, now)
	return song, path
}

func (l *taggedLibrary) tag(path, now string) {
	l.t.Helper()
	switch now {
	case "":
	case "?":
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			l.t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("fLaC"), 0o644); err != nil {
			l.t.Fatal(err)
		}
	default:
		tags := strings.Split(now, "|")
		writeTaggedFLAC(l.t, path, "ARTIST="+tags[0], "ALBUM="+tags[1], "TITLE="+tags[2], "TRACKNUMBER="+filepath.Base(path)[:2])
	}
}

func (l *taggedLibrary) GetItem(ctx context.Context, id uuid.UUID) (*media.Item, error) {
	item, err := l.mockMediaService.GetItem(ctx, id)
	if err != nil {
		return nil, err
	}
	now := *item // as from the database
	return &now, nil
}

func (l *taggedLibrary) ListAlbumSongs(_ context.Context, albums []uuid.UUID) (songs []media.AlbumTrack, err error) {
	l.listed++
	for _, song := range l.songs {
		if slices.Contains(albums, *l.items[song.TrackID].ParentID) {
			songs = append(songs, song)
		}
	}
	return songs, l.mixedErr
}

func (l *taggedLibrary) GetFiles(_ context.Context, song uuid.UUID) ([]media.File, error) {
	return l.files[song], nil
}

func (l *taggedLibrary) ListRetitledArtists(context.Context, uuid.UUID) ([]media.RetitledArtist, error) {
	l.asked++
	return l.named, nil
}

func (l *taggedLibrary) FindOrCreateHierarchyItem(ctx context.Context, p media.CreateItemParams) (*media.Item, error) {
	if p.Type == "artist" {
		l.formers = append(l.formers, derefUUID(p.FormerItem))
	}
	for _, item := range l.items {
		if item.Type == p.Type && derefUUID(item.ParentID) == derefUUID(p.ParentID) && item.Title == p.Title {
			return l.GetItem(ctx, item.ID)
		}
	}
	if p.Corrected != nil {
		if item := p.Corrected(); item != nil && !(p.Type == "artist" && l.refuses) {
			item = l.items[item.ID]
			if !slices.Contains(item.LockedFields, media.FieldTitle) {
				item.Title = p.Title
				if p.Type == "artist" {
					item.PosterPath = nil
				}
			}
			item.ParentID = p.ParentID
			return l.GetItem(ctx, item.ID)
		}
	}
	return l.mockMediaService.FindOrCreateHierarchyItem(ctx, p)
}

const (
	oldTags = "Elton Jon|Blue Moves [Remastered]|"
	newName = "Elton John|Blue Moves [Remastered]|"
	newBoth = "Elton John|Blue Moves|"
	newOnes = "Elton Jon|Blue Moves|"
)

// The tags of the first song were corrected. Whether its album and artist are the same ones
// is what the other files say.
func TestAlbumOf_Corrected(t *testing.T) {
	for _, tc := range []struct {
		name          string
		first         string                                            // the tags of "01 Tonight", without the title
		others        map[string]string                                 // of the same album
		more          func(l *taggedLibrary, artist, album *media.Item) // in the library
		chosen        bool                                              // the artist's picture is an admin's
		artist, album bool                                              // whether they are the same ones
		want          string                                            // what they are called
	}{
		{name: "all have the new title", first: newOnes, others: map[string]string{"02 Chameleon": newOnes + "Chameleon", "CD2/01 Cage": newOnes + "Cage"},
			artist: true, album: true, want: "Elton Jon / Blue Moves"},
		{name: "one has the old title", first: newOnes, others: map[string]string{"02 Chameleon": newOnes + "Chameleon", "CD2/01 Cage": oldTags + "Cage"},
			artist: true, want: "Elton Jon / Blue Moves"},
		{name: "one has a third title", first: newOnes, others: map[string]string{"02 Chameleon": "Elton Jon|Blue|Chameleon"},
			artist: true, want: "Elton Jon / Blue Moves"},
		{name: "one is gone", first: newOnes, others: map[string]string{"02 Chameleon": ""},
			artist: true, album: true, want: "Elton Jon / Blue Moves"},
		{name: "one has no tags", first: newOnes, others: map[string]string{"02 Chameleon": "?"},
			artist: true, want: "Elton Jon / Blue Moves"},
		{name: "most have other songs in their place", first: "Kate Bush|Aerial|", others: map[string]string{"02 Chameleon": "Kate Bush|Aerial|Pi", "03 Cage": "Kate Bush|Aerial|Bertie"},
			want: "Kate Bush / Aerial"},
		{name: "the titles of the songs were corrected too", first: newOnes, others: map[string]string{"02 Chameleon": newOnes + "Chameleon (Live)", "03 Track 03": newOnes + "Cage", "04 Track 4": newOnes + "Crazy Water"},
			artist: true, album: true, want: "Elton Jon / Blue Moves"},
		{name: "all have the new name", first: newName, others: map[string]string{"02 Chameleon": newName + "Chameleon"},
			artist: true, album: true, want: "Elton John / Blue Moves [Remastered]"},
		{name: "all have the new name, and one a guest", first: newName, others: map[string]string{"02 Chameleon": "Elton John & Kiki Dee|Blue Moves [Remastered]|Chameleon"},
			artist: true, album: true, want: "Elton John / Blue Moves [Remastered]"},
		{name: "both were corrected", first: newBoth, others: map[string]string{"02 Chameleon": newBoth + "Chameleon"},
			artist: true, album: true, want: "Elton John / Blue Moves"},
		{name: "both were corrected, and an admin has chosen a picture of the artist", first: newBoth, others: map[string]string{"02 Chameleon": newBoth + "Chameleon"},
			chosen: true, artist: true, album: true, want: "Elton John / Blue Moves"},
		{name: "another album has the old name", first: newName, others: map[string]string{"02 Chameleon": newName + "Chameleon"},
			more: func(l *taggedLibrary, artist, _ *media.Item) {
				l.song(l.add("album", "Madman", artist), "Madman/01 Levon.flac", "Elton Jon|Madman|Levon")
			},
			album: true, want: "Elton John / Blue Moves [Remastered]"},
		{name: "another album has the new name too", first: newName,
			more: func(l *taggedLibrary, artist, _ *media.Item) {
				l.song(l.add("album", "Madman", artist), "Madman/01 Levon.flac", "Elton John|Madman|Levon")
			},
			artist: true, album: true, want: "Elton John / Blue Moves [Remastered]"},
		{name: "there is a video of the artist", first: newName, more: func(l *taggedLibrary, artist, _ *media.Item) { l.add("music_video", "Live", artist) },
			album: true, want: "Elton John / Blue Moves [Remastered]"},
		{name: "there is an artist with the new name", first: newName, more: func(l *taggedLibrary, _, _ *media.Item) { l.add("artist", "Elton John", nil) },
			album: true, want: "Elton John / Blue Moves [Remastered]"},
		{name: "songs of others have the old name", first: newName, more: func(l *taggedLibrary, _, _ *media.Item) { l.refuses = true },
			album: true, want: "Elton John / Blue Moves [Remastered]"},
		{name: "an admin has named the album", first: newName, more: func(_ *taggedLibrary, _, album *media.Item) {
			album.Title, album.LockedFields = "The blue one", []string{media.FieldTitle}
		},
			artist: true, album: true, want: "Elton John / The blue one"},
		{name: "an admin has named the artist", first: newBoth, more: func(_ *taggedLibrary, artist, _ *media.Item) {
			artist.Title, artist.LockedFields = "Sir Elton", []string{media.FieldTitle}
		},
			artist: true, album: true, want: "Sir Elton / Blue Moves"},
		{name: "the database is away", first: newOnes, more: func(l *taggedLibrary, _, _ *media.Item) { l.mixedErr = errors.New("connection lost") },
			artist: true, want: "Elton Jon / Blue Moves"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := newTaggedLibrary(t)
			artist := l.add("artist", "Elton Jon", nil)
			album := l.add("album", "Blue Moves [Remastered]", artist)
			song, path := l.song(album, "Blue Moves/01 Tonight.flac", tc.first+"Tonight")
			for file, now := range tc.others {
				l.song(album, "Blue Moves/"+file+".flac", now)
			}
			if tc.more != nil {
				tc.more(l, artist, album)
			}
			// A picture that was looked up, or one that an admin has chosen.
			poster := "Blue Moves/" + artist.ID.String() + "-poster.jpg"
			var err error
			if tc.chosen {
				_, err = artwork.New(t.TempDir()).ChoosePoster(context.Background(), artist.ID, coloured(t, "red", 90), filepath.Join(l.root, "Blue Moves"))
			} else {
				err = os.WriteFile(filepath.Join(l.root, filepath.FromSlash(poster)), []byte("a picture"), 0o644)
			}
			if err != nil {
				t.Fatal(err)
			}
			artist.PosterPath = &poster
			oldArtist, oldAlbum := *artist, *album

			s, st := l.scanner(), &scanState{}
			ctx := withScanState(context.Background(), st)
			tags := s.readMusicTags(ctx, []string{path})[0]
			gotArtist, gotAlbum, err := s.albumOf(ctx, l.id, path, tags, s.albumWith(ctx, &song.ID), []string{l.root})
			if err != nil {
				t.Fatal(err)
			}
			if got := gotArtist.Title + " / " + gotAlbum.Title; got != tc.want {
				t.Errorf("the song is on %q, want %q", got, tc.want)
			}
			if (gotArtist.ID == artist.ID) != tc.artist || (gotAlbum.ID == album.ID) != tc.album {
				t.Errorf("the same artist: %v, the same album: %v; want %v and %v", gotArtist.ID == artist.ID, gotAlbum.ID == album.ID, tc.artist, tc.album)
			}

			// The lookup of another artist says whom the song was by.
			if len(l.formers) > 1 || len(l.formers) == 1 && l.formers[0] != artist.ID {
				t.Errorf("artists were looked up with %v, want %v", l.formers, artist.ID)
			}

			// What was looked up under the old name goes, and is looked up again.
			renamed := gotArtist.ID == artist.ID && gotArtist.Title != oldArtist.Title
			if there := s.posterExists(ctx, filepath.Join(l.root, filepath.FromSlash(poster))); there != (!renamed || tc.chosen) {
				t.Errorf("the artist's picture is there: %v", there)
			}
			if now := l.items[artist.ID].PosterPath; tc.chosen && (now == nil || *now != poster) {
				t.Errorf("the artist has the picture %v", now)
			}
			if slices.Contains(l.forgot, artist.ID) != renamed {
				t.Errorf("looked up again are %v", l.forgot)
			}
			changed := gotAlbum.ID == album.ID && (gotAlbum.Title != oldAlbum.Title || gotArtist.Title != oldArtist.Title)
			if slices.Contains(l.forgot, album.ID) != changed {
				t.Errorf("the album is looked up again: %v, want %v", !changed, changed)
			}
			// What the song has left is cleaned up.
			touched := st.scopeIDs()
			if left := gotAlbum.ID != album.ID || gotArtist.ID != artist.ID; slices.Contains(touched, album.ID) != left || slices.Contains(touched, artist.ID) != left {
				t.Errorf("cleaned up: %v, want %v", !left, left)
			}
		})
	}
}

// Each song of an album asks about it, and its files are read for the first one.
func TestCorrectedAlbum_Once(t *testing.T) {
	l := newTaggedLibrary(t)
	artist := l.add("artist", "Elton Jon", nil)
	album := l.add("album", "Blue Moves [Remastered]", artist)
	l.song(album, "Blue Moves/01 Tonight.flac", newOnes+"Tonight")
	s := l.scanner()
	for _, scan := range []string{"a scan", "the next scan"} {
		ctx := withScanState(context.Background(), &scanState{})
		l.listed = 0
		for range 3 {
			if s.correctedAlbum(ctx, l.id, album, "Elton Jon", "Blue Moves") == nil || s.correctedAlbum(ctx, l.id, album, "Elton Jon", "Madman") != nil {
				t.Errorf("%s: the album isn't the one that its file says", scan)
			}
		}
		if l.listed != 2 {
			t.Errorf("%s: its files were listed %d times for two titles", scan, l.listed)
		}
	}

	// The name that an admin has given an artist isn't for the tags to change.
	l.items[artist.ID].LockedFields = []string{media.FieldTitle}
	l.tag(filepath.Join(l.root, "Blue Moves", "01 Tonight.flac"), newName+"Tonight")
	if got := s.correctedArtist(context.Background(), artist.ID, "Elton John"); got != nil {
		t.Errorf("got %q", got.Title)
	}
}

// lockedStore has files that can't be opened.
type lockedStore struct {
	mediastore.Store
	locked string
}

func (s lockedStore) Open(ctx context.Context, key string) (io.ReadSeekCloser, error) {
	if strings.Contains(key, s.locked) {
		return nil, errors.New("access is denied")
	}
	return s.Store.Open(ctx, key)
}

// A file that is there and can't be read could say anything. One that is gone says nothing.
func TestAllSay(t *testing.T) {
	l := newTaggedLibrary(t)
	album := l.add("album", "Blue Moves", l.add("artist", "Elton Jon", nil))
	_, tonight := l.song(album, "Blue Moves/01 Tonight.flac", newOnes+"Tonight")
	_, locked := l.song(album, "Blue Moves/02 Locked.flac", newOnes+"Locked")
	empty, untagged := filepath.Join(l.root, "03 Empty.flac"), filepath.Join(l.root, "04 Untagged.flac")
	for path, content := range map[string]string{empty: "", untagged: "fLaC"} {
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	s := l.scanner()
	s.WithMediaStore(lockedStore{s.mediaStore(), "Locked"})
	yes := func(string, *MusicTags) bool { return true }
	for _, tc := range []struct {
		name  string
		paths []string
		want  bool
	}{
		{"all can be read", []string{tonight}, true},
		{"one is gone", []string{tonight, tonight + ".gone"}, true},
		{"one can't be read", []string{tonight, locked}, false},
		{"one is empty", []string{tonight, empty}, false},
		{"one has no tags", []string{tonight, untagged}, true},
		{"none", nil, true},
	} {
		if got := s.allSay(context.Background(), tc.paths, yes); got != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
	if s.songsSay(context.Background(), nil, yes) {
		t.Error("an album without a file says something")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if s.allSay(ctx, []string{tonight}, yes) {
		t.Error("a scan that is stopped has an answer")
	}
}

func TestCorrectedSong(t *testing.T) {
	ms := func(n int64) *int64 { return &n }
	for _, tc := range []struct {
		name   string
		was    string // the title in the library
		now    string // in the tags
		length *int64 // in the library; the file is 200 s long
		edited bool
		other  string // the tags of its second file, "" without one
		want   bool
	}{
		{"the title is the same", "Tonight", "Tonight", nil, false, "", true},
		{"the title has something more", "Tonight", "Tonight (Remastered)", nil, false, "", true},
		{"it had no title", "Track 01", "Tonight", nil, false, "", true},
		{"another title, and as long", "Tonigth", "Tonight", ms(200_400), false, "", true},
		{"another title, and not as long", "Pi", "Tonight", ms(195_000), false, "", false},
		{"another title, and nobody knows how long it was", "Pi", "Tonight", nil, false, "", false},
		{"another title, from an admin", "My song", "Tonight", nil, true, "", true},
		{"its other file has moved too", "Tonight", "Tonight", nil, false, newBoth + "Tonight", true},
		{"its other file is on the old album", "Tonight", "Tonight", nil, false, oldTags + "Tonight", false},
		{"its other file is gone", "Tonight", "Tonight", nil, false, "gone", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := newTaggedLibrary(t)
			album := l.add("album", "Blue Moves [Remastered]", l.add("artist", "Elton Jon", nil))
			song, path := l.song(album, "Blue Moves/01 Tonight.flac", newBoth+tc.now)
			song.Title, song.DurationMS = tc.was, tc.length
			if tc.edited {
				song.LockedFields = []string{media.FieldTitle}
			}
			if tc.other != "" {
				other := filepath.Join(l.root, "MP3", "01 Tonight.flac")
				l.files[song.ID] = append(l.files[song.ID], media.File{FilePath: other, Status: "active"}, media.File{FilePath: path + ".missing", Status: "missing"})
				if tc.other != "gone" {
					l.tag(other, tc.other)
				}
			}
			s := l.scanner()
			s.probeFile = func(context.Context, string) (*ProbeResult, error) { return &ProbeResult{DurationMs: ms(200_000)}, nil }
			ctx := context.Background()
			got := s.correctedSong(ctx, l.id, song.ID, path, s.readMusicTags(ctx, []string{path})[0])
			if (got != nil) != tc.want {
				t.Errorf("it is the same song: %v, want %v", got != nil, tc.want)
			}
		})
	}
}

func TestTakesSongTitle(t *testing.T) {
	for _, tc := range []struct {
		name   string
		edited bool
		other  string // the title of its second file, "" without one
		want   string
	}{
		{"one file", false, "", "Tonight"},
		{"the title is an admin's", true, "", "Track 01"},
		{"two files that agree", false, "Tonight", "Tonight"},
		{"two files that don't", false, "Tonight (Live)", "Track 01"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := newTaggedLibrary(t)
			song, path := l.song(l.add("album", "Blue Moves", nil), "Blue Moves/01 Track 01.flac", newBoth+"Tonight")
			song.Title = "Track 01"
			if tc.edited {
				song.LockedFields = []string{media.FieldTitle}
			}
			if tc.other != "" {
				other := filepath.Join(l.root, "MP3", "01.flac")
				l.files[song.ID] = append(l.files[song.ID], media.File{FilePath: other, Status: "active"})
				l.tag(other, newBoth+tc.other)
			}
			l.scanner().takesSongTitle(context.Background(), song, path, "Tonight")
			if song.Title != tc.want {
				t.Errorf("it is called %q, want %q", song.Title, tc.want)
			}
			l.scanner().takesSongTitle(context.Background(), song, path, "")
			if song.Title != tc.want {
				t.Error("it has lost its title")
			}
		})
	}
}

// An admin has given an artist another name. New files have the old one, and go there.
func TestRetitledArtist(t *testing.T) {
	l := newTaggedLibrary(t)
	artist := l.add("artist", "Sir Elton", nil)
	artist.LockedFields = []string{media.FieldTitle}
	_, tonight := l.song(l.add("album", "Blue Moves", artist), "Blue Moves/01 Tonight.flac", "John, Elton|Blue Moves|Tonight")
	_, levon := l.song(l.add("album", "Madman", artist), "Madman/01 Levon.flac", "Reg Dwight feat. Kiki|Madman|Levon")
	l.named = []media.RetitledArtist{{ID: artist.ID, FilePaths: []string{tonight, levon}}}
	other := l.add("artist", "Kate Bush", nil)

	s := l.scanner()
	ctx := withScanState(context.Background(), &scanState{})
	for name, want := range map[string]*media.Item{
		"Elton John": artist, "Reg Dwight": artist, "Sir Elton": artist, "Kate Bush": other, "Elton Johnson": nil, "Elton": nil, "Kiki": nil, "": nil,
	} {
		if got, err := s.artistNamed(ctx, l.id, name); err != nil || (got == nil) != (want == nil) || got != nil && got.ID != want.ID {
			t.Errorf("%q is %v, %v, want %v", name, got, err, want)
		}
	}
	if got := s.resolveArtistTitle(ctx, l.id, "Elton John & Dua Lipa"); got != "Sir Elton" {
		t.Errorf("a duet is by %q", got)
	}
	if l.asked != 1 {
		t.Errorf("the artists were listed %d times in one scan", l.asked)
	}

	// The first album of a new artist, and one that belongs to the renamed one.
	for name, same := range map[string]bool{"Elton John": true, "Elton Jon": false} {
		path := filepath.Join(l.root, name, "01 New.flac")
		l.tag(path, name+"|New|New")
		got, _, err := s.albumOf(ctx, l.id, path, s.readMusicTags(ctx, []string{path})[0], nil, nil)
		if err != nil || (got.ID == artist.ID) != same || artist.Title != "Sir Elton" {
			t.Errorf("a new album by %q is by %v, %v; the artist is called %q", name, got, err, artist.Title)
		}
	}

	// Somebody has taken the name back meanwhile.
	artist.LockedFields = nil
	if got, _ := s.artistNamed(ctx, l.id, "Elton John"); got != nil {
		t.Errorf("got %v for the name of an artist that nobody has renamed", got)
	}
}

func TestIsSong_WithoutProbe(t *testing.T) {
	l := newTaggedLibrary(t)
	s := l.scanner()
	s.probeFile = func(context.Context, string) (*ProbeResult, error) { return nil, errors.New("no ffprobe") }
	n := (200 * time.Second).Milliseconds()
	if s.isSong(context.Background(), &media.Item{Title: "Pi", DurationMS: &n}, "/m/a.flac", &MusicTags{Title: "Tonight"}) {
		t.Error("a file whose length isn't known passes for another song")
	}
}

// A song gets the year and the genres that all of its files have now, if it has others.
func TestTakesYearAndGenres(t *testing.T) {
	for _, tc := range []struct {
		name   string
		tags   []string
		others [][]string // the tags of its other files; nil for one that is gone
		unread string     // files with this in their paths can't be read
		locked []string
		want   string // "" if there is nothing to do
	}{
		{name: "both", tags: []string{"DATE=1976", "GENRE=Rock", "GENRE=Soul"}, want: "Tonight: 1976 Rock Soul"},
		{name: "the year", tags: []string{"DATE=1976", "GENRE=Pop"}, want: "Tonight: 1976"},
		{name: "the genres", tags: []string{"DATE=2014", "GENRE=Rock"}, want: "Tonight: Rock"},
		{name: "the same", tags: []string{"DATE=2014", "GENRE=Pop"}},
		{name: "none", tags: []string{"NOTE=none"}},
		{name: "the year is edited", tags: []string{"DATE=1976", "GENRE=Rock"}, locked: []string{media.FieldYear}, want: "Tonight: Rock"},
		{name: "the genres are edited", tags: []string{"DATE=1976", "GENRE=Rock"}, locked: []string{media.FieldGenres}, want: "Tonight: 1976"},
		{name: "both are edited", tags: []string{"DATE=1976", "GENRE=Rock"}, locked: []string{media.FieldGenres, media.FieldYear}},
		{name: "another file has them", tags: []string{"DATE=1976", "GENRE=Rock"}, others: [][]string{{"DATE=1976", "GENRE=Rock"}}, want: "Tonight: 1976 Rock"},
		{name: "another file has the old year", tags: []string{"DATE=1976", "GENRE=Rock"}, others: [][]string{{"DATE=2014", "GENRE=Rock"}}, want: "Tonight: Rock"},
		{name: "another file has the old genres", tags: []string{"DATE=1976", "GENRE=Rock"}, others: [][]string{{"DATE=1976", "GENRE=Pop"}}, want: "Tonight: 1976"},
		{name: "two files have something old", tags: []string{"DATE=1976", "GENRE=Rock"}, others: [][]string{{"DATE=2014", "GENRE=Rock"}, {"DATE=1976", "GENRE=Pop"}}},
		{name: "another file has none", tags: []string{"DATE=1976", "GENRE=Rock"}, others: [][]string{{"NOTE=none"}}, want: "Tonight: 1976 Rock"},
		{name: "another file is gone", tags: []string{"DATE=1976", "GENRE=Rock"}, others: [][]string{nil}, want: "Tonight: 1976 Rock"},
		{name: "another file can't be read", tags: []string{"DATE=1976", "GENRE=Rock"}, others: [][]string{{"DATE=1976", "GENRE=Rock"}}, unread: "Copies"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := newTaggedLibrary(t)
			song, path := l.song(l.add("album", "Blue Moves", l.add("artist", "Elton John", nil)), "Blue Moves/01 Tonight.flac", "")
			year := 2014
			song.Year, song.Genres, song.LockedFields = &year, []string{"Pop"}, tc.locked
			writeTaggedFLAC(t, path, append(tc.tags, "TITLE=Tonight")...)
			for i, tags := range tc.others {
				other := filepath.Join(l.root, "Copies", fmt.Sprintf("%02d Tonight.flac", i))
				l.files[song.ID] = append(l.files[song.ID], media.File{MediaItemID: song.ID, FilePath: other, Status: "active"})
				if tags != nil {
					writeTaggedFLAC(t, other, append(tags, "TITLE=Tonight")...)
				}
			}
			tags, err := ReadMusicTags(path)
			if err != nil {
				t.Fatal(err)
			}
			l.locked = tc.unread
			l.scanner().takesYearAndGenres(context.Background(), song, path, tags, []string{l.root})
			if got := strings.Join(l.corrected, "; "); got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}

// Only a song that a file was on already is corrected by it. A new copy of a song can have other
// tags, and so can a file that has become another song.
func TestProcessMusicHierarchy_YearAndGenres(t *testing.T) {
	for _, tc := range []struct {
		name string
		was  func(tonight, cage uuid.UUID) *uuid.UUID // the song that the file was on
		want string
	}{
		{"its own", func(tonight, _ uuid.UUID) *uuid.UUID { return &tonight }, "Tonight: 1976 Rock"},
		{"a new file", func(uuid.UUID, uuid.UUID) *uuid.UUID { return nil }, ""},
		{"another song", func(_, cage uuid.UUID) *uuid.UUID { return &cage }, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := newTaggedLibrary(t)
			album := l.add("album", "Blue Moves", l.add("artist", "Elton John", nil))
			tonight, path := l.song(album, "Blue Moves/01 Tonight.flac", "")
			cage, _ := l.song(album, "Blue Moves/02 Cage.flac", "")
			writeTaggedFLAC(t, path, "ARTIST=Elton John", "ALBUM=Blue Moves", "TITLE=Tonight", "TRACKNUMBER=1", "DATE=1976", "GENRE=Rock")
			got, _, err := l.scanner().processMusicHierarchy(context.Background(), l.id, path, []string{l.root}, tc.was(tonight.ID, cage.ID))
			if err != nil || got.ID != tonight.ID {
				t.Fatalf("got %+v, %v", got, err)
			}
			if got := strings.Join(l.corrected, "; "); got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}

// The year says which one of several albums with one title it is. With another year, it can have
// what was looked up for another one.
func TestTakesYearAndGenres_AlbumWithANamesake(t *testing.T) {
	const theirs, own = "The first one.", ""
	for _, tc := range []struct {
		name    string
		title   string // of the other album
		year    int    // of its songs
		had     int    // the album's year before; 0 for none
		summary string // the album's
		as      func(l *taggedLibrary)
		want    string
		forgot  bool // it is looked up again
	}{
		{name: "it had the year of that one", title: "Weezer", year: 1994, had: 1994, summary: theirs, want: own, forgot: true},
		{name: "it had a year of its own", title: "Weezer", year: 1996, had: 1994, summary: theirs, want: theirs},
		{name: "it had a year of its own, and nothing was found", title: "Weezer", year: 1996, had: 1994, summary: own, want: own, forgot: true},
		{name: "it had no year", title: "Weezer", year: 0, had: 0, summary: theirs, want: theirs},
		{name: "no other album has its title", title: "Pinkerton", year: 1994, had: 1994, summary: theirs, want: theirs},
		{name: "no other album has its title, and nothing was found", title: "Pinkerton", year: 1994, had: 1994, summary: own, want: own},
		{name: "the songs of the other one can't be read", title: "Weezer", year: 1994, had: 1994, summary: theirs, want: theirs,
			as: func(l *taggedLibrary) { l.mixedErr = errors.New("connection lost") }},
		{name: "the song wasn't corrected", title: "Weezer", year: 1994, had: 1994, summary: theirs, want: theirs,
			as: func(l *taggedLibrary) { l.correctErr = errors.New("connection lost") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := newTaggedLibrary(t)
			artist := l.add("artist", "Weezer", nil)
			other, album := l.add("album", tc.title, artist), l.add("album", "Weezer", artist)
			l.song(other, "Other/01 My Name Is Jonas.flac", "")
			l.songs[0].Year = tc.year
			song, path := l.song(album, "Green/01 Don't Let Go.flac", "")
			writeTaggedFLAC(t, path, "DATE=2001", "GENRE=Rock")
			album.Year = numberOrNil(tc.had)
			if tc.summary != "" {
				album.Summary = &tc.summary
			}
			before := *album
			l.redated = &before
			if tc.as != nil {
				tc.as(l)
			}
			tags, err := ReadMusicTags(path)
			if err != nil {
				t.Fatal(err)
			}
			l.scanner().takesYearAndGenres(context.Background(), song, path, tags, []string{l.root})
			if got := derefStr(album.Summary); got != tc.want {
				t.Errorf("the album has the text %q, want %q", got, tc.want)
			}
			if forgot := slices.Contains(l.forgot, album.ID); forgot != tc.forgot || len(l.forgot) > 1 {
				t.Errorf("it is looked up again: %v (%d), want %v", forgot, len(l.forgot), tc.forgot)
			}
		})
	}
}
