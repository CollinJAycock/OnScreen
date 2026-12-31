package scrobble

import (
	"context"
	"time"

	"github.com/google/uuid"
)

// Play is something a user stopped playing on one of this server's outposts, perhaps
// days ago.
type Play struct {
	MediaID    uuid.UUID
	PositionMS int64
	DurationMS *int64
	At         time.Time
}

// traktWatched is how much of a video Trakt itself counts as watched, when a player tells
// it that it stopped there.
const traktWatched = 0.8

// OnPlayedElsewhere is OnPlayback for plays that are over: each goes out with the time it
// had, the oldest first, and nothing is announced as playing now. Outposts don't export
// anything themselves, so that nothing is counted twice.
func (s *Service) OnPlayedElsewhere(ctx context.Context, userID uuid.UUID, plays []Play) {
	st, err := s.store.Get(ctx, userID)
	if err != nil {
		s.warn(ctx, "scrobble: load settings", "user_id", userID, "err", err)
		return
	}
	// One after the other, and each with a time limit of its own: it can be a week of
	// music.
	one := func(f func(ctx context.Context)) {
		ctx, cancel := context.WithTimeout(ctx, dispatchTimeout)
		defer cancel()
		f(ctx)
	}
	if st.musicLinked() {
		for _, p := range plays {
			one(func(ctx context.Context) {
				s.dispatchMusic(ctx, playStop, st, p.MediaID, p.PositionMS, p.DurationMS, p.At)
			})
		}
	}
	if !st.Trakt.linked() {
		return
	}
	one(func(ctx context.Context) {
		var watched []watchedVideo
		for _, p := range plays {
			v, ok, err := s.media.Video(ctx, p.MediaID)
			if err != nil {
				s.warn(ctx, "scrobble: resolve video", "media_id", p.MediaID, "err", err)
				continue
			}
			dur := v.DurationMS
			if p.DurationMS != nil && *p.DurationMS > 0 {
				dur = *p.DurationMS
			}
			if ok && dur > 0 && float64(p.PositionMS)/float64(dur) >= traktWatched {
				watched = append(watched, watchedVideo{v, p.At})
			}
		}
		s.addToTrakt(ctx, userID, st.Trakt, watched)
	})
}
