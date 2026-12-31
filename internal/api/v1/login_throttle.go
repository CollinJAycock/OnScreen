package v1

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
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
// FailureThrottle, a plain read of the committed count, and a remembered set
// (the networks an account signed in from). Satisfied by
// *valkey.RateLimiter.
type LoginFailureCounter interface {
	FailureThrottle
	Failures(ctx context.Context, key string) (int, error)
	// RememberMember / HasMember keep the per-account set of networks that
	// signed in recently. HasMember must report false when it can't answer.
	RememberMember(ctx context.Context, key, member string, ttl time.Duration, max int)
	HasMember(ctx context.Context, key, member string) (bool, error)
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
// /48, so rotating addresses inside one allocation doesn't reset it (a /48 is
// a typical single-site IPv6 allocation, the rate limiter's site tier). Per
// username across all sources there is a higher cap that still bounds a
// botnet, and before it a growing delay: every attempt on a name under
// attack waits, the owner included.
//
// The all-sources cap alone would be the same lockout lever one step removed:
// five source networks (a few cheap IPv6 /48s) could hold it. So a network
// that signed in to the account in the last 30 days (LoginKnownSourceTTL) is
// exempt from it: the owner, from home or their phone's network, still gets
// in while the account is under attack from elsewhere. Unknown networks still
// hit the all-sources cap, and every network, known or not, its own cap.
const (
	MaxLoginFailuresPerSource  = 10
	MaxLoginFailuresPerAccount = 50
	LoginFailureWindow         = 15 * time.Minute

	// LoginKnownSourceTTL is how long a network that signed in stays exempt
	// from the all-sources cap; each sign-in from it renews the 30 days.
	LoginKnownSourceTTL = 30 * 24 * time.Hour
	// maxKnownLoginSources bounds the remembered set per account (the
	// longest-unused network drops first).
	maxKnownLoginSources = 32

	// loginSourceBitsV4 / loginSourceBitsV6 size one source network.
	loginSourceBitsV4 = 24
	loginSourceBitsV6 = 48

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
	// knownKey is the account's set of networks that signed in recently;
	// srcMember this attempt's network in it ("" = no usable source).
	knownKey  string
	srcMember string
	// acctHeld: this attempt holds a slot under the all-sources cap. False
	// when a known network was let past that cap.
	acctHeld bool
}

// Begin reserves a slot for an attempt on account (an opaque per-name key:
// a peppered hash such as auth.HashUsernameForLog; it lands in Valkey keys
// and log lines, so never a raw name). It returns a *LoginThrottledError
// when a cap is hit, and otherwise waits out the growing per-account delay
// before returning. Another error means that the request ended before it held a
// slot: nothing may be checked then, but it is no lockout. The source network
// comes from the request's
// SessionClient (CaptureSessionClient on the sign-in routes).
func (t *LoginThrottle) Begin(ctx context.Context, account string) (*LoginAttempt, error) {
	if t == nil || t.counter == nil || account == "" {
		return &LoginAttempt{}, nil
	}
	src := loginSource(ctx)
	a := &LoginAttempt{
		t:       t,
		acctKey: t.keyPrefix + ":" + account,
	}
	a.srcKey = a.acctKey + ":src:" + src
	a.knownKey = a.acctKey + ":known"
	if src != "unknown" {
		a.srcMember = knownSourceMember(account, src)
	}

	// Source first: when the account cap refuses instead, the reservation this
	// leaves behind only weighs on this source, never on the shared cap.
	if ok, err := t.counter.CheckFailures(ctx, a.srcKey, MaxLoginFailuresPerSource); err != nil {
		return nil, err
	} else if !ok {
		t.logger.WarnContext(ctx, "login throttle hit", "scope", "source", "key", a.acctKey)
		return nil, &LoginThrottledError{Scope: "source"}
	}
	if ok, err := t.counter.CheckFailures(ctx, a.acctKey, MaxLoginFailuresPerAccount); err != nil {
		return nil, err
	} else if ok {
		a.acctHeld = true
	} else if a.srcMember == "" || !t.knownSource(ctx, a) {
		t.logger.WarnContext(ctx, "login throttle hit", "scope", "account", "key", a.acctKey)
		return nil, &LoginThrottledError{Scope: "account"}
	} else {
		t.logger.InfoContext(ctx, "login throttle: account cap hit, letting a network this account signed in from through",
			"key", a.acctKey)
	}
	if n, err := t.counter.Failures(ctx, a.acctKey); err == nil {
		if d := loginDelay(n); d > 0 {
			t.sleep(ctx, d)
		}
	}
	return a, nil
}

// knownSource reports whether the attempt's network signed in to the account
// within LoginKnownSourceTTL. Any doubt (a Valkey error) is "no".
func (t *LoginThrottle) knownSource(ctx context.Context, a *LoginAttempt) bool {
	ok, err := t.counter.HasMember(ctx, a.knownKey, a.srcMember)
	return err == nil && ok
}

// Failed records a confirmed wrong credential against both caps (only the
// source cap for a known network let past the all-sources one: it holds no
// slot there, and the cap is already full).
func (a *LoginAttempt) Failed(ctx context.Context) {
	if a == nil || a.t == nil {
		return
	}
	a.t.counter.IncrFailure(ctx, a.srcKey, LoginFailureWindow)
	if a.acctHeld {
		a.t.counter.IncrFailure(ctx, a.acctKey, LoginFailureWindow)
	}
}

// Succeeded clears the counters (the owner signed in) and remembers the
// network as one the account signs in from. A known network let past a full
// all-sources cap leaves that counter alone: clearing it would hand whoever
// is filling it from elsewhere a fresh budget every time the owner signs in.
func (a *LoginAttempt) Succeeded(ctx context.Context) {
	if a == nil || a.t == nil {
		return
	}
	a.t.counter.ResetFailures(ctx, a.srcKey)
	if a.acctHeld {
		a.t.counter.ResetFailures(ctx, a.acctKey)
	}
	if a.srcMember != "" {
		a.t.counter.RememberMember(ctx, a.knownKey, a.srcMember, LoginKnownSourceTTL, maxKnownLoginSources)
	}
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

// loginSource is the network an attempt came from: the IPv4 /24 or IPv6 /48
// of the trusted client address, or "unknown" when none was captured.
func loginSource(ctx context.Context) string {
	if src, ok := ctx.Value(loginSourceKey{}).(string); ok {
		return src
	}
	c, ok := SessionClientFromContext(ctx)
	if !ok || c.IP == nil {
		return "unknown"
	}
	addr := c.IP.WithZone("").Unmap()
	bits := loginSourceBitsV6
	if addr.Is4() {
		bits = loginSourceBitsV4
	}
	p, err := addr.Prefix(bits)
	if err != nil {
		return "unknown"
	}
	return p.String()
}

type loginSourceKey struct{}

// WithLoginSource says where an attempt comes from when that isn't a client's network:
// one of this server's outposts.
func WithLoginSource(ctx context.Context, src string) context.Context {
	return context.WithValue(ctx, loginSourceKey{}, src)
}

// knownSourceMember is how a source network is stored in an account's
// known-networks set: a hash of the account key and the prefix, so the set
// (which lives 30 days) holds no addresses.
func knownSourceMember(account, src string) string {
	sum := sha256.Sum256([]byte(account + "\x00" + src))
	return hex.EncodeToString(sum[:12])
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
