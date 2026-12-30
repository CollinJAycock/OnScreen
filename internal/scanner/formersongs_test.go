package scanner

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/domain/media"
)

// renamedLibrary is a taggedLibrary that knows the songs of its albums, and which files have an
// entry.
type renamedLibrary struct {
	*taggedLibrary
	mu       sync.Mutex
	searched int // for albums with some songs
	refused  []uuid.UUID
	recalled []uuid.UUID
	err      error
	numbers  map[uuid.UUID][]media.TrackNumber
}

func newRenamedLibrary(t *testing.T) *renamedLibrary {
	return &renamedLibrary{taggedLibrary: newTaggedLibrary(t), numbers: map[uuid.UUID][]media.TrackNumber{}}
}

func (l *renamedLibrary) scanner() *Scanner {
	return New(l, l, serialConc{}, slog.New(slog.DiscardHandler))
}

func (l *renamedLibrary) ListAlbumsWithSongs(_ context.Context, _ uuid.UUID, _, _ string, _ []media.AlbumSong) (albums []media.KnownAlbum, err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.searched++
	for id, item := range l.items {
		if item.Type != "album" {
			continue
		}
		album := media.KnownAlbum{ID: id, Title: item.Title, ArtistID: *item.ParentID, Artist: l.items[*item.ParentID].Title}
		for _, song := range l.songs {
			if song.AlbumID == id {
				album.Songs = append(album.Songs, song)
			}
		}
		albums = append(albums, album)
	}
	return albums, l.err
}

func (l *renamedLibrary) ScannedSongs(_ context.Context, songs []media.AlbumSong) (out []media.ScannedSong, err error) {
	for _, song := range songs {
		out = append(out, media.ScannedSong{AlbumSong: song, Known: slices.ContainsFunc(l.songs, func(s media.AlbumTrack) bool { return s.Path == song.Path })})
	}
	return out, l.mixedErr
}

func (l *renamedLibrary) RecallSong(_ context.Context, song media.AlbumTrack) (bool, error) {
	if slices.Contains(l.refused, song.TrackID) {
		return false, nil
	}
	l.recalled = append(l.recalled, song.TrackID)
	return true, nil
}

func (l *renamedLibrary) RenumberTracks(_ context.Context, album uuid.UUID, numbers []media.TrackNumber) error {
	l.numbers[album] = numbers
	return l.err
}

// A tagging program has given the files of an album another folder, other names and another title
// of the album.
func TestFormerSong(t *testing.T) {
	names := []string{"Tonight", "Chameleon", "Cage", "Planes"}
	for _, tc := range []struct {
		name    string
		as      func(l *renamedLibrary, st *scanState, songs []*media.Item)
		title   string // of the album now; "Blue Moves" if empty
		want    string // the songs that are on their old entries, and "album" for one that is only on the old album
		library bool   // the library is asked
		renamed bool   // the album has the new title in all files
	}{
		{name: "all of its files", want: "Tonight Chameleon Cage", library: true, renamed: true},
		{name: "nothing is gone", as: func(_ *renamedLibrary, st *scanState, _ []*media.Item) { st.filesGone = false }},
		{name: "one is still to come", as: func(l *renamedLibrary, _ *scanState, songs []*media.Item) {
			if err := os.Rename(filepath.Join(l.root, "New", "03 Cage.flac"), l.files[songs[2].ID][0].FilePath); err != nil {
				l.t.Fatal(err)
			}
			l.tag(l.files[songs[2].ID][0].FilePath, oldTags+"Cage")
		}, want: "Tonight Chameleon", library: true},
		{name: "one was deleted in the app", as: func(l *renamedLibrary, _ *scanState, songs []*media.Item) { l.refused = []uuid.UUID{songs[1].ID} },
			want: "Tonight Cage", library: true, renamed: true},
		{name: "a song has come with them", as: func(l *renamedLibrary, _ *scanState, _ []*media.Item) {
			l.tag(filepath.Join(l.root, "New", "04 Planes.flac"), newOnes+"Planes")
		}, want: "Tonight Chameleon Cage album", library: true, renamed: true},
		{name: "the songs of another album are gone", as: func(l *renamedLibrary, _ *scanState, songs []*media.Item) {
			for i := range l.songs {
				l.songs[i].Title = fmt.Sprint("Another ", i)
			}
		}, library: true},
		{name: "the database is away", as: func(l *renamedLibrary, _ *scanState, _ []*media.Item) { l.err = errors.New("connection lost") }, library: true},
		{name: "the database is away for the files", as: func(l *renamedLibrary, _ *scanState, _ []*media.Item) { l.mixedErr = errors.New("connection lost") }, library: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := newRenamedLibrary(t)
			album := l.add("album", "Blue Moves [Remastered]", l.add("artist", "Elton Jon", nil))
			st := &scanState{filesGone: true}
			var songs []*media.Item
			for i, name := range names[:3] {
				song, _ := l.song(album, fmt.Sprintf("Old/%02d %s.flac", i+1, name), "")
				songs = append(songs, song)
				l.tag(filepath.Join(l.root, "New", fmt.Sprintf("%02d %s.flac", i+1, name)), newOnes+name)
			}
			if err := os.MkdirAll(filepath.Join(l.root, "Old"), 0o755); err != nil {
				t.Fatal(err)
			}
			if tc.as != nil {
				tc.as(l, st, songs)
			}
			length := time.Minute.Milliseconds()
			for i := range l.songs {
				l.songs[i].Length = func() time.Duration { return time.Minute }
			}
			s := l.scanner()
			s.probeFile = func(context.Context, string) (*ProbeResult, error) { return &ProbeResult{DurationMs: &length}, nil }
			ctx := withScanState(context.Background(), st)

			// All files at the same time, as in a scan.
			got := make([]string, len(names))
			var wg sync.WaitGroup
			for i, name := range names {
				path := filepath.Join(l.root, "New", fmt.Sprintf("%02d %s.flac", i+1, name))
				tags := s.readMusicTags(ctx, []string{path})[0]
				if tags == nil {
					continue
				}
				wg.Go(func() {
					entry, own := s.formerSong(ctx, l.id, path, tags, []string{l.root})
					if own != nil && own.ID != album.ID {
						t.Errorf("%s was on %q", name, own.Title)
					}
					switch {
					case entry != nil && i < len(songs) && *entry == songs[i].ID && own != nil:
						got[i] = name
					case entry != nil:
						got[i] = "another song"
					case own != nil:
						got[i] = "album"
					}
				})
			}
			wg.Wait()
			if got := strings.Join(slices.DeleteFunc(got, func(s string) bool { return s == "" }), " "); got != tc.want {
				t.Errorf("on their old entries are %q, want %q", got, tc.want)
			}
			if want := map[bool]int{true: 1}[tc.library]; l.searched != want {
				t.Errorf("the library was asked %d times, want %d", l.searched, want)
			}
			if tc.want == "" {
				return
			}

			// The new files say what the album is called, instead of those that are gone. The entries
			// are looked after in a scan of one folder, and no other file gets them.
			if renamed := s.correctedAlbum(ctx, l.id, album, "Elton Jon", "Blue Moves") != nil; renamed != tc.renamed {
				t.Errorf("the album has another title: %v, want %v", renamed, tc.renamed)
			}
			for _, id := range l.recalled {
				if !slices.Contains(st.scopeIDs(), id) {
					t.Error("a song isn't in the scope of the scan")
				}
			}
			path := filepath.Join(l.root, "Copy", "01 Tonight.flac")
			l.tag(path, newOnes+"Tonight")
			if entry, _ := s.formerSong(ctx, l.id, path, s.readMusicTags(ctx, []string{path})[0], []string{l.root}); entry != nil {
				t.Error("two new files have the entry of one song")
			}
		})
	}

	// Outside a scan, a file is what it is.
	l := newRenamedLibrary(t)
	if entry, album := l.scanner().formerSong(context.Background(), l.id, "/m/01 Tonight.flac", &MusicTags{Title: "Tonight"}, nil); entry != nil || album != nil || l.searched > 0 {
		t.Errorf("got %v and %v", entry, album)
	}
}

// A name that was corrected in the tags is also that of an artist whose files are all new ones.
func TestCorrectedArtist_NewFiles(t *testing.T) {
	l := newRenamedLibrary(t)
	artist := l.add("artist", "Elton Jon", nil)
	album := l.add("album", "Blue Moves", artist)
	song, _ := l.song(album, "Old/01 Tonight.flac", "")
	path := filepath.Join(l.root, "New", "01 Tonight.flac")
	st := &scanState{successors: map[uuid.UUID][]media.AlbumTrack{album.ID: {{AlbumID: album.ID, TrackID: song.ID, AlbumSong: media.AlbumSong{Path: path, Title: "Tonight", Number: 1}}}}}
	for _, tc := range []struct {
		tags []string
		want bool
	}{
		{[]string{"ARTIST=Elton John"}, true},
		{[]string{"ARTIST=Kiki Dee", "ALBUMARTIST=Elton John"}, true},
		{[]string{"ARTIST=Elton Jon", "ALBUMARTIST=Elton John"}, false}, // the song still names the old one
		{[]string{"ARTIST=Kate Bush"}, false},
	} {
		writeTaggedFLAC(t, path, append(tc.tags, "ALBUM=Blue Moves", "TITLE=Tonight", "TRACKNUMBER=1")...)
		st.answers.Clear()
		if got := l.scanner().correctedArtist(withScanState(context.Background(), st), artist.ID, "Elton John"); (got != nil) != tc.want {
			t.Errorf("%q: renamed %v, want %v", tc.tags, got != nil, tc.want)
		}
	}
	if got := l.scanner().correctedArtist(context.Background(), artist.ID, "Elton John"); got != nil {
		t.Error("an artist without a file has another name")
	}
}

func TestGoneFromFolder(t *testing.T) {
	root := t.TempDir()
	for _, dir := range []string{"Artist/Emptied", "Drive", "Other"} {
		if err := os.MkdirAll(filepath.Join(root, filepath.FromSlash(dir)), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "Other", "01 There.flac"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	s := newTaggedLibrary(t).scanner()
	for name, want := range map[string]bool{
		"Other/01 There.flac":              false,
		"Other/02 Gone.flac":               true,
		"Artist/Emptied/01 Gone.flac":      true,  // its folder is empty now
		"Artist/Deleted/01 Gone.flac":      true,  // it is gone too, and the artist isn't
		"Artist/Emptied/CD1/01 Gone.flac":  false, // an empty folder can be where a drive was
		"Drive/Artist/Album/01 Away.flac":  false,
		"Deleted/Artist/Album/01 Gone.mp3": true,
	} {
		if got := s.goneFromFolder(context.Background(), filepath.Join(root, filepath.FromSlash(name)), []string{root}); got != want {
			t.Errorf("%s is gone: %v, want %v", name, got, want)
		}
	}
	link := filepath.Join(root, "Other", "03 Link.flac")
	if err := os.Symlink(filepath.Join(root, "Drive", "03 Link.flac"), link); err != nil {
		t.Logf("no links here: %v", err)
	} else if s.goneFromFolder(context.Background(), link, []string{root}) {
		t.Error("a link is gone whose file is only away")
	}
	away := filepath.Join(root, "Unplugged")
	if s.goneFromFolder(context.Background(), filepath.Join(away, "Album", "01 Away.flac"), []string{root + "/Other", away}) {
		t.Error("a file is gone whose library folder isn't there")
	}
	if !s.goneFromFolder(context.Background(), filepath.Join(away, "Album", "01 Away.flac"), []string{filepath.Join(root, "Other")}) {
		t.Error("a file isn't gone that lies outside the library's folders")
	}
}

// A scan files the songs on their old entries, with the title of the album and the numbers that
// they have now.
func TestScan_RenamedSongs(t *testing.T) {
	for _, dir := range []bool{false, true} {
		t.Run(fmt.Sprintf("only a folder: %v", dir), func(t *testing.T) {
			l := newRenamedLibrary(t)
			album := l.add("album", "Blue Moves [Remastered]", l.add("artist", "Elton Jon", nil))
			length := time.Minute.Milliseconds()
			want := map[string]uuid.UUID{}
			for i, name := range []string{"01 Tonight", "02 Chameleon", "03 Cage"} {
				song, path := l.song(album, "Old/"+name+".flac", "")
				l.fileByPath[path] = &media.File{ID: uuid.New(), MediaItemID: song.ID, FilePath: path, Status: "active"}
				l.songs[i].Length = func() time.Duration { return time.Minute }
				if name == "03 Cage" {
					name = "05 Cage"
				}
				now := filepath.Join(l.root, "New", name+".flac")
				l.tag(now, newOnes+name[3:])
				want[now] = song.ID
			}
			if err := os.Mkdir(filepath.Join(l.root, "Old"), 0o755); err != nil {
				t.Fatal(err)
			}
			s := l.scanner()
			s.probeFile = func(context.Context, string) (*ProbeResult, error) { return &ProbeResult{DurationMs: &length}, nil }
			var err error
			if dir {
				_, err = s.ScanDirectory(context.Background(), l.id, "music", filepath.Join(l.root, "New"), []string{l.root})
			} else {
				_, err = s.ScanLibrary(context.Background(), l.id, "music", []string{l.root})
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(l.fileCalls) != len(want) {
				t.Errorf("%d files were stored", len(l.fileCalls))
			}
			for _, file := range l.fileCalls {
				if file.MediaItemID != want[file.FilePath] {
					t.Errorf("%s isn't on its old entry", filepath.Base(file.FilePath))
				}
			}
			if got := l.items[album.ID].Title; got != "Blue Moves" {
				t.Errorf("the album is called %q", got)
			}
			if got := l.numbers[album.ID]; len(got) != 1 || got[0].Number != 5 {
				t.Errorf("the numbers that have changed are %+v, want one", got)
			}
		})
	}
}

// In a first scan, and in one that finds all files, no new one can be an old one.
func TestScan_LooksForFormerSongs(t *testing.T) {
	for _, tc := range []struct {
		name string
		old  string // the file of a song that the library has: "", "there" or "gone"
		dir  bool   // only a folder is scanned
		want bool
	}{
		{"the first scan", "", false, false},
		{"all files are there", "there", false, false},
		{"one is gone", "gone", false, true},
		{"a folder", "there", true, true}, // the others aren't looked at
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := newRenamedLibrary(t)
			writeTaggedFLAC(t, filepath.Join(l.root, "New", "01 Tonight.flac"), "ARTIST=Elton John", "ALBUM=Blue Moves", "TITLE=Tonight", "TRACKNUMBER=1")
			if tc.old != "" {
				path := filepath.Join(l.root, "Old", "01 Levon.flac")
				song := l.add("track", "Levon", l.add("album", "Madman", l.add("artist", "Elton John", nil)))
				l.fileByPath[path] = &media.File{ID: uuid.New(), MediaItemID: song.ID, FilePath: path, Status: "active"}
				if tc.old == "there" {
					l.tag(path, "Elton John|Madman|Levon")
				}
			}
			s := l.scanner()
			var err error
			if tc.dir {
				_, err = s.ScanDirectory(context.Background(), l.id, "music", filepath.Join(l.root, "New"), []string{l.root})
			} else {
				_, err = s.ScanLibrary(context.Background(), l.id, "music", []string{l.root})
			}
			if err != nil {
				t.Fatal(err)
			}
			if (l.searched > 0) != tc.want {
				t.Errorf("the library was asked %d times, want it to be: %v", l.searched, tc.want)
			}
		})
	}

	// Without the list of files it isn't known whether one is gone.
	if st := new(scanState); !st.lacks(nil) {
		t.Error("a scan that doesn't know the files lacks none")
	}
}

func TestTakesSongNumber(t *testing.T) {
	n := func(i int) *int { return &i }
	for _, tc := range []struct {
		name        string
		index, disc *int // in the library
		track, on   int  // in the tags
		other       string
		want        string // "number/disc", "" if it stays
	}{
		{name: "another number", index: n(1), track: 5, want: "5/1"},
		{name: "the same", index: n(1), track: 1},
		{name: "the same on the first disc", index: n(1), track: 1, on: 1},
		{name: "on another disc", index: n(1), track: 1, on: 2, want: "1/2"},
		{name: "another number, and the disc isn't in the tags", index: n(1), disc: n(2), track: 5, want: "5/2"},
		{name: "it had none", track: 5},
		{name: "it has none now", index: n(1)},
		{name: "its other file has it too", index: n(1), track: 5, other: "05", want: "5/1"},
		{name: "its other file has the old one", index: n(1), track: 5, other: "01"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := newRenamedLibrary(t)
			album := l.add("album", "Blue Moves", l.add("artist", "Elton John", nil))
			song, path := l.song(album, "Blue Moves/01 Tonight.flac", newBoth+"Tonight")
			song.Index, song.DiscNumber = tc.index, tc.disc
			if tc.other != "" {
				other := filepath.Join(l.root, "MP3", tc.other+" Tonight.flac")
				l.files[song.ID] = append(l.files[song.ID], media.File{FilePath: other, Status: "active"})
				l.tag(other, newBoth+"Tonight")
			}
			s, st := l.scanner(), &scanState{}
			tags := &MusicTags{Title: "Tonight", Track: tc.track, Disc: tc.on}
			s.takesSongNumber(withScanState(context.Background(), st), song, path, tags)
			if len(l.numbers) > 0 {
				t.Error("it has got a number while other files are read")
			}
			l.err = errors.New("connection lost") // only a warning
			s.renumberSongs(context.Background(), st)
			var got string
			for id, numbers := range l.numbers {
				if id != album.ID || len(numbers) != 1 || numbers[0].ID != song.ID {
					t.Errorf("%v on %v", numbers, id)
				}
				got = fmt.Sprintf("%d/%d", numbers[0].Number, media.TrackDisc(numbers[0].Disc))
			}
			if got != tc.want {
				t.Errorf("its number is %q now, want %q", got, tc.want)
			}
			s.takesSongNumber(context.Background(), song, path, tags) // outside a scan
		})
	}
}
