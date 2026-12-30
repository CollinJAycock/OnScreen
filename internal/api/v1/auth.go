package v1

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/api/middleware"
	"github.com/onscreen/onscreen/internal/api/respond"
	"github.com/onscreen/onscreen/internal/audit"
)

// isLocalPeer reports whether the request's client address is on the local host
// or a private/link-local network.
//
// It reads RemoteAddr, which TrustedRealIP rewrites from a trusted proxy's
// X-Forwarded-For / X-Real-IP — but ONLY when the proxy actually sends one of
// those headers. The bundled docker/nginx.conf sample and cloudflared both do,
// so on a supported deployment a public client behind the proxy correctly shows
// its real public IP. The gate's soundness therefore depends on the fronting
// proxy forwarding the client IP: a same-host proxy that forwards WITHOUT
// setting XFF would leave RemoteAddr as its own loopback address and a remote
// client would read as local. That is a proxy misconfiguration, but operators
// exposing setup through a custom proxy should confirm it forwards the client
// IP (or complete setup over the LAN / set ALLOW_PUBLIC_SETUP deliberately).
func isLocalPeer(r *http.Request) bool {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	return isLocalAddr(host)
}

// isLocalAddr is isLocalPeer's classifier for a bare IP string (no port):
// loopback, private, link-local, Tailscale/CGNAT, or inside one of this
// host's own on-link IPv6 prefixes. Also labels Now Playing streams LAN vs
// remote, so the two surfaces can't disagree about what "local" means.
func isLocalAddr(host string) bool {
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsUnspecified() {
		return true
	}
	// Tailscale / CGNAT (100.64.0.0/10): a tailnet peer is the operator's own
	// device, and the TV clients already treat this range as local.
	if cgnatRange.Contains(ip) {
		return true
	}
	// A dual-stack LAN hands clients GLOBAL IPv6 addresses, which IsPrivate
	// rejects — a browser on the same segment connecting over IPv6 would be
	// refused setup. Accept a peer inside one of this host's own on-link
	// prefixes: an internet client cannot source from our subnet.
	return onLinkPeer(ip)
}

var cgnatRange = &net.IPNet{IP: net.IPv4(100, 64, 0, 0), Mask: net.CIDRMask(10, 32)}

// onLinkPeer reports whether an IPv6 ip falls inside a /64-or-longer prefix
// assigned to one of this host's interfaces (skipping loopback, whose peers
// IsLoopback covers). IPv4 is deliberately excluded: a VPS's public IPv4
// subnet is routinely shared with other tenants, whereas an IPv6 /64 is a
// single site-owned segment.
//
// The host's prefixes come from onLinkPrefixes, which re-reads the
// interfaces at most every onLinkPrefixTTL: this runs on every direct-play
// request (Range continuations included) from a global IPv6 client, and
// enumerating every interface and its addresses per request cost a netlink
// dump per interface (~30 ms on a host with a dozen).
func onLinkPeer(ip net.IP) bool {
	if ip.To4() != nil {
		return false
	}
	for _, n := range hostPrefixes.get() {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

// onLinkPrefixTTL is how long the host's on-link IPv6 prefixes are reused.
// Prefixes change only when the network is reconfigured (a new router
// advertisement, an interface coming up); a client in a new prefix reads as
// remote for at most this long.
const onLinkPrefixTTL = 30 * time.Second

// hostPrefixes caches the host's on-link IPv6 prefixes for onLinkPeer.
var hostPrefixes = &prefixCache{read: readOnLinkPrefixes, ttl: onLinkPrefixTTL}

// prefixCache memoises a prefix list for ttl. A failed read keeps serving
// the previous list and is retried on the next call.
type prefixCache struct {
	read func() ([]*net.IPNet, error)
	ttl  time.Duration

	mu   sync.Mutex
	nets []*net.IPNet
	at   time.Time // zero = never read successfully
}

func (c *prefixCache) get() []*net.IPNet {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.at.IsZero() && time.Since(c.at) < c.ttl {
		return c.nets
	}
	nets, err := c.read()
	if err != nil {
		return c.nets
	}
	c.nets, c.at = nets, time.Now()
	return nets
}

// readOnLinkPrefixes lists the /64-or-longer IPv6 prefixes on this host's
// up, non-loopback interfaces.
func readOnLinkPrefixes() ([]*net.IPNet, error) {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil, err
	}
	var out []*net.IPNet
	for _, ifc := range ifaces {
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := ifc.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			n, ok := a.(*net.IPNet)
			if !ok || n.IP.To4() != nil {
				continue
			}
			if ones, bits := n.Mask.Size(); bits == 128 && ones >= 64 {
				out = append(out, n)
			}
		}
	}
	return out, nil
}

// usernameRe matches valid usernames: 2-32 alphanumeric characters or underscores.
var usernameRe = regexp.MustCompile(`^[a-zA-Z0-9_]{2,32}$`)

const (
	// maxLoginUsernameBytes bounds the username a sign-in may carry. Local
	// usernames are at most 32 characters (usernameRe); the bound is far above
	// that so no real account is refused, and far below the 1 MB body cap a
	// login used to be able to fill with "username" — which was hashed for the
	// throttle key, looked up, and written whole into the audit log.
	maxLoginUsernameBytes = 256
	// maxAuditUsernameRunes is how much of an attempted username a failed
	// sign-in's audit record keeps: enough to read any real name, and the
	// record stays small whatever was typed.
	maxAuditUsernameRunes = 64
)

// ErrUserExists is returned by AuthService.CreateUser when the username is taken.
var ErrUserExists = errors.New("user already exists")

// ErrNotFirstUser is returned by CreateFirstAdmin when the users table
// already has rows. Setup-wizard callers translate to a 409 "setup
// already complete" so the loser of a concurrent setup race gets a
// clear message instead of a misleading 500.
var ErrNotFirstUser = errors.New("users already exist")

// ErrRefreshInvalid is returned (possibly wrapped) by AuthService.Refresh when
// the presented refresh token is not valid: no live session matches it (unknown
// or expired), its user is gone, or it was spent moments ago
// (RefreshReuseToleratedError wraps it). AuthHandler.Refresh answers it — like
// RefreshReuseError — with 401 and cleared cookies, which native clients take
// as definitive and wipe their stored sign-in. Any OTHER Refresh error means
// the server could not answer (database outage, connection reset, a failed
// token mint) and is not a verdict on the token: the handler answers 503 and
// leaves the cookies alone so the client retries instead of signing out.
var ErrRefreshInvalid = errors.New("refresh: session not found or expired")

// RefreshReuseError is returned by AuthService.Refresh when refresh-token reuse
// detection fires: the presented token had already been spent, so the service
// burned the user's whole session family (signed out on every device). To the
// client it is an ordinary refresh failure — 401, cookies cleared — but it is
// typed so the handler can audit it: the service has neither the audit logger
// nor the request (client IP, User-Agent) that make the entry useful.
type RefreshReuseError struct {
	UserID    uuid.UUID
	SessionID uuid.UUID
	// Trigger is which reuse check fired: RefreshReuseSuperseded or
	// RefreshReuseRotationRace.
	Trigger string
	// SessionsDeleted and EpochBumped say whether each half of the wipe —
	// DeleteSessionsForUser, BumpSessionEpoch — actually landed. The service
	// logs a failure at ERROR; these carry it into the audit entry, which must
	// not claim a revocation that did not happen.
	SessionsDeleted bool
	EpochBumped     bool
	// APIKeysRevoked is how many personal API keys the burned session had
	// minted and the wipe deleted (a thief holding the session could have
	// minted one, and a key outlives the epoch bump); APIKeysRevokeOK says
	// whether that delete landed.
	APIKeysRevoked  int64
	APIKeysRevokeOK bool
	// Forensics from the session row the spent token resolved to, to help tell
	// a benign replay (one of the user's own clients re-sending a refresh whose
	// response it lost — seconds after the rotation) from theft (a copy
	// presented long after the owner moved on). Empty / nil when the row did
	// not have them. Never the token or its hash.
	//
	// ClientName / Platform copy sessions.client_name / platform: the device
	// label recorded at sign-in and refreshed on each refresh (see
	// CaptureSessionClient). Sessions created before that existed have none.
	// SecondsSinceLastSeen, next to the request's User-Agent that the handler
	// adds, is the other clue.
	ClientName string
	Platform   string
	// SecondsSinceLastSeen is how long before detection the session was last
	// rotated or touched (sessions.last_seen), nil when last_seen was null.
	// For RefreshReuseRotationRace it is the value read before the competing
	// rotation, i.e. how long the chain sat idle before two requests raced.
	SecondsSinceLastSeen *int64
}

func (e *RefreshReuseError) Error() string {
	return "refresh: token already used; session invalidated"
}

// RefreshReuseToleratedError is returned by AuthService.Refresh when a spent
// refresh token comes back so soon after the rotation that retired it (within
// the service's grace window) that it is taken for one of the owner's own
// clients — two requests racing, or a client re-sending a refresh whose
// response it lost — rather than for theft. The token is refused and no tokens
// are issued, but the session family is NOT wiped and the epoch is not bumped:
// nobody is signed out on their other devices.
//
// It unwraps to ErrRefreshInvalid, so to the client it is the same 401 (with
// cleared cookies) as an unknown or expired token. It is typed so the handler
// can record it as auth.refresh_reuse_tolerated instead of
// auth.sessions_revoked.
type RefreshReuseToleratedError struct {
	UserID    uuid.UUID
	SessionID uuid.UUID
	// Trigger is which reuse check fired: RefreshReuseSuperseded or
	// RefreshReuseRotationRace.
	Trigger string
	// Forensics, as on RefreshReuseError. Never the token or its hash.
	ClientName string
	Platform   string
	// SecondsSinceLastSeen is how long before detection the token was rotated
	// away (sessions.last_seen, which rotation sets). Always known here: a
	// session with no last_seen is never tolerated. For RefreshReuseRotationRace
	// it is read after the competing rotation, so it is the time since THAT
	// rotation (about zero), not the chain's idle time RefreshReuseError gives.
	SecondsSinceLastSeen int64
}

func (e *RefreshReuseToleratedError) Error() string {
	return "refresh: token already used moments ago; refused without revoking sessions"
}

// Unwrap makes errors.Is(err, ErrRefreshInvalid) hold: the token is refused
// like any dead one.
func (e *RefreshReuseToleratedError) Unwrap() error { return ErrRefreshInvalid }

// Refresh-reuse triggers, recorded as the audit entry's detail.trigger.
const (
	// RefreshReuseSuperseded: a retired token was presented. The legitimate
	// client always holds the newest one, so this is the usual theft shape —
	// or a client that lost the response carrying its rotated token.
	RefreshReuseSuperseded = "superseded_token"
	// RefreshReuseRotationRace: the token was current at lookup, but another
	// request rotated it before this one's compare-and-swap landed.
	RefreshReuseRotationRace = "rotation_race"
)

// AuthService defines the domain interface for authentication.
type AuthService interface {
	LoginLocal(ctx context.Context, username, password string) (*TokenPair, error)
	Refresh(ctx context.Context, refreshToken string) (*TokenPair, error)
	Logout(ctx context.Context, refreshToken string) error
	CreateUser(ctx context.Context, username, email, password string, isAdmin bool) (*UserInfo, error)
	// CreateFirstAdmin is the atomic setup-wizard path. Inserts the user
	// as admin if and only if the users table is empty. Returns
	// ErrNotFirstUser if someone beat us to it — caller can fall back
	// to admin-authenticated CreateUser or surface a clearer error.
	CreateFirstAdmin(ctx context.Context, username, email, password string) (*UserInfo, error)
	UserCount(ctx context.Context) (int64, error)
}

// TokenPair holds the access token and refresh token returned on login.
type TokenPair struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	// AssetToken is a 24 h purpose=asset PASETO bound to the user.
	// Cross-origin clients (Tauri, the TV fleet) embed it in `?token=`
	// on the read-only asset routes — artwork, trickplay, external
	// subtitles, SSE — where an Authorization header isn't reachable
	// and the auth cookie doesn't survive cross-origin. Browsers ignore
	// it (same-origin asset requests carry the httpOnly cookie). Empty
	// only on builds that predate the asset-token work; clients fall
	// back to omitting the param (same-origin) in that case.
	AssetToken string    `json:"asset_token,omitempty"`
	ExpiresAt  time.Time `json:"expires_at"`
	UserID     uuid.UUID `json:"user_id"`
	Username   string    `json:"username"`
	IsAdmin    bool      `json:"is_admin"`
	// TOTPRequired is set when a TOTP-enabled local account clears the
	// password check but still owes a second factor. AccessToken /
	// RefreshToken / AssetToken are empty in that case; the client posts
	// the 6-digit code (or a recovery code) plus LoginChallengeToken to
	// /auth/totp/verify to finish login. Federated logins never set this
	// — they get 2FA at their IdP.
	TOTPRequired        bool   `json:"totp_required,omitempty"`
	LoginChallengeToken string `json:"login_challenge_token,omitempty"`
}

// UserInfo is a public-safe user representation.
type UserInfo struct {
	ID       uuid.UUID `json:"id"`
	Username string    `json:"username"`
	IsAdmin  bool      `json:"is_admin"`
}

// AuthHandler handles auth endpoints.
type AuthHandler struct {
	outpost          bool // OnOutpost
	svc              AuthService
	logger           *slog.Logger
	audit            *audit.Logger
	allowPublicSetup bool

	// usersSeenAt is when SetupStatus last counted at least one user (unix
	// nanoseconds, 0 = never); see setupDoneTTL.
	usersSeenAt atomic.Int64
}

// setupDoneTTL is how long SetupStatus reuses a "users exist" answer. The
// endpoint is anonymous and unthrottled (the login page and every native
// client ask it), and once an account exists the answer only changes back
// if every user is deleted, so a flood costs one count per TTL. An empty
// users table is never cached: the first account must flip the answer at
// once, or the web app would send its creator back to the setup page.
const setupDoneTTL = 2 * time.Second

// OnOutpost says that this server is an outpost: its first page asks for a code of
// its main server, and not for an admin account.
func (h *AuthHandler) OnOutpost() *AuthHandler {
	h.outpost = true
	return h
}

// WithSetupPolicy sets whether first-run admin creation may come from a
// non-local client. Default (false) confines the empty-users-table window to
// loopback / private-network peers.
func (h *AuthHandler) WithSetupPolicy(allowPublic bool) *AuthHandler {
	h.allowPublicSetup = allowPublic
	return h
}

// NewAuthHandler creates an AuthHandler.
func NewAuthHandler(svc AuthService, logger *slog.Logger) *AuthHandler {
	return &AuthHandler{svc: svc, logger: logger}
}

// WithAudit attaches an audit logger. Returns the handler for chaining.
func (h *AuthHandler) WithAudit(a *audit.Logger) *AuthHandler {
	h.audit = a
	return h
}

// Login handles POST /api/v1/auth/login.
func (h *AuthHandler) Login(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		respond.BadRequest(w, r, "invalid request body")
		return
	}

	if strings.TrimSpace(body.Username) == "" || body.Password == "" {
		respond.BadRequestT(w, r, "error.auth.credentialsRequired", nil)
		return
	}
	// Refused before any work: no throttle hash, no lookup, no audit row. A
	// name this long can't belong to an account.
	if len(body.Username) > maxLoginUsernameBytes {
		respond.BadRequestT(w, r, "error.auth.usernameTooLong", nil)
		return
	}

	pair, err := h.svc.LoginLocal(r.Context(), body.Username, body.Password)
	if err != nil {
		if errors.Is(err, ErrOutpostOffline) {
			respond.Fail(w, r, http.StatusServiceUnavailable, "OUTPOST_OFFLINE", "outposts.signInOffline", nil)
			return
		}
		if errors.Is(err, ErrOutpostCode) {
			respond.Fail(w, r, http.StatusConflict, "OUTPOST_TWO_FACTOR", "outposts.twoFactor", nil)
			return
		}
		if errors.Is(err, ErrLoginThrottled) {
			// A lockout, not one more wrong password: its own action so an
			// operator can see the account is under attack. Same answer on
			// the wire as a wrong password.
			auditLoginThrottled(r, h.audit, body.Username, err, "")
		} else if h.audit != nil {
			// The attempted name, bounded. Operator logs carry only its peppered
			// hash (auth.HashUsernameForLog, in the login throttle); the audit
			// log is the admin-facing record of who was tried, so it keeps the
			// readable name — trimmed and cut to maxAuditUsernameRunes.
			h.audit.Log(r.Context(), nil, audit.ActionLoginFailed,
				truncateRunes(strings.TrimSpace(body.Username), maxAuditUsernameRunes), nil, audit.ClientIP(r))
		}
		respond.Fail(w, r, http.StatusUnauthorized, "UNAUTHORIZED", "error.auth.invalidCredentials", nil)
		return
	}
	if pair.TOTPRequired {
		// Password verified but 2FA owed — no session exists yet, so no
		// cookies and no success audit. The /auth/totp/verify step logs
		// the login once the second factor lands. The password step is
		// recorded on its own: a run of these with no success after them is
		// someone who has the password and not the code.
		if h.audit != nil {
			h.audit.Log(r.Context(), &pair.UserID, audit.ActionLoginTOTPPending, pair.Username, nil, audit.ClientIP(r))
		}
		respond.Success(w, r, pair)
		return
	}
	if h.audit != nil {
		h.audit.Log(r.Context(), &pair.UserID, audit.ActionLoginSuccess, pair.Username, nil, audit.ClientIP(r))
	}
	setAuthCookies(w, r, pair)
	respond.Success(w, r, pair)
}

// Refresh handles POST /api/v1/auth/refresh.
func (h *AuthHandler) Refresh(w http.ResponseWriter, r *http.Request) {
	// Read refresh token from JSON body (legacy/API clients) or httpOnly cookie.
	var refreshToken string
	var body struct {
		RefreshToken string `json:"refresh_token"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err == nil && body.RefreshToken != "" {
		refreshToken = body.RefreshToken
	} else if v, err := middleware.AuthCookie(r, cookieRefreshToken); err != nil {
		// Sent twice: one copy was planted by another app on this host (see
		// middleware.ErrDuplicateAuthCookie). Spending either could switch
		// this browser to someone else's account, so neither is read and
		// the cookies are left alone.
		middleware.WriteAuthCookieConflict(w, r)
		return
	} else {
		refreshToken = v
	}
	if refreshToken == "" {
		respond.Unauthorized(w, r)
		return
	}

	pair, err := h.svc.Refresh(r.Context(), refreshToken)
	if err != nil {
		var reuse *RefreshReuseError
		if !errors.As(err, &reuse) && !errors.Is(err, ErrRefreshInvalid) {
			// The server could not check the token (DB outage, connection
			// reset, restart window) — not a verdict on it. Answering 401 here
			// signed out every client that refreshed through the blip: native
			// clients treat 401/403 from this route as definitive and wipe
			// their stored sign-in. 503 with the cookies untouched lets them
			// retry with the same, still-valid token. Not logged when the
			// request itself was cancelled — the client left.
			if h.logger != nil && r.Context().Err() == nil {
				h.logger.ErrorContext(r.Context(), "refresh: could not validate refresh token; answered 503, client stays signed in",
					"err", err)
			}
			respond.ServiceUnavailable(w, r, "")
			return
		}
		// Only reuse is audited: it just signed the user out everywhere. A
		// plain expired / unknown token is routine and stays out of the log.
		// Reuse inside the grace window wiped nothing, so it gets its own,
		// non-alarming action instead of auth.sessions_revoked.
		var tolerated *RefreshReuseToleratedError
		if reuse != nil && h.audit != nil {
			h.auditRefreshReuse(r, reuse)
		} else if errors.As(err, &tolerated) && h.audit != nil {
			h.auditRefreshReuseTolerated(r, tolerated)
		}
		// Tolerated reuse clears the cookies too. For a browser it means the
		// request carried a refresh cookie that is already spent. The likely
		// way a browser gets there (its tabs take turns refreshing, see
		// web/src/lib/api.ts) is a refresh the server finished but whose
		// response was lost: the jar still holds the spent cookie and nothing
		// holds the new one. Leaving it in place would only defer the damage —
		// the next refresh from any tab after the window would present it
		// again and wipe every device. Clearing it signs out just this browser.
		// The cost lands on the rarer case of two requests from one jar
		// racing, where this clear can also remove the winner's fresh cookie;
		// that too signs out only this browser. Native clients send the token
		// in the body and have no cookies to lose.
		clearAuthCookies(w, r)
		respond.Unauthorized(w, r)
		return
	}
	setAuthCookies(w, r, pair)
	respond.Success(w, r, pair)
}

// auditRefreshReuse records a reuse-triggered session-family wipe.
// sessions_deleted / epoch_bumped record whether each half of it landed — a
// false is a failed revocation (the service also logged it at ERROR), not a
// completed one. The User-Agent is the best clue to WHICH client re-presented
// the spent token: attacker tooling, or one of the user's own clients retrying
// after it lost a response; how long the session had been idle
// (seconds_since_last_seen) is what to weigh it against. client_name /
// platform are added only when the session row has them (sessions created
// before sign-ins were labelled don't). Client-supplied strings are bounded.
// The token and its hash are deliberately not recorded.
func (h *AuthHandler) auditRefreshReuse(r *http.Request, e *RefreshReuseError) {
	uid := e.UserID
	detail := map[string]any{
		"reason":           "refresh_token_reuse",
		"trigger":          e.Trigger,
		"session_id":       e.SessionID.String(),
		"sessions_deleted": e.SessionsDeleted,
		"epoch_bumped":     e.EpochBumped,
		"api_keys_revoked": e.APIKeysRevoked,
		"api_keys_ok":      e.APIKeysRevokeOK,
		"user_agent":       truncate(r.UserAgent(), 200),
	}
	if e.ClientName != "" {
		detail["client_name"] = truncate(e.ClientName, 200)
	}
	if e.Platform != "" {
		detail["platform"] = truncate(e.Platform, 200)
	}
	if e.SecondsSinceLastSeen != nil {
		detail["seconds_since_last_seen"] = *e.SecondsSinceLastSeen
	}
	h.audit.Log(r.Context(), &uid, audit.ActionSessionsRevoked, uid.String(), detail, audit.ClientIP(r))
}

// auditRefreshReuseTolerated records spent-token reuse inside the grace window:
// the token was refused but no session was revoked. Same forensic fields as
// auditRefreshReuse, so a pattern of these (or one far from any of the user's
// own clients) can still be weighed as theft. The token and its hash are
// deliberately not recorded.
func (h *AuthHandler) auditRefreshReuseTolerated(r *http.Request, e *RefreshReuseToleratedError) {
	uid := e.UserID
	detail := map[string]any{
		"trigger":                 e.Trigger,
		"session_id":              e.SessionID.String(),
		"seconds_since_last_seen": e.SecondsSinceLastSeen,
		"user_agent":              truncate(r.UserAgent(), 200),
	}
	if e.ClientName != "" {
		detail["client_name"] = truncate(e.ClientName, 200)
	}
	if e.Platform != "" {
		detail["platform"] = truncate(e.Platform, 200)
	}
	h.audit.Log(r.Context(), &uid, audit.ActionRefreshReuseTolerated, uid.String(), detail, audit.ClientIP(r))
}

// maxLogoutCookieTokens bounds how many copies of the refresh cookie one
// sign-out revokes (each is a DB lookup); a browser holds one, or two when
// another app planted a second.
const maxLogoutCookieTokens = 4

// Logout handles POST /api/v1/auth/logout.
func (h *AuthHandler) Logout(w http.ResponseWriter, r *http.Request) {
	// Browser logout always takes the cookie path — SameSite=Strict on
	// the refresh cookie means it's only attached to first-party POST
	// /auth/logout calls, which is the intended use.
	//
	// Every copy of the cookie is revoked: with a second one planted by
	// another app on the host (middleware.ErrDuplicateAuthCookie) we can't
	// tell which is the user's, and ending the planted session costs nobody
	// but whoever planted it.
	var refreshToken string
	cookieTokens := middleware.AuthCookieValues(r, cookieRefreshToken)
	if len(cookieTokens) > maxLogoutCookieTokens {
		cookieTokens = cookieTokens[:maxLogoutCookieTokens]
	}
	if len(cookieTokens) > 0 {
		refreshToken = cookieTokens[0] // revoked below, with the body path
		for _, tok := range cookieTokens[1:] {
			_ = h.svc.Logout(r.Context(), tok)
		}
	}
	// JSON-body path is for native clients (Tauri / TV / Android) that don't
	// have cookies. It does NOT require a valid access token: sign-out is
	// exactly when a client's access token has most likely expired, and
	// gating on it made those sign-outs silently skip the revoke, leaving the
	// refresh token alive server-side for its full lifetime. Requiring claims
	// never protected anything either — whoever holds a refresh token can
	// already spend it on /auth/refresh, and reuse detection then ends the
	// victim's session family, so revoking it is strictly less power than
	// possessing it.
	if refreshToken == "" {
		var body struct {
			RefreshToken string `json:"refresh_token"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err == nil && body.RefreshToken != "" {
			refreshToken = body.RefreshToken
		}
	}
	if refreshToken != "" {
		_ = h.svc.Logout(r.Context(), refreshToken)
	}
	clearAuthCookies(w, r)
	respond.NoContent(w)
}

// Register handles POST /api/v1/auth/register (setup wizard / admin).
func (h *AuthHandler) Register(w http.ResponseWriter, r *http.Request) {
	// Allow registration only if no users exist yet (setup wizard), or if
	// the requester is an admin.
	count, err := h.svc.UserCount(r.Context())
	if err != nil {
		respond.InternalError(w, r)
		return
	}

	if count > 0 {
		// Not first user — require admin.
		claims := middleware.ClaimsFromContext(r.Context())
		if claims == nil || !claims.IsAdmin {
			respond.Forbidden(w, r)
			return
		}
	} else if !firstRunOriginAllowed(r) {
		// First-run: this call creates the admin and answers with its tokens.
		// A page on another site must not be able to make it — and read the
		// answer — from a LAN visitor's browser while setup is open. See
		// firstRunOriginAllowed. Applies with ALLOW_PUBLIC_SETUP too: that
		// setting is about where the operator connects from, not about
		// letting a third-party page drive setup.
		if h.logger != nil {
			h.logger.WarnContext(r.Context(), "first-run register refused: cross-origin request",
				"origin", truncateRunes(r.Header.Get("Origin"), 200),
				"sec_fetch_site", truncateRunes(r.Header.Get("Sec-Fetch-Site"), 40))
		}
		respond.Fail(w, r, http.StatusForbidden, "SETUP_CROSS_ORIGIN", "error.setup.crossOrigin", nil)
		return
	} else if !h.allowPublicSetup && !isLocalPeer(r) {
		// First-run: while the users table is empty this call makes the caller
		// the admin. Confine that to a loopback / private-network client so a
		// fresh install briefly reachable on the internet can't be claimed by a
		// stranger before the operator finishes setup. See isLocalPeer for the
		// proxy-forwarding assumption this rests on.
		if h.logger != nil {
			h.logger.WarnContext(r.Context(), "first-run register refused: non-local client",
				"remote_addr", r.RemoteAddr)
		}
		respond.Fail(w, r, http.StatusForbidden, "SETUP_LOCAL_ONLY", "error.setup.localOnly", nil)
		return
	} else if !h.allowPublicSetup && !setupHostAllowed(r) {
		// A LAN peer is not enough on its own: DNS rebinding lets a web page on
		// any domain reach this box from a LAN browser as same-origin and read
		// the response. See setupHostAllowed.
		if h.logger != nil {
			h.logger.WarnContext(r.Context(), "first-run register refused: non-local Host",
				"host", r.Host)
		}
		respond.Fail(w, r, http.StatusForbidden, "SETUP_LOCAL_HOST_ONLY", "error.setup.localHostOnly", nil)
		return
	}

	var body struct {
		Username string `json:"username"`
		Email    string `json:"email"`
		Password string `json:"password"`
		IsAdmin  bool   `json:"is_admin"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		respond.BadRequest(w, r, "invalid request body")
		return
	}

	if strings.TrimSpace(body.Username) == "" || body.Password == "" {
		respond.BadRequestT(w, r, "error.auth.credentialsRequired", nil)
		return
	}

	if !usernameRe.MatchString(body.Username) {
		respond.BadRequestT(w, r, "error.setup.usernameInvalid", nil)
		return
	}

	if err := ValidatePassword(body.Password); err != nil {
		badRequestErr(w, r, err)
		return
	}

	// First user is always admin — go through the atomic
	// CreateFirstAdmin path so two concurrent /auth/register calls when
	// count=0 can't both succeed as admins. The SQL uses
	// `INSERT ... WHERE NOT EXISTS` so only one of the racing goroutines
	// wins; the loser gets ErrNotFirstUser and we surface a helpful 409.
	var user *UserInfo
	if count == 0 {
		user, err = h.svc.CreateFirstAdmin(r.Context(), body.Username, body.Email, body.Password)
		if errors.Is(err, ErrNotFirstUser) {
			respond.Fail(w, r, http.StatusConflict, "SETUP_COMPLETE", "error.setup.complete", nil)
			return
		}
	} else {
		user, err = h.svc.CreateUser(r.Context(), body.Username, body.Email, body.Password, body.IsAdmin)
	}
	if err != nil {
		if errors.Is(err, ErrUserExists) {
			respond.Fail(w, r, http.StatusConflict, "CONFLICT", "error.user.usernameTaken", nil)
			return
		}
		h.logger.ErrorContext(r.Context(), "create user", "err", err)
		respond.InternalError(w, r)
		return
	}
	if h.audit != nil {
		actorID := user.ID
		// If an admin is creating the user, attribute to the admin.
		if claims := middleware.ClaimsFromContext(r.Context()); claims != nil {
			actorID = claims.UserID
		}
		h.audit.Log(r.Context(), &actorID, audit.ActionUserCreate, user.Username, nil, audit.ClientIP(r))
	}
	respond.Created(w, r, user)
}

// firstRunOriginAllowed reports whether a first-run /auth/register request may
// come from where it says it does.
//
// While no account exists, register needs no credential and makes the caller
// the admin. CORS answers the preflight for `Origin: null` (the TV apps' file://
// pages — and a sandboxed iframe on any site) and the CSRF guard only refuses
// cross-origin bodies that aren't JSON, so a hostile page opened by someone on
// the server's LAN could create the admin with a password it chose and read the
// tokens from the response. So, during setup only:
//
//   - the desktop app's webview origins (middleware.IsDesktopAppOrigin) are
//     allowed: the desktop app runs the web UI's setup page against a server
//     on another origin, and a website can't send those origins;
//   - otherwise a browser's cross-origin mark refuses the request:
//     Sec-Fetch-Site same-site / cross-site, or, from a browser that sends no
//     Sec-Fetch-Site, an Origin that isn't this server's own (`null` and
//     file:// included). See middleware.CrossOriginBrowserRequest.
//
// The setup page the server itself serves is same-origin, and a request with
// neither header (curl, a provisioning script, the TV apps' native HTTP
// clients) is not a browser being driven by a third party, so both pass. No
// first-party client runs setup from a TV app's file:// page.
func firstRunOriginAllowed(r *http.Request) bool {
	if middleware.IsDesktopAppOrigin(r.Header.Get("Origin")) {
		return true
	}
	return !middleware.CrossOriginBrowserRequest(r)
}

// truncateRunes cuts s to at most n runes, never splitting a character (an
// audit or log field must stay valid UTF-8).
func truncateRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n])
}

// ── Cookie-based auth ────────────────────────────────────────────────────────

const (
	cookieAccessToken  = "onscreen_at"
	cookieRefreshToken = "onscreen_rt"
)

// isSecure returns true if the request arrived over HTTPS.
//
// Delegates to middleware.IsSecure — there is exactly ONE implementation of
// this decision on purpose. This package used to carry a byte-identical copy,
// and when the middleware's notion of "trusted peer" was corrected (it now
// reads the trust decision TrustedRealIP recorded, rather than re-deriving it
// from an r.RemoteAddr that TrustedRealIP has already overwritten), the copy
// would have silently kept the old, wrong behaviour for the cookie Secure flag
// while HSTS got the right one.
func isSecure(r *http.Request) bool {
	return middleware.IsSecure(r)
}

// setAuthCookies writes httpOnly cookies for both tokens.
// The access token cookie is sent on all paths; the refresh token is scoped to /api/v1/auth.
func setAuthCookies(w http.ResponseWriter, r *http.Request, pair *TokenPair) {
	secure := isSecure(r)
	http.SetCookie(w, &http.Cookie{
		Name:     cookieAccessToken,
		Value:    pair.AccessToken,
		Path:     "/",
		HttpOnly: true,
		Secure:   secure,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   max(0, int(time.Until(pair.ExpiresAt).Seconds())),
	})
	// Refresh token: long-lived, scoped to auth endpoints only.
	// MaxAge must match auth.RefreshTokenTTL (30 days).
	http.SetCookie(w, &http.Cookie{
		Name:     cookieRefreshToken,
		Value:    pair.RefreshToken,
		Path:     "/api/v1/auth",
		HttpOnly: true,
		Secure:   secure,
		SameSite: http.SameSiteStrictMode,
		MaxAge:   30 * 24 * 60 * 60, // 30 days — matches auth.RefreshTokenTTL
	})
}

// clearAuthCookies expires both auth cookies. Cookie attributes (Path,
// Secure, SameSite) must match what setAuthCookies wrote so browsers
// actually evict them — a Strict-on-write/Lax-on-delete cookie can survive.
func clearAuthCookies(w http.ResponseWriter, r *http.Request) {
	secure := isSecure(r)
	http.SetCookie(w, &http.Cookie{
		Name:     cookieAccessToken,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		Secure:   secure,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   -1,
	})
	http.SetCookie(w, &http.Cookie{
		Name:     cookieRefreshToken,
		Value:    "",
		Path:     "/api/v1/auth",
		HttpOnly: true,
		Secure:   secure,
		SameSite: http.SameSiteStrictMode,
		MaxAge:   -1,
	})
}

// SetupStatus handles GET /api/v1/setup/status — returns whether setup is required.
func (h *AuthHandler) SetupStatus(w http.ResponseWriter, r *http.Request) {
	if seen := h.usersSeenAt.Load(); seen != 0 && time.Since(time.Unix(0, seen)) < setupDoneTTL {
		respond.Success(w, r, map[string]bool{"setup_required": false, "outpost": h.outpost})
		return
	}
	count, err := h.svc.UserCount(r.Context())
	if err != nil {
		respond.InternalError(w, r)
		return
	}
	if count > 0 {
		h.usersSeenAt.Store(time.Now().UnixNano())
	}
	respond.Success(w, r, map[string]bool{"setup_required": count == 0, "outpost": h.outpost})
}
