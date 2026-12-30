package api

import (
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"testing"

	v1 "github.com/onscreen/onscreen/internal/api/v1"
)

// outpostAllowed are the routes about somebody's own account that work on an
// outpost: they are about this server's sign-ins, or how things look here.
var outpostAllowed = []string{
	"POST /api/v1/auth/login", "POST /api/v1/auth/refresh", "POST /api/v1/auth/logout",
	"POST /api/v1/auth/totp/verify", "POST /api/v1/auth/ldap/login", "POST /api/v1/auth/saml/acs", // nothing to sign in with there
	"POST /api/v1/auth/pin-switch",
	"POST /api/v1/auth/pair/code", "POST /api/v1/auth/pair/claim", "POST /api/v1/auth/pair/poll",
	"PUT /api/v1/users/me/preferences", "PUT /api/v1/users/me/hub-layout", "PUT /api/v1/users/me/ui-language", "PUT /api/v1/users/me/quality-profile",
	"DELETE /api/v1/users/me/sessions", "DELETE /api/v1/users/me/sessions/{id}",
	"POST /api/v1/users/me/api-keys", "DELETE /api/v1/users/me/api-keys/{id}",
	"POST /api/v1/users/me/export",
}

func TestOutpostRefused_CoversEveryRoute(t *testing.T) {
	routes := allRoutes(t)
	for r := range outpostRefused {
		if !slices.Contains(routes, r) {
			t.Errorf("outpostRefused has %q, which is not a route", r)
		}
	}
	about := regexp.MustCompile(`^(POST|PUT|PATCH|DELETE) /api/v1/(auth|users/me|profiles|invites/accept)(/|$)`)
	for _, r := range routes {
		if about.MatchString(r) && !outpostRefused[r] && !slices.Contains(outpostAllowed, r) {
			t.Errorf("%s: add it to outpostRefused, or to outpostAllowed if it works on an outpost", r)
		}
	}
}

func TestOutpostRefused_InTheRouter(t *testing.T) {
	for _, outpost := range []bool{true, false} {
		router, _, tok := newTestRouterWith(t, t.TempDir(), func(h *Handlers) {
			fillHandlers(h)
			h.Outpost = nil
			if outpost {
				h.Outpost = &v1.OutpostHandler{}
			}
		})
		for route := range outpostRefused {
			method, path, _ := strings.Cut(route, " ")
			req := httptest.NewRequest(method, strings.ReplaceAll(path, "{id}", "x"), strings.NewReader("{}"))
			req.Header.Set("Authorization", "Bearer "+tok)
			rec := httptest.NewRecorder()
			func() {
				defer func() { _ = recover() }() // the empty handler was reached
				router.ServeHTTP(rec, req)
			}()
			refused := rec.Code == http.StatusConflict && strings.Contains(rec.Body.String(), "ON_MAIN_SERVER")
			if refused != outpost && rec.Code != http.StatusTooManyRequests {
				t.Errorf("outpost %v: %s: %d %s", outpost, route, rec.Code, rec.Body)
			}
		}
	}
}
