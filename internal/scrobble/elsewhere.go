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
	// Again: they had finished it less than half an hour before. Trakt itself leaves
	// that out when a player tells it, but not when it is added to the history.
	Again bool
}

// Mark is something a user marked as watched there.
type Mark struct {
	MediaID uuid.UUID
	At      time.Time
}

// traktWatched is how much of a video Trakt itself counts as watched, when a player tells
// it that it stopped there.
const traktWatched = 0.8

// OnElsewhere is OnPlayback and OnMarkedWatched for what is over: everything goes out with
// the time it had, the oldest first, and nothing is announced as playing now. Outposts
// don't export anything themselves, so that nothing is counted twice.
//
// It goes to Trakt in one request, which takes only about one a second.
func (s *Service) OnElsewhere(ctx context.Context, userID uuid.UUID, plays []Play, marks []Mark) {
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
		add := func(id uuid.UUID, at time.Time, enough func(v Video) bool) {
			v, ok, err := s.media.Video(ctx, id)
			if err != nil {
				s.warn(ctx, "scrobble: resolve video", "media_id", id, "err", err)
				return
			}
			if ok && enough(v) {
				watched = append(watched, watchedVideo{v, at})
			}
		}
		for _, p := range plays {
			if p.Again {
				continue
			}
			add(p.MediaID, p.At, func(v Video) bool {
				dur := v.DurationMS
				if p.DurationMS != nil && *p.DurationMS > 0 {
					dur = *p.DurationMS
				}
				return dur > 0 && float64(p.PositionMS)/float64(dur) >= traktWatched
			})
		}
		for _, m := range marks {
			add(m.MediaID, m.At, func(Video) bool { return true })
		}
		s.addToTrakt(ctx, userID, st.Trakt, watched)
	})
}
