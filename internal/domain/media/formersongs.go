package media

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"
)

// A tagging program can correct the tags of an album and give the files other names in one
// go. To a scan they are new files then, by their names and by what is in them, and the ones
// that they were are gone. What says which ones these were are the songs: their numbers,
// their titles and how long they are.

// KnownAlbum is an album of the library, with the files of its songs. They can be gone, and
// the album hidden.
type KnownAlbum struct {
	ID, ArtistID  uuid.UUID
	Title, Artist string
	Songs         []AlbumTrack
}

// ListAlbumsWithSongs returns the albums of a library that these new songs can be from: those
// that have songs with the same titles, and the others of their artist.
func (s *Service) ListAlbumsWithSongs(ctx context.Context, libraryID uuid.UUID, artist, title string, songs []AlbumSong) ([]KnownAlbum, error) {
	var titles []string
	for i := range songs {
		if songs[i].HasTitle() {
			titles = append(titles, songs[i].Title)
		}
	}
	if len(titles) == 0 {
		return nil, nil
	}
	albums, err := s.rw.ListAlbumsWithSongs(ctx, libraryID, artist, title, titles)
	if err != nil {
		return nil, fmt.Errorf("list albums with the songs of %q: %w", title, err)
	}
	remembered, err := scanCacheFrom(ctx).rememberedItems(ctx, libraryID, s.rw.ListRememberedItems)
	if err != nil {
		return nil, fmt.Errorf("list hidden albums with the songs of %q: %w", title, err)
	}
	if albums, err = s.addHidden(ctx, albums, remembered, artist, titles); err != nil {
		return nil, fmt.Errorf("list hidden albums with the songs of %q: %w", title, err)
	}

	ids, index := make([]uuid.UUID, len(albums)), map[uuid.UUID]int{}
	for i, album := range albums {
		ids[i], index[album.ID] = album.ID, i
		albums[i].Songs = remembered.tracksOf(album.ID)
	}
	tracks, err := s.rw.ListAlbumSongs(ctx, ids)
	if err != nil {
		return nil, fmt.Errorf("list the songs of albums: %w", err)
	}
	for _, track := range tracks {
		album := &albums[index[track.AlbumID]]
		album.Songs = append(album.Songs, track)
	}
	return albums, nil
}

// addHidden adds the albums that ListAlbumsWithSongs is for and that have them among the songs
// whose files are missing.
func (s *Service) addHidden(ctx context.Context, albums []KnownAlbum, remembered rememberedItems, artist string, titles []string) ([]KnownAlbum, error) {
	wanted, known, artists := map[string]bool{}, map[uuid.UUID]bool{}, map[uuid.UUID]bool{}
	for _, title := range titles {
		wanted[rememberedTitle(title)] = true
	}
	for _, album := range albums {
		known[album.ID] = true
		if SameTitle(album.Artist, artist) {
			artists[album.ArtistID] = true
		}
	}
	for _, a := range remembered.at[rememberedPlace{itemType: "artist"}] {
		if SameTitle(a.Title, artist) {
			artists[a.ID] = true
		}
	}
	var more []uuid.UUID
	for place, tracks := range remembered.at {
		if place.itemType != "track" || known[place.parent] {
			continue
		}
		album := remembered.byID[place.parent]
		if album != nil && album.ParentID != nil && artists[*album.ParentID] ||
			slices.ContainsFunc(tracks, func(t *rememberedEntry) bool { return wanted[t.titles[0]] }) {
			more = append(more, place.parent)
		}
	}
	slices.SortFunc(more, func(a, b uuid.UUID) int { return bytes.Compare(a[:], b[:]) })

	// They can be hidden with their artist, or only some of their songs are.
	named := func(id uuid.UUID) (title string, parent *uuid.UUID, err error) {
		if hidden := remembered.byID[id]; hidden != nil {
			return hidden.Title, hidden.ParentID, nil
		}
		item, err := s.liveItem(ctx, id)
		if err != nil || item == nil {
			return "", nil, err
		}
		return item.Title, item.ParentID, nil
	}
	for _, id := range more {
		title, parent, err := named(id)
		if err != nil {
			return nil, err
		}
		if parent == nil {
			continue // it has been deleted since
		}
		by, _, err := named(*parent)
		if err != nil {
			return nil, err
		}
		albums = append(albums, KnownAlbum{ID: id, ArtistID: *parent, Title: title, Artist: by})
	}
	return albums, nil
}

// retaggedTolerance is how far two lengths of a song can be apart if only its tags have
// changed: nothing, but for a format that doesn't say how long it is.
const retaggedTolerance = time.Second

// ScannedSong is a song that a scan has found in a folder.
type ScannedSong struct {
	AlbumSong
	Known   bool // it has an entry already
	Renamed bool // and that had another file before, which is gone
}

// ScannedSongs looks up which songs have an entry already.
func (s *Service) ScannedSongs(ctx context.Context, songs []AlbumSong) ([]ScannedSong, error) {
	paths, out := make([]string, len(songs)), make([]ScannedSong, len(songs))
	for i := range songs {
		paths[i] = songs[i].Path
	}
	known, err := s.rw.ListKnownFiles(ctx, paths)
	if err != nil {
		return nil, fmt.Errorf("list known files: %w", err)
	}
	for i, song := range songs {
		renamed, there := known[song.Path]
		out[i] = ScannedSong{song, there, renamed}
	}
	return out, nil
}

// FormerSongs finds out which songs of the library new files were before, by their paths. songs
// are those of one album in one folder, and gone reports whether a file of the library isn't
// there any more. For a song that has come with the others, only the album is known. If it isn't
// sure, the result is empty: plays on another song are worse than lost ones.
//
// A song is the same if it is as long, and has the same title, or the same number if most of
// them have the same titles. Where a length isn't known, it takes both.
//
// Most of the songs have to be found, and an album has to have most of what it has lost among
// them. So a single isn't taken for the album that had the song, or the other way round. If
// neither the artist nor the title of the album is the same, it takes three songs. Several albums
// can have become one: its discs, or the songs of a compilation that had no artist.
func FormerSongs(artist, title string, songs []ScannedSong, albums []KnownAlbum, gone func(AlbumTrack) bool) map[string]AlbumTrack {
	var found []*formerAlbum
	for i := range albums {
		if album := matchFormer(artist, title, songs, &albums[i], gone); album != nil {
			found = append(found, album)
		}
	}
	slices.SortStableFunc(found, func(a, b *formerAlbum) int {
		return cmp.Or(cmp.Compare(len(b.songs), len(a.songs)), cmp.Compare(a.off, b.off), cmp.Compare(b.named, a.named))
	})
	was, left, discs, measured := map[string]AlbumTrack{}, songs, map[int]bool{}, true
	for i, album := range found {
		if i > 0 { // some of its songs can be another one's
			if album = matchFormer(artist, title, left, album.of, gone); album == nil {
				continue
			}
		}
		maps.Copy(was, album.songs)
		measured = measured && album.measured == len(album.songs)
		left = slices.DeleteFunc(slices.Clone(left), func(s ScannedSong) bool {
			_, isFound := was[s.Path]
			discs[s.place().disc] = discs[s.place().disc] || isFound
			return isFound
		})
	}
	others := 0
	for i := range left {
		// One that was renamed before can have been on the same album. And another disc can be new.
		if !left[i].Renamed && discs[left[i].place().disc] {
			others++
		}
	}
	if 3*others > len(was) || others > 0 && !measured {
		return nil
	}
	news := 0
	for i := range songs {
		if songs[i].Known {
			delete(was, songs[i].Path)
		} else if _, isFound := was[songs[i].Path]; isFound {
			news++
		} else if len(found) > 0 {
			was[songs[i].Path] = AlbumTrack{AlbumID: found[0].of.ID}
		}
	}
	if news == 0 {
		return nil
	}
	return was
}

// formerAlbum is an album that some of the new songs were on.
type formerAlbum struct {
	of       *KnownAlbum
	songs    map[string]AlbumTrack // by the paths of the new ones
	measured int                   // the ones that are as long
	off      time.Duration         // how far they are off, on average and roughly
	named    int                   // how many of its names the album still has: the title, the artist's
}

// lostSong is a song of the library that a new one can have been.
type lostSong struct {
	files []AlbumTrack
	gone  func() bool
	now   *AlbumSong
}

func (l *lostSong) song() *AlbumSong { return &l.files[0].AlbumSong }

// matchFormer returns the songs of an album that new ones were before, or nil if they are from
// another one.
func matchFormer(artist, title string, songs []ScannedSong, of *KnownAlbum, gone func(AlbumTrack) bool) *formerAlbum {
	album := &formerAlbum{of: of, songs: map[string]AlbumTrack{}}
	for _, same := range []bool{SameTitle(of.Title, title), SameTitle(of.Artist, artist)} {
		if same {
			album.named++
		}
	}
	var lost []*lostSong
	entries, numbered, titled := map[uuid.UUID]*lostSong{}, map[int][]*lostSong{}, map[titleKey][]*lostSong{}
	for _, track := range of.Songs {
		l := entries[track.TrackID]
		if l == nil {
			l = &lostSong{}
			l.gone = sync.OnceValue(func() bool {
				return !slices.ContainsFunc(l.files, func(file AlbumTrack) bool { return !gone(file) })
			})
			lost, entries[track.TrackID] = append(lost, l), l
			if track.Number > 0 {
				numbered[track.Number] = append(numbered[track.Number], l)
			}
			if track.HasTitle() {
				titled[titleKeyOf(track.Title)] = append(titled[titleKeyOf(track.Title)], l)
			}
		}
		l.files = append(l.files, track)
	}

	// First by the titles alone, as mostly that says already that it is another album.
	alike, hits := make([][]*lostSong, len(songs)), 0
	for i := range songs {
		s := &songs[i].AlbumSong
		if !s.HasTitle() {
			continue
		}
		for _, l := range numbered[s.Number] {
			if was := l.song(); was.HasTitle() && AlikeTitles(was.Title, s.Title) && s.isNumbered(was) {
				alike[i] = append(alike[i], l)
			}
		}
		if alike[i] = append(alike[i], titled[titleKeyOf(s.Title)]...); len(alike[i]) > 0 {
			hits++
		}
	}
	const several = 3
	if hits == 0 || album.named == 0 && hits < several {
		return nil
	}

	var off time.Duration
	take := func(s *AlbumSong, among []*lostSong, sure func(was *AlbumSong) bool) {
		for _, l := range among {
			if l.now != nil && !(l.now.place() == s.place() && l.now.isCopyOf(s)) || !l.gone() {
				continue
			}
			apart, known := s.apartFrom(l.files)
			if known && apart > retaggedTolerance || !known && !sure(l.song()) {
				continue
			}
			if known {
				album.measured++
				off += apart
			}
			l.now, album.songs[s.Path] = s, l.files[0]
			return
		}
	}
	for i := range songs {
		take(&songs[i].AlbumSong, alike[i], func(was *AlbumSong) bool {
			return songs[i].isNumbered(was) && SameTitle(was.Title, songs[i].Title)
		})
	}
	for i, titles := 0, len(album.songs); i < len(songs) && len(album.songs) < 2*titles; i++ {
		if s := &songs[i].AlbumSong; album.songs[s.Path].TrackID == uuid.Nil {
			there := slices.DeleteFunc(slices.Clone(numbered[s.Number]), func(l *lostSong) bool { return l.song().place() != s.place() })
			take(s, there, func(*AlbumSong) bool { return false })
		}
	}
	if len(album.songs) == 0 || album.named == 0 && album.measured < several {
		return nil
	}

	discs, found, missing := map[int]bool{}, 0, 0
	for _, l := range lost {
		if l.now != nil {
			discs[l.song().place().disc] = true
			found++
		}
	}
	for _, l := range lost {
		if l.now == nil && discs[l.song().place().disc] && l.gone() {
			missing++
		}
	}
	if missing > found {
		return nil
	}
	album.off = (off / time.Duration(len(album.songs))).Round(100 * time.Millisecond)
	return album
}

// isNumbered reports whether a song has the number of another one, as far as the discs are known.
func (s *AlbumSong) isNumbered(as *AlbumSong) bool {
	return s.Number == as.Number && (s.Disc == 0 || as.Disc == 0 || s.Disc == as.Disc)
}

// apartFrom returns how far the length of a song is from that of the closest of these files,
// if both are known.
func (s *AlbumSong) apartFrom(files []AlbumTrack) (least time.Duration, known bool) {
	for i := range files {
		there := files[i].length()
		if there == 0 {
			continue
		}
		here := s.length()
		if here == 0 {
			return 0, false
		}
		if apart := (here - there).Abs(); !known || apart < least {
			least, known = apart, true
		}
	}
	return least, known
}

// RecallSong has a song of the library ready for a new file that it is in now. If it is hidden,
// it is back, with its album and artist. false if it was deleted since the scan has listed it, or
// if something else has its place.
func (s *Service) RecallSong(ctx context.Context, song AlbumTrack) (bool, error) {
	item, err := s.liveItem(ctx, song.TrackID)
	if err == nil && item == nil {
		item, err = s.bringBack(ctx, song.TrackID, []string{song.Path})
	}
	if err != nil {
		return false, fmt.Errorf("recall song %s: %w", song.TrackID, err)
	}
	return item != nil, nil
}
