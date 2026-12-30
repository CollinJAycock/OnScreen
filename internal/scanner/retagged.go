package scanner

import (
	"context"
	"errors"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/domain/media"
	"github.com/onscreen/onscreen/internal/mediastore"
)

// Somebody corrects the title of an album or the name of an artist, in the tags or in
// OnScreen. A file is read on its own, and its tags then have a title that isn't in the
// library. This finds out whether it is an item that is there, with the plays, favourites
// and edits: what an album or artist is called is what all of its files say.

// correctedAlbum returns the album that a song is on if all of its files say that it is this
// one now (media.CreateItemParams.Corrected). If they say that it is another one, or some of
// them still have the old title, it is nil.
func (s *Scanner) correctedAlbum(ctx context.Context, libraryID uuid.UUID, album *media.Item, artist, title string) *media.Item {
	agreed := s.oncePerScan(ctx, "album\x00"+album.ID.String()+"\x00"+artist+"\x00"+title, func() bool {
		files, err := s.media.ListAlbumSongs(ctx, []uuid.UUID{album.ID})
		if err != nil {
			s.logger.WarnContext(ctx, "list the files of an album failed", "album_id", album.ID, "err", err)
			return false
		}
		files = append(files, scanStateFrom(ctx).successorsOf(album.ID)...)
		if !s.songsSay(ctx, files, func(path string, tags *MusicTags) bool { return s.isOnAlbum(ctx, libraryID, path, tags, artist, title) }) {
			return false
		}
		s.logger.InfoContext(ctx, "the tags of an album were corrected; it keeps its entry",
			"album_id", album.ID, "from", album.Title, "to", title, "artist", artist)
		return true
	})
	if !agreed {
		return nil
	}
	return album
}

// correctedArtist returns an artist if this is the name in all of their files now. If a song is
// still by the one with the old name, only its album has another artist: "Various Artists", say.
func (s *Scanner) correctedArtist(ctx context.Context, artistID uuid.UUID, name string) *media.Item {
	artist, err := s.media.GetItem(ctx, artistID)
	if err != nil || artist.Type != "artist" || slices.Contains(artist.LockedFields, media.FieldTitle) {
		return nil
	}
	agreed := s.oncePerScan(ctx, "artist\x00"+artistID.String()+"\x00"+name, func() bool {
		files, hasVideos, err := s.filesOfArtist(ctx, artistID)
		if err != nil {
			s.logger.WarnContext(ctx, "list the files of an artist failed", "artist_id", artistID, "err", err)
			return false
		}
		if hasVideos {
			return false // the name of a video says who it is by
		}
		return s.songsSay(ctx, files, func(_ string, tags *MusicTags) bool {
			tagged := albumArtistName(tags.AlbumArtist)
			return (isCalled(tagged, name) || isCalled(primaryArtistName(tagged), name) || isCalled(secondaryArtistName(tagged), name)) &&
				!isCalled(tags.Artist, artist.Title)
		})
	})
	if !agreed {
		return nil
	}
	return artist
}

// filesOfArtist lists the files of an artist's albums, and reports whether there are videos too. The
// first file of each album comes first: mostly it is only one album that says something else, and
// its first song does.
func (s *Scanner) filesOfArtist(ctx context.Context, artistID uuid.UUID) (files []media.AlbumTrack, hasVideos bool, err error) {
	children, err := s.media.ListChildren(ctx, artistID)
	if err != nil {
		return nil, false, err
	}
	var albums []uuid.UUID
	for _, child := range children {
		if child.Type == "album" {
			albums = append(albums, child.ID)
		} else {
			hasVideos = true
		}
	}
	if files, err = s.media.ListAlbumSongs(ctx, albums); err != nil {
		return nil, false, err
	}
	known := map[uuid.UUID]bool{}
	var firsts, rest []media.AlbumTrack
	for _, file := range append(files, scanStateFrom(ctx).successorsOf(albums...)...) {
		if known[file.AlbumID] {
			rest = append(rest, file)
		} else {
			known[file.AlbumID], firsts = true, append(firsts, file)
		}
	}
	return append(firsts, rest...), hasVideos, nil
}

// correctedSong returns the song that a file is on if it is still that one, and is only on
// another album now, or has another number there. If it has more files, they have to say so
// too.
func (s *Scanner) correctedSong(ctx context.Context, libraryID, songID uuid.UUID, path string, tags *MusicTags) *media.Item {
	song, err := s.media.GetItem(ctx, songID)
	if err != nil || song.Type != "track" || !s.isSong(ctx, song, path, tags) {
		return nil
	}
	artist := s.resolveArtistTitle(ctx, libraryID, albumArtistName(tags.AlbumArtist))
	album := albumTitleOrFallback(tags.Album, path, artist)
	if !s.othersSay(ctx, songID, path, func(path string, other *MusicTags) bool {
		return other.Track == tags.Track && other.Disc == tags.Disc && s.isOnAlbum(ctx, libraryID, path, other, artist, album)
	}) {
		return nil
	}
	return song
}

// takesSongTitle gives a song the title that its file at path has now, unless somebody has
// edited it. If it has more files, they have to have it too: they can be two editions, "Song"
// and "Song (Remastered)".
func (s *Scanner) takesSongTitle(ctx context.Context, song *media.Item, path, title string) {
	if title != "" && !goesBy(song, title) && s.othersSay(ctx, song.ID, path, func(_ string, other *MusicTags) bool { return media.SameTitle(other.Title, title) }) {
		s.takesTitle(ctx, song, title)
	}
}

// takesYearAndGenres gives a song the year and the genres that its file at path has now, unless
// somebody has edited them. If it has more files, they have to have them too, but for one that has
// none. The song's album can follow (media.CorrectSong).
func (s *Scanner) takesYearAndGenres(ctx context.Context, song *media.Item, path string, tags *MusicTags, roots []string) {
	year, genres := numberOrNil(tags.Year), tags.Genres
	if slices.Contains(song.LockedFields, media.FieldYear) || year != nil && song.Year != nil && *song.Year == *year {
		year = nil
	}
	if slices.Contains(song.LockedFields, media.FieldGenres) || slices.Equal(song.Genres, genres) {
		genres = nil
	}
	if year == nil && genres == nil || !s.othersSay(ctx, song.ID, path, func(_ string, other *MusicTags) bool {
		if year != nil && other.Year > 0 && other.Year != *year {
			year = nil
		}
		if len(other.Genres) > 0 && !slices.Equal(other.Genres, genres) {
			genres = nil
		}
		return year != nil || genres != nil
	}) {
		return
	}
	was, err := s.media.CorrectSong(ctx, song, year, genres)
	if err != nil {
		s.logger.WarnContext(ctx, "give a song the year and genres in its tags failed", "track_id", song.ID, "path", path, "err", err)
		return
	}
	if was != nil {
		s.redated(ctx, was, path, tags, roots)
	}
}

// numberOn is the number of a song on an album.
type numberOn struct {
	album uuid.UUID
	media.TrackNumber
}

// takesSongNumber notes the number that a song has in its file at path now, if it had another
// one. If it has more files, they have to have it too.
func (s *Scanner) takesSongNumber(ctx context.Context, song *media.Item, path string, tags *MusicTags) {
	st, disc := scanStateFrom(ctx), song.DiscNumber
	if tags.Disc > 0 {
		disc = &tags.Disc
	}
	if st == nil || song.ParentID == nil || song.Index == nil || tags.Track == 0 || *song.Index == tags.Track && media.TrackDisc(song.DiscNumber) == media.TrackDisc(disc) {
		return
	}
	if s.othersSay(ctx, song.ID, path, func(_ string, other *MusicTags) bool { return other.Track == tags.Track && other.Disc == tags.Disc }) {
		st.numbers.Store(song.ID, numberOn{*song.ParentID, media.TrackNumber{ID: song.ID, Number: tags.Track, Disc: disc}})
	}
}

// renumberSongs gives songs the numbers that they have in their files now. That is only done
// when all files are read: two songs can have changed theirs.
func (s *Scanner) renumberSongs(ctx context.Context, st *scanState) {
	albums := map[uuid.UUID][]media.TrackNumber{}
	st.numbers.Range(func(_, value any) bool {
		number := value.(numberOn)
		albums[number.album] = append(albums[number.album], number.TrackNumber)
		return true
	})
	for album, numbers := range albums {
		if err := s.media.RenumberTracks(ctx, album, numbers); err != nil {
			s.logger.WarnContext(ctx, "give songs the numbers in their tags failed", "album_id", album, "err", err)
		}
	}
}

// othersSay is allSay for the files that a song has besides the one at path.
func (s *Scanner) othersSay(ctx context.Context, songID uuid.UUID, path string, says func(path string, tags *MusicTags) bool) bool {
	files, err := s.media.GetFiles(ctx, songID)
	if err != nil {
		return false
	}
	var others []string
	for _, file := range files {
		if file.Status == "active" && file.FilePath != path {
			others = append(others, file.FilePath)
		}
	}
	return s.allSay(ctx, others, says)
}

// isSong reports whether the file at path is still the song that it was. If its title has
// changed a lot, the length has to be the same: there can be another song in its place.
func (s *Scanner) isSong(ctx context.Context, song *media.Item, path string, tags *MusicTags) bool {
	was := media.AlbumSong{Title: song.Title, Number: derefInt(song.Index)}
	if slices.Contains(song.LockedFields, media.FieldTitle) || !was.HasTitle() || media.AlikeTitles(song.Title, tags.Title) {
		return true
	}
	if song.DurationMS == nil || *song.DurationMS <= 0 {
		return false
	}
	length := s.songLength(ctx, path)
	return length > 0 && (length-time.Duration(*song.DurationMS)*time.Millisecond).Abs() <= time.Second
}

// isOnAlbum reports whether a file's tags say that it is on this album.
func (s *Scanner) isOnAlbum(ctx context.Context, libraryID uuid.UUID, path string, tags *MusicTags, artist, title string) bool {
	by := s.resolveArtistTitle(ctx, libraryID, albumArtistName(tags.AlbumArtist))
	return media.SameTitle(by, artist) && media.SameTitle(albumTitleOrFallback(tags.Album, path, by), title)
}

// allSay reports whether the tags of all these files say something. One that is gone says
// nothing. One that can't be read could say something else. In one without tags, the names of
// the folders do.
func (s *Scanner) allSay(ctx context.Context, paths []string, says func(path string, tags *MusicTags) bool) bool {
	for some := range slices.Chunk(paths, 8) {
		for i, tags := range s.readMusicTags(ctx, some) {
			if tags != nil && (tags.TagsRead || s.canBeRead(ctx, some[i])) {
				if !says(some[i], tags) {
					return false
				}
			} else if _, err := mediastore.StatFile(ctx, s.mediaStore(), some[i]); !errors.Is(err, mediastore.ErrNotFound) {
				return false
			}
		}
	}
	return ctx.Err() == nil
}

func (s *Scanner) canBeRead(ctx context.Context, path string) bool {
	f, err := s.mediaStore().Open(ctx, path)
	if err != nil {
		return false
	}
	defer f.Close()
	_, err = io.ReadFull(f, make([]byte, 1))
	return err == nil
}

// songsSay is allSay for the songs of an album or artist. Most of them have to be the songs that
// they were, too: somebody can have put other files in their place.
func (s *Scanner) songsSay(ctx context.Context, songs []media.AlbumTrack, says func(path string, tags *MusicTags) bool) bool {
	paths, was := make([]string, len(songs)), map[string]*media.AlbumTrack{}
	for i := range songs {
		paths[i], was[songs[i].Path] = songs[i].Path, &songs[i]
	}
	same, read := 0, 0
	return s.allSay(ctx, paths, func(path string, tags *MusicTags) bool {
		if read++; !was[path].HasTitle() || media.AlikeTitles(was[path].Title, tags.Title) {
			same++
		}
		return says(path, tags)
	}) && read > 0 && 2*same >= read
}

// oncePerScan answers a question once in a scan, as each file of an album asks it.
func (s *Scanner) oncePerScan(ctx context.Context, question string, answer func() bool) bool {
	st := scanStateFrom(ctx)
	if st == nil {
		return answer()
	}
	once, _ := st.answers.LoadOrStore(question, sync.OnceValue(answer))
	return once.(func() bool)()
}

// leftAlbum has a scan of one folder clean up what a song was on, if it isn't there any more:
// that can be empty now.
func (s *Scanner) leftAlbum(ctx context.Context, was, album *media.Item) {
	if was != nil && (was.ID != album.ID || *was.ParentID != *album.ParentID) {
		scanStateFrom(ctx).touch(was.ID, *was.ParentID)
	}
}

// isCalled reports whether an artist's name in the tags is this one.
func isCalled(tagged, name string) bool {
	if flipped := flipLastFirst(tagged); flipped != "" {
		tagged = flipped
	}
	return tagged != "" && media.SameTitle(tagged, name)
}

// artistNamed returns the artist with this name in the library or in the tags, or nil.
func (s *Scanner) artistNamed(ctx context.Context, libraryID uuid.UUID, name string) (*media.Item, error) {
	if found, err := s.media.FindTopLevelItem(ctx, libraryID, "artist", name); err != nil || found != nil {
		return found, err
	}
	return s.retitledFrom(ctx, libraryID, name), nil
}

// retitledFrom returns the artist who has this name in the tags, and got another one from an
// admin, or nil. A new file goes there, instead of to a second artist.
func (s *Scanner) retitledFrom(ctx context.Context, libraryID uuid.UUID, name string) *media.Item {
	for _, artist := range s.retitledArtists(ctx, libraryID) {
		if slices.ContainsFunc(artist.names(), func(tagged string) bool { return isCalled(tagged, name) }) {
			if found, err := s.media.GetItem(ctx, artist.id); err == nil && slices.Contains(found.LockedFields, media.FieldTitle) {
				return found
			}
		}
	}
	return nil
}

// retitledArtist is an artist that an admin has given another name, and the ones that they
// have in their files.
type retitledArtist struct {
	id    uuid.UUID
	names func() []string
}

// maxNamesOf is how many albums of an artist with another name are asked for the one in
// the tags.
const maxNamesOf = 5

// retitledArtists returns the artists that an admin has given another name. They are few, and
// read once per scan: the first one of a library asks for thousands of names.
func (s *Scanner) retitledArtists(ctx context.Context, libraryID uuid.UUID) []retitledArtist {
	read := func() (artists []retitledArtist) {
		found, err := s.media.ListRetitledArtists(ctx, libraryID)
		if err != nil {
			s.logger.WarnContext(ctx, "list the artists with another name failed", "library_id", libraryID, "err", err)
		}
		for _, artist := range found {
			artists = append(artists, retitledArtist{artist.ID, sync.OnceValue(func() (names []string) {
				for _, tags := range s.readMusicTags(ctx, artist.FilePaths[:min(len(artist.FilePaths), maxNamesOf)]) {
					if tags != nil {
						names = append(names, albumArtistName(tags.AlbumArtist))
					}
				}
				return names
			})})
		}
		return artists
	}
	if st := scanStateFrom(ctx); st != nil {
		st.retitledOnce.Do(func() { st.retitled = read() })
		return st.retitled
	}
	return read()
}

// dropPictures deletes the pictures that were loaded for an artist's old name: they would be
// found again under the new one. The ones that lie beside the music stay, and so does one that
// somebody has chosen: the artist gets it back.
func (s *Scanner) dropPictures(ctx context.Context, artist *media.Item, roots []string) {
	poster := artist.PosterPath
	if chosen := s.resolveArtworkPath(ctx, poster, roots); s.isChosen(ctx, chosen) && s.setPoster(ctx, artist, chosen, roots) {
		poster = nil
	}
	for _, picture := range []*string{poster, artist.FanartPath, artist.LogoPath, artist.BannerPath} {
		if picture == nil || !strings.HasPrefix(filepath.Base(filepath.FromSlash(*picture)), artist.ID.String()) {
			continue
		}
		for _, root := range roots {
			if path := filepath.Join(root, filepath.FromSlash(*picture)); s.posterExists(ctx, path) {
				s.deletePicture(ctx, path)
			}
		}
	}
}
