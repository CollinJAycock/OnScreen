package v1

import (
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/api/respond"
	"github.com/onscreen/onscreen/internal/domain/media"
	"github.com/onscreen/onscreen/internal/mediastore"
)

// overLink begins the client address of what is played over a link: that has none, and an
// admin stops a stream by it.
const overLink = "link:"

// LinkClient is that address for one linked server.
func LinkClient(link uuid.UUID) string { return overLink + link.String() }

// failRemote answers for a film on a linked server that can't be read.
func failRemote(w http.ResponseWriter, r *http.Request, logger *slog.Logger, file *media.File, err error) {
	var refused *mediastore.RefusedError
	switch {
	case r.Context().Err() != nil:
		return
	case errors.As(err, &refused) && refused.Reason == mediastore.RefusedStreams:
		respond.Fail(w, r, http.StatusTooManyRequests, "LINK_BUSY", "links.busy", nil)
	case errors.As(err, &refused):
		respond.Fail(w, r, http.StatusForbidden, errCodePlaybackStopped, "links.stopped", nil)
	case errors.Is(err, mediastore.ErrOffline):
		respond.Fail(w, r, http.StatusServiceUnavailable, "LINK_OFFLINE", "links.offline", nil)
	case errors.Is(err, mediastore.ErrNotFound):
		// It was taken back, or replaced, and the catalog doesn't know yet.
		respond.Fail(w, r, http.StatusUnprocessableEntity, "SOURCE_MISSING", "error.playback.sourceMissing", nil)
	default:
		logger.WarnContext(r.Context(), "linked servers: play a film", "file_id", file.ID, "err", err)
		respond.Fail(w, r, http.StatusServiceUnavailable, "LINK_OFFLINE", "links.offline", nil)
	}
}

// remoteType is what a film on a linked server is sent as. Never anything that a browser
// would run.
func remoteType(file *media.File) string {
	container := ""
	if file.Container != nil {
		container, _, _ = strings.Cut(strings.ToLower(*file.Container), ",")
	}
	video := file.VideoCodec != nil
	switch container {
	case "matroska", "mkv":
		return "video/x-matroska"
	case "webm":
		return "video/webm"
	case "mp4", "m4v", "mov", "isom", "m4a", "3gp":
		if !video {
			return "audio/mp4"
		}
		return "video/mp4"
	case "avi":
		return "video/x-msvideo"
	case "ts", "mpegts", "mpeg-ts":
		return "video/mp2t"
	case "mp3":
		return "audio/mpeg"
	case "flac":
		return "audio/flac"
	case "ogg", "opus":
		return "audio/ogg"
	case "wav":
		return "audio/wav"
	case "aac":
		return "audio/aac"
	}
	return "application/octet-stream"
}
