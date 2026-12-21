package v1

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"
)

// refreshRecordingSvc records every token the handler hands the service.
type refreshRecordingSvc struct {
	*mockAuthService
	refreshed []string
	revoked   []string
}

func (s *refreshRecordingSvc) Refresh(ctx context.Context, tok string) (*TokenPair, error) {
	s.refreshed = append(s.refreshed, tok)
	return s.mockAuthService.Refresh(ctx, tok)
}

func (s *refreshRecordingSvc) Logout(_ context.Context, tok string) error {
	s.revoked = append(s.revoked, tok)
	return nil
}

// Another app on the host (another port, or a sibling subdomain using the
// parent domain) can plant `onscreen_rt=<attacker's token>;
// Path=/api/v1/auth/refresh`. The browser sends it first and the next
// same-origin refresh silently switched the web app to the attacker's
// account — CSRFGuard can't see it, the request is same-origin. A refresh
// carrying the cookie twice is now refused.
func TestRefresh_RefusesDuplicateRefreshCookie(t *testing.T) {
	svc := &refreshRecordingSvc{mockAuthService: &mockAuthService{refreshResult: &TokenPair{AccessToken: "a", RefreshToken: "r"}}}
	h := NewAuthHandler(svc, nil)

	req := httptest.NewRequest("POST", "/api/v1/auth/refresh", nil)
	req.Header.Set("Cookie", "onscreen_rt=ATTACKER; onscreen_rt=REAL")
	rec := httptest.NewRecorder()
	h.Refresh(rec, req)

	if len(svc.refreshed) != 0 {
		t.Fatalf("refreshed %v; a duplicate refresh cookie must not be spent", svc.refreshed)
	}
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "AUTH_COOKIE_CONFLICT") {
		t.Fatalf("status %d body %s, want 400 AUTH_COOKIE_CONFLICT", rec.Code, rec.Body.String())
	}
	if got := rec.Result().Cookies(); len(got) != 0 {
		t.Errorf("set cookies %v; the refusal must not touch the session cookies", got)
	}

	// A body token (bearer-mode clients) doesn't read the cookies at all.
	req = httptest.NewRequest("POST", "/api/v1/auth/refresh", strings.NewReader(`{"refresh_token":"BODY"}`))
	req.Header.Set("Cookie", "onscreen_rt=ATTACKER; onscreen_rt=REAL")
	rec = httptest.NewRecorder()
	h.Refresh(rec, req)
	if rec.Code != http.StatusOK || len(svc.refreshed) != 1 || svc.refreshed[0] != "BODY" {
		t.Fatalf("body refresh: status %d refreshed %v", rec.Code, svc.refreshed)
	}
}

// Signing out with two refresh cookies revokes both: the user's real session
// ends, and ending the planted one costs nobody but its owner.
func TestLogout_DuplicateRefreshCookiesRevokesEach(t *testing.T) {
	svc := &refreshRecordingSvc{mockAuthService: &mockAuthService{}}
	h := NewAuthHandler(svc, nil)
	req := httptest.NewRequest("POST", "/api/v1/auth/logout", nil)
	req.Header.Set("Cookie", "onscreen_rt=ATTACKER; onscreen_rt=REAL")
	rec := httptest.NewRecorder()
	h.Logout(rec, req)
	sort.Strings(svc.revoked)
	if len(svc.revoked) != 2 || svc.revoked[0] != "ATTACKER" || svc.revoked[1] != "REAL" {
		t.Fatalf("revoked %v, want both presented tokens", svc.revoked)
	}
	if rec.Code != http.StatusNoContent {
		t.Errorf("status = %d, want 204", rec.Code)
	}
}
