package v1

import (
	"log/slog"
	"net/http"

	"github.com/onscreen/onscreen/internal/api/respond"
	"github.com/onscreen/onscreen/internal/domain/media"
	"github.com/onscreen/onscreen/internal/mediastore"
)

// refuseUnprobedLink 404s a library file reached through a symbolic link when
// the scan found no media in it, and reports whether it did.
//
// Anyone who can create a link in a library folder (a household member with
// NFS/SMB write access, an unpacker restoring archive links) could point
// Movies/X (2024)/X (2024).mkv at the server's .env or TLS key. ffprobe fails
// on it, the scanner still indexes the file with minimal metadata (so a
// transiently unreadable real file still appears), and /media/stream and
// /media/download then served the raw bytes to every account with that
// library. Links that leave the library root can't simply be refused: debrid
// and rclone libraries are built from them. What a planted link can't fake is
// a successful probe, so a linked file is served only when its row records
// one. Links to directories, devices and FIFOs are refused by the store
// itself (mediastore.ErrNotRegular); a regular file is served as before,
// probed or not.
func refuseUnprobedLink(w http.ResponseWriter, r *http.Request, store mediastore.Store, logger *slog.Logger, file *media.File, item *media.Item) bool {
	if !mediastore.IsSymlink(store, file.FilePath) || hasProbedMedia(file, item) {
		return false
	}
	logger.WarnContext(r.Context(), "refusing to serve a linked file the scan found no media in",
		"file_id", file.ID, "path", file.FilePath)
	respond.NotFound(w, r)
	return true
}

// hasProbedMedia reports whether the scan found media in file: an audio or
// video stream, decoded image dimensions, or — for a book, which has neither —
// a page count, which the scanner only gets from a readable archive / EPUB.
func hasProbedMedia(file *media.File, item *media.Item) bool {
	if file.VideoCodec != nil || file.AudioCodec != nil || file.ResolutionW != nil {
		return true
	}
	return item != nil && item.Type == "book" && item.DurationMS != nil && *item.DurationMS > 0
}
