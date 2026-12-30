package scanner

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/domain/media"
)

// mbid is a MusicBrainz ID that one can tell from others.
func mbid(name string) uuid.UUID { return uuid.NewSHA1(uuid.Nil, []byte(name)) }

// valueTags are tags for a song of "Blue Moves": "A1" is a release of the group A, and "=" stands for
// a tag as it is.
func valueTags(title string, values ...string) []string {
	tags := []string{"ARTIST=Elton John", "ALBUM=Blue Moves", "TITLE=" + title}
	for _, value := range values {
		if strings.Contains(value, "=") {
			key, _, _ := strings.Cut(value, "=")
			tags = append(slices.DeleteFunc(tags, func(tag string) bool { return strings.HasPrefix(tag, key+"=") }), value)
			continue
		}
		tags = append(tags, "MUSICBRAINZ_TRACKID="+mbid(title).String(), "MUSICBRAINZ_ALBUMID="+mbid(value).String(), "MUSICBRAINZ_RELEASEGROUPID="+mbid(value[:1]).String(),
			"MUSICBRAINZ_ARTISTID="+mbid("elton").String(), "MUSICBRAINZ_ALBUMARTISTID="+mbid("elton").String())
	}
	return tags
}

func readTagged(t *testing.T, path string) *MusicTags {
	t.Helper()
	tags, err := ReadMusicTags(path)
	if err != nil {
		t.Fatal(err)
	}
	return tags
}

func TestTakesSongValues(t *testing.T) {
	elton, tonight := mbid("elton"), mbid("Tonight")
	all := media.TagValues{ID: tonight, ReleaseID: mbid("A1"), ReleaseGroupID: mbid("A"), ArtistID: elton, AlbumArtistID: elton}
	for _, tc := range []struct {
		name   string
		tags   []string
		other  []string // the tags of its second file, nil without one
		has    func(song *media.Item)
		as     func(l *taggedLibrary)
		want   media.TagValues
		unread bool // the song isn't read from the database
	}{
		{name: "it had none", tags: valueTags("Tonight", "A1"), want: all},
		{name: "it has none now", tags: valueTags("Tonight"), unread: true},
		{name: "it has them", tags: valueTags("Tonight", "A1"), has: func(song *media.Item) {
			song.MusicBrainzID, song.MusicBrainzReleaseID, song.MusicBrainzReleaseGroupID, song.MusicBrainzArtistID, song.MusicBrainzAlbumArtistID = &all.ID, &all.ReleaseID, &all.ReleaseGroupID, &elton, &elton
		}},
		{name: "it had the group", tags: valueTags("Tonight", "A1"), has: func(song *media.Item) { song.MusicBrainzReleaseGroupID = &all.ReleaseGroupID },
			want: media.TagValues{ID: tonight, ReleaseID: mbid("A1"), ArtistID: elton, AlbumArtistID: elton}},
		{name: "its other file has them", tags: valueTags("Tonight", "A1"), other: valueTags("Tonight", "A1"), want: all},
		{name: "its other file has none", tags: valueTags("Tonight", "A1"), other: valueTags("Tonight"), want: all},
		{name: "its other file is from another release", tags: valueTags("Tonight", "A1"), other: valueTags("Tonight", "A2"),
			want: media.TagValues{ID: tonight, ReleaseGroupID: mbid("A"), ArtistID: elton, AlbumArtistID: elton}},
		{name: "its other file is another recording", tags: valueTags("Tonight", "MUSICBRAINZ_TRACKID="+tonight.String()), other: valueTags("Tonight", "MUSICBRAINZ_TRACKID="+elton.String())},
		{name: "its other file can't be read", tags: valueTags("Tonight", "A1"), other: valueTags("Tonight", "A1"), as: func(l *taggedLibrary) { l.locked = "Copies" }},
		{name: "it was deleted", tags: valueTags("Tonight", "A1"), as: func(l *taggedLibrary) { clear(l.items) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := newTaggedLibrary(t)
			song, path := l.song(l.add("album", "Blue Moves", l.add("artist", "Elton John", nil)), "Blue Moves/01 Tonight.flac", "")
			writeTaggedFLAC(t, path, tc.tags...)
			if tc.other != nil {
				other := filepath.Join(l.root, "Copies", "01 Tonight.flac")
				l.files[song.ID] = append(l.files[song.ID], media.File{MediaItemID: song.ID, FilePath: other, Status: "active"})
				writeTaggedFLAC(t, other, tc.other...)
			}
			if tc.has != nil {
				tc.has(song)
			}
			if tc.as != nil {
				tc.as(l)
			}
			l.scanner().takesSongValues(context.Background(), song.ID, path, readTagged(t, path))
			if got, written := l.tagged[song.ID]; got != tc.want || written != (tc.want != media.TagValues{}) {
				t.Errorf("got %+v (written: %v), want %+v", got, written, tc.want)
			}
			if tc.unread != (l.getItemCalls == 0) {
				t.Errorf("the song was read %d times", l.getItemCalls)
			}
		})
	}
}

func TestTakesAlbumValues(t *testing.T) {
	elton, more := mbid("elton"), []string{"A1", "ORIGINALDATE=1976-10-22", "RELEASETYPE=album", "COMPILATION=1", "DISCTOTAL=2", "TRACKTOTAL=9"}
	ids := media.TagValues{ID: mbid("A1"), ReleaseID: mbid("A1"), ReleaseGroupID: mbid("A"), AlbumArtistID: elton}
	all := ids
	all.OriginalYear, all.ReleaseType, all.Compilation, all.DiscTotal, all.TrackTotal = 1976, "album", true, 2, 9
	poster := "Blue Moves/cover.jpg"
	for _, tc := range []struct {
		name    string
		first   []string
		second  []string // the tags of the other song
		as      func(l *taggedLibrary, st *scanState, album *media.Item, second string)
		want    media.TagValues
		forgot  bool // it is looked up again
		unasked bool // the files aren't read
		none    bool // nor is the album
	}{
		{name: "all files have them", first: valueTags("Tonight", more...), second: valueTags("Cage", more...), want: all, forgot: true},
		{name: "only one has them", first: valueTags("Tonight", more...), second: valueTags("Cage"), want: all, forgot: true},
		{name: "none has any", first: valueTags("Tonight"), second: valueTags("Cage"), unasked: true, none: true},
		{name: "one is from another release", first: valueTags("Tonight", "A1"), second: valueTags("Cage", "A2"), want: media.TagValues{ReleaseGroupID: mbid("A"), AlbumArtistID: elton}, forgot: true},
		{name: "one has another number of songs", first: valueTags("Tonight", "TRACKTOTAL=9"), second: valueTags("Cage", "TRACKTOTAL=8")},
		{name: "one is on another album by its tags", first: valueTags("Tonight", "A1"), second: valueTags("Cage", "B1", "ALBUM=Madman"), want: ids, forgot: true},
		{name: "one is on the wrong album", first: valueTags("Tonight", "A1"), second: valueTags("Cage", "B1"), want: ids, forgot: true,
			as: func(_ *taggedLibrary, st *scanState, _ *media.Item, second string) { st.misfiled[second] = uuid.Nil }},
		{name: "one can't be read", first: valueTags("Tonight", "A1"), second: valueTags("Cage", "A1"),
			as: func(l *taggedLibrary, _ *scanState, _ *media.Item, _ string) { l.locked = "Cage" }},
		{name: "it has a cover", first: valueTags("Tonight", "A1"), second: valueTags("Cage", "A1"), want: ids,
			as: func(_ *taggedLibrary, _ *scanState, album *media.Item, _ string) { album.PosterPath = &poster }},
		{name: "it only gets a year", first: valueTags("Tonight", "ORIGINALDATE=1976"), second: valueTags("Cage"), want: media.TagValues{OriginalYear: 1976}},
		{name: "it has them", first: valueTags("Tonight", "A1"), second: valueTags("Cage", "A1"), unasked: true,
			as: func(_ *taggedLibrary, _ *scanState, album *media.Item, _ string) {
				album.MusicBrainzID, album.MusicBrainzReleaseID, album.MusicBrainzReleaseGroupID, album.MusicBrainzAlbumArtistID = &ids.ID, &ids.ReleaseID, &ids.ReleaseGroupID, &elton
			}},
		{name: "an admin has renamed it", first: valueTags("Tonight", "A1"), second: valueTags("Cage", "A1"), want: ids, forgot: true,
			as: func(_ *taggedLibrary, _ *scanState, album *media.Item, _ string) { album.Title = "The blue one" }},
		{name: "the database is away", first: valueTags("Tonight", "A1"), second: valueTags("Cage", "A1"),
			as: func(l *taggedLibrary, _ *scanState, _ *media.Item, _ string) {
				l.mixedErr = errors.New("connection lost")
			}},
		{name: "it can't be written", first: valueTags("Tonight", "A1"), second: valueTags("Cage", "A1"),
			as: func(l *taggedLibrary, _ *scanState, _ *media.Item, _ string) {
				l.tagErr = errors.New("connection lost")
			}},
		{name: "it was deleted", first: valueTags("Tonight", "A1"), second: valueTags("Cage", "A1"), unasked: true,
			as: func(l *taggedLibrary, _ *scanState, album *media.Item, _ string) { delete(l.items, album.ID) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l, st := newTaggedLibrary(t), &scanState{misfiled: map[string]uuid.UUID{}}
			album := l.add("album", "Blue Moves", l.add("artist", "Elton John", nil))
			_, first := l.song(album, "Blue Moves/01 Tonight.flac", "")
			_, second := l.song(album, "Blue Moves/02 Cage.flac", "")
			writeTaggedFLAC(t, first, tc.first...)
			writeTaggedFLAC(t, second, tc.second...)
			if tc.as != nil {
				tc.as(l, st, album, second)
			}
			ctx, s := withScanState(context.Background(), st), l.scanner()
			for range 3 { // as for each song with the same values
				s.takesAlbumValues(ctx, l.id, album.ID, first, readTagged(t, first))
			}
			if got, written := l.tagged[album.ID]; got != tc.want || written != (tc.want != media.TagValues{}) {
				t.Errorf("got %+v (written: %v), want %+v", got, written, tc.want)
			}
			if tc.none != (l.getItemCalls == 0) {
				t.Errorf("the album was read %d times", l.getItemCalls)
			}
			if forgot := slices.Contains(l.forgot, album.ID); forgot != tc.forgot {
				t.Errorf("it is looked up again: %v, want %v", forgot, tc.forgot)
			}
			if want := map[bool]int{false: 1}[tc.unasked]; l.listed != want {
				t.Errorf("the files were listed %d times, want %d", l.listed, want)
			}
		})
	}
}

// Each file can say something else about its album, and so can the files of two albums say the same.
func TestTakesAlbumValues_Several(t *testing.T) {
	l := newTaggedLibrary(t)
	artist := l.add("artist", "Elton John", nil)
	ctx, s := withScanState(context.Background(), &scanState{}), l.scanner()
	for _, title := range []string{"Blue Moves", "Madman"} {
		album := l.add("album", title, artist)
		_, first := l.song(album, title+"/01 Tonight.flac", "")
		_, second := l.song(album, title+"/02 Cage.flac", "")
		writeTaggedFLAC(t, first, valueTags("Tonight", "ALBUM="+title, "ORIGINALDATE=1976")...)
		writeTaggedFLAC(t, second, valueTags("Cage", "ALBUM="+title, "DISCTOTAL=2")...)
		for path, want := range map[string]media.TagValues{first: {OriginalYear: 1976}, second: {DiscTotal: 2}} {
			s.takesAlbumValues(ctx, l.id, album.ID, path, readTagged(t, path))
			if got := l.tagged[album.ID]; got != want {
				t.Errorf("%s: got %+v, want %+v", title, got, want)
			}
		}
	}
}

// A duet has the ID of one of the two, and nobody can tell which.
func TestMusicTags_ArtistID(t *testing.T) {
	theirs, guests := uuid.New(), uuid.New()
	for _, tc := range []struct {
		name          string
		artist        string
		renamed       bool
		by, songBy    string
		byID, songsID uuid.UUID
		want          uuid.UUID
	}{
		{"their own album", "Elton John", false, "Elton John", "Elton John", theirs, theirs, theirs},
		{"the last name comes first", "Elton John", false, "John, Elton", "John, Elton", theirs, uuid.Nil, theirs},
		{"a song with a guest", "Elton John", false, "Elton John", "Elton John feat. Kiki Dee", theirs, guests, theirs},
		{"a duet", "Elton John", false, "Elton John & Dua Lipa", "Elton John & Dua Lipa", guests, guests, uuid.Nil},
		{"an album with a guest", "Elton John", false, "Elton John feat. Kiki Dee", "Elton John", guests, theirs, uuid.Nil},
		{"a duo", "Simon & Garfunkel", false, "Simon & Garfunkel", "Simon & Garfunkel", theirs, theirs, theirs},
		{"no ID", "Elton John", false, "Elton John", "Elton John", uuid.Nil, uuid.Nil, uuid.Nil},
		{"only that of the song", "Elton John", false, "Elton John", "Elton John", uuid.Nil, theirs, theirs},
		{"only that of the song, with a guest", "Elton John", false, "Elton John", "Elton John feat. Kiki Dee", uuid.Nil, guests, uuid.Nil},
		{"only that of the song, by somebody else", "Various Artists", false, "Various Artists", "Elton John", uuid.Nil, guests, uuid.Nil},
		{"an admin has renamed them", "Rocket Man", true, "Elton John", "Elton John", theirs, theirs, theirs},
		{"an admin has renamed them, and it is a duet", "Rocket Man", true, "Elton John & Dua Lipa", "Elton John & Dua Lipa", guests, guests, uuid.Nil},
		{"somebody else", "Kate Bush", false, "Elton John", "Elton John", theirs, theirs, uuid.Nil},
	} {
		artist := &media.Item{Type: "artist", Title: tc.artist}
		if tc.renamed {
			artist.LockedFields = []string{media.FieldTitle}
		}
		tags := &MusicTags{AlbumArtist: tc.by, Artist: tc.songBy, MBAlbumArtistID: tc.byID, MBArtistID: tc.songsID}
		if got := tags.artistID(artist); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestTakesArtistID(t *testing.T) {
	elton, other := mbid("elton"), "MUSICBRAINZ_ALBUMARTISTID="+mbid("another elton").String()
	for _, tc := range []struct {
		name    string
		second  []string // the tags of a song on their second album
		as      func(l *taggedLibrary, artist *media.Item)
		want    uuid.UUID
		unasked bool // the files aren't read
	}{
		{name: "both albums say so", second: valueTags("Levon", "ALBUM=Madman", "B1"), want: elton},
		{name: "one album has none", second: valueTags("Levon", "ALBUM=Madman"), want: elton},
		{name: "one album is by another one with the name", second: valueTags("Levon", "ALBUM=Madman", other)},
		{name: "one album is a duet", second: valueTags("Levon", "ALBUM=Madman", "ARTIST=Elton John & Dua Lipa", other), want: elton},
		{name: "it has another one", second: valueTags("Levon", "ALBUM=Madman", "B1"), want: elton,
			as: func(_ *taggedLibrary, artist *media.Item) { was := uuid.New(); artist.MusicBrainzID = &was }},
		{name: "it has it", second: valueTags("Levon", "ALBUM=Madman", other), unasked: true,
			as: func(_ *taggedLibrary, artist *media.Item) { artist.MusicBrainzID = &elton }},
		{name: "the files can't be listed", second: valueTags("Levon", "ALBUM=Madman", "B1"),
			as: func(l *taggedLibrary, _ *media.Item) { l.mixedErr = errors.New("connection lost") }},
		{name: "it was deleted", second: valueTags("Levon", "ALBUM=Madman", "B1"), unasked: true,
			as: func(l *taggedLibrary, artist *media.Item) { delete(l.items, artist.ID) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := newTaggedLibrary(t)
			artist := l.add("artist", "Elton John", nil)
			_, first := l.song(l.add("album", "Blue Moves", artist), "Blue Moves/01 Tonight.flac", "")
			_, second := l.song(l.add("album", "Madman", artist), "Madman/01 Levon.flac", "")
			writeTaggedFLAC(t, first, valueTags("Tonight", "A1")...)
			writeTaggedFLAC(t, second, tc.second...)
			if tc.as != nil {
				tc.as(l, artist)
			}
			ctx, s := withScanState(context.Background(), &scanState{}), l.scanner()
			for range 3 {
				s.takesArtistID(ctx, artist, readTagged(t, first))
			}
			if got := l.tagged[artist.ID].ID; got != tc.want {
				t.Errorf("got %v, want %v", got, tc.want)
			}
			if want := map[bool]int{false: 1}[tc.unasked]; l.listed != want {
				t.Errorf("the files were listed %d times, want %d", l.listed, want)
			}
		})
	}
}

// A new file doesn't change what the album and the artist have: it can be from another release.
func TestProcessMusicHierarchy_TagValues(t *testing.T) {
	for _, known := range []bool{true, false} {
		l := newTaggedLibrary(t)
		artist := l.add("artist", "Elton John", nil)
		album := l.add("album", "Blue Moves", artist)
		song, path := l.song(album, "Blue Moves/01 Tonight.flac", "")
		writeTaggedFLAC(t, path, append(valueTags("Tonight", "A1"), "TRACKNUMBER=1")...)
		entry := &song.ID
		if !known {
			entry = nil
		}
		if got, _, err := l.scanner().processMusicHierarchy(context.Background(), l.id, path, []string{l.root}, entry); err != nil || got.ID != song.ID {
			t.Fatalf("got %+v, %v", got, err)
		}
		if got := []bool{l.tagged[song.ID].ID == mbid("Tonight"), l.tagged[album.ID].ID == mbid("A1"), l.tagged[artist.ID].ID == mbid("elton")}; !slices.Equal(got, []bool{known, known, known}) {
			t.Errorf("a known file %v: the song, album and artist have IDs: %v", known, got)
		}
	}
}
