package api

import (
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/onscreen/onscreen/internal/api/respond"
)

// outpostRefused lists what an outpost doesn't do, because it belongs to the main
// server: accounts, passwords, profiles and two-factor sign-in, and everything that
// would be sent on from there twice. (Nobody is an admin on an outpost, so what
// admins do needs no list.)
var outpostRefused = map[string]bool{
	"POST /api/v1/auth/register":                          true,
	"POST /api/v1/auth/forgot-password":                   true,
	"POST /api/v1/auth/reset-password":                    true,
	"POST /api/v1/auth/totp/setup":                        true,
	"POST /api/v1/auth/totp/activate":                     true,
	"POST /api/v1/auth/totp/disable":                      true,
	"POST /api/v1/invites/accept":                         true,
	"PUT /api/v1/users/me/password":                       true,
	"DELETE /api/v1/users/me":                             true,
	"PUT /api/v1/users/me/digest":                         true,
	"PUT /api/v1/users/me/scrobble/listenbrainz":          true,
	"DELETE /api/v1/users/me/scrobble/lastfm":             true,
	"DELETE /api/v1/users/me/scrobble/trakt":              true,
	"POST /api/v1/users/me/scrobble/lastfm/link":          true,
	"POST /api/v1/users/me/scrobble/lastfm/link/complete": true,
	"POST /api/v1/users/me/scrobble/trakt/link":           true,
	"POST /api/v1/users/me/scrobble/trakt/link/complete":  true,
	"POST /api/v1/profiles":                               true,
	"PATCH /api/v1/profiles/{id}":                         true,
	"DELETE /api/v1/profiles/{id}":                        true,
	"PUT /api/v1/profiles/{id}/library-inherit":           true,
}

// refuseOnOutpost answers 409 ON_MAIN_SERVER on those routes on an outpost. Use it
// in a chi group, where the route is known by the time it runs.
func refuseOnOutpost(outpost bool) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		if !outpost {
			return next
		}
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if outpostRefused[r.Method+" "+chi.RouteContext(r.Context()).RoutePattern()] {
				respond.Fail(w, r, http.StatusConflict, "ON_MAIN_SERVER", "outposts.onMainServer", nil)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}
