package api

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	v1 "github.com/onscreen/onscreen/internal/api/v1"
)

// GET /fs/browse opens whatever path it is given; on Windows a UNC path makes
// the server authenticate to that SMB host. CSRFGuard lets GETs through and
// the access cookie is SameSite=Lax, so a link on another site (or a sibling
// subdomain) carried an admin's cookie straight to it. A cookie-authenticated
// browse is refused unless the browser says it came from OnScreen's own
// origin (or sends no Sec-Fetch-Site); Bearer clients are unaffected.
func TestRouter_FSBrowseRefusesCrossSiteCookie(t *testing.T) {
	router, _, tok := newTestRouterWith(t, t.TempDir(), func(h *Handlers) {
		h.FS = v1.NewFSHandler()
	})
	target := "/api/v1/fs/browse?path=" + url.QueryEscape(t.TempDir())

	do := func(cookie bool, bearer bool, site string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, target, nil)
		if cookie {
			req.AddCookie(&http.Cookie{Name: "onscreen_at", Value: tok})
		}
		if bearer {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		if site != "" {
			req.Header.Set("Sec-Fetch-Site", site)
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		return w
	}

	for _, site := range []string{"cross-site", "same-site"} {
		if w := do(true, false, site); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "CSRF_BLOCKED") {
			t.Errorf("cookie, Sec-Fetch-Site %s: status %d body %s; want 403 CSRF_BLOCKED", site, w.Code, w.Body.String())
		}
	}
	for _, site := range []string{"same-origin", "none", ""} {
		if w := do(true, false, site); w.Code != http.StatusOK {
			t.Errorf("cookie, Sec-Fetch-Site %q: status %d body %s; want 200", site, w.Code, w.Body.String())
		}
	}
	if w := do(false, true, "cross-site"); w.Code != http.StatusOK {
		t.Errorf("bearer, cross-site: status %d body %s; want 200", w.Code, w.Body.String())
	}
}
