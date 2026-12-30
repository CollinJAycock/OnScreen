package scanner

import (
	"context"
	"fmt"
	"slices"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/domain/media"
)

// A tagging program such as MusicBrainz Picard adds IDs to music that the library has already, and
// more about its albums. A song, an album or an artist gets what all of their files say
// (media.TagValues). A file without a value says nothing about it.

// songValues are what the tags of a file say about its song.
func (m *MusicTags) songValues() media.TagValues {
	return media.TagValues{ID: m.MBRecordingID, ReleaseID: m.MBReleaseID, ReleaseGroupID: m.MBReleaseGroupID,
		ArtistID: m.MBArtistID, AlbumArtistID: m.MBAlbumArtistID}
}

// albumValues are what the tags of a file say about its album.
func (m *MusicTags) albumValues() media.TagValues {
	return media.TagValues{ID: m.MBReleaseID, ReleaseID: m.MBReleaseID, ReleaseGroupID: m.MBReleaseGroupID, AlbumArtistID: m.MBAlbumArtistID,
		OriginalYear: m.OriginalYear, DiscTotal: max(m.DiscTotal, 0), TrackTotal: max(m.TrackTotal, 0), ReleaseType: m.ReleaseType, Compilation: m.Compilation}
}

// artistID is the ID that the tags of a file have for an artist. It is uuid.Nil if there is none, or
// if it can be that of somebody else: a duet, or a song with a guest, has the ID of one of the two.
func (m *MusicTags) artistID(artist *media.Item) uuid.UUID {
	renamed := slices.Contains(artist.LockedFields, media.FieldTitle)
	isTheirs := func(name string) bool {
		return isCalled(name, artist.Title) || renamed && primaryArtistName(name) == ""
	}
	switch {
	case !isTheirs(m.AlbumArtist):
		return uuid.Nil
	case m.MBAlbumArtistID == uuid.Nil && isTheirs(m.Artist):
		return m.MBArtistID
	}
	return m.MBAlbumArtistID
}

// takesSongValues gives a song the values that its file at path has now, if its other files don't
// have others.
func (s *Scanner) takesSongValues(ctx context.Context, songID uuid.UUID, path string, tags *MusicTags) {
	said := tags.songValues()
	if said == (media.TagValues{}) {
		return
	}
	song, err := s.media.GetItem(ctx, songID)
	if err != nil {
		return
	}
	news := said.Except(song.TagValues())
	if news == (media.TagValues{}) || !s.othersSay(ctx, songID, path, func(_ string, other *MusicTags) bool {
		news = news.Undisputed(other.songValues())
		return news != media.TagValues{}
	}) {
		return
	}
	if err := s.media.SetTagValues(ctx, songID, news); err != nil {
		s.logger.WarnContext(ctx, "give a song the IDs in its tags failed", "track_id", songID, "path", path, "err", err)
	}
}

// takesAlbumValues gives an album the values that all of its files have, as the one at path. A file
// that is from another album by its tags isn't asked.
func (s *Scanner) takesAlbumValues(ctx context.Context, libraryID, albumID uuid.UUID, path string, tags *MusicTags) {
	said := tags.albumValues()
	if said == (media.TagValues{}) {
		return
	}
	artist := s.resolveArtistTitle(ctx, libraryID, albumArtistName(tags.AlbumArtist))
	title := albumTitleOrFallback(tags.Album, path, artist)
	s.oncePerScan(ctx, fmt.Sprint("values\x00", albumID, title, said), func() bool {
		album, err := s.media.GetItem(ctx, albumID)
		if err != nil {
			return false
		}
		news := said.Except(album.TagValues())
		if news == (media.TagValues{}) {
			return true
		}
		files, err := s.media.ListAlbumSongs(ctx, []uuid.UUID{albumID})
		if err != nil {
			s.logger.WarnContext(ctx, "list the files of an album failed", "album_id", albumID, "err", err)
			return false
		}
		if !s.allSay(ctx, pathsOf(files), func(path string, other *MusicTags) bool {
			if !scanStateFrom(ctx).hasMisfiled(path) && s.isOnAlbum(ctx, libraryID, path, other, artist, title) {
				news = news.Undisputed(other.albumValues())
			}
			return news != media.TagValues{}
		}) {
			return false
		}
		if err := s.media.SetTagValues(ctx, albumID, news); err != nil {
			s.logger.WarnContext(ctx, "give an album the IDs in its tags failed", "album_id", albumID, "err", err)
			return false
		}
		// Cover Art Archive goes by the IDs. A cover that is there stays.
		if album.PosterPath == nil && (news.ReleaseID != uuid.Nil || news.ReleaseGroupID != uuid.Nil) {
			s.lookUpAgain(ctx, album)
		}
		return true
	})
}

// takesArtistID gives an artist the MusicBrainz ID that all of their files have, as this one.
func (s *Scanner) takesArtistID(ctx context.Context, artist *media.Item, tags *MusicTags) {
	said := tags.artistID(artist)
	if said == uuid.Nil {
		return
	}
	s.oncePerScan(ctx, fmt.Sprint("artist ID\x00", artist.ID, said), func() bool {
		artist, err := s.media.GetItem(ctx, artist.ID)
		if err != nil {
			return false
		}
		if artist.TagValues().ID == said {
			return true
		}
		files, _, err := s.filesOfArtist(ctx, artist.ID)
		if err != nil {
			s.logger.WarnContext(ctx, "list the files of an artist failed", "artist_id", artist.ID, "err", err)
			return false
		}
		if !s.allSay(ctx, pathsOf(files), func(_ string, other *MusicTags) bool {
			id := other.artistID(artist)
			return id == uuid.Nil || id == said
		}) {
			return false
		}
		given, err := s.media.SetArtistMusicBrainzID(ctx, artist.ID, said)
		if err != nil {
			s.logger.WarnContext(ctx, "give an artist the ID in the tags failed", "artist_id", artist.ID, "err", err)
		}
		return given
	})
}

func pathsOf(files []media.AlbumTrack) []string {
	paths := make([]string, len(files))
	for i := range files {
		paths[i] = files[i].Path
	}
	return paths
}
