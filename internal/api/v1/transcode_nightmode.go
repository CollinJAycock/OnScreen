package v1

import (
	"context"

	"github.com/onscreen/onscreen/internal/domain/media"
	"github.com/onscreen/onscreen/internal/transcode"
)

// nightModeAvailable reports whether a stream of file can have its sound
// filtered for night mode: a video with a sound track, and a worker that knows
// the job field. Music and audiobooks are left alone.
func (h *NativeTranscodeHandler) nightModeAvailable(ctx context.Context, file *media.File) bool {
	return file.VideoCodec != nil && file.AudioCodec != nil && h.sessions != nil &&
		h.sessions.FleetHasFeature(ctx, transcode.WorkerFeatureNightMode)
}

// requestedPlaybackRate is a start request's playback_rate held to what a
// session can be paced for; 0 for normal speed or slower, which needs nothing.
func requestedPlaybackRate(rate *float64) float64 {
	if rate == nil || *rate < 1.005 {
		return 0
	}
	return min(*rate, transcode.MaxPlaybackRate)
}

// pacedPlaybackRate is requestedPlaybackRate where a worker can keep up with
// it, else 0: the client then stays at normal speed on this stream.
func (h *NativeTranscodeHandler) pacedPlaybackRate(ctx context.Context, rate *float64) float64 {
	r := requestedPlaybackRate(rate)
	if r == 0 || h.sessions == nil || !h.sessions.FleetHasFeature(ctx, transcode.WorkerFeaturePlaybackRate) {
		return 0
	}
	return r
}

// playable reports whether d is a verdict a client can start a stream from.
func playable(d transcode.Decision) bool {
	return d == transcode.DecisionDirectStream || d == transcode.DecisionTranscode
}
