package media

import (
	"context"
	"fmt"
	"reflect"

	"github.com/google/uuid"
)

// TagValues are what a song or an album has from the tags of its files and from nowhere else.
// Nobody edits them. A zero is for what the tags don't say.
type TagValues struct {
	// These are IDs in MusicBrainz. The first one is that of the recording for a song, and that
	// of the release for an album.
	ID, ReleaseID, ReleaseGroupID, ArtistID, AlbumArtistID uuid.UUID
	// These are about an album.
	OriginalYear, DiscTotal, TrackTotal int
	ReleaseType                         string
	Compilation                         bool
}

// TagValues returns the ones that an item has. It has to be from GetItem: a list doesn't have them.
func (i *Item) TagValues() TagValues {
	return TagValues{
		ID:             valueOr(i.MusicBrainzID, uuid.Nil),
		ReleaseID:      valueOr(i.MusicBrainzReleaseID, uuid.Nil),
		ReleaseGroupID: valueOr(i.MusicBrainzReleaseGroupID, uuid.Nil),
		ArtistID:       valueOr(i.MusicBrainzArtistID, uuid.Nil),
		AlbumArtistID:  valueOr(i.MusicBrainzAlbumArtistID, uuid.Nil),
		OriginalYear:   valueOr(i.OriginalYear, 0),
		DiscTotal:      valueOr(i.DiscTotal, 0),
		TrackTotal:     valueOr(i.TrackTotal, 0),
		ReleaseType:    valueOr(i.ReleaseType, ""),
		Compilation:    i.Compilation,
	}
}

// Except returns the values that aren't the same in other.
func (v TagValues) Except(other TagValues) TagValues {
	return v.only(other, func(mine, theirs reflect.Value) bool { return !mine.Equal(theirs) })
}

// Undisputed returns the values that are the same in other, or that it says nothing about.
func (v TagValues) Undisputed(other TagValues) TagValues {
	return v.only(other, func(mine, theirs reflect.Value) bool { return mine.Equal(theirs) || theirs.IsZero() })
}

func (v TagValues) only(other TagValues, keep func(mine, theirs reflect.Value) bool) TagValues {
	mine, theirs := reflect.ValueOf(&v).Elem(), reflect.ValueOf(other)
	for i := range mine.NumField() {
		if !keep(mine.Field(i), theirs.Field(i)) {
			mine.Field(i).SetZero()
		}
	}
	return v
}

// SetTagValues gives a song or an album these values. What is zero stays as it is.
func (s *Service) SetTagValues(ctx context.Context, id uuid.UUID, v TagValues) error {
	if err := s.rw.SetTagValues(ctx, id, v); err != nil {
		return fmt.Errorf("set the values of the tags of %s: %w", id, err)
	}
	return nil
}

// SetArtistMusicBrainzID gives an artist an ID, unless another one of the library has it. It
// reports whether the artist has it now.
func (s *Service) SetArtistMusicBrainzID(ctx context.Context, id, mbid uuid.UUID) (bool, error) {
	given, err := s.rw.SetArtistMusicBrainzID(ctx, id, mbid)
	if err != nil {
		return false, fmt.Errorf("set the MusicBrainz ID of artist %s: %w", id, err)
	}
	return given, nil
}
