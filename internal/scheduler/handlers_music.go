package scheduler

import (
	"context"
	"encoding/json"
)

// MusicLookup looks up the albums and artists that lack a picture or description. Satisfied
// by *scanner.Enricher.
type MusicLookup interface {
	LookUpMusic(ctx context.Context) (string, error)
}

// NewMusicMetadataHandler returns the music_metadata task: ask TheAudioDB and Cover Art
// Archive about the albums and artists that a scan couldn't ask about, or got nothing for.
func NewMusicMetadataHandler(m MusicLookup) HandlerFunc {
	return func(ctx context.Context, _ json.RawMessage) (string, error) {
		return m.LookUpMusic(ctx)
	}
}
