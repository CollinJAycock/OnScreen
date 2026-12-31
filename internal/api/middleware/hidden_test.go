package middleware

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/auth"
)

type oneKey struct{ user uuid.UUID }

func (k oneKey) ResolveAPIKey(context.Context, string) (APIKeyIdentity, error) {
	return APIKeyIdentity{KeyID: k.user, UserID: k.user, BlockedLabels: []string{"private"}}, nil
}
func (k oneKey) APIKeyState(context.Context, uuid.UUID, uuid.UUID) (int64, bool, error) {
	return 0, true, nil
}
func (k oneKey) TouchAPIKey(context.Context, uuid.UUID) error { return nil }

// What is hidden right now is hidden from every kind of credential, and no longer when it
// is back.
func TestWithHidden(t *testing.T) {
	maker, err := auth.NewTokenMaker(auth.DeriveKey32("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	offline := true
	a := NewAuthenticator(maker).WithAPIKeys(oneKey{uuid.New()}).WithHidden(func() []string {
		if offline {
			return []string{"away"}
		}
		return nil
	})
	token, err := maker.IssueAccessToken(auth.Claims{UserID: uuid.New(), Username: "anna"})
	if err != nil {
		t.Fatal(err)
	}
	asset, err := maker.IssueAssetToken(auth.Claims{UserID: uuid.New(), Username: "anna"})
	if err != nil {
		t.Fatal(err)
	}
	var blocked []string
	show := http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		blocked = ClaimsFromContext(r.Context()).LabelFilter().Blocked
	})
	for name, c := range map[string]struct {
		through http.Handler
		set     func(r *http.Request)
	}{
		"bearer":     {a.Required(show), func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+token) }},
		"cookie":     {a.Required(show), func(r *http.Request) { r.AddCookie(&http.Cookie{Name: "onscreen_at", Value: token}) }},
		"in a url":   {a.RequiredAllowQueryToken(show), func(r *http.Request) { r.URL.RawQuery = "token=" + asset }},
		"optional":   {a.Optional(show), func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+token) }},
		"an API key": {a.Required(show), func(r *http.Request) { r.Header.Set("X-Api-Key", "osk_0123456789abcdef0123456789abcdef0123456789a") }},
	} {
		for _, offline = range []bool{true, false} {
			blocked = []string{"nobody came through"}
			r := httptest.NewRequest(http.MethodGet, "/", nil)
			c.set(r)
			w := httptest.NewRecorder()
			c.through.ServeHTTP(w, r)
			if slices.Contains(blocked, "away") != offline || slices.Contains(blocked, "nobody came through") {
				t.Errorf("%s, offline %v: %d, blocked %v", name, offline, w.Code, blocked)
			}
		}
	}
}
