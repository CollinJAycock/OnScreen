package api

import "net/http"

// resizedArtworkWriter is the io.Writer handed to artwork.Manager.Resize. It
// holds back the success headers — image/jpeg plus the ETag and Cache-Control
// (and the Vary pair when shared-cacheable) — until Resize writes its first
// body byte.
//
// Setting them up front meant a resize that failed before writing anything
// (an undecodable .tbn, a source deleted mid-request) went out as a 200 with
// an empty body that the browser, and a CDN when the response was public,
// then pinned for a week as the poster.
type resizedArtworkWriter struct {
	w            http.ResponseWriter
	cacheControl string
	etag         string
	vary         bool
	wrote        bool
}

func (rw *resizedArtworkWriter) Write(p []byte) (int, error) {
	if !rw.wrote {
		rw.wrote = true
		rw.w.Header().Set("Content-Type", "image/jpeg")
		rw.setCaching()
	}
	return rw.w.Write(p)
}

func (rw *resizedArtworkWriter) setCaching() {
	h := rw.w.Header()
	if rw.vary {
		// Both carriers, always: a cache keyed on only one of them will
		// happily serve a cookie-authenticated response to a
		// token-authenticated caller.
		h.Add("Vary", "Authorization")
		h.Add("Vary", "Cookie")
	}
	h.Set("Cache-Control", rw.cacheControl)
	h.Set("ETag", rw.etag)
}

// notModified says that what the client has is still the picture.
func (rw *resizedArtworkWriter) notModified() {
	rw.wrote = true
	rw.setCaching()
	rw.w.WriteHeader(http.StatusNotModified)
}

// fail answers a Resize error. Before any byte went out it sends the same 404
// a missing artwork file gets, marked no-store so nothing caches the failure.
// After that the status line is already on the wire and there is nothing left
// to change.
func (rw *resizedArtworkWriter) fail(req *http.Request) {
	if !rw.wrote {
		failArtwork(rw.w, req)
	}
}

// failArtwork answers for a picture that can't be sent like for a missing one, and so that
// nobody keeps the answer. Nothing may have been written before.
func failArtwork(w http.ResponseWriter, req *http.Request) {
	w.Header().Del("ETag")
	w.Header().Set("Cache-Control", "no-store")
	http.NotFound(w, req)
}
