package middleware

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/api/respond"
	"github.com/onscreen/onscreen/internal/auth"
	"github.com/onscreen/onscreen/internal/observability"
)

// ErrUserNotFound is the sentinel a SessionEpochReader must return when the
// user row is gone. The middleware treats this as authoritative revocation
// (fail closed); other errors fall back to fail-open so a transient DB blip
// doesn't log everybody out.
var ErrUserNotFound = errors.New("auth: user not found")

// Auth accepts two credential carriers:
//
//   1. `Authorization: Bearer <paseto>` — used by native API clients. Browsers
//      never attach this automatically on cross-origin requests, so it carries
//      no CSRF surface.
//   2. The httpOnly `onscreen_at` cookie set by setAuthCookies in the v1
//      package. This *does* carry CSRF surface, mitigated by SameSite=Lax on
//      the cookie itself (cross-origin POST/PATCH/PUT/DELETE never include the
//      cookie). The refresh cookie uses SameSite=Strict and is scoped to
//      /api/v1/auth, so it is not attached to non-auth endpoints at all.
//
// Two invariants protect the cookie path: every state-changing route must use
// a non-GET method (chi routers enforce per-method handlers), and no top-level
// GET endpoint may have side effects. Audit both before adding new routes — if
// either invariant breaks, a double-submit CSRF token layer becomes required.

type claimsKey struct{}

// SessionEpochReader looks up the current session_epoch for a user.
// Token epochs that don't match the DB row's epoch are rejected — this
// is what makes a stateless PASETO token revocable in seconds after
// admin demotion, delete, or force-logout.
//
// Interface is kept minimal so the auth package has no direct DB
// dependency. cmd/server supplies a gen.Queries-backed impl.
type SessionEpochReader interface {
	GetSessionEpoch(ctx context.Context, userID uuid.UUID) (int64, error)
}

// SessionStateReader is the optional per-sign-in extension of
// SessionEpochReader. When the configured reader implements it and a token
// carries a session ID (the sid claim), the middleware asks for the epoch AND
// whether that refresh session still exists, in one query — so revoking a
// single device (deleting its sessions row) rejects that device's access,
// asset and stream tokens on their next request, while the user's other
// devices are untouched. A token with no sid keeps the epoch-only check.
//
// sessionLive=false is an authoritative answer (fail closed), not an error;
// an error keeps epochValid's fail-open posture. ErrUserNotFound as for
// GetSessionEpoch.
type SessionStateReader interface {
	GetSessionState(ctx context.Context, userID, sessionID uuid.UUID) (epoch int64, sessionLive bool, err error)
}

// Authenticator validates Paseto access tokens and personal API keys.
type Authenticator struct {
	tokens *auth.TokenMaker
	epochs SessionEpochReader // optional; when nil the middleware skips the epoch check
	keys   APIKeyResolver     // optional; when nil API keys are refused (401)
	// hidden, if any, are the labels nobody is shown right now.
	hidden func() []string
	// touched throttles the last_used_at write per key (see touchAPIKey).
	touched sync.Map // uuid.UUID → time.Time
}

// NewAuthenticator creates an Authenticator.
func NewAuthenticator(tokens *auth.TokenMaker) *Authenticator {
	return &Authenticator{tokens: tokens}
}

// WithEpochReader attaches the session-epoch lookup. Without it, PASETO
// tokens remain valid until TTL expiry (the pre-hardening behavior).
// Production wiring supplies one; tests that don't care about
// revocation can omit.
func (a *Authenticator) WithEpochReader(r SessionEpochReader) *Authenticator {
	a.epochs = r
	return a
}

// WithAPIKeys enables personal API keys (`Authorization: Bearer osk_…` or
// `X-Api-Key: osk_…`). Without it a presented key is simply not a valid
// credential.
func (a *Authenticator) WithAPIKeys(r APIKeyResolver) *Authenticator {
	a.keys = r
	return a
}

// WithHidden has every request go without the titles that have one of these labels
// (auth.Claims.Hidden).
func (a *Authenticator) WithHidden(labels func() []string) *Authenticator {
	a.hidden = labels
	return a
}

// admit authenticates the request the way Required does: an API key when one
// is presented, otherwise the Bearer / cookie PASETO token (plus the ?token=
// carrier when allowQuery), with the revocation check applied. A nil claims
// result with a nil error means "no credential".
func (a *Authenticator) admit(r *http.Request, allowQuery bool) (*auth.Claims, error) {
	claims, err := a.credential(r, allowQuery)
	a.hide(claims)
	return claims, err
}

func (a *Authenticator) hide(claims *auth.Claims) {
	if claims != nil && a.hidden != nil {
		claims.Hidden = a.hidden()
	}
}

// credential is whoever the request's credential stands for.
func (a *Authenticator) credential(r *http.Request, allowQuery bool) (*auth.Claims, error) {
	if key, ok := presentedAPIKey(r); ok {
		return a.admitAPIKey(r, key)
	}
	var claims *auth.Claims
	var err error
	if allowQuery {
		claims, err = a.extractClaimsAllowQuery(r)
	} else {
		claims, err = a.extractClaims(r)
	}
	if err != nil || claims == nil {
		return nil, err
	}
	if !a.epochValid(r.Context(), claims) {
		return nil, errRevoked
	}
	return claims, nil
}

// errRevoked is admit's answer for a token that decrypted but has been
// revoked (epoch moved, session signed out, key deleted).
var errRevoked = errors.New("auth: credential revoked")

// ErrDuplicateAuthCookie means the request carried an OnScreen auth cookie
// (onscreen_at / onscreen_rt) more than once.
//
// Cookies ignore ports, and a sibling subdomain can set one for the parent
// domain, so another app on the same host can plant a second cookie of the
// same name — with a longer Path, which browsers send first. r.Cookie takes
// the first, so the planted session silently won (on a same-origin request
// CSRFGuard can't see). OnScreen only ever sets each cookie once (host-only,
// one Path), so a second copy is never ours: refuse rather than guess.
var ErrDuplicateAuthCookie = errors.New("auth: auth cookie sent more than once")

// AuthCookie returns the value of the named auth cookie ("" when absent or
// empty), or ErrDuplicateAuthCookie when the request carries it more than
// once. Every read of onscreen_at / onscreen_rt goes through here.
func AuthCookie(r *http.Request, name string) (string, error) {
	var value string
	seen := 0
	for _, c := range r.Cookies() {
		if c.Name != name {
			continue
		}
		seen++
		value = c.Value
	}
	if seen > 1 {
		return "", ErrDuplicateAuthCookie
	}
	return value, nil
}

// AuthCookieValues returns every value of the named cookie the request
// carries (sign-out revokes each one).
func AuthCookieValues(r *http.Request, name string) []string {
	var out []string
	for _, c := range r.Cookies() {
		if c.Name == name && c.Value != "" {
			out = append(out, c.Value)
		}
	}
	return out
}

// WriteAuthCookieConflict answers a request refused for ErrDuplicateAuthCookie:
// 400 AUTH_COOKIE_CONFLICT, so the client shows the message instead of
// looping through refresh.
func WriteAuthCookieConflict(w http.ResponseWriter, r *http.Request) {
	respond.Fail(w, r, http.StatusBadRequest, "AUTH_COOKIE_CONFLICT", "error.auth.cookieConflict", nil)
}

// writeAdmitError maps an admit failure onto the response: a read-only key
// on a write is a 403 the caller can act on, a duplicated auth cookie a 400,
// everything else a plain 401.
func writeAdmitError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, errAPIKeyReadOnly) {
		respond.Fail(w, r, http.StatusForbidden, "API_KEY_READ_ONLY", "error.apiKey.readOnly", nil)
		return
	}
	if errors.Is(err, ErrDuplicateAuthCookie) {
		WriteAuthCookieConflict(w, r)
		return
	}
	respond.Unauthorized(w, r)
}

// RequiredAllowQueryToken is `Required` plus a `?token=` query
// fallback. Designed for asset endpoints — `<img src=…>`, `<audio
// src=…>`, `<a download href=…>` — that can't carry an
// Authorization header and where cookies don't survive cross-
// origin (Tauri webview → remote OnScreen). DO NOT use on
// regular API routes: putting a long-lived bearer in a URL means
// it appears in server logs, browser history, and Referer
// headers, broadening the leak surface. Asset URLs are the
// trade-off — they're already private-cached and don't trigger
// external navigation.
//
// The query fallback only fires when both the Bearer header AND
// the cookie are absent, so browser builds (cookie auth) keep
// the existing path with no URL pollution.
func (a *Authenticator) RequiredAllowQueryToken(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		claims, err := a.admit(r, true)
		if err != nil || claims == nil {
			writeAdmitError(w, r, err)
			return
		}
		ctx := context.WithValue(r.Context(), claimsKey{}, claims)
		ctx = observability.ContextWithUserID(ctx, claims.UserID.String())
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// extractClaimsAllowQuery layers a `?token=<paseto>` lookup on top
// of the standard Bearer/cookie extraction. Used only by
// RequiredAllowQueryToken — broadcasting it via plain extractClaims
// would let a leaked asset URL grant general API access, which is
// exactly the trade-off this variant exists to scope.
//
// Only purpose-scoped tokens are honoured in the `?token=` carrier:
//
//   - purpose=stream — per-file token (24 h, file_id-bound). Valid only
//     on a route that carries the matching file UUID as its {id} /
//     {fileId} param (/media/stream, /media/download, /media/subtitles).
//   - purpose=asset — user-scoped read token (24 h, no resource
//     binding). Valid on any asset route; each handler still enforces
//     its own ACL (artwork library check, trickplay item access,
//     subtitle ownership). It is accepted on the file routes too, but
//     first-party clients use the stronger file-bound stream token
//     there — an asset token can read only what its user already can,
//     same scope the old access-token-in-URL had, minus the Bearer
//     replay surface.
//   - empty purpose — the general access token. REJECTED here: putting
//     a general-API credential in a URL (logs, Referer, history) was an
//     SSRF/credential-leak vector. Browsers don't hit this path (they
//     authenticate assets via the httpOnly cookie through extractClaims
//     above); cross-origin clients send a stream/asset token instead.
func (a *Authenticator) extractClaimsAllowQuery(r *http.Request) (*auth.Claims, error) {
	// A valid Bearer/cookie session wins outright.
	hdrClaims, hdrErr := a.extractClaims(r)
	if hdrClaims != nil {
		return hdrClaims, nil
	}
	// Otherwise fall back to the purpose-scoped ?token= carrier. This fires even
	// when the header/cookie path *errored* (e.g. an expired cookie): EventSource
	// (SSE), <img>, and native players can't resend a Bearer, so a short-lived
	// access-token cookie that lapsed mid-stream must not shadow a still-valid
	// asset/stream token sitting in the URL. Safe because the query path below
	// only honours purpose=stream (file-bound) / purpose=asset and rejects the
	// general token outright — a stale cookie can't widen what a URL token grants.
	tok := r.URL.Query().Get("token")
	if tok == "" {
		return nil, hdrErr // no query carrier — preserve the header/cookie result
	}
	claims, err := a.tokens.ValidateAccessToken(tok)
	if err != nil || claims == nil {
		return claims, err
	}
	switch claims.Purpose {
	case "stream":
		// Bind enforcement: the token's file_id must match the file-scoped
		// path param. If no such param is present, the token is out of scope
		// here — a file-bound token shouldn't be honoured on a non-file route.
		want := fileScopedParam(r)
		if want == "" {
			return nil, fmt.Errorf("validate token: stream token presented on non-file-scoped route")
		}
		if claims.FileID == nil || claims.FileID.String() != want {
			return nil, fmt.Errorf("validate token: stream token file_id mismatch")
		}
	case "asset":
		// User-scoped; valid on any asset route. No binding check —
		// the per-handler ACL is the authorization gate.
	default:
		// Empty (general access token) or any unknown purpose: not a
		// legitimate URL credential. Closing this is the point of the
		// asset-token work — a general token must never travel in a URL.
		return nil, fmt.Errorf("validate token: %q tokens are not accepted as a ?token= query credential", claims.Purpose)
	}
	return claims, nil
}

// RequiredOrQueryCapability is Required, except for a request that carries
// no credential of its own (no Authorization header, no session cookie, no
// API key) but does carry a ?token=: that one reaches next WITHOUT claims,
// and next must check the token itself. It exists for capabilities a URL
// token proves on its own — DELETE /transcode/sessions/{sid}, where the
// session's segment token (the one every playlist and segment fetch of the
// session already carries) shows the caller holds that session. A request
// with any credential goes through Required unchanged: a bad bearer is
// still a 401, never a fall-through to the token.
func (a *Authenticator) RequiredOrQueryCapability(next http.Handler) http.Handler {
	required := a.Required(next)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !presentsCredential(r) && r.URL.Query().Get("token") != "" {
			next.ServeHTTP(w, r)
			return
		}
		required.ServeHTTP(w, r)
	})
}

// presentsCredential reports whether r carries anything admit would read as
// the caller's own credential.
func presentsCredential(r *http.Request) bool {
	if r.Header.Get("Authorization") != "" {
		return true
	}
	if c, err := r.Cookie("onscreen_at"); err == nil && c.Value != "" {
		return true
	}
	_, ok := presentedAPIKey(r)
	return ok
}

// Required rejects unauthenticated requests with 401. When an epoch
// reader is configured, tokens whose session_epoch doesn't match the
// DB's current value are also rejected — this is how admin demotion
// or user delete take effect before the token's 1h TTL.
func (a *Authenticator) Required(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		claims, err := a.admit(r, false)
		if err != nil || claims == nil {
			writeAdmitError(w, r, err)
			return
		}
		ctx := context.WithValue(r.Context(), claimsKey{}, claims)
		ctx = observability.ContextWithUserID(ctx, claims.UserID.String())
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// Optional parses the token if present but does not reject unauthenticated requests.
//
// Personal API keys are deliberately NOT read here: Optional fronts only the
// sign-in endpoints (login, refresh, register…), which refuse keys outright
// (RefuseAPIKey) — an admin's key must never be able to create users through
// /auth/register's "admin creates a user" path.
func (a *Authenticator) Optional(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		claims, _ := a.extractClaims(r)
		if claims != nil && a.epochValid(r.Context(), claims) {
			a.hide(claims)
			ctx := context.WithValue(r.Context(), claimsKey{}, claims)
			ctx = observability.ContextWithUserID(ctx, claims.UserID.String())
			r = r.WithContext(ctx)
		}
		next.ServeHTTP(w, r)
	})
}

// SessionStillValid re-runs the revocation check the middleware applied when
// the request was admitted (session_epoch match / user still exists) against
// already-parsed claims. Long-lived responses — the SSE notification stream —
// call it periodically so a logout, demote, password reset or delete closes a
// stream that was opened before it, instead of letting it run forever.
// Same fail-open-on-DB-error posture as the admission check (see epochValid).
func (a *Authenticator) SessionStillValid(ctx context.Context, claims *auth.Claims) bool {
	if claims == nil {
		return false
	}
	return a.epochValid(ctx, claims)
}

// epochValid compares the token's session_epoch against the DB's
// current value. Missing reader → skip (legacy test setup); DB error
// → fail-open (we don't want a DB blip to log everybody out) but log
// as a concern; mismatch → fail-closed.
//
// The reader must query the PRIMARY (read-write) pool, not a replica:
// revocation is an epoch bump written to the primary, and reading it from a
// lagging replica would keep a just-revoked token working for the length of
// the replication lag. cmd/server wires sessionEpochAdapter to rwPool.
//
// Zero-epoch tokens minted before the field existed match any row —
// they age out within 1h via TTL, and after a single demote/delete
// the DB row's epoch diverges so they're rejected anyway.
func (a *Authenticator) epochValid(ctx context.Context, claims *auth.Claims) bool {
	if claims.APIKeyID != uuid.Nil {
		// Minted under (or built from) a personal API key: valid only while
		// the key exists and the user's epoch hasn't moved.
		return a.apiKeyStillValid(ctx, claims)
	}
	if a.epochs == nil {
		return true
	}
	var current int64
	var err error
	if sr, ok := a.epochs.(SessionStateReader); ok && claims.SessionID != uuid.Nil {
		var live bool
		current, live, err = sr.GetSessionState(ctx, claims.UserID, claims.SessionID)
		if err == nil && !live {
			// The sign-in this token belongs to was revoked (signed out from
			// Settings ▸ Security, by an admin, or swept by a family burn).
			return false
		}
	} else {
		current, err = a.epochs.GetSessionEpoch(ctx, claims.UserID)
	}
	if err != nil {
		// Fail closed when the user row is gone — a deleted user's PASETO
		// token must stop working immediately, not ride out the 1h TTL.
		if errors.Is(err, ErrUserNotFound) {
			return false
		}
		// ACCEPTED RISK — fail open on any other error. A DB hiccup must not
		// log every user out, so while the epoch lookup is failing, a token
		// revoked by an earlier epoch bump is honoured again until the
		// lookup recovers (or the token's own TTL ends). The revocation
		// itself can't be lost — the bump is a committed write — but its
		// enforcement is suspended for the duration of the outage. Reviewed
		// and accepted as a Low: exploiting it needs an already-revoked
		// token AND a concurrent primary-DB failure, during which most
		// authenticated handlers fail anyway.
		return true
	}
	if claims.SessionEpoch == 0 {
		// Token predates the session_epoch field. Accept but treat the
		// next demote/delete as authoritative.
		return current == 0
	}
	return claims.SessionEpoch == current
}

// AdminRequired rejects non-admin users with 403.
//
// Mounted inside the authenticated group, it checks the claims already on
// the context — those Required admitted, or the target's that ViewAs
// substituted — instead of authenticating the request a second time. It
// used to re-run Required, which re-read the cookie and replaced a view_as
// identity with the real admin's, so "view as" a non-admin still opened
// every admin-only route. Only a general-purpose session's claims are
// reused (a purpose-scoped ?token= asset or stream token is never an admin
// credential); with none on the context it authenticates itself as before.
func (a *Authenticator) AdminRequired(next http.Handler) http.Handler {
	check := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		claims := ClaimsFromContext(r.Context())
		if claims == nil || !claims.IsAdmin {
			respond.Forbidden(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
	required := a.Required(check)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if c := ClaimsFromContext(r.Context()); c != nil && c.Purpose == "" {
			check.ServeHTTP(w, r)
			return
		}
		required.ServeHTTP(w, r)
	})
}

// ClaimsFromContext returns the auth claims stored in ctx, or nil if not present.
func ClaimsFromContext(ctx context.Context) *auth.Claims {
	v, _ := ctx.Value(claimsKey{}).(*auth.Claims)
	return v
}

// ImpersonationLookup loads the fields the view-as middleware needs to
// synthesize a target user's claims. Returns ErrUserNotFound when the
// row is gone — the middleware maps that to 404 so admins can't probe
// for live user IDs.
type ImpersonationLookup interface {
	GetUserForImpersonation(ctx context.Context, userID uuid.UUID) (ImpersonatedUser, error)
}

// ImpersonatedUser carries the subset of users.* the view-as
// middleware substitutes into the request claims.
type ImpersonatedUser struct {
	ID               uuid.UUID
	Username         string
	IsAdmin          bool
	MaxContentRating string
	// BlockedLabels / AllowedLabels: the target's label restriction, so
	// "view as" shows exactly what the label filter leaves them.
	BlockedLabels []string
	AllowedLabels []string
}

// ViewAs returns a middleware that, when an admin appends
// `?view_as=<uuid>` to a GET request, swaps the auth claims for the
// target user's so every downstream handler executes the same DB
// queries with the same content-rating ceiling and library access
// the target would see. Verifies the policy stack end-to-end without
// having to PIN-switch.
//
// Read-only by design: any non-GET request that carries the param
// returns 403, so an admin can't accidentally write while
// impersonating (and clients that auto-append the param to every
// fetch don't break write paths). The original claims are *not*
// preserved on the context — handlers see exactly what the target
// would see, including admin handlers refusing because the target
// lacks the role.
//
// When the param is absent the middleware is a pass-through; safe to
// mount unconditionally on any router that already runs Required.
//
// auditor may be nil; when set, every successful impersonation emits
// a single audit.ActionImpersonateBegin record with the *real* admin's
// UserID as actor and the target user's ID in the target column. The
// downstream request log line otherwise attributes the GETs to the
// target user (since the synthetic claims carry their identity), so
// without this trail an admin can browse another user's home page,
// history, libraries, etc. with no forensic record.
func (a *Authenticator) ViewAs(lookup ImpersonationLookup, auditor ViewAsAuditor) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw := r.URL.Query().Get("view_as")
			if raw == "" {
				next.ServeHTTP(w, r)
				return
			}
			// Block on non-GET so a client that adds the param to every
			// request can't accidentally mutate state as the target.
			if r.Method != http.MethodGet {
				respond.Error(w, r, http.StatusForbidden, "FORBIDDEN", "view_as is only supported on GET requests")
				return
			}
			caller := ClaimsFromContext(r.Context())
			if caller == nil || !caller.IsAdmin {
				respond.Error(w, r, http.StatusForbidden, "FORBIDDEN", "view_as requires admin")
				return
			}
			targetID, err := uuid.Parse(raw)
			if err != nil {
				respond.Error(w, r, http.StatusBadRequest, "BAD_REQUEST", "view_as: invalid uuid")
				return
			}
			target, err := lookup.GetUserForImpersonation(r.Context(), targetID)
			if err != nil {
				if errors.Is(err, ErrUserNotFound) {
					http.NotFound(w, r)
					return
				}
				respond.InternalError(w, r)
				return
			}
			// Stamp the audit trail before context swap so the actor is
			// the *real* admin, not the synthetic target. The auditor
			// gets the raw request and can pull whatever client-IP /
			// header context it needs (the audit package already has
			// ClientIP; importing it here would couple middleware to
			// audit's deps).
			if auditor != nil {
				adminID := caller.UserID
				auditor.LogImpersonate(r, &adminID, target.ID)
			}
			synth := *caller // copy so we don't mutate the cached claims
			synth.UserID = target.ID
			synth.Username = target.Username
			synth.IsAdmin = target.IsAdmin
			synth.MaxContentRating = target.MaxContentRating
			// The admin's sign-in is not one of the target's: a sid paired
			// with the target's user ID would name no session of theirs.
			synth.SessionID = uuid.Nil
			synth.BlockedLabels = target.BlockedLabels
			synth.AllowedLabels = target.AllowedLabels
			next.ServeHTTP(w, r.WithContext(WithClaims(r.Context(), &synth)))
		})
	}
}

// ViewAsAuditor is the narrow audit-write interface ViewAs depends on.
// Defined here (instead of importing internal/audit) so the middleware
// package stays free of the audit package's transitive deps. The
// adapter on the cmd/server side wraps audit.Logger.Log and pulls
// client IP via audit.ClientIP from the raw request.
type ViewAsAuditor interface {
	LogImpersonate(r *http.Request, adminID *uuid.UUID, targetID uuid.UUID)
}

// WithClaims returns a copy of ctx with the given claims attached.
// Used by tests and server-to-server handlers that construct contexts directly.
func WithClaims(ctx context.Context, claims *auth.Claims) context.Context {
	return context.WithValue(ctx, claimsKey{}, claims)
}

func (a *Authenticator) extractClaims(r *http.Request) (*auth.Claims, error) {
	// Native API: Authorization: Bearer <paseto>
	if bearer := r.Header.Get("Authorization"); strings.HasPrefix(bearer, "Bearer ") {
		token := strings.TrimPrefix(bearer, "Bearer ")
		return a.validateGeneralPurposeToken(token)
	}

	// Browser cookie fallback: httpOnly access-token cookie set by auth handlers.
	// Sent twice, it isn't read at all (see ErrDuplicateAuthCookie).
	v, err := AuthCookie(r, "onscreen_at")
	if err != nil {
		return nil, err
	}
	if v != "" {
		return a.validateGeneralPurposeToken(v)
	}

	return nil, nil
}

// validateGeneralPurposeToken decrypts a token and rejects narrowly-
// scoped variants (purpose=stream) so they can't be presented as a
// Bearer to a non-asset API route. Stream tokens flow only through
// extractClaimsAllowQuery's `?token=` path on /media/stream and
// /media/subtitles, which additionally enforces the file_id binding.
func (a *Authenticator) validateGeneralPurposeToken(token string) (*auth.Claims, error) {
	claims, err := a.tokens.ValidateAccessToken(token)
	if err != nil {
		return nil, err
	}
	if claims != nil && claims.Purpose != "" {
		// Any token with a non-empty purpose is scoped to a specific
		// asset route (today: stream). Reject on the general path so
		// a leaked stream URL can't grant settings / item-mutation
		// access via Bearer header.
		return nil, fmt.Errorf("validate token: purpose=%q not accepted on general route", claims.Purpose)
	}
	return claims, nil
}

// userIDFromContext retrieves the user ID string from context (set by auth middleware).
func userIDFromContext(ctx context.Context) string {
	return observability.UserIDFromContext(ctx)
}

// fileScopedParam returns the value of the route's file-id path parameter,
// matching the parameter NAME case-insensitively.
//
// chi's URLParam is case-sensitive. This lookup used to check only "id" and
// "fileId", but the static-ABR routes declare {fileID} (capital D) — so both
// lookups missed, the binding fell through to "presented on non-file-scoped
// route", and every purpose=stream token was rejected on those routes. The
// failure was invisible in a browser, which carries the auth cookie instead.
//
// Scanning the route's actual parameters means a future route that picks yet
// another spelling can't silently re-break the binding.
func fileScopedParam(r *http.Request) string {
	rctx := chi.RouteContext(r.Context())
	if rctx == nil {
		return ""
	}
	for i, k := range rctx.URLParams.Keys {
		if i >= len(rctx.URLParams.Values) {
			break
		}
		switch strings.ToLower(k) {
		case "id", "fileid":
			if v := rctx.URLParams.Values[i]; v != "" {
				return v
			}
		}
	}
	return ""
}
