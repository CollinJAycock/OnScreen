package middleware

import (
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"os"
	"strconv"
	"time"

	"github.com/onscreen/onscreen/internal/api/respond"
	"github.com/onscreen/onscreen/internal/auth"
	"github.com/onscreen/onscreen/internal/valkey"
)

// RateLimitConfig defines limits for a specific endpoint class.
type RateLimitConfig struct {
	Limit  int
	Window time.Duration
	// FailClosed rejects with 503 instead of allowing when the limiter backend
	// (Valkey) is unreachable. Default false preserves the ADR-015 fail-open
	// posture; opt in for credential paths so a Valkey outage can't silently
	// disable brute-force protection.
	FailClosed bool
}

// Production defaults. The E2E test suite easily exceeds the auth +
// transcode caps during a full Playwright run, so both are overridable via
// env vars for local dev / CI:
//
//	OS_AUTH_RATE_LIMIT_PER_MIN            overrides AuthLimit
//	OS_TRANSCODE_START_RATE_LIMIT_PER_MIN overrides TranscodeStartLimit
//
// Defaults stay tight so production is unaffected.
const (
	authLimitDefault           = 10
	transcodeStartLimitDefault = 10
)

var (
	// AuthLimit applies to /auth/login — 10 req/min per IP by default.
	// Loose enough for legitimate human users (login, password change, MFA),
	// tight enough that brute-force attempts trip 429 quickly.
	AuthLimit = RateLimitConfig{
		Limit:      resolveLimit("OS_AUTH_RATE_LIMIT_PER_MIN", authLimitDefault),
		Window:     time.Minute,
		FailClosed: resolveBool("OS_AUTH_RATE_LIMIT_FAIL_CLOSED", false),
	}
	// SessionLimit applies to all authenticated endpoints — 1000 req/min per token.
	SessionLimit = RateLimitConfig{Limit: 1000, Window: time.Minute}
	// PairLimit applies to the device-pairing endpoints (create-code +
	// poll), which MUST NOT share AuthLimit's bucket: the TV polls
	// /auth/pair/poll every 5 s (12/min) while the PIN is on screen, which
	// alone exceeds AuthLimit's 10/min — so the household's entire login
	// budget was zero while any TV sat on the pairing screen, and the
	// phone that was supposed to CLAIM the PIN got 429s. The flow
	// deadlocked itself. Polling is not brute-forceable (the device_token
	// is the credential; the PIN claim happens on the authenticated web
	// session under SessionLimit), so a bucket sized above the poll
	// cadence gives up nothing.
	PairLimit = RateLimitConfig{Limit: 60, Window: time.Minute}
	// TranscodeStartLimit caps how often a session can spin up new ffmpeg
	// transcode jobs. Each Start kicks off a hardware encoder and writes a
	// segment directory; a runaway client (or a bug in the player) shouldn't
	// be able to DoS the host by hammering the endpoint.
	TranscodeStartLimit = RateLimitConfig{
		Limit:  resolveLimit("OS_TRANSCODE_START_RATE_LIMIT_PER_MIN", transcodeStartLimitDefault),
		Window: time.Minute,
	}
	// DiscoverLimit caps TMDB-backed search hits per session. The Discover
	// endpoint proxies every keystroke to TMDB; even with debouncing in the
	// UI a noisy client could burn the operator's TMDB budget.
	DiscoverLimit = RateLimitConfig{Limit: 60, Window: time.Minute}
	// SubtitlesLimit caps OpenSubtitles-backed search + download per
	// user. Each call burns the operator's OS quota and is gated by
	// the OS client's own 1 req/s limiter — a noisy user can stall
	// the queue for everyone else if uncapped at the API layer.
	SubtitlesLimit = RateLimitConfig{Limit: 30, Window: time.Minute}
	// ScrobbleLinkLimit caps the Last.fm / Trakt account-link calls per
	// session. Each one reaches the service under the operator's API
	// credentials; the link page polls "complete" every few seconds while the
	// user approves, which this sits comfortably above.
	ScrobbleLinkLimit = RateLimitConfig{Limit: 30, Window: time.Minute}
	// ArrWebhookLimit bounds the unauthenticated-until-key-checked *arr
	// notification webhook per source IP. Sized well above a real import burst
	// (a season pack fires one event per episode) while turning online guessing
	// of the X-Api-Key into a slow crawl.
	ArrWebhookLimit = RateLimitConfig{Limit: 120, Window: time.Minute}
	// DigestUnsubscribeLimit bounds the sign-in-free digest unsubscribe link
	// per source IP. A person clicks it once or twice; the token is an HMAC,
	// so this only keeps a flood of bad tokens cheap.
	DigestUnsubscribeLimit = RateLimitConfig{Limit: 30, Window: time.Minute}
)

// resolveLimit reads the named env var at package init. Falls back to the
// supplied default on any parse failure or empty value so a typo in the env
// can't accidentally disable a limiter.
func resolveLimit(envVar string, fallback int) int {
	raw := os.Getenv(envVar)
	if raw == "" {
		return fallback
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return fallback
	}
	return n
}

// resolveBool reads a boolean env var at package init, falling back to the
// supplied default on any parse failure or empty value.
func resolveBool(envVar string, fallback bool) bool {
	raw := os.Getenv(envVar)
	if raw == "" {
		return fallback
	}
	b, err := strconv.ParseBool(raw)
	if err != nil {
		return fallback
	}
	return b
}

// siteTierFactor sizes the IPv6 /48 ("site") tier relative to the per-/64
// tier it backs up. A /48 is one customer's allocation, so it gets a few
// subnets' worth of headroom rather than the full 65,536 /64s it contains.
const siteTierFactor = 4

// SiteTier returns cfg widened for the /48 second tier that sits behind a
// per-/64 limit (see [IPSiteKey]).
func SiteTier(cfg RateLimitConfig) RateLimitConfig {
	cfg.Limit *= siteTierFactor
	return cfg
}

// RateLimit returns a middleware that enforces the given rate limit config.
// keyFn extracts the rate limit key from the request (e.g. client IP or session hash).
// An empty key means the limit does not apply to this request (an IPv4 client
// under [IPSiteKey]) and the request passes through untouched.
func RateLimit(limiter *valkey.RateLimiter, cfg RateLimitConfig, keyFn func(r *http.Request) string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			key := keyFn(r)
			if key == "" {
				next.ServeHTTP(w, r)
				return
			}
			allow := limiter.Allow
			if cfg.FailClosed {
				allow = limiter.AllowFailClosed
			}
			allowed, remaining, resetAt, err := allow(r.Context(), key, cfg.Limit, cfg.Window)
			if err != nil {
				writeRateLimitError(w, r, http.StatusServiceUnavailable,
					"RATE_LIMITER_UNAVAILABLE", "error.rateLimit.unavailable")
				return
			}

			w.Header().Set("X-RateLimit-Limit", fmt.Sprintf("%d", cfg.Limit))
			w.Header().Set("X-RateLimit-Remaining", fmt.Sprintf("%d", remaining))
			if !resetAt.IsZero() {
				w.Header().Set("X-RateLimit-Reset", fmt.Sprintf("%d", resetAt.Unix()))
				w.Header().Set("Retry-After", fmt.Sprintf("%d", int(time.Until(resetAt).Seconds())))
			}

			if !allowed {
				writeRateLimitError(w, r, http.StatusTooManyRequests,
					"RATE_LIMITED", "error.rateLimit.exceeded")
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// IPKey returns a key function that uses the client's address for rate
// limiting: the IPv4 address, or the /64 an IPv6 address sits in (see
// [RateLimitBucket]).
func IPKey(prefix string) func(r *http.Request) string {
	return func(r *http.Request) string {
		return fmt.Sprintf("%s:%s", prefix, RateLimitBucket(clientIP(r)))
	}
}

// IPSiteKey returns a key function for the second, wider tier behind
// [IPKey]: the /48 an IPv6 client sits in. IPv4 clients get an empty key, so
// [RateLimit] skips the tier for them; their address is already the bucket.
func IPSiteKey(prefix string) func(r *http.Request) string {
	return func(r *http.Request) string {
		site := RateLimitSite(clientIP(r))
		if site == "" {
			return ""
		}
		return fmt.Sprintf("%s:%s", prefix, site)
	}
}

// RateLimitBucket returns what a per-client limit should key on for ip.
//
// IPv4 is keyed on the address. IPv6 is keyed on its /64: a single
// subscriber is handed at least a /64 (usually a /56 or /48), and every
// address in it is theirs to use, so keying on the full address let one
// client rotate addresses and make every anonymous limit per-request — login
// and reset throttles, pairing-code creation, the OPDS failure counter. An
// IPv4-mapped IPv6 address is the IPv4 client it maps. Anything unparseable is
// returned unchanged.
func RateLimitBucket(ip string) string {
	addr, err := netip.ParseAddr(ip)
	if err != nil {
		return ip
	}
	addr = addr.WithZone("").Unmap()
	if addr.Is4() {
		return addr.String()
	}
	p, err := addr.Prefix(64)
	if err != nil {
		return ip
	}
	return p.String()
}

// RateLimitSite returns the /48 an IPv6 address sits in — one customer's
// allocation — or "" for IPv4 and unparseable input.
func RateLimitSite(ip string) string {
	addr, err := netip.ParseAddr(ip)
	if err != nil {
		return ""
	}
	addr = addr.WithZone("").Unmap()
	if addr.Is4() {
		return ""
	}
	p, err := addr.Prefix(48)
	if err != nil {
		return ""
	}
	return p.String()
}

// PairCodeLimits bounds how many pairing codes may be outstanding at once.
// Window must match the code lifetime (v1.pairCodeTTL), so a count of codes
// created within it is a count of codes still live.
type PairCodeLimits struct {
	PerPrefix     int // per IPv4 address or IPv6 /64
	PerSite       int // per IPv6 /48
	Global        int // server-wide, past which only light prefixes get codes
	PressureHeavy int // codes a prefix may hold while the global budget is spent
	Window        time.Duration
}

// DefaultPairCodeLimits are the production caps. A household pairs a handful
// of devices at a time and a TV asks for a fresh code when one expires, so 20
// per prefix per 10 minutes is far above real use. The global budget is 5% of
// the 10⁶ PIN space, which keeps collision retries rare and bounds Valkey
// memory.
var DefaultPairCodeLimits = PairCodeLimits{
	PerPrefix:     20,
	PerSite:       60,
	Global:        50_000,
	PressureHeavy: 3,
	Window:        10 * time.Minute,
}

// PairCodeGuard caps outstanding pairing codes for POST /auth/pair/code.
//
// Each code holds one of 10⁶ PINs and two Valkey keys for 10 minutes, and the
// endpoint needs no credential. A per-request rate limit alone let a client
// with an IPv6 /64 (or a few /48s) hold most of the PIN space — every real
// TV then got PAIR_BUSY — and a user who mistyped their TV's PIN was likely to
// authorise one of the attacker's polled codes instead.
//
// Codes are capped per IPv4 address or /64 and per /48. A server-wide cap on
// its own would be the DoS lever (whoever fills it locks everyone out), so
// past the global budget only prefixes already holding more than
// PressureHeavy codes are refused; a household asking for its first code
// still gets one. Refusals past the per-prefix caps are 429; under global
// pressure they are 503 PAIR_BUSY, as for an exhausted PIN space. Fails open
// with the limiter (ADR-015).
func PairCodeGuard(limiter *valkey.RateLimiter, lim PairCodeLimits) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		if limiter == nil {
			return next
		}
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx := r.Context()
			ip := clientIP(r)
			bucket := RateLimitBucket(ip)

			ok, remaining, resetAt, err := limiter.Allow(ctx, "ratelimit:paircode:"+bucket, lim.PerPrefix, lim.Window)
			if err != nil || !ok {
				writePairCodeRefusal(w, r, err, resetAt)
				return
			}
			held := 0 // codes this prefix holds, this one included
			if !resetAt.IsZero() {
				held = lim.PerPrefix - remaining
			}
			if site := RateLimitSite(ip); site != "" {
				ok, _, resetAt, err := limiter.Allow(ctx, "ratelimit:paircode48:"+site, lim.PerSite, lim.Window)
				if err != nil || !ok {
					writePairCodeRefusal(w, r, err, resetAt)
					return
				}
			}
			ok, _, _, err = limiter.Allow(ctx, "ratelimit:paircode:global", lim.Global, lim.Window)
			if err != nil {
				writePairCodeRefusal(w, r, err, time.Time{})
				return
			}
			if !ok && held > lim.PressureHeavy {
				respond.Fail(w, r, http.StatusServiceUnavailable, "PAIR_BUSY", "error.pair.busy", nil)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

func writePairCodeRefusal(w http.ResponseWriter, r *http.Request, err error, resetAt time.Time) {
	if err != nil {
		writeRateLimitError(w, r, http.StatusServiceUnavailable,
			"RATE_LIMITER_UNAVAILABLE", "error.rateLimit.unavailable")
		return
	}
	if !resetAt.IsZero() {
		w.Header().Set("Retry-After", fmt.Sprintf("%d", int(time.Until(resetAt).Seconds())))
	}
	writeRateLimitError(w, r, http.StatusTooManyRequests, "RATE_LIMITED", "error.rateLimit.exceeded")
}

// SessionKey returns a key function using the user ID hash, falling back to IP.
func SessionKey(prefix string) func(r *http.Request) string {
	return func(r *http.Request) string {
		claims := ClaimsFromContext(r.Context())
		if claims == nil {
			return IPKey(prefix)(r)
		}
		return fmt.Sprintf("%s:%s", prefix, auth.HashToken(claims.UserID.String()))
	}
}

// writeRateLimitError emits the standard error envelope (code/message/
// request_id), with the catalog text for key in the request's language.
func writeRateLimitError(w http.ResponseWriter, r *http.Request, status int, code, key string) {
	respond.Fail(w, r, status, code, key, nil)
}

// clientIP extracts the client IP from r.RemoteAddr.
// chi's RealIP middleware (applied globally) already rewrites RemoteAddr
// from X-Forwarded-For / X-Real-IP, so we don't re-parse those headers here.
func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}
