package scanner

import (
	"context"
	"fmt"
	"hash/fnv"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"golang.org/x/sync/errgroup"

	"github.com/onscreen/onscreen/internal/artwork"
	"github.com/onscreen/onscreen/internal/domain/media"
	"github.com/onscreen/onscreen/internal/mediastore"
	"github.com/onscreen/onscreen/internal/metadata"
)

// An artist can have several albums of one title. What says which one a song is from are
// the songs beside it (media.AlbumFile), and this reads them.

// maxFolderSongs is how many songs a folder can have to be read for that. One with more
// is a folder for everything.
const maxFolderSongs = 200

// folderSong is a song in a folder, and the album that its tags say it is from.
type folderSong struct {
	artist, album string
	media.AlbumSong
}

func (s *Scanner) folderSong(ctx context.Context, path string, tags *MusicTags) folderSong {
	artist := albumArtistName(tags.AlbumArtist)
	return folderSong{artist: artist, album: albumTitleOrFallback(tags.Album, path, artist), AlbumSong: media.AlbumSong{
		Path: path, Title: tags.Title, Disc: tags.Disc, Number: tags.Track, Year: tags.Year, ReleaseGroup: tags.MBReleaseGroupID,
		Length: sync.OnceValue(func() time.Duration { return s.songLength(ctx, path) }),
	}}
}

// songLength asks ffprobe how long a song is; 0 if it can't say.
func (s *Scanner) songLength(ctx context.Context, path string) time.Duration {
	source, err := mediastore.SourceURL(ctx, s.mediaStore(), path, probeURLTTL)
	if err != nil {
		return 0 // a source that couldn't be checked isn't for ffprobe
	}
	if source == "" {
		source = path
	}
	probe, err := s.ffprobe(ctx, source)
	if err != nil || probe.DurationMs == nil {
		return 0
	}
	return time.Duration(*probe.DurationMs) * time.Millisecond
}

// albumFile is the file at path, for looking up its album.
func (s *Scanner) albumFile(ctx context.Context, path string, tags *MusicTags) *media.AlbumFile {
	song := s.folderSong(ctx, path, tags)
	file := &media.AlbumFile{AlbumSong: song.AlbumSong, Key: media.AlbumFolder(path) + "\x00" + song.ReleaseGroup.String()}
	file.Beside = sync.OnceValue(func() []media.AlbumSong {
		songs := []media.AlbumSong{song.AlbumSong}
		for _, other := range s.folderSongs(ctx, path) {
			if other.Path != path && media.SameTitle(other.album, song.album) && media.SameTitle(other.artist, song.artist) {
				songs = append(songs, other.AlbumSong)
			}
		}
		slices.SortFunc(songs, func(a, b media.AlbumSong) int { return strings.Compare(a.Path, b.Path) }) // the same for each of them
		for _, album := range media.AlbumsIn(songs) {
			if slices.ContainsFunc(album, func(s media.AlbumSong) bool { return s.Path == path }) {
				return album
			}
		}
		return songs
	})
	file.TitleIn = func(path string) string {
		if tags := s.readMusicTags(ctx, []string{path})[0]; tags != nil {
			return s.folderSong(ctx, path, tags).album
		}
		return ""
	}
	if s.numberedOnce(ctx, path) {
		return file
	}
	// There can be two albums of the title in the folder. The first song of each stands
	// for it, or the year in a folder that has too many.
	if songs := file.Beside(); len(songs) > 1 {
		file.Key += "\x00" + songs[0].Path
	} else {
		file.Key += "\x00" + strconv.Itoa(song.Year)
	}
	return file
}

// folderSongs reads the songs that lie in the folder of the one at path, once per scan.
// nil if there are too many.
func (s *Scanner) folderSongs(ctx context.Context, path string) []folderSong {
	read := func() []folderSong {
		var paths []string
		for _, name := range folderFileNames(ctx, s.mediaStore(), path) {
			if isMusicFile(name) {
				paths = append(paths, filepath.Join(filepath.Dir(path), name))
			}
		}
		if len(paths) > maxFolderSongs {
			return nil
		}
		var songs []folderSong
		for i, tags := range s.readMusicTags(ctx, paths) {
			if tags != nil {
				songs = append(songs, s.folderSong(ctx, paths[i], tags))
			}
		}
		return songs
	}
	st := scanStateFrom(ctx)
	if st == nil {
		return read()
	}
	once, _ := st.folderSongs.LoadOrStore(filepath.Dir(path), sync.OnceValue(read))
	return once.(func() []folderSong)()
}

// numberedOnce reports whether each number is one song by the names of the files in a
// folder. Then it can't have two albums of one title, and needn't be read for that.
func (s *Scanner) numberedOnce(ctx context.Context, path string) bool {
	st := scanStateFrom(ctx)
	if st != nil {
		if known, ok := st.numberedOnce.Load(filepath.Dir(path)); ok {
			return known.(bool)
		}
	}
	once := songsNumberedOnce(folderFileNames(ctx, s.mediaStore(), path))
	if st != nil {
		st.numberedOnce.Store(filepath.Dir(path), once)
	}
	return once
}

func songsNumberedOnce(names []string) bool {
	titles := map[[2]int]string{}
	for _, name := range names {
		if !isMusicFile(name) {
			continue
		}
		song := parseMusicPath(name)
		if song.Track == 0 {
			return false
		}
		place := [2]int{song.Disc, song.Track}
		if title, taken := titles[place]; taken && !media.SameTitle(title, song.Title) {
			return false
		}
		titles[place] = song.Title
	}
	return true
}

// albumResult returns the one of a provider's results that is for this album, or nil. An
// artist can have several albums of one title, and mostly a provider only knows one of them.
// So if there is another one in the library, the release group or the year has to be right.
func (e *Enricher) albumResult(ctx context.Context, album *media.Item, results []metadata.AlbumResult) *metadata.AlbumResult {
	var dated, others []int // by their year; and all that don't say that they are another album
	for i, r := range results {
		group := album.MusicBrainzReleaseGroupID
		if group != nil && r.ReleaseGroupID == *group {
			return &results[i]
		}
		if group == nil || r.ReleaseGroupID == uuid.Nil {
			others = append(others, i)
		}
		if r.Year > 0 && (album.OriginalYear != nil && *album.OriginalYear == r.Year || album.Year != nil && *album.Year == r.Year) {
			dated = append(dated, i)
		}
	}
	if len(results) == 0 {
		return nil
	}
	if e.hasNamesake(ctx, album) {
		dated = slices.DeleteFunc(dated, func(i int) bool { return !slices.Contains(others, i) })
		if len(dated) != 1 {
			return nil
		}
	}
	if fits := append(dated, others...); len(fits) > 0 {
		return &results[fits[0]]
	}
	return nil
}

// hasNamesake reports whether the artist has another album with this one's title.
func (e *Enricher) hasNamesake(ctx context.Context, album *media.Item) bool {
	if album.ParentID == nil {
		return false
	}
	albums, err := e.updater.ListChildren(ctx, *album.ParentID)
	if err != nil {
		e.logger.WarnContext(ctx, "list the albums of an artist failed", "artist_id", *album.ParentID, "err", err)
	}
	return slices.ContainsFunc(albums, func(other media.Item) bool { return areNamesakes(&other, album) })
}

// areNamesakes reports whether two albums of an artist have one title.
func areNamesakes(a, b *media.Item) bool {
	return a.ID != b.ID && a.Type == "album" && b.Type == "album" && media.SameTitle(a.Title, b.Title)
}

// giveOwnMetadata gives albums their own year and cover back that have those of another one
// with their title: up to v3.2.1, each took what the provider had for the title. What it
// said about the other album goes too.
func (s *Scanner) giveOwnMetadata(ctx context.Context, libraryID uuid.UUID, roots []string) {
	albums, err := s.media.ListAlbumsDatedLikeAnother(ctx, libraryID)
	if err != nil {
		s.logger.WarnContext(ctx, "look for albums with the metadata of another one failed", "library_id", libraryID, "err", err)
		return
	}
	for _, pair := range albums {
		album, err := s.media.GetItem(ctx, pair.ID)
		if err != nil {
			continue
		}
		songs, err := s.media.ListAlbumSongs(ctx, []uuid.UUID{pair.ID})
		if err != nil || len(songs) == 0 {
			continue
		}
		if tags := s.readMusicTags(ctx, []string{songs[0].Path})[0]; tags != nil && tags.Year > 0 {
			s.giveOwn(ctx, album, pair.OtherID, songs[0].Path, tags, roots)
		}
	}
}

// giveOwn is giveOwnMetadata for one album. path and tags are those of one of its songs.
func (s *Scanner) giveOwn(ctx context.Context, album *media.Item, otherID uuid.UUID, path string, tags *MusicTags, roots []string) {
	if _, err := s.media.UpdateItemMetadata(ctx, media.UpdateItemMetadataParams{
		ID: album.ID, Title: album.Title, SortTitle: album.SortTitle, Year: &tags.Year, Genres: tags.Genres,
	}); err != nil {
		s.logger.WarnContext(ctx, "give an album its own metadata failed", "album_id", album.ID, "err", err)
		return
	}
	s.logger.InfoContext(ctx, "an album had the metadata of another one with its title; it has its own now",
		"library_id", album.LibraryID, "album_id", album.ID, "title", album.Title, "year", tags.Year)
	s.giveOwnCover(ctx, album, otherID, path, tags, roots)
	s.lookUpAgain(ctx, album)
}

// redated is for an album whose year was corrected in the tags. was is how it was before. If the
// artist has several with its title, the year says which one it is (albumResult). So it can have
// what was found for the one with the old year, and gets its own. Or nothing was found.
func (s *Scanner) redated(ctx context.Context, was *media.Item, path string, tags *MusicTags, roots []string) {
	albums, err := s.media.ListChildren(ctx, *was.ParentID)
	var others []uuid.UUID
	for i := range albums {
		if areNamesakes(&albums[i], was) {
			others = append(others, albums[i].ID)
		}
	}
	var songs []media.AlbumTrack
	if err == nil && len(others) > 0 {
		songs, err = s.media.ListAlbumSongs(ctx, others)
	}
	if err != nil {
		s.logger.WarnContext(ctx, "look for albums with the title of one failed", "album_id", was.ID, "err", err)
		return
	}
	if i := slices.IndexFunc(songs, func(song media.AlbumTrack) bool { return was.Year != nil && song.Year == *was.Year }); i >= 0 {
		s.giveOwn(ctx, was, songs[i].AlbumID, path, tags, roots)
	} else if len(others) > 0 && was.Summary == nil {
		s.lookUpAgain(ctx, was)
	}
}

// giveOwnCover replaces an album's cover with the one that its song at path has, or lies
// beside. If there is none, the cover only goes if the other album has the same. One that
// somebody has chosen stays.
func (s *Scanner) giveOwnCover(ctx context.Context, album *media.Item, otherID uuid.UUID, path string, tags *MusicTags, roots []string) {
	old, picture := s.readPoster(ctx, album, roots)
	if old == "" || artwork.IsChosen(picture) {
		return
	}
	art, _ := s.readEmbeddedArt(ctx, path)
	_, inFolder := s.findArt(ctx, filepath.Dir(path), albumArtFilenames, roots)
	if len(art) == 0 && !inFolder {
		other, err := s.media.GetItem(ctx, otherID)
		if err != nil {
			return
		}
		if _, theirs := s.readPoster(ctx, other, roots); !samePicture(picture, theirs) {
			return // somebody may have chosen it
		}
	}
	if err := s.media.ClearItemArtPaths(ctx, album.ID, true, false); err != nil {
		s.logger.WarnContext(ctx, "clear the path of a cover failed", "album_id", album.ID, "err", err)
		return
	}
	album.PosterPath = nil
	s.deletePicture(ctx, old)
	s.extractAlbumArt(ctx, album, path, roots, tags.AlbumArt)
}

// readMusicTags reads the tags of several files. Where that fails, they are nil.
func (s *Scanner) readMusicTags(ctx context.Context, paths []string) []*MusicTags {
	tags := make([]*MusicTags, len(paths))
	var g errgroup.Group
	g.SetLimit(4)
	for i, path := range paths {
		g.Go(func() error {
			defer func() {
				if r := recover(); r != nil { // a broken file, as in the file pass
					s.logger.ErrorContext(ctx, "read tags panic", "path", path, "panic", r)
				}
			}()
			if _, err := mediastore.StatFile(ctx, s.mediaStore(), path); err != nil {
				return nil // gone, or no regular file
			}
			if read, err := ReadMusicTagsStore(ctx, s.mediaStore(), path); err == nil {
				tags[i] = read
			}
			return nil
		})
	}
	_ = g.Wait()
	return tags
}

// albumOf finds or creates the album that a file is from, and its artist.
//
// own is the album that the file is on already. The file stays with that and its artist,
// unless the tags have other titles now, and nobody has given them the ones they have. If
// all files of the album have those, it is still the same one, and gets them
// (correctedAlbum). If the file is on the wrong one, only the artist is right
// (takeAlbumsApart).
func (s *Scanner) albumOf(ctx context.Context, libraryID uuid.UUID, path string, tags *MusicTags, own *media.Item, roots []string) (artist, album *media.Item, err error) {
	// 1. Find or create the artist (top-level, parent_id=null). Use the
	//    album artist so compilations group under one parent rather than
	//    fanning out to one artist per track.
	// A featured clause in the album artist tag ("Jay-Z feat. Rihanna",
	// common when ALBUMARTIST is missing and defaults to ARTIST) is a
	// credit on the track, not part of the artist the album hangs under.
	artistTitle := s.resolveArtistTitle(ctx, libraryID, albumArtistName(tags.AlbumArtist))
	artist = s.artistWith(ctx, libraryID, own, artistTitle)
	if scanStateFrom(ctx).hasMisfiled(path) {
		own = nil
	}
	artistParams := media.CreateItemParams{
		LibraryID: libraryID,
		Type:      "artist",
		Title:     artistTitle,
		SortTitle: sortTitle(artistTitle),
	}
	if tags.MBAlbumArtistID != uuid.Nil {
		artistParams.MusicBrainzID = &tags.MBAlbumArtistID
		artistParams.MusicBrainzArtistID = &tags.MBAlbumArtistID
	} else if tags.MBArtistID != uuid.Nil {
		artistParams.MusicBrainzID = &tags.MBArtistID
		artistParams.MusicBrainzArtistID = &tags.MBArtistID
	}
	var was *media.Item // the artist, if they have been given the name in the tags
	if artist == nil {
		if own != nil {
			artistParams.FormerItem = own.ParentID
		}
		artistParams.Corrected = func() *media.Item {
			if found := s.retitledFrom(ctx, libraryID, artistTitle); found != nil {
				return found
			}
			if own != nil {
				was = s.correctedArtist(ctx, *own.ParentID, artistTitle)
			}
			return was
		}
		if artist, err = s.media.FindOrCreateHierarchyItem(ctx, artistParams); err != nil {
			return nil, nil, err
		}
		if was != nil && was.ID != artist.ID {
			was = nil
		}
		if was != nil {
			s.dropPictures(ctx, was, roots)
			s.lookUpAgain(ctx, artist)
		}
	}

	// 2. Find or create the album (parent_id=artist.id).
	// When tags.Album is empty (untagged file) the album row would land
	// with title="" — multiple such files under one artist all collide
	// into the same nameless album, and the UI shows a row with no
	// title. Fall back to deriving a title from the file path: the
	// parent folder's basename is almost always the album folder name
	// for any sanely-organized library, and even on flat layouts where
	// the parent folder equals the artist's name, grouping still works
	// because every same-artist file lands in one bucket.
	albumTitle := albumTitleOrFallback(tags.Album, path, artistTitle)
	if own != nil && *own.ParentID == artist.ID && media.SameTitle(own.Title, albumTitle) {
		if was != nil {
			s.lookUpAgain(ctx, own)
		}
		return artist, own, nil
	}
	albumParams := media.CreateItemParams{
		LibraryID:    libraryID,
		Type:         "album",
		Title:        albumTitle,
		SortTitle:    sortTitle(albumTitle),
		Year:         numberOrNil(tags.Year),
		OriginalYear: numberOrNil(tags.OriginalYear),
		ParentID:     &artist.ID,
		Genres:       tags.Genres,
		Compilation:  tags.Compilation,
		ReleaseType:  tags.ReleaseType,
		DiscTotal:    numberOrNil(tags.DiscTotal),
		TrackTotal:   numberOrNil(tags.TrackTotal),
		Album:        s.albumFile(ctx, path, tags),
	}
	if tags.MBReleaseID != uuid.Nil {
		albumParams.MusicBrainzID = &tags.MBReleaseID
		albumParams.MusicBrainzReleaseID = &tags.MBReleaseID
	}
	if tags.MBReleaseGroupID != uuid.Nil {
		albumParams.MusicBrainzReleaseGroupID = &tags.MBReleaseGroupID
	}
	if tags.MBAlbumArtistID != uuid.Nil {
		albumParams.MusicBrainzAlbumArtistID = &tags.MBAlbumArtistID
	}
	if own != nil {
		albumParams.FormerItem = &own.ID
		albumParams.Corrected = func() *media.Item { return s.correctedAlbum(ctx, libraryID, own, artistTitle, albumTitle) }
	}
	if album, err = s.media.FindOrCreateHierarchyItem(ctx, albumParams); err != nil {
		return nil, nil, err
	}
	if own != nil && own.ID == album.ID && (was != nil || *own.ParentID != artist.ID || !media.SameTitle(own.Title, album.Title)) {
		s.lookUpAgain(ctx, album)
	}
	s.leftAlbum(ctx, own, album)
	return artist, album, nil
}

// lookUpAgain has the enricher look up an album or artist that has another title, or that
// had what belongs to another one.
func (s *Scanner) lookUpAgain(ctx context.Context, item *media.Item) {
	if agent, ok := s.agent.(interface {
		Forget(context.Context, *media.Item)
	}); ok {
		agent.Forget(ctx, item)
	}
}

// numberOrNil is a number from the tags, where 0 is none.
func numberOrNil(n int) *int {
	if n <= 0 {
		return nil
	}
	return &n
}

// albumWith returns the album that a song is on, or nil.
func (s *Scanner) albumWith(ctx context.Context, track *uuid.UUID) *media.Item {
	if track == nil {
		return nil
	}
	song, err := s.media.GetItem(ctx, *track)
	if err != nil || song.ParentID == nil {
		return nil
	}
	album, err := s.media.GetItem(ctx, *song.ParentID)
	if err != nil || album.Type != "album" || album.ParentID == nil {
		return nil
	}
	return album
}

// artistWith returns the artist of an album if it is the one with this title, or somebody
// has given it another one. Then the title can only be that of another artist if there is
// one.
func (s *Scanner) artistWith(ctx context.Context, libraryID uuid.UUID, album *media.Item, title string) *media.Item {
	if album == nil {
		return nil
	}
	artist, err := s.media.GetItem(ctx, *album.ParentID)
	if err != nil {
		return nil
	}
	if media.SameTitle(artist.Title, title) {
		return artist
	}
	if !slices.Contains(artist.LockedFields, media.FieldTitle) {
		return nil
	}
	if other, err := s.media.FindTopLevelItem(ctx, libraryID, "artist", title); err != nil || other != nil {
		return nil
	}
	return artist
}

// takeAlbumsApart looks for albums that were made of two with one title: up to v3.2.1, the
// title was all that counted, and songs with one number became versions of each other. It
// runs before the file pass, and marks the files that are on a wrong entry (hasMisfiled).
//
// The album stays with its oldest file, and so does the entry of each song, with the plays
// and what was edited. If that is a song of the other album, the entry moves there.
func (s *Scanner) takeAlbumsApart(ctx context.Context, libraryID uuid.UUID, st *scanState, roots []string) {
	ids, err := s.media.ListUnevenAlbums(ctx, libraryID)
	var files []media.AlbumTrack
	if err == nil && len(ids) > 0 {
		files, err = s.media.ListAlbumSongs(ctx, ids)
	}
	if err != nil {
		s.logger.WarnContext(ctx, "look for albums that are two with one title failed", "library_id", libraryID, "err", err)
		return
	}
	albums := map[uuid.UUID][]media.AlbumTrack{}
	for _, file := range files {
		albums[file.AlbumID] = append(albums[file.AlbumID], file)
	}
	for _, id := range ids {
		if ctx.Err() != nil {
			return
		}
		if s.albumChanged(id, albums[id]) && mayBeTwoAlbums(albums[id]) {
			s.takeAlbumApart(ctx, libraryID, id, albums[id], st, roots)
		}
	}
}

// mayBeTwoAlbums reports whether an album's songs have to be read to tell. The entry of a
// song has the title of one of its files, and the names mostly say whether the others are
// the same song.
func mayBeTwoAlbums(files []media.AlbumTrack) bool {
	songs := make([]media.AlbumSong, len(files))
	first := map[uuid.UUID]int{}
	for i, file := range files {
		songs[i] = file.AlbumSong
		j, version := first[file.TrackID]
		if !version {
			first[file.TrackID] = i
			continue
		}
		name, other := parseMusicPath(file.Path), parseMusicPath(files[j].Path)
		title := media.AlbumSong{Title: name.Title, Number: file.Number}
		if !title.HasTitle() || !media.AlikeTitles(name.Title, other.Title) || !media.SameLength(file.AlbumSong, files[j].AlbumSong) {
			return true
		}
	}
	return len(media.AlbumsIn(songs)) > 1
}

// albumChanged reports whether an album has other files than when it was last looked at, or if
// they are from another year or release group now, so that this is done once in this process for
// one that stays as it is.
func (s *Scanner) albumChanged(id uuid.UUID, files []media.AlbumTrack) bool {
	sum := fnv.New64a()
	for _, file := range files {
		_, _ = fmt.Fprint(sum, file.Path, "\x00", file.Year, file.ReleaseGroup)
	}
	last, known := s.albumsRead.Swap(id, sum.Sum64())
	return !known || last != sum.Sum64()
}

func (s *Scanner) takeAlbumApart(ctx context.Context, libraryID, id uuid.UUID, files []media.AlbumTrack, st *scanState, roots []string) {
	paths := make([]string, len(files))
	for i, file := range files {
		paths[i] = file.Path
	}
	tags, songs := s.readMusicTags(ctx, paths), make([]media.AlbumSong, len(files))
	for i, file := range files {
		songs[i] = file.AlbumSong
		if tags[i] != nil && tags[i].TagsRead {
			songs[i] = s.folderSong(ctx, file.Path, tags[i]).AlbumSong
			songs[i].Length = file.Length
		}
	}
	albums := media.AlbumsIn(songs)
	if len(albums) < 2 {
		return
	}
	s.logger.InfoContext(ctx, "an album was made of several with one title; taking them apart",
		"library_id", libraryID, "album_id", id, "albums", len(albums))
	st.apart = append(st.apart, paths...)
	from := map[string]int{} // by path: which of the albums the file is from
	for i, album := range albums {
		for _, song := range album {
			from[song.Path] = i
		}
	}

	// The files that don't belong on their entry are filed anew by the file pass. And for
	// now, nothing of the other albums counts as this one's.
	entries := map[uuid.UUID][]int{}
	for i, file := range files {
		entries[file.TrackID] = append(entries[file.TrackID], i)
		if from[file.Path] > 0 || from[file.Path] != from[files[entries[file.TrackID][0]].Path] {
			st.misfiled[file.Path] = uuid.Nil
		}
	}
	covered := map[uuid.UUID]bool{}
	for i, file := range files {
		if from[file.Path] == 0 || entries[file.TrackID][0] != i || tags[i] == nil {
			continue
		}
		_, album, err := s.albumOf(ctx, libraryID, file.Path, tags[i], s.albumWith(ctx, &file.TrackID), roots)
		if err == nil && album.ID != id {
			err = s.media.MoveTrack(ctx, file.TrackID, album.ID)
		}
		if err != nil {
			s.logger.WarnContext(ctx, "move a song to its album failed", "track_id", file.TrackID, "path", file.Path, "err", err)
			continue
		}
		for _, j := range entries[file.TrackID] {
			if from[files[j].Path] == from[file.Path] {
				delete(st.misfiled, files[j].Path)
			}
		}
		if !covered[album.ID] {
			covered[album.ID] = true
			s.extractAlbumArt(ctx, album, file.Path, roots, tags[i].AlbumArt)
		}
	}
	s.keepOwnCover(ctx, id, albums[0], roots)
	if tags[0] != nil { // the oldest file is one of its own
		s.takesAlbumValues(ctx, libraryID, id, files[0].Path, tags[0])
	}
}

// keepOwnCover gives an album a new cover if the one it has lies with songs that aren't
// its own any more: that is the cover of another album. One that somebody has chosen for
// it goes along with its own songs.
func (s *Scanner) keepOwnCover(ctx context.Context, id uuid.UUID, songs []media.AlbumSong, roots []string) {
	album, err := s.media.GetItem(ctx, id)
	if err != nil || album.PosterPath == nil || *album.PosterPath == "" {
		return
	}
	for _, root := range roots {
		dir := filepath.Dir(filepath.Join(root, filepath.FromSlash(*album.PosterPath)))
		if slices.ContainsFunc(songs, func(song media.AlbumSong) bool { return filepath.Dir(song.Path) == dir }) {
			return
		}
	}
	if !s.isChosen(ctx, s.resolveArtworkPath(ctx, album.PosterPath, roots)) {
		if err := s.media.ClearItemArtPaths(ctx, id, true, false); err != nil {
			s.logger.WarnContext(ctx, "clear the path of a cover failed", "album_id", id, "err", err)
			return
		}
		album.PosterPath = nil
	}
	s.extractAlbumArt(ctx, album, songs[0].Path, roots, true)
}
