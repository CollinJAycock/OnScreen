package api

import (
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/onscreen/onscreen/internal/artwork"
	"github.com/onscreen/onscreen/internal/mediastore"
)

// A picture is replaced under its name: an admin picks another poster, or an album's songs get
// another cover. Two things let a client notice.
//
// An address can have a version (?v=): the updated_at that the API gives with the picture. It is
// another address after the change, so whatever was sent for this one can be kept for good.
// Without a version the client has to ask each time whether what it has, by its ETag, is still
// the picture. If so, a 304 says that, without the picture having been read.

// artworkCacheControl says how long a client can keep a picture without asking.
func artworkCacheControl(query url.Values, resized, shareable bool) string {
	scope := "private, "
	if shareable {
		scope = "public, "
	}
	switch {
	case !isArtworkVersion(query.Get("v")):
		return scope + "no-cache"
	case resized:
		return scope + "max-age=604800, immutable"
	default:
		return scope + "max-age=86400, must-revalidate"
	}
}

// isArtworkVersion reports whether v is the updated_at of something: milliseconds, or a date as
// the photos have it. A page that doesn't know it can send "undefined" or 0, which would never
// change.
func isArtworkVersion(v string) bool {
	if ms, err := strconv.ParseInt(v, 10, 64); err == nil {
		return ms > 0
	}
	date, err := time.Parse(time.RFC3339, v)
	return err == nil && !date.IsZero()
}

// artworkETag names what is sent of a picture: at that size, or the file as it is.
func artworkETag(path string, file mediastore.FileInfo, width, height int, resized bool) string {
	version := artwork.Version(path, file, width, height)
	if !resized {
		version += "-original"
	}
	return `"` + version + `"`
}

// hasArtwork reports whether the client has what the ETag names already. "*" doesn't count: only
// scaling a file shows whether it is a picture.
func hasArtwork(req *http.Request, etag string) bool {
	for _, header := range req.Header.Values("If-None-Match") {
		for has := range strings.SplitSeq(header, ",") {
			if strings.TrimPrefix(strings.TrimSpace(has), "W/") == etag {
				return true
			}
		}
	}
	return false
}
