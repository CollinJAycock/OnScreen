package v1

import (
	"errors"
	"io"
	"net/http"
	"os"
	"strconv"
	"time"

	"github.com/onscreen/onscreen/internal/api/respond"
)

// maxEmbeddedSubtitleBytes caps one embedded subtitle track extracted as
// WebVTT. A real track is tens to hundreds of KB (a heavily typeset anime
// ASS track converts to a few MB at most), but the extraction output is
// whatever the source file makes ffmpeg write: a huge text track, or a
// Matroska track of zlib-compressed blocks that each inflate to ~10 MB,
// would otherwise fill the cache disk and be read whole into memory on
// every request. A var so tests can lower it.
var maxEmbeddedSubtitleBytes int64 = 32 << 20

// subtitleTooLargeSuffix marks, beside the cache path, a track whose
// extraction went past maxEmbeddedSubtitleBytes, so later requests are
// refused at once instead of demuxing the whole source again.
const subtitleTooLargeSuffix = ".toolarge"

// errSubtitleTooLarge is the extraction result for a track past the cap.
var errSubtitleTooLarge = errors.New("subtitle track exceeds the size limit")

// subtitleCapWriter passes writes through until limit bytes have been
// written, then fails every write. ffmpeg's stdout is copied through it, so
// the copy stops at the cap and ffmpeg exits on the closed pipe.
type subtitleCapWriter struct {
	w        io.Writer
	left     int64
	exceeded bool
}

func newSubtitleCapWriter(w io.Writer) *subtitleCapWriter {
	return &subtitleCapWriter{w: w, left: maxEmbeddedSubtitleBytes}
}

func (c *subtitleCapWriter) Write(p []byte) (int, error) {
	if int64(len(p)) > c.left {
		c.exceeded = true
		n := 0
		if c.left > 0 {
			n, _ = c.w.Write(p[:c.left])
			c.left -= int64(n)
		}
		return n, errSubtitleTooLarge
	}
	n, err := c.w.Write(p)
	c.left -= int64(n)
	return n, err
}

// respondSubtitleTooLarge is the answer for a track past the cap.
func respondSubtitleTooLarge(w http.ResponseWriter, r *http.Request) {
	respond.Fail(w, r, http.StatusUnprocessableEntity, "SUBTITLE_TOO_LARGE", "error.subtitle.tooLarge", nil)
}

// serveCachedSubtitle answers from the extraction cache when it can and
// reports whether it did. A cached track past the cap (one cached before the
// cap existed) or a too-large marker is refused without reading it. With no
// offset the file is streamed as it is (http.ServeContent, no buffering);
// with one it is read, bounded by the cap, and shifted.
func serveCachedSubtitle(w http.ResponseWriter, r *http.Request, cachePath string, offsetMS int) bool {
	f, err := os.Open(cachePath)
	if err != nil {
		if _, merr := os.Stat(cachePath + subtitleTooLargeSuffix); merr == nil {
			respondSubtitleTooLarge(w, r)
			return true
		}
		return false
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		return false
	}
	if fi.Size() > maxEmbeddedSubtitleBytes {
		respondSubtitleTooLarge(w, r)
		return true
	}
	if offsetMS != 0 {
		data, err := io.ReadAll(io.LimitReader(f, maxEmbeddedSubtitleBytes))
		if err != nil {
			return false
		}
		serveVTT(w, r, data, offsetMS)
		return true
	}
	// The cached file is immutable once renamed into place (a re-extraction
	// writes a new file), so its size and mtime identify the bytes; the "f"
	// keeps this ETag apart from serveVTT's content hashes, so moving between
	// no offset and an offset still changes it.
	etag := `"f` + strconv.FormatInt(fi.Size(), 36) + "-" + strconv.FormatInt(fi.ModTime().UnixNano(), 36) + `"`
	w.Header().Set("Content-Type", "text/vtt; charset=utf-8")
	// `private`, no-cache: as serveVTT (per-request ACL; an offset change
	// must reach players on their next load).
	w.Header().Set("Cache-Control", "private, no-cache")
	w.Header().Set("ETag", etag)
	// Zero modtime: no Last-Modified, so revalidation goes by the ETag
	// alone, like serveVTT's responses (an If-Modified-Since could
	// otherwise 304 a player still holding cues shifted by an old offset).
	http.ServeContent(w, r, "", time.Time{}, f)
	return true
}
