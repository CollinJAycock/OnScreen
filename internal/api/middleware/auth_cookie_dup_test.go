package middleware

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// Cookies ignore ports, and a sibling subdomain can set one for the parent
// domain, so another app on the host can plant `onscreen_at` /
// `onscreen_rt` next to the real one. Browsers send the longer-path cookie
// first and r.Cookie takes the first, so the planted session silently won.
// A request carrying an auth cookie twice is refused instead.
func TestRequired_RefusesDuplicateAccessCookie(t *testing.T) {
	tm := testTokenMaker(t)
	a := NewAuthenticator(tm)
	reached := false
	h := a.Required(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached = true }))

	req := httptest.NewRequest("GET", "/api/v1/hub", nil)
	// The planted cookie first, the way a browser orders a longer path.
	req.Header.Set("Cookie", "onscreen_at="+issueTestToken(t, tm, false)+"; onscreen_at="+issueTestToken(t, tm, true))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if reached {
		t.Fatal("a request with two onscreen_at cookies reached the handler")
	}
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
	var env struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &env)
	if env.Error.Code != "AUTH_COOKIE_CONFLICT" {
		t.Errorf("code = %q, want AUTH_COOKIE_CONFLICT", env.Error.Code)
	}
}

// The duplicate must not be read on the ?token= asset path either.
func TestRequiredAllowQueryToken_RefusesDuplicateAccessCookie(t *testing.T) {
	tm := testTokenMaker(t)
	a := NewAuthenticator(tm)
	reached := false
	h := a.RequiredAllowQueryToken(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached = true }))
	req := httptest.NewRequest("GET", "/artwork/x", nil)
	req.Header.Add("Cookie", "onscreen_at="+issueTestToken(t, tm, false))
	req.Header.Add("Cookie", "onscreen_at="+issueTestToken(t, tm, false))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if reached || rec.Code != http.StatusBadRequest {
		t.Fatalf("reached=%v status=%d, want refused with 400", reached, rec.Code)
	}
}

// On the sign-in routes (Optional) a duplicate is read as no session, so the
// user can still sign in.
func TestOptional_DuplicateAccessCookieIsAnonymous(t *testing.T) {
	tm := testTokenMaker(t)
	a := NewAuthenticator(tm)
	var sawClaims, reached bool
	h := a.Optional(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		reached = true
		sawClaims = ClaimsFromContext(r.Context()) != nil
	}))
	req := httptest.NewRequest("POST", "/api/v1/auth/login", nil)
	req.Header.Set("Cookie", "onscreen_at="+issueTestToken(t, tm, true)+"; onscreen_at="+issueTestToken(t, tm, false))
	h.ServeHTTP(httptest.NewRecorder(), req)
	if !reached || sawClaims {
		t.Fatalf("reached=%v claims=%v, want reached with no claims", reached, sawClaims)
	}
}

func TestAuthCookie(t *testing.T) {
	req := httptest.NewRequest("GET", "/", nil)
	if v, err := AuthCookie(req, "onscreen_rt"); v != "" || err != nil {
		t.Errorf("absent: %q %v", v, err)
	}
	req.Header.Set("Cookie", "other=1; onscreen_rt=abc")
	if v, err := AuthCookie(req, "onscreen_rt"); v != "abc" || err != nil {
		t.Errorf("single: %q %v", v, err)
	}
	req.Header.Set("Cookie", "onscreen_rt=planted; other=1; onscreen_rt=abc")
	if _, err := AuthCookie(req, "onscreen_rt"); err != ErrDuplicateAuthCookie {
		t.Errorf("duplicate: err = %v, want ErrDuplicateAuthCookie", err)
	}
}
