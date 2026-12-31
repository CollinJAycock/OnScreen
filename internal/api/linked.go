package api

import (
	"context"
	"log/slog"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/api/middleware"
	"github.com/onscreen/onscreen/internal/api/respond"
	v1 "github.com/onscreen/onscreen/internal/api/v1"
	"github.com/onscreen/onscreen/internal/domain/library"
)

// linkedRefused lists the routes that can't be used on a linked server's
// library, title or file (internal/linkshare), with the URL parameter that
// says which one it is. The other server owns the details, the artwork and the
// files; only labels, ratings, watch history and who may see them are kept
// here. (Bulk edits and "Optimize" name their titles in the body: they skip
// linked ones and say so.)
//
// Everything that needs the file itself is here too.
var linkedRefused = map[string]string{
	"POST /api/v1/libraries/{id}/scan":                            "id",
	"POST /api/v1/libraries/{id}/detect-intros":                   "id",
	"POST /api/v1/libraries/{id}/trickplay/generate":              "id",
	"PUT /api/v1/libraries/{id}/subtitle-auto-download":           "id",
	"PUT /api/v1/libraries/{id}/photo-settings":                   "id",
	"PATCH /api/v1/items/{id}":                                    "id",
	"DELETE /api/v1/items/{id}":                                   "id",
	"POST /api/v1/items/{id}/enrich":                              "id",
	"PUT /api/v1/items/{id}/episode-order":                        "id",
	"GET /api/v1/items/{id}/match/search":                         "id",
	"POST /api/v1/items/{id}/match":                               "id",
	"GET /api/v1/items/{id}/posters":                              "id",
	"POST /api/v1/items/{id}/poster":                              "id",
	"DELETE /api/v1/items/{id}/poster":                            "id",
	"PUT /api/v1/items/{id}/markers/{kind}":                       "id",
	"DELETE /api/v1/items/{id}/markers/{kind}":                    "id",
	"POST /api/v1/admin/items/{id}/regrab":                        "id",
	"POST /api/v1/items/{id}/trickplay":                           "id",
	"GET /api/v1/items/{id}/subtitles/search":                     "id",
	"POST /api/v1/items/{id}/subtitles/download":                  "id",
	"POST /api/v1/items/{id}/subtitles/ocr":                       "id",
	"DELETE /api/v1/items/{id}/subtitles/{subId}":                 "id",
	"PUT /api/v1/files/{file_id}/subtitle-streams/{index}/offset": "file_id",
	"GET /api/v1/items/{id}/downloads":                            "id",
	"POST /api/v1/items/{id}/downloads":                           "id",
	"POST /api/v1/items/{id}/transcode":                           "id",
	"GET /media/stream/{id}":                                      "id",
	"GET /media/download/{id}":                                    "id",
	"GET /media/subtitles/{fileId}/{streamIndex}":                 "fileId",
}

// playsKept are those of the routes above that work on an outpost, for what it keeps.
var playsKept = map[string]bool{
	"POST /api/v1/items/{id}/transcode":           true,
	"GET /media/stream/{id}":                      true,
	"GET /media/subtitles/{fileId}/{streamIndex}": true,
}

// KeptHere is what an outpost keeps on its disk. *linkshare.Keeper satisfies it.
type KeptHere interface {
	// Kept reports whether a title or a file is there.
	Kept(ctx context.Context, id uuid.UUID) (bool, error)
	// Locked: it has been too long since it reached its main server.
	Locked() bool
}

// refuseLinked answers 409 LINKED_SERVER on those routes when libraryOf says the
// id belongs to a linked server, and 404 to those who may not see that library.
// On an outpost (kept isn't nil) what it keeps can be played, and the answer about
// anything else is 409 NOT_KEPT.
//
// Use it in a chi group, where the route is known by the time it runs, and after
// the caller is.
func refuseLinked(libraryOf func(ctx context.Context, id uuid.UUID) (uuid.UUID, bool, error), access v1.LibraryAccessChecker, kept KeptHere, logger *slog.Logger) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		if libraryOf == nil {
			return next
		}
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			method := r.Method
			if method == http.MethodHead {
				method = http.MethodGet
			}
			route := method + " " + chi.RouteContext(r.Context()).RoutePattern()
			param, ok := linkedRefused[route]
			if !ok {
				next.ServeHTTP(w, r)
				return
			}
			id, err := uuid.Parse(chi.URLParam(r, param))
			if err != nil {
				next.ServeHTTP(w, r) // the handler says what's wrong with it
				return
			}
			lib, linked, err := libraryOf(r.Context(), id)
			if err == nil && !linked {
				next.ServeHTTP(w, r)
				return
			}
			sees := access == nil
			if claims := middleware.ClaimsFromContext(r.Context()); err == nil && access != nil && claims != nil {
				sees, err = access.CanAccessLibrary(r.Context(), claims.UserID, lib, claims.IsAdmin)
			}
			plays := err == nil && sees && kept != nil && playsKept[route]
			here := false
			if plays {
				here, err = kept.Kept(r.Context(), id)
			}
			switch {
			case err != nil:
				respond.ServerError(w, r, logger, err, "linked servers: look up "+param)
			case !sees:
				respond.NotFound(w, r)
			case plays && kept.Locked():
				respond.Fail(w, r, http.StatusConflict, "OUTPOST_LOCKED", "outposts.locked", nil)
			case here:
				next.ServeHTTP(w, r)
			case plays:
				respond.Fail(w, r, http.StatusConflict, "NOT_KEPT", "outposts.notKept", nil)
			default:
				respond.Fail(w, r, http.StatusConflict, "LINKED_SERVER", "links.notHere", nil)
			}
		})
	}
}

// appHeader names the OnScreen app a request comes from.
const appHeader = "X-OnScreen-App"

// hideLinked keeps linked servers' libraries out of the Fire TV app. Amazon has
// rejected apps for offering other people's libraries.
//
// The Android apps say which one they are since v3.3. Older ones can't be told
// apart, on a Fire TV or anywhere else, so none of them gets to see linked
// libraries until it's updated.
func hideLinked(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		app := r.Header.Get(appHeader)
		if app == "firetv" || app == "" && strings.HasPrefix(r.UserAgent(), "okhttp/") {
			r = r.WithContext(library.WithLinkedHidden(r.Context()))
		}
		next.ServeHTTP(w, r)
	})
}
