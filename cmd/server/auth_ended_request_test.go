package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2/server"
	"github.com/google/uuid"
	"golang.org/x/crypto/bcrypt"

	v1 "github.com/onscreen/onscreen/internal/api/v1"
	"github.com/onscreen/onscreen/internal/db/gen"
)

// A client that ends its side of the connection right after sending ends the
// request's context as well, but it still gets the answer. Failures used to be
// recorded on that context, so none of them was counted: whoever hung up in
// time could guess passwords for ever, held back only by the reservations of
// the attempts under way, which lapse after a minute.

// leavingDB is challengeFakeDB for a client that hangs up while its password is
// being checked: once the user has been looked up, left runs. Like a real
// database it answers nothing on a context that has ended.
type leavingDB struct {
	*challengeFakeDB
	left func()
}

func (d *leavingDB) GetUser(ctx context.Context, id uuid.UUID) (gen.User, error) {
	if err := ctx.Err(); err != nil {
		return gen.User{}, err
	}
	defer d.left()
	return d.challengeFakeDB.GetUser(ctx, id)
}

func (d *leavingDB) GetUserByUsername(ctx context.Context, name string) (gen.User, error) {
	if err := ctx.Err(); err != nil {
		return gen.User{}, err
	}
	defer d.left()
	return d.challengeFakeDB.GetUserByUsername(ctx, name)
}

func (d *leavingDB) CreateSession(ctx context.Context, arg gen.CreateSessionParams) (gen.Session, error) {
	if err := ctx.Err(); err != nil {
		return gen.Session{}, err
	}
	return d.challengeFakeDB.CreateSession(ctx, arg)
}

func (d *leavingDB) ConsumeTOTPRecoveryCode(ctx context.Context, arg gen.ConsumeTOTPRecoveryCodeParams) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	return d.challengeFakeDB.ConsumeTOTPRecoveryCode(ctx, arg)
}

type leavingFixture struct {
	*stepUpFixture
	db  *leavingDB
	log *bytes.Buffer
}

func newLeavingFixture(t *testing.T) *leavingFixture {
	t.Helper()
	f, db := newChallengeFixture(t)
	l := &leavingFixture{stepUpFixture: f, db: &leavingDB{challengeFakeDB: db, left: func() {}}, log: &bytes.Buffer{}}
	f.svc.db = l.db
	f.svc.loginSleep = func(context.Context, time.Duration) {}
	f.svc.logger = slog.New(slog.NewTextHandler(l.log, &slog.HandlerOptions{
		ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
			if a.Key == slog.TimeKey {
				return slog.Attr{}
			}
			return a
		},
	}))
	return l
}

// When a client hangs up, if it does.
const (
	stays         = "stays"
	atLookup      = "leaves when the user has been looked up"
	betweenLimits = "leaves while the first limit is checked"
	inPassword    = "leaves while the password is checked"
	afterCode     = "leaves once the code has been compared"
)

// request returns the context of one request whose client hangs up at when.
func (l *leavingFixture) request(t *testing.T, when string) context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	l.db.left = func() {}
	l.svc.now = func() time.Time { return *l.clock }
	l.mr.Server().SetPreHook(nil)
	switch when {
	case atLookup:
		l.db.left = cancel
	case betweenLimits:
		// Signing in reserves a slot under two limits, one after the other.
		l.mr.Server().SetPreHook(func(*server.Peer, string, ...string) bool { cancel(); return false })
	case inPassword:
		// A step-up holds its slot from just before the password is compared,
		// which takes some milliseconds.
		go func() {
			for ctx.Err() == nil && !l.mr.Exists(stepUpFailureKey(l.userID)+":pending") {
				time.Sleep(50 * time.Microsecond)
			}
			cancel()
		}()
	case afterCode:
		// The clock is read to compare an authenticator code.
		l.svc.now = func() time.Time { cancel(); return *l.clock }
	}
	return ctx
}

func (l *leavingFixture) misses(t *testing.T, key string) int {
	t.Helper()
	n, err := l.svc.rateLimiter.Failures(context.Background(), key)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// aMinuteLater lets the reservations lapse, so only counted failures are left.
func (l *leavingFixture) aMinuteLater() { l.mr.FastForward(61 * time.Second) }

func TestEndedRequest_SignInPasswordsCount(t *testing.T) {
	l := newLeavingFixture(t)
	for i := range v1.MaxLoginFailuresPerSource {
		if _, err := l.svc.LoginLocal(l.request(t, atLookup), "alice", "wrong"); err == nil || errors.Is(err, v1.ErrLoginThrottled) {
			t.Fatalf("attempt %d: got %v, want a wrong password", i, err)
		}
	}
	l.aMinuteLater()
	if _, err := l.svc.LoginLocal(l.request(t, stays), "alice", stepUpPassword); !errors.Is(err, v1.ErrLoginThrottled) {
		t.Fatalf("after %d wrong passwords: got %v, want the lockout", v1.MaxLoginFailuresPerSource, err)
	}
}

func TestEndedRequest_SignInCodesCount(t *testing.T) {
	l := newLeavingFixture(t)
	challenge := l.login(t)
	for i := range MaxTOTPFailuresPerUser {
		if _, err := l.svc.VerifyTOTPLogin(l.request(t, afterCode), challenge, "000000"); !errors.Is(err, v1.ErrBadTOTPCode) {
			t.Fatalf("attempt %d: got %v, want a wrong code", i, err)
		}
	}
	if a, b := l.misses(t, loginTOTPFailureKey(l.userID)), l.misses(t, totpDailyKey(l.userID)); a != MaxTOTPFailuresPerUser || b != MaxTOTPFailuresPerUser {
		t.Errorf("counted %d and %d, want %d", a, b, MaxTOTPFailuresPerUser)
	}
	l.aMinuteLater()
	_, err := l.svc.VerifyTOTPLogin(l.request(t, stays), challenge, l.code(t))
	var fe *v1.TOTPFailedError
	if !errors.As(err, &fe) || !fe.Locked {
		t.Fatalf("right code after %d wrong ones: got %v, want the lockout", MaxTOTPFailuresPerUser, err)
	}
}

// Every refused step-up counts once and leaves the same trace, whatever was
// wrong and whenever the client left: neither the answer nor the log nor the
// moment the cap is hit may tell a stolen session that the password was right.
func TestEndedRequest_StepUpsCountAlike(t *testing.T) {
	attempts := []struct{ name, password, code string }{
		{"wrong password", "hunter2", "000000"},
		{"right password, wrong authenticator code", stepUpPassword, "000000"},
		{"right password, wrong recovery code", stepUpPassword, "ZZZZZ-ZZZZZ"},
		{"right password, no code", stepUpPassword, ""},
	}
	slowHash, err := bcrypt.GenerateFromPassword([]byte(stepUpPassword), 8)
	if err != nil {
		t.Fatal(err)
	}
	slow := string(slowHash)
	for _, when := range []string{stays, inPassword, afterCode} {
		for _, spent := range []bool{false, true} {
			for _, a := range attempts {
				t.Run(fmt.Sprintf("%s/%s/day's budget spent=%v", when, a.name, spent), func(t *testing.T) {
					l := newLeavingFixture(t)
					if when == inPassword {
						u := l.stepUpFixture.db.users[l.userID]
						u.PasswordHash = &slow
						l.stepUpFixture.db.users[l.userID] = u
					}
					if spent {
						for range MaxTOTPFailuresPerDay {
							l.svc.recordTOTPDailyFailure(context.Background(), l.userID)
						}
					}
					for i := range MaxTOTPFailuresPerUser {
						if err := l.svc.VerifyReauth(l.request(t, when), l.userID, a.password, a.code); err == nil {
							t.Fatalf("attempt %d passed", i)
						}
						if n := l.misses(t, stepUpFailureKey(l.userID)); n != i+1 {
							t.Fatalf("after attempt %d: %d counted", i+1, n)
						}
					}
					if l.log.Len() != 0 {
						t.Errorf("logged:\n%s", l.log.String())
					}
					l.aMinuteLater()
					if err := l.svc.VerifyReauth(l.request(t, stays), l.userID, stepUpPassword, l.code(t)); !errors.Is(err, errStepUpLocked) {
						t.Fatalf("right password and code after %d refusals: got %v, want the lockout", MaxTOTPFailuresPerUser, err)
					}
				})
			}
		}
	}
}

// A code that was compared counts for the day too.
func TestEndedRequest_StepUpCodesCountForTheDay(t *testing.T) {
	l := newLeavingFixture(t)
	if err := l.svc.VerifyReauth(l.request(t, afterCode), l.userID, stepUpPassword, "000000"); err == nil {
		t.Fatal("wrong code passed")
	}
	if n := l.misses(t, totpDailyKey(l.userID)); n != 1 {
		t.Errorf("daily count = %d, want 1", n)
	}
}

// What can't hold a slot isn't checked: a request that ends before it has one is
// refused even with the right password and code, and nothing is counted. It is no
// lockout either, which the audit log would show as somebody guessing.
func TestEndedRequest_NothingIsCheckedWithoutASlot(t *testing.T) {
	l := newLeavingFixture(t)
	challenge := l.login(t)
	l.log.Reset()
	if err := l.svc.VerifyReauth(l.request(t, atLookup), l.userID, stepUpPassword, l.code(t)); err == nil {
		t.Error("step-up passed without a slot")
	}
	if err := l.svc.DisableTOTP(l.request(t, atLookup), l.userID, l.code(t)); err == nil || l.stepUpFixture.db.totpOff {
		t.Errorf("two-factor was turned off without a slot (%v)", err)
	}
	ended, cancel := context.WithCancel(context.Background())
	cancel()
	if err := l.svc.reserveTOTPDaily(ended, l.userID, "000000"); !errors.Is(err, context.Canceled) {
		t.Errorf("daily budget: got %v; an authenticator code may not be checked without a slot in it", err)
	}
	for when, ctx := range map[string]context.Context{"at once": ended, betweenLimits: l.request(t, betweenLimits)} {
		if _, err := l.svc.LoginLocal(ctx, "alice", stepUpPassword); !errors.Is(err, context.Canceled) || errors.Is(err, v1.ErrLoginThrottled) {
			t.Errorf("sign-in, %s: got %v, want only that the request has ended", when, err)
		}
	}
	var lockout *v1.TOTPFailedError
	for _, when := range []string{atLookup, betweenLimits} {
		if _, err := l.svc.VerifyTOTPLogin(l.request(t, when), challenge, l.code(t)); !errors.Is(err, context.Canceled) || errors.As(err, &lockout) {
			t.Errorf("sign-in, second step, %s: got %v, want only that the request has ended", when, err)
		}
	}
	if strings.Contains(l.log.String(), "throttle hit") || strings.Contains(l.log.String(), "cap hit") {
		t.Errorf("logged as a lockout:\n%s", l.log.String())
	}
	if a, b := l.misses(t, stepUpFailureKey(l.userID)), l.misses(t, totpDailyKey(l.userID)); a != 0 || b != 0 {
		t.Errorf("counted %d and %d, want 0", a, b)
	}
	// A code that had been compared would be spent now, and the sign-in with it.
	if _, err := l.svc.VerifyTOTPLogin(l.request(t, stays), challenge, l.code(t)); err != nil {
		t.Errorf("the same code afterwards: %v", err)
	}
}

// The daily cap is said in the log at sign-in, where the password is known to
// be right, and only when it was the cap.
func TestDailyCap_LoggedAtSignInOnly(t *testing.T) {
	const line = "daily TOTP cap hit"
	l := newLeavingFixture(t)
	challenge := l.login(t)
	for range MaxTOTPFailuresPerDay {
		l.svc.recordTOTPDailyFailure(context.Background(), l.userID)
	}
	_ = l.svc.VerifyReauth(l.request(t, stays), l.userID, stepUpPassword, "000000")
	if strings.Contains(l.log.String(), line) {
		t.Errorf("step-up logged it:\n%s", l.log.String())
	}
	if _, err := l.svc.VerifyTOTPLogin(l.request(t, stays), challenge, "000000"); err == nil || !strings.Contains(l.log.String(), line) {
		t.Errorf("sign-in: err %v, log:\n%s", err, l.log.String())
	}
}

// The same over a real connection: the client closes its sending side and reads
// the answer.
func TestHalfClosedConnection_PasswordsCount(t *testing.T) {
	l := newLeavingFixture(t)
	lookedUp := make(chan struct{})
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		l.db.left = func() {}
		if r.Header.Get("X-Test") == "leaves" {
			// The attempt holds its slot: let the client close its side, and go
			// on when the server has noticed.
			l.db.left = func() {
				lookedUp <- struct{}{}
				select {
				case <-r.Context().Done():
				case <-time.After(5 * time.Second):
					t.Error("the server didn't notice that the client had closed its side")
				}
			}
		}
		v1.NewAuthHandler(l.svc, l.svc.logger).Login(w, r)
	})
	srv := httptest.NewServer(h)
	defer srv.Close()
	post := func(password string, leave bool) int {
		t.Helper()
		c, err := net.Dial("tcp", strings.TrimPrefix(srv.URL, "http://"))
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		body, mark := `{"username":"alice","password":"`+password+`"}`, "stays"
		if leave {
			mark = "leaves"
		}
		fmt.Fprintf(c, "POST / HTTP/1.1\r\nHost: x\r\nX-Test: %s\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", mark, len(body), body)
		if leave {
			<-lookedUp
			_ = c.(*net.TCPConn).CloseWrite()
		}
		_ = c.SetReadDeadline(time.Now().Add(10 * time.Second))
		resp, err := http.ReadResponse(bufio.NewReader(c), nil)
		if err != nil {
			t.Fatalf("no answer: %v", err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	if got := post(stepUpPassword, false); got != http.StatusOK {
		t.Fatalf("right password: %d", got)
	}
	for i := range v1.MaxLoginFailuresPerSource {
		if got := post("wrong", true); got != http.StatusUnauthorized {
			t.Fatalf("attempt %d: %d, want 401", i, got)
		}
	}
	l.aMinuteLater()
	if got := post(stepUpPassword, false); got != http.StatusUnauthorized {
		t.Fatalf("right password after %d wrong ones from a client that hangs up: %d, want 401", v1.MaxLoginFailuresPerSource, got)
	}
}
