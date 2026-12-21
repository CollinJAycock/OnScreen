package v1

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/onscreen/onscreen/internal/audit"
)

// ErrLoginThrottled is the sentinel every password sign-in throttle refusal
// matches (errors.Is). The handlers audit it as auth.login_throttled and still
// answer like a wrong password, so the throttle reveals nothing on the wire.
var ErrLoginThrottled = errors.New("too many failed sign-ins; try again in 15 minutes")

// LoginThrottledError says which cap refused the attempt: "source" (this
// account from this network) or "account" (this account from everywhere).
type LoginThrottledError struct{ Scope string }

func (e *LoginThrottledError) Error() string { return ErrLoginThrottled.Error() }

// Is makes errors.Is(err, ErrLoginThrottled) hold.
func (e *LoginThrottledError) Is(target error) bool { return target == ErrLoginThrottled }

// LoginFailureCounter is the failure counter a [LoginThrottle] needs:
// FailureThrottle plus a plain read of the committed count. Satisfied by
// *valkey.RateLimiter.
type LoginFailureCounter interface {
	FailureThrottle
	Failures(ctx context.Context, key string) (int, error)
}

// Password sign-in brute-force caps.
//
// The hard cap used to be per USERNAME only, checked before the password. Any
// anonymous client could send ten wrong passwords for a known name (admin,
// or any name POST /profiles answers 409 for) every 15 minutes and the real
// owner's correct password was refused indefinitely: no new device, expired
// session or re-pair could sign in.
//
// The hard cap is now per (username, source network): an IPv4 /24 or IPv6
// /64, so rotating addresses inside one allocation doesn't reset it. Per
// username across all sources there is a higher cap that still bounds a
// botnet, and before it a growing delay: every attempt on a name under
// attack waits, the owner included, but the owner still gets in.
const (
	MaxLoginFailuresPerSource  = 10
	MaxLoginFailuresPerAccount = 50
	LoginFailureWindow         = 15 * time.Minute

	loginDelayFreeFailures = 5
	loginDelayStep         = 250 * time.Millisecond
	loginDelayMax          = 4 * time.Second
)

// LoginThrottle guards one password sign-in surface (local, LDAP).
type LoginThrottle struct {
	counter   LoginFailureCounter
	keyPrefix string
	logger    *slog.Logger
	sleep     func(context.Context, time.Duration)
}

// NewLoginThrottle builds a throttle whose keys start with keyPrefix
// ("ratelimit:auth_user"). A nil counter disables throttling (tests that
// don't wire Valkey).
func NewLoginThrottle(counter LoginFailureCounter, keyPrefix string, logger *slog.Logger) *LoginThrottle {
	if logger == nil {
		logger = slog.Default()
	}
	return &LoginThrottle{counter: counter, keyPrefix: keyPrefix, logger: logger, sleep: sleepCtx}
}

// WithSleep replaces the delay function (tests). Returns the throttle.
func (t *LoginThrottle) WithSleep(fn func(context.Context, time.Duration)) *LoginThrottle {
	if fn != nil {
		t.sleep = fn
	}
	return t
}

// LoginAttempt holds the slots one sign-in attempt reserved. Exactly one of
// Failed / Succeeded should follow; an attempt that ends in neither (an
// infrastructure error) lets its reservations age out.
type LoginAttempt struct {
	t       *LoginThrottle
	srcKey  string
	acctKey string
}

// Begin reserves a slot for an attempt on account (an opaque per-name key:
// a peppered hash, or the lowercased name). It returns a *LoginThrottledError
// when a cap is hit, and otherwise waits out the growing per-account delay
// before returning. The source network comes from the request's
// SessionClient (CaptureSessionClient on the sign-in routes).
func (t *LoginThrottle) Begin(ctx context.Context, account string) (*LoginAttempt, error) {
	if t == nil || t.counter == nil || account == "" {
		return &LoginAttempt{}, nil
	}
	a := &LoginAttempt{
		t:       t,
		acctKey: t.keyPrefix + ":" + account,
	}
	a.srcKey = a.acctKey + ":src:" + loginSource(ctx)

	// Source first: when the account cap refuses instead, the reservation this
	// leaves behind only weighs on this source, never on the shared cap.
	if ok, _ := t.counter.CheckFailures(ctx, a.srcKey, MaxLoginFailuresPerSource); !ok {
		t.logger.WarnContext(ctx, "login throttle hit", "scope", "source", "key", a.acctKey)
		return nil, &LoginThrottledError{Scope: "source"}
	}
	if ok, _ := t.counter.CheckFailures(ctx, a.acctKey, MaxLoginFailuresPerAccount); !ok {
		t.logger.WarnContext(ctx, "login throttle hit", "scope", "account", "key", a.acctKey)
		return nil, &LoginThrottledError{Scope: "account"}
	}
	if n, err := t.counter.Failures(ctx, a.acctKey); err == nil {
		if d := loginDelay(n); d > 0 {
			t.sleep(ctx, d)
		}
	}
	return a, nil
}

// Failed records a confirmed wrong credential against both caps.
func (a *LoginAttempt) Failed(ctx context.Context) {
	if a == nil || a.t == nil {
		return
	}
	a.t.counter.IncrFailure(ctx, a.srcKey, LoginFailureWindow)
	a.t.counter.IncrFailure(ctx, a.acctKey, LoginFailureWindow)
}

// Succeeded clears both counters: the owner signed in.
func (a *LoginAttempt) Succeeded(ctx context.Context) {
	if a == nil || a.t == nil {
		return
	}
	a.t.counter.ResetFailures(ctx, a.srcKey)
	a.t.counter.ResetFailures(ctx, a.acctKey)
}

// loginDelay is the wait before checking a password for an account with n
// recent failures: none for the first few (typos), then growing in steps.
func loginDelay(n int) time.Duration {
	if n <= loginDelayFreeFailures {
		return 0
	}
	d := time.Duration(n-loginDelayFreeFailures) * loginDelayStep
	if d > loginDelayMax {
		d = loginDelayMax
	}
	return d
}

// loginSource is the network an attempt came from: the IPv4 /24 or IPv6 /64
// of the trusted client address, or "unknown" when none was captured.
func loginSource(ctx context.Context) string {
	c, ok := SessionClientFromContext(ctx)
	if !ok || c.IP == nil {
		return "unknown"
	}
	addr := c.IP.WithZone("").Unmap()
	bits := 64
	if addr.Is4() {
		bits = 24
	}
	p, err := addr.Prefix(bits)
	if err != nil {
		return "unknown"
	}
	return p.String()
}

// auditLoginThrottled records a sign-in refused by the throttle as
// auth.login_throttled (target = the attempted name, bounded; detail.scope =
// which cap; detail.method for non-local sign-ins). One row per refused
// attempt, the same volume auth.login_failed already had.
func auditLoginThrottled(r *http.Request, a *audit.Logger, username string, err error, method string) {
	if a == nil {
		return
	}
	detail := map[string]any{}
	var te *LoginThrottledError
	if errors.As(err, &te) {
		detail["scope"] = te.Scope
	}
	if method != "" {
		detail["method"] = method
	}
	a.Log(r.Context(), nil, audit.ActionLoginThrottled,
		truncateRunes(strings.TrimSpace(username), maxAuditUsernameRunes), detail, audit.ClientIP(r))
}

func sleepCtx(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}
