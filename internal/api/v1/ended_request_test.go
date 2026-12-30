package v1

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/api/middleware"
	"github.com/onscreen/onscreen/internal/auth"
)

// leavingUserService refuses every password and PIN, and the client hangs up
// while it is being checked.
type leavingUserService struct {
	mockUserService
	left func()
}

func (s *leavingUserService) ChangePassword(context.Context, uuid.UUID, string, string) error {
	s.left()
	return ErrInvalidCredentials
}

func (s *leavingUserService) VerifyPIN(context.Context, uuid.UUID, uuid.UUID, string) (*PINSwitchResult, error) {
	s.left()
	return nil, ErrInvalidCredentials
}

// A wrong password or PIN counts even if the client doesn't wait for the
// answer; otherwise a stolen session could try all 10,000 PINs of a profile.
func TestEndedRequest_PasswordChangeAndPINCount(t *testing.T) {
	caller := &auth.Claims{UserID: uuid.New(), SessionID: uuid.New()}
	profile := uuid.New().String()
	pin := `{"user_id":"` + profile + `","pin":"9999"}`
	for _, c := range []struct {
		name  string
		limit int
		key   string
		call  func(*UserHandler) http.HandlerFunc
		req   func() *http.Request
	}{
		{"password change", passwordChangeMaxFailures, "ratelimit:pwchange:" + caller.UserID.String(),
			func(h *UserHandler) http.HandlerFunc { return h.ChangePassword },
			func() *http.Request { return changePasswordRequest(caller, goodPasswordChange) }},
		{"PIN switch", pinSwitchMaxFailures, "ratelimit:pinswitch:" + caller.UserID.String() + ":" + profile,
			func(h *UserHandler) http.HandlerFunc { return h.PINSwitch },
			func() *http.Request {
				req := httptest.NewRequest("POST", "/api/v1/auth/pin-switch", strings.NewReader(pin))
				return req.WithContext(middleware.WithClaims(req.Context(), caller))
			}},
	} {
		t.Run(c.name, func(t *testing.T) {
			svc, counter := &leavingUserService{}, newTestFailureCounter(t)
			h := NewUserHandler(svc).WithDB(&mockUserDB{}).
				WithTokenMaker(testTokenMaker(t), slog.New(slog.DiscardHandler)).
				WithPINThrottle(counter)
			send := func(leave bool) int {
				req := c.req()
				ctx, cancel := context.WithCancel(req.Context())
				defer cancel()
				svc.left = func() {}
				if leave {
					svc.left = cancel
				}
				rec := httptest.NewRecorder()
				c.call(h)(rec, req.WithContext(ctx))
				return rec.Code
			}
			for i := range c.limit {
				if got := send(true); got != http.StatusUnauthorized && got != http.StatusForbidden {
					t.Fatalf("attempt %d: %d, want a refusal", i, got)
				}
			}
			// The 429 alone would prove nothing: for a minute, the reservations
			// of five uncounted attempts lead to it as well.
			if n, err := counter.Failures(context.Background(), c.key); err != nil || n != c.limit {
				t.Errorf("%d counted (%v), want %d", n, err, c.limit)
			}
			if got := send(false); got != http.StatusTooManyRequests {
				t.Fatalf("after %d failures: %d, want 429", c.limit, got)
			}
		})
	}
}

// A PIN that couldn't be looked up isn't a wrong one, and a client that left
// isn't an error worth a line in the log, nor somebody who hit the limit.
func TestEndedRequest_PINNotLookedUpDoesNotCount(t *testing.T) {
	for name, counter := range map[string]FailureThrottle{
		"left before the limit was checked": newTestFailureCounter(t),
		"left after that":                   &fakeThrottle{allowed: true},
	} {
		var out strings.Builder
		h := NewUserHandler(&mockUserService{verifyPINErr: context.Canceled}).WithDB(&mockUserDB{}).
			WithTokenMaker(testTokenMaker(t), slog.New(slog.NewTextHandler(&out, nil))).WithPINThrottle(counter)
		req := pinCaller(httptest.NewRequest("POST", "/api/v1/auth/pin-switch",
			strings.NewReader(`{"user_id":"`+uuid.New().String()+`","pin":"1234"}`)))
		ctx, cancel := context.WithCancel(req.Context())
		cancel()
		h.PINSwitch(httptest.NewRecorder(), req.WithContext(ctx))
		if f, ok := counter.(*fakeThrottle); ok && f.incrCalls != 0 {
			t.Errorf("%s: counted %d failures, want 0", name, f.incrCalls)
		}
		if out.Len() != 0 {
			t.Errorf("%s: logged:\n%s", name, out.String())
		}
	}
}
