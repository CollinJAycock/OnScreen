package scanner

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sync"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/domain/media"
	"github.com/onscreen/onscreen/internal/mediastore"
)

// A tagging program can correct the tags of an album and give the files other names in one go,
// as MusicBrainz Picard does. Neither the names nor what is in the files is known to the scan
// then. This finds the entries that the songs were on (media.FormerSongs), and from there on
// they are like files whose tags alone were corrected (retagged.go).

// formerSong returns the entry that the song in a new file was on before, and its album. The
// entry is nil for a song that has come with the others of the album, and both are if the file
// is just a new one.
func (s *Scanner) formerSong(ctx context.Context, libraryID uuid.UUID, path string, tags *MusicTags, roots []string) (entry *uuid.UUID, album *media.Item) {
	st := scanStateFrom(ctx)
	if st == nil || !st.filesGone {
		return nil, nil
	}
	songs := s.albumFile(ctx, path, tags).Beside()
	once, _ := st.former.LoadOrStore(songs[0].Path, sync.OnceValue(func() map[string]media.AlbumTrack {
		return s.formerSongs(ctx, libraryID, s.folderSong(ctx, path, tags), songs, roots)
	}))
	was, known := once.(func() map[string]media.AlbumTrack)()[path]
	if !known {
		return nil, nil
	}
	if was.TrackID != uuid.Nil {
		return &was.TrackID, s.albumWith(ctx, &was.TrackID)
	}
	if album, _ = s.media.GetItem(ctx, was.AlbumID); album != nil && album.ParentID == nil {
		album = nil
	}
	return nil, album
}

// formerSongs is formerSong for all songs of an album in one folder. Their entries are there
// again if they were hidden, and no other new file gets them.
func (s *Scanner) formerSongs(ctx context.Context, libraryID uuid.UUID, of folderSong, songs []media.AlbumSong, roots []string) map[string]media.AlbumTrack {
	artist := s.resolveArtistTitle(ctx, libraryID, of.artist)
	albums, err := s.media.ListAlbumsWithSongs(ctx, libraryID, artist, of.album, songs)
	var scanned []media.ScannedSong
	if err == nil {
		scanned, err = s.media.ScannedSongs(ctx, songs)
	}
	if err != nil {
		s.logger.WarnContext(ctx, "look for the album that new files are from failed", "library_id", libraryID, "title", of.album, "err", err)
		return nil
	}
	gone := func(song media.AlbumTrack) bool { return s.goneFromFolder(ctx, song.Path, roots) }
	if len(media.FormerSongs(artist, of.album, scanned, albums, gone)) == 0 {
		return nil
	}
	// Two folders can have the songs of one album. Only this has to wait for the other one: how
	// long the songs are is known by now.
	st := scanStateFrom(ctx)
	st.successorsMu.Lock()
	defer st.successorsMu.Unlock()
	was := media.FormerSongs(artist, of.album, scanned, albums, func(song media.AlbumTrack) bool {
		return !slices.ContainsFunc(st.successors[song.AlbumID], func(other media.AlbumTrack) bool { return other.TrackID == song.TrackID }) && gone(song)
	})
	kept := 0
	for path, song := range was {
		if song.TrackID == uuid.Nil {
			continue
		}
		if there, err := s.media.RecallSong(ctx, song); err != nil || !there {
			if err != nil {
				s.logger.WarnContext(ctx, "bring back the entry of a song failed", "track_id", song.TrackID, "path", path, "err", err)
			}
			delete(was, path)
			continue
		}
		st.touch(song.TrackID)
		s.replaceLostArtAbove(ctx, song.TrackID, song.Path, path, roots)
		if st.successors == nil {
			st.successors = map[uuid.UUID][]media.AlbumTrack{}
		}
		song.Path = path
		st.successors[song.AlbumID] = append(st.successors[song.AlbumID], song)
		kept++
	}
	if kept > 0 {
		s.logger.InfoContext(ctx, "the files of an album have other tags and other names; its songs keep their entries",
			"library_id", libraryID, "folder", filepath.Dir(of.Path), "artist", artist, "title", of.album, "songs", kept)
	}
	return was
}

// goneFromFolder is fileGone for a file that is gone for good, as far as one can tell. If its
// drive is only away, its folder is too, and the last one that is left of its path is empty. Or
// there is a link, and it leads to nothing.
func (s *Scanner) goneFromFolder(ctx context.Context, path string, roots []string) bool {
	if !s.fileGone(ctx, path, roots) {
		return false
	}
	if !mediastore.IsLocal(s.mediaStore()) || !s.isAllowedPath(path, roots) {
		return true
	}
	if _, err := os.Lstat(path); err == nil {
		return false
	}
	for dir := filepath.Dir(path); s.isAllowedPath(dir, roots); dir = filepath.Dir(dir) {
		folder, err := os.Open(dir)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		} else if err != nil {
			return false
		}
		_, err = folder.Readdirnames(1)
		_ = folder.Close()
		return err == nil || errors.Is(err, io.EOF) && dir == filepath.Dir(path)
	}
	return false
}

// successorsOf returns the new files that have songs of these albums now, with the titles that
// the songs had.
func (st *scanState) successorsOf(albums ...uuid.UUID) (songs []media.AlbumTrack) {
	if st == nil {
		return nil
	}
	st.successorsMu.Lock()
	defer st.successorsMu.Unlock()
	for _, album := range albums {
		songs = append(songs, st.successors[album]...)
	}
	return songs
}

// lacks reports whether some of the files that the library has are not among these.
func (st *scanState) lacks(paths []string) bool {
	known := 0
	for _, path := range paths {
		if _, ok := st.files[path]; ok {
			known++
		}
	}
	return st.files == nil || known < len(st.files)
}
