package metadata

import (
	"context"
	"errors"

	"github.com/google/uuid"
)

// ErrBusy is what a provider returns that can't be asked right now: its limit is used up, or
// it didn't answer a moment ago. Ask again later, or wait for a turn (WithPatience).
var ErrBusy = errors.New("the provider can't be asked right now")

// ErrKeyRefused is what a provider returns that doesn't take the key any more. Asking again
// is of no use.
var ErrKeyRefused = errors.New("the provider refuses the key")

type patienceKey struct{}

// WithPatience is for a caller that can wait for its turn. For any other, a provider with a
// low limit returns ErrBusy: a scan would take hours.
func WithPatience(ctx context.Context) context.Context {
	return context.WithValue(ctx, patienceKey{}, true)
}

// HasPatience reports whether ctx is from WithPatience.
func HasPatience(ctx context.Context) bool {
	patient, _ := ctx.Value(patienceKey{}).(bool)
	return patient
}

// ArtistResult holds artist metadata from a music metadata provider.
type ArtistResult struct {
	Name      string
	ThumbURL  string // artist photo / thumbnail
	FanartURL string // artist backdrop
	Biography string
}

// AlbumResult holds album metadata from a music metadata provider.
type AlbumResult struct {
	Name        string
	ThumbURL    string // album cover art
	Description string
	Year        int
	Genres      []string
	// ReleaseGroupID is the album in MusicBrainz; uuid.Nil if the provider doesn't say.
	ReleaseGroupID uuid.UUID
}

// MusicAgent is implemented by music metadata providers (e.g. TheAudioDB).
type MusicAgent interface {
	SearchArtist(ctx context.Context, name string) (*ArtistResult, error)
	// SearchAlbums returns the artist's albums with this title that the provider knows.
	SearchAlbums(ctx context.Context, artistName, albumName string) ([]AlbumResult, error)
}
