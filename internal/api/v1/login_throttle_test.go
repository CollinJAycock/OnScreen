package v1

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/go-ldap/ldap/v3"
	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/audit"
	"github.com/onscreen/onscreen/internal/db/gen"
	"github.com/onscreen/onscreen/internal/testvalkey"
	"github.com/onscreen/onscreen/internal/valkey"
)

func withLoginSource(t *testing.T, ip string) context.Context {
	t.Helper()
	a := netip.MustParseAddr(ip)
	return WithSessionClient(context.Background(), SessionClient{IP: &a})
}

func newTestFailureCounter(t *testing.T) *valkey.RateLimiter {
	t.Helper()
	return valkey.NewRateLimiter(testvalkey.New(t), slog.New(slog.NewTextHandler(io.Discard, nil)), nil)
}

// passwordLDAPConn binds the service account with anything and a user DN only
// with the password "right".
type passwordLDAPConn struct{ fakeLDAPConn }

func (c *passwordLDAPConn) Bind(dn, pw string) error {
	if strings.HasPrefix(dn, "uid=") && pw != "right" {
		return &ldap.Error{ResultCode: ldap.LDAPResultInvalidCredentials}
	}
	return nil
}

// The LDAP sign-in had the same per-username lockout: any anonymous client
// could keep a directory user out by failing ten times every 15 minutes.
func TestLDAPLogin_StrangerCannotLockOwnerOut(t *testing.T) {
	dn := "uid=alice,ou=people,dc=ex,dc=com"
	conn := &passwordLDAPConn{fakeLDAPConn{searchOut: &ldap.SearchResult{Entries: []*ldap.Entry{
		userEntry(dn, "alice", "a@ex.com"),
	}}}}
	db := &mockLDAPDB{dnUser: gen.User{ID: uuid.New(), Username: "alice"}}
	svc := NewLDAPAuthService(&fakeLDAPSettings{cfg: validLDAPCfg()}, &fakeLDAPDialer{conn: conn}, db, fakeIssueTokens, slog.Default()).
		WithThrottle(newTestFailureCounter(t))
	svc.sleep = func(context.Context, time.Duration) {}

	attacker := withLoginSource(t, "2001:db8:66:1::5")
	for i := 0; i < MaxLoginFailuresPerSource; i++ {
		if _, err := svc.LoginLDAP(attacker, "alice", "wrong"); !errors.Is(err, ErrLDAPInvalidCredentials) || errors.Is(err, ErrLoginThrottled) {
			t.Fatalf("attempt %d: got %v, want a plain invalid-credentials failure", i, err)
		}
	}
	// Another address in the attacker's /48 is refused before any bind...
	_, err := svc.LoginLDAP(withLoginSource(t, "2001:db8:66:2::99"), "alice", "right")
	if !errors.Is(err, ErrLoginThrottled) || !errors.Is(err, ErrLDAPInvalidCredentials) {
		t.Fatalf("same /48 after the cap: got %v, want a throttled invalid-credentials error", err)
	}
	// ...while the owner, elsewhere, signs in.
	if _, err := svc.LoginLDAP(withLoginSource(t, "203.0.113.7"), "alice", "right"); err != nil {
		t.Fatalf("owner from another network: %v", err)
	}
}

// The LDAP throttle was keyed by the raw lowercased name, and its WARN lines
// logged that key: what people type in the username box is now and then
// their password. It is keyed by the peppered hash now, as local sign-in is.
func TestLDAPLogin_ThrottleNeverLogsTheName(t *testing.T) {
	dn := "uid=alice,ou=people,dc=ex,dc=com"
	conn := &passwordLDAPConn{fakeLDAPConn{searchOut: &ldap.SearchResult{Entries: []*ldap.Entry{
		userEntry(dn, "alice", "a@ex.com"),
	}}}}
	var logs strings.Builder
	logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	db := &mockLDAPDB{dnUser: gen.User{ID: uuid.New(), Username: "alice"}}
	svc := NewLDAPAuthService(&fakeLDAPSettings{cfg: validLDAPCfg()}, &fakeLDAPDialer{conn: conn}, db, fakeIssueTokens, logger).
		WithThrottle(newTestFailureCounter(t)).
		WithUsernamePepper([]byte("pepper"))
	svc.sleep = func(context.Context, time.Duration) {}

	const typed = "Correct-Horse-Battery"
	src := withLoginSource(t, "198.51.100.4")
	for i := 0; i <= MaxLoginFailuresPerSource; i++ {
		_, _ = svc.LoginLDAP(src, typed, "wrong")
	}
	out := logs.String()
	if !strings.Contains(out, "login throttle hit") {
		t.Fatalf("expected a throttle log line, got:\n%s", out)
	}
	if strings.Contains(strings.ToLower(out), strings.ToLower(typed)) {
		t.Errorf("the attempted name reached the log:\n%s", out)
	}
}

func TestLoginDelay_GrowsAndIsBounded(t *testing.T) {
	if d := loginDelay(loginDelayFreeFailures); d != 0 {
		t.Errorf("delay for %d failures = %v, want none", loginDelayFreeFailures, d)
	}
	if a, b := loginDelay(loginDelayFreeFailures+1), loginDelay(loginDelayFreeFailures+4); !(a > 0 && b > a) {
		t.Errorf("delay should grow: %v then %v", a, b)
	}
	if d := loginDelay(MaxLoginFailuresPerAccount); d != loginDelayMax {
		t.Errorf("delay at the account cap = %v, want the %v ceiling", d, loginDelayMax)
	}
}

// A throttled sign-in is audited as such (not as one more wrong password), so
// an operator can see the account is under attack; the client still gets the
// ordinary wrong-credentials answer.
func TestLogin_ThrottleIsAudited(t *testing.T) {
	svc := &mockAuthService{loginErr: &LoginThrottledError{Scope: "account"}}
	capture := &auditCapture{ch: make(chan gen.InsertAuditLogParams, 4)}
	h := newAuthHandler(svc).WithAudit(audit.New(capture, slog.Default()))

	req := httptest.NewRequest("POST", "/api/v1/auth/login",
		strings.NewReader(`{"username":"admin","password":"x"}`))
	req.RemoteAddr = "203.0.113.7:51234"
	rec := httptest.NewRecorder()
	h.Login(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status: got %d, want 401", rec.Code)
	}
	p, detail := awaitAudit(t, capture.ch)
	if p.Action != audit.ActionLoginThrottled {
		t.Errorf("action = %q, want %q", p.Action, audit.ActionLoginThrottled)
	}
	if detail["scope"] != "account" {
		t.Errorf("detail.scope = %v, want account", detail["scope"])
	}
	if p.Target == nil || *p.Target != "admin" {
		t.Errorf("target = %v, want the attempted name", p.Target)
	}
}

// A failed second factor used to leave no audit row at all; neither did a
// correct password that stopped at the TOTP step. Both are now recorded.
func TestTOTPVerify_FailureIsAudited(t *testing.T) {
	uid := uuid.New()
	svc := &mockTOTPService{verifyErr: &TOTPFailedError{UserID: uid, Username: "alice", Locked: true}}
	capture := &auditCapture{ch: make(chan gen.InsertAuditLogParams, 4)}
	h := newTOTPHandler(svc).WithAudit(audit.New(capture, slog.Default()))

	rec := httptest.NewRecorder()
	req := totpReq("POST", "/auth/totp/verify", `{"login_challenge_token":"c","code":"123456"}`, false)
	req.RemoteAddr = "203.0.113.7:4000"
	h.Verify(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", rec.Code)
	}
	p, detail := awaitAudit(t, capture.ch)
	if p.Action != audit.ActionTOTPFailed {
		t.Errorf("action = %q, want %q", p.Action, audit.ActionTOTPFailed)
	}
	if !p.UserID.Valid || uuid.UUID(p.UserID.Bytes) != uid || p.Target == nil || *p.Target != "alice" {
		t.Errorf("user/target = %v/%v, want alice", p.UserID, p.Target)
	}
	if detail["locked"] != true {
		t.Errorf("detail.locked = %v, want true", detail["locked"])
	}
	if _, ok := detail["secret_unreadable"]; ok {
		t.Errorf("detail = %v, want no secret_unreadable", detail)
	}

	// A code the server couldn't check, for want of the right SECRET_KEY, says
	// so: this row is not somebody guessing.
	svc.verifyErr = &TOTPFailedError{UserID: uid, Username: "alice", SecretUnreadable: true}
	h.Verify(httptest.NewRecorder(), totpReq("POST", "/auth/totp/verify", `{"login_challenge_token":"c","code":"123456"}`, false))
	if p, detail := awaitAudit(t, capture.ch); p.Action != audit.ActionTOTPFailed || detail["secret_unreadable"] != true || detail["locked"] != false {
		t.Errorf("action %q, detail %v, want %q with secret_unreadable", p.Action, detail, audit.ActionTOTPFailed)
	}

	// A bad challenge names nobody, so it isn't audited.
	svc.verifyErr = ErrInvalidTOTPChallenge
	h.Verify(httptest.NewRecorder(), totpReq("POST", "/auth/totp/verify", `{"login_challenge_token":"c","code":"1"}`, false))
	assertNoAudit(t, capture.ch)
}

func TestLogin_PasswordStepBeforeTOTPIsAudited(t *testing.T) {
	uid := uuid.New()
	svc := &mockAuthService{loginResult: &TokenPair{TOTPRequired: true, LoginChallengeToken: "c", UserID: uid, Username: "alice"}}
	capture := &auditCapture{ch: make(chan gen.InsertAuditLogParams, 4)}
	h := newAuthHandler(svc).WithAudit(audit.New(capture, slog.Default()))

	req := httptest.NewRequest("POST", "/api/v1/auth/login", strings.NewReader(`{"username":"alice","password":"pw"}`))
	h.Login(httptest.NewRecorder(), req)
	p, _ := awaitAudit(t, capture.ch)
	if p.Action != audit.ActionLoginTOTPPending || !p.UserID.Valid || uuid.UUID(p.UserID.Bytes) != uid {
		t.Errorf("audit = %q for %v, want %q for alice", p.Action, p.UserID, audit.ActionLoginTOTPPending)
	}
}

func TestLDAPLogin_ThrottleIsAudited(t *testing.T) {
	svc := &stubLDAPAuthSvc{err: errors.Join(ErrLDAPInvalidCredentials, &LoginThrottledError{Scope: "source"})}
	capture := &auditCapture{ch: make(chan gen.InsertAuditLogParams, 4)}
	h := NewLDAPHandler(&fakeLDAPSettings{}, svc, slog.Default()).WithAudit(audit.New(capture, slog.Default()))

	rec := postLDAPLogin(h, map[string]string{"username": "alice", "password": "pw"})
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status: got %d, want 401", rec.Code)
	}
	p, detail := awaitAudit(t, capture.ch)
	if p.Action != audit.ActionLoginThrottled || detail["scope"] != "source" || detail["method"] != "ldap" {
		t.Errorf("audit = %q %v, want %q with scope source, method ldap", p.Action, detail, audit.ActionLoginThrottled)
	}
}
