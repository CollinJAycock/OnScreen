package v1

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"golang.org/x/crypto/bcrypt"

	"github.com/onscreen/onscreen/internal/api/middleware"
	"github.com/onscreen/onscreen/internal/api/respond"
	"github.com/onscreen/onscreen/internal/audit"
	"github.com/onscreen/onscreen/internal/auth"
	"github.com/onscreen/onscreen/internal/contentrating"
	"github.com/onscreen/onscreen/internal/db/gen"
	"github.com/onscreen/onscreen/internal/i18n"
	"github.com/onscreen/onscreen/internal/itemlabel"
)

// Sentinel errors returned by UserService.
var (
	ErrBadPIN             = errors.New("PIN must be exactly 4 digits")
	ErrInvalidCredentials = errors.New("invalid credentials")
	// ErrReauthNoLocalPassword is returned by a ReauthVerifier when the account
	// is federated (OIDC/SAML/LDAP) and has no local password to re-verify
	// against. Callers decide whether that means "refuse the step-up" (the
	// worker-credentials reveal) or "no local step-up is possible, fall back to
	// the base gate" (restore).
	ErrReauthNoLocalPassword = errors.New("re-verification requires a password-based account")
	// ErrNoLocalPassword is returned by UserService.ChangePassword for an
	// account with no local password to change: one that signs in through
	// single sign-on or LDAP, or a managed profile.
	ErrNoLocalPassword = errors.New("this account has no OnScreen password to change")
)

// SwitchableUser is a public-safe user representation for the user picker.
type SwitchableUser struct {
	ID       uuid.UUID `json:"id"`
	Username string    `json:"username"`
	IsAdmin  bool      `json:"is_admin"`
	HasPin   bool      `json:"has_pin"`
}

// PINSwitchResult is returned by VerifyPIN on success.
type PINSwitchResult struct {
	UserID           uuid.UUID
	Username         string
	IsAdmin          bool
	MaxContentRating string
	BlockedLabels    []string
	AllowedLabels    []string
	SessionEpoch     int64
}

// UserService manages user profile operations.
type UserService interface {
	// ChangePassword checks current against the stored hash and stores a
	// hash of next. ErrInvalidCredentials when current is wrong,
	// ErrNoLocalPassword when the account has no local password.
	ChangePassword(ctx context.Context, userID uuid.UUID, current, next string) error
	ListSwitchable(ctx context.Context, callerID uuid.UUID) ([]SwitchableUser, error)
	VerifyPIN(ctx context.Context, callerID, targetID uuid.UUID, rawPIN string) (*PINSwitchResult, error)
}

// UserDB defines the database interface for user admin operations.
type UserDB interface {
	ListUsers(ctx context.Context) ([]gen.ListUsersRow, error)
	// DeleteUserGuarded and SetUserAdminGuarded refuse, inside the same
	// statement, to remove the last admin (users.sql has the locking that
	// makes that hold under concurrency). SetUserAdminGuarded also bumps the
	// session epoch and deletes the user's sign-ins in that statement.
	DeleteUserGuarded(ctx context.Context, id uuid.UUID) (gen.DeleteUserGuardedRow, error)
	SetUserAdminGuarded(ctx context.Context, arg gen.SetUserAdminGuardedParams) (gen.SetUserAdminGuardedRow, error)
	BumpSessionEpoch(ctx context.Context, id uuid.UUID) error
	DeleteSessionsForUser(ctx context.Context, userID uuid.UUID) error
	DeleteOtherSessionsForUser(ctx context.Context, arg gen.DeleteOtherSessionsForUserParams) (int64, error)
	UpdateUserPassword(ctx context.Context, arg gen.UpdateUserPasswordParams) error
	// DeleteAPIKeysForUser: an admin password reset revokes the user's
	// personal API keys along with their sign-ins.
	DeleteAPIKeysForUser(ctx context.Context, userID uuid.UUID) (int64, error)
	ListManagedProfiles(ctx context.Context, parentUserID pgtype.UUID) ([]gen.ListManagedProfilesRow, error)
	ListAllManagedProfiles(ctx context.Context) ([]gen.ListAllManagedProfilesRow, error)
	CreateManagedProfile(ctx context.Context, arg gen.CreateManagedProfileParams) (gen.CreateManagedProfileRow, error)
	UpdateManagedProfile(ctx context.Context, arg gen.UpdateManagedProfileParams) (gen.UpdateManagedProfileRow, error)
	UpdateManagedProfileAdmin(ctx context.Context, arg gen.UpdateManagedProfileAdminParams) (gen.UpdateManagedProfileAdminRow, error)
	DeleteManagedProfile(ctx context.Context, arg gen.DeleteManagedProfileParams) error
	DeleteManagedProfileAdmin(ctx context.Context, id uuid.UUID) error
	GetUserPreferences(ctx context.Context, id uuid.UUID) (gen.GetUserPreferencesRow, error)
	UpdateUserPreferences(ctx context.Context, arg gen.UpdateUserPreferencesParams) error
	UpdateUserUILanguage(ctx context.Context, arg gen.UpdateUserUILanguageParams) error
	UpdateUserHubLayout(ctx context.Context, arg gen.UpdateUserHubLayoutParams) error
	UpdateUserQualityProfile(ctx context.Context, arg gen.UpdateUserQualityProfileParams) error
	UpdateUserContentRating(ctx context.Context, arg gen.UpdateUserContentRatingParams) error
	// ListManagedProfileIDs backs the revocation cascade that must accompany
	// the content-rating cascade — see SetContentRating.
	ListManagedProfileIDs(ctx context.Context, parentUserID pgtype.UUID) ([]uuid.UUID, error)
	// The label restriction (blocked / allowed labels, migration 00047):
	// cascades to managed profiles like UpdateUserContentRating.
	GetUserLabelRestrictions(ctx context.Context, id uuid.UUID) (gen.GetUserLabelRestrictionsRow, error)
	UpdateUserLabelRestrictions(ctx context.Context, arg gen.UpdateUserLabelRestrictionsParams) error
	UpdateUserStreamCaps(ctx context.Context, arg gen.UpdateUserStreamCapsParams) error
	GetUserStreamCaps(ctx context.Context, id uuid.UUID) (gen.GetUserStreamCapsRow, error)
	SetProfileInheritLibraryAccess(ctx context.Context, arg gen.SetProfileInheritLibraryAccessParams) (int64, error)
	// SetUserRequestPermissions backs the per-user media-request
	// auto-approval toggles. Rows affected = 0 means no such user.
	SetUserRequestPermissions(ctx context.Context, arg gen.SetUserRequestPermissionsParams) (int64, error)
}

// UserLibraryAccessService is the subset of the library service needed to
// read/write per-user library grants. Kept small so the user handler doesn't
// depend on the whole library service API surface. The adapter is responsible
// for looking up the target user's is_admin flag to decide whether to report
// every library as enabled.
type UserLibraryAccessService interface {
	ListAccessForUser(ctx context.Context, userID uuid.UUID) ([]UserLibraryAccessEntry, error)
	ReplaceAccessForUser(ctx context.Context, userID uuid.UUID, libraryIDs []uuid.UUID) error
}

// UserLibraryAccessEntry is a flat shape suitable for returning over JSON
// without pulling the full library domain type into this package.
type UserLibraryAccessEntry struct {
	LibraryID uuid.UUID `json:"library_id"`
	Name      string    `json:"name"`
	Type      string    `json:"type"`
	Enabled   bool      `json:"enabled"`
}

// SegmentTokenRevoker wipes every outstanding HLS segment token for a
// user. Wired into credential-rotation paths (password reset, admin
// demote) so an active playback can't outlive the access-token
// revocation by up to 4h. Optional — nil means tokens age out via TTL.
type SegmentTokenRevoker interface {
	RevokeAllForUser(ctx context.Context, userID uuid.UUID) error
}

// UserHandler handles /api/v1/users endpoints.
type UserHandler struct {
	users     UserService
	db        UserDB
	tokens    *auth.TokenMaker
	segTokens SegmentTokenRevoker
	logger    *slog.Logger
	audit     *audit.Logger
	libAccess UserLibraryAccessService
	throttle  FailureThrottle
}

// FailureThrottle is the brute-force counter the PIN-switch path uses to lock
// out repeated bad PINs against a target user. Satisfied by *valkey.RateLimiter;
// nil in tests that don't exercise throttling (the handler no-ops the gate).
type FailureThrottle interface {
	CheckFailures(ctx context.Context, key string, limit int) (bool, error)
	IncrFailure(ctx context.Context, key string, window time.Duration)
	ResetFailures(ctx context.Context, key string)
}

const (
	// pinSwitchMaxFailures / pinSwitchFailWindow bound PIN-switch guessing.
	// A 4-digit PIN has only 10⁴ values and mints a token carrying the
	// TARGET's privileges (including admin), so without a lockout it's
	// brute-forceable in minutes. 5 failures per 15 min per target makes
	// exhausting the space take days while leaving genuine "wrong PIN"
	// retries unaffected.
	pinSwitchMaxFailures = 5
	pinSwitchFailWindow  = 15 * time.Minute

	// passwordChangeMaxFailures / passwordChangeFailWindow bound guesses at
	// the current password through PUT /users/me/password, so a borrowed
	// signed-in browser can't be used to brute-force the account password.
	passwordChangeMaxFailures = 5
	passwordChangeFailWindow  = 15 * time.Minute

	// maxProfilesPerAccount caps the managed profiles one account can own.
	// Creating a profile is open to every signed-in user and each one is a
	// users row (with its own sessions, watch state and requests), so the
	// count needs a bound; 20 is far past any household.
	maxProfilesPerAccount = 20
)

// serverError logs err with msg and attrs, then answers 500. The handler's
// 500s go through it so that a failure (a user delete, a role change) leaves
// a trace in the log instead of a bare "an unexpected error occurred".
func (h *UserHandler) serverError(w http.ResponseWriter, r *http.Request, msg string, err error, attrs ...any) {
	if h.logger != nil {
		h.logger.ErrorContext(r.Context(), msg, append(attrs, "err", err)...)
	}
	respond.InternalError(w, r)
}

// WithAudit attaches an audit logger. Returns the handler for chaining.
func (h *UserHandler) WithAudit(a *audit.Logger) *UserHandler {
	h.audit = a
	return h
}

// NewUserHandler creates a UserHandler.
func NewUserHandler(users UserService) *UserHandler {
	return &UserHandler{users: users}
}

// WithDB attaches the admin DB queries. Returns the handler for chaining.
func (h *UserHandler) WithDB(db UserDB) *UserHandler {
	h.db = db
	return h
}

// WithTokenMaker attaches the token maker for PIN switch.
func (h *UserHandler) WithTokenMaker(tokens *auth.TokenMaker, logger *slog.Logger) *UserHandler {
	h.tokens = tokens
	h.logger = logger
	return h
}

// WithLibraryAccess attaches the library-access service used by the per-user
// library grant endpoints.
func (h *UserHandler) WithLibraryAccess(svc UserLibraryAccessService) *UserHandler {
	h.libAccess = svc
	return h
}

// WithSegmentTokenRevoker attaches the HLS segment-token revoker so password
// changes and admin demotes also wipe in-flight playback credentials.
func (h *UserHandler) WithSegmentTokenRevoker(r SegmentTokenRevoker) *UserHandler {
	h.segTokens = r
	return h
}

// WithPINThrottle attaches the brute-force throttle used by PINSwitch.
func (h *UserHandler) WithPINThrottle(t FailureThrottle) *UserHandler {
	h.throttle = t
	return h
}

// ── Admin user management ─────────────────────────────────────────────────────

type userListEntry struct {
	ID        uuid.UUID `json:"id"`
	Username  string    `json:"username"`
	IsAdmin   bool      `json:"is_admin"`
	CreatedAt time.Time `json:"created_at"`
	// Per-user media-request auto-approval toggles, as stored. They have no
	// effect while the user has a content-rating ceiling, and an admin's own
	// requests are auto-approved regardless.
	AutoApproveMovies bool `json:"auto_approve_movies"`
	AutoApproveTV     bool `json:"auto_approve_tv"`
	// The user's content-rating ceiling, when set — lets the admin UI explain
	// that the toggles above are inert for this user.
	MaxContentRating *string `json:"max_content_rating,omitempty"`
	// CanRequest: false blocks the user's new requests (admins are never
	// blocked). The quotas are per-window request limits; null = the server
	// default applies, 0 = unlimited. Always present so the UI can bind them.
	CanRequest         bool   `json:"can_request"`
	RequestQuotaMovies *int32 `json:"request_quota_movies"`
	RequestQuotaTV     *int32 `json:"request_quota_tv"`
	// The user's label restriction (PUT /users/{id}/label-restrictions):
	// never shown items carrying a blocked label; when allowed_labels is
	// non-empty, shown only items carrying one of them. Always present.
	BlockedLabels []string `json:"blocked_labels"`
	AllowedLabels []string `json:"allowed_labels"`
	// TOTPEnabled: the user signs in with a second factor. Lets the admin UI
	// offer "Reset two-factor" (POST /users/{id}/totp/reset) only where it
	// does something.
	TOTPEnabled bool `json:"totp_enabled"`
}

func tsToTime(ts pgtype.Timestamptz) time.Time {
	if ts.Valid {
		return ts.Time
	}
	return time.Time{}
}

// ListUsers handles GET /api/v1/users — returns all users (admin only).
func (h *UserHandler) ListUsers(w http.ResponseWriter, r *http.Request) {
	if h.db == nil {
		respond.InternalError(w, r)
		return
	}

	rows, err := h.db.ListUsers(r.Context())
	if err != nil {
		h.serverError(w, r, "list users", err)
		return
	}

	users := make([]userListEntry, len(rows))
	for i, row := range rows {
		users[i] = userListEntry{
			ID:                row.ID,
			Username:          row.Username,
			IsAdmin:           row.IsAdmin,
			CreatedAt:         tsToTime(row.CreatedAt),
			AutoApproveMovies: row.AutoApproveMovies,
			AutoApproveTV:     row.AutoApproveTv,
			MaxContentRating:  row.MaxContentRating,

			CanRequest:         row.CanRequest,
			RequestQuotaMovies: row.RequestQuotaMovies,
			RequestQuotaTV:     row.RequestQuotaTv,
			BlockedLabels:      nonNilStrings(row.BlockedLabels),
			AllowedLabels:      nonNilStrings(row.AllowedLabels),
			TOTPEnabled:        row.TotpEnabled,
		}
	}
	respond.List(w, r, users, int64(len(users)), "")
}

// DeleteUser handles DELETE /api/v1/users/{id} — deletes a user (admin only).
// Prevents self-deletion.
func (h *UserHandler) DeleteUser(w http.ResponseWriter, r *http.Request) {
	if h.db == nil {
		respond.InternalError(w, r)
		return
	}

	claims := middleware.ClaimsFromContext(r.Context())
	if claims == nil {
		respond.Forbidden(w, r)
		return
	}

	targetID, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		respond.BadRequest(w, r, "invalid user id")
		return
	}

	if targetID == claims.UserID {
		respond.BadRequestT(w, r, "error.user.cannotDeleteSelf", nil)
		return
	}

	// The caller can't delete themselves, but two admins deleting each other
	// at once could still leave none; the guarded delete refuses the second.
	res, err := h.db.DeleteUserGuarded(r.Context(), targetID)
	if err != nil {
		h.serverError(w, r, "delete user", err, "target_id", targetID)
		return
	}
	if !res.Deleted {
		if res.UserExists {
			respond.BadRequestT(w, r, "error.user.lastAdminDelete", nil)
			return
		}
		respond.NoContent(w) // already gone: deleting is idempotent
		return
	}
	if h.audit != nil {
		h.audit.Log(r.Context(), &claims.UserID, audit.ActionUserDelete, targetID.String(), nil, audit.ClientIP(r))
	}
	respond.NoContent(w)
}

// DeleteSelf handles DELETE /api/v1/users/me — a user deletes their own
// account. Refuses if the caller is the last admin (deleting them would lock
// everyone out), audits the deletion, and clears the auth cookies. The access
// token dies on the next request regardless: the user row is gone, so the
// epoch check fails closed on ErrUserNotFound.
func (h *UserHandler) DeleteSelf(w http.ResponseWriter, r *http.Request) {
	if h.db == nil {
		respond.InternalError(w, r)
		return
	}
	claims := middleware.ClaimsFromContext(r.Context())
	if claims == nil {
		respond.Unauthorized(w, r)
		return
	}
	// A 4-digit PIN must not be able to destroy the account it switched into.
	if blockSwitchedSession(w, r, "error.pinSession.deleteAccount") {
		return
	}
	// The last-admin check and the delete are one statement (see
	// DeleteUserGuarded): counting admins first and deleting after let two
	// admins deleting themselves at the same moment both pass the count. It
	// also reads the admin flag from the row, not from the token.
	res, err := h.db.DeleteUserGuarded(r.Context(), claims.UserID)
	if err != nil {
		h.serverError(w, r, "delete own account", err, "user_id", claims.UserID)
		return
	}
	if !res.Deleted && res.UserExists {
		respond.BadRequestT(w, r, "error.user.lastAdminDelete", nil)
		return
	}
	if res.Deleted && h.audit != nil {
		h.audit.Log(r.Context(), &claims.UserID, audit.ActionUserDelete, claims.UserID.String(), nil, audit.ClientIP(r))
	}
	clearAuthCookies(w, r) // also when the row was already gone
	respond.NoContent(w)
}

// SetAdmin handles PATCH /api/v1/users/{id} — sets admin status (admin only).
// Prevents demoting the last admin.
func (h *UserHandler) SetAdmin(w http.ResponseWriter, r *http.Request) {
	if h.db == nil {
		respond.InternalError(w, r)
		return
	}

	claims := middleware.ClaimsFromContext(r.Context())
	if claims == nil {
		respond.Forbidden(w, r)
		return
	}

	targetID, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		respond.BadRequest(w, r, "invalid user id")
		return
	}

	var body struct {
		IsAdmin *bool `json:"is_admin"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.IsAdmin == nil {
		respond.BadRequest(w, r, "is_admin field is required")
		return
	}

	// One statement does the whole change (SetUserAdminGuarded): it refuses to
	// demote the last admin, sets the role, bumps the session epoch (revoking
	// the access / asset / stream tokens already issued) and deletes the
	// user's sign-ins (revoking their refresh tokens), so a demoted admin
	// can't ride out an access token's TTL. Counting admins first and writing
	// after let two admins demoting each other both pass the count, and a
	// failed epoch bump after the role write left the worst possible state:
	// role changed, old tokens live.
	res, err := h.db.SetUserAdminGuarded(r.Context(), gen.SetUserAdminGuardedParams{
		ID:      targetID,
		IsAdmin: *body.IsAdmin,
	})
	if err != nil {
		h.serverError(w, r, "set admin role", err, "target_id", targetID)
		return
	}
	if !res.UserExists {
		respond.NotFound(w, r)
		return
	}
	if !res.Updated {
		respond.BadRequestT(w, r, "error.user.lastAdminRemove", nil)
		return
	}
	// HLS segment tokens live in Valkey with their own 4h TTL and don't
	// participate in session_epoch checks (HLS.js can't carry headers, so
	// the carrier is a query-string capability). Revoke them here too —
	// a demoted admin shouldn't keep streaming for hours.
	if h.segTokens != nil {
		if err := h.segTokens.RevokeAllForUser(r.Context(), targetID); err != nil && h.logger != nil {
			h.logger.WarnContext(r.Context(), "revoke segment tokens after role change",
				"target_id", targetID, "err", err)
		}
	}
	if h.audit != nil {
		h.audit.Log(r.Context(), &claims.UserID, audit.ActionUserRoleChange, targetID.String(), map[string]any{"is_admin": *body.IsAdmin}, audit.ClientIP(r))
	}
	respond.NoContent(w)
}

// ResetPassword handles PUT /api/v1/users/{id}/password — admin resets a user's password.
func (h *UserHandler) ResetPassword(w http.ResponseWriter, r *http.Request) {
	if h.db == nil {
		respond.InternalError(w, r)
		return
	}

	targetID, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		respond.BadRequest(w, r, "invalid user id")
		return
	}

	var body struct {
		Password string `json:"password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		respond.BadRequest(w, r, "invalid request body")
		return
	}
	if err := ValidatePassword(body.Password); err != nil {
		badRequestErr(w, r, err)
		return
	}

	hash, err := bcrypt.GenerateFromPassword([]byte(body.Password), 12)
	if err != nil {
		h.serverError(w, r, "admin password reset: hash password", err)
		return
	}
	hashStr := string(hash)
	if err := h.db.UpdateUserPassword(r.Context(), gen.UpdateUserPasswordParams{
		ID:           targetID,
		PasswordHash: &hashStr,
	}); err != nil {
		h.serverError(w, r, "admin password reset: update password", err, "target_id", targetID)
		return
	}
	// Invalidate every existing session for the target user. The password
	// change is the user's "I'm compromised, kick everyone out" lever — if
	// we leave the existing PASETO access tokens (1h TTL) and refresh
	// tokens (30d) in place, an attacker who already grabbed a session
	// keeps it. Bumping the epoch revokes outstanding access tokens
	// immediately; deleting refresh-token rows revokes the refresh path; and
	// the user's personal API keys go too, since a key minted from a stolen
	// session would otherwise outlive the reset (see revokeAllAPIKeys).
	if err := h.db.BumpSessionEpoch(r.Context(), targetID); err != nil {
		h.serverError(w, r, "admin password reset: bump session epoch", err, "target_id", targetID)
		return
	}
	if err := h.db.DeleteSessionsForUser(r.Context(), targetID); err != nil {
		h.serverError(w, r, "admin password reset: delete sessions", err, "target_id", targetID)
		return
	}
	claims := middleware.ClaimsFromContext(r.Context())
	var actor *uuid.UUID
	if claims != nil {
		actor = &claims.UserID
	}
	keysRevoked, err := revokeAllAPIKeys(r, h.db, h.audit, actor, targetID, "admin_password_reset")
	if err != nil {
		h.serverError(w, r, "admin password reset: delete api keys", err, "target_id", targetID)
		return
	}
	if h.segTokens != nil {
		if err := h.segTokens.RevokeAllForUser(r.Context(), targetID); err != nil && h.logger != nil {
			h.logger.WarnContext(r.Context(), "revoke segment tokens after admin password reset",
				"target_id", targetID, "err", err)
		}
	}
	if h.audit != nil && claims != nil {
		h.audit.Log(r.Context(), &claims.UserID, audit.ActionPasswordReset, targetID.String(),
			map[string]any{"api_keys_revoked": keysRevoked}, audit.ClientIP(r))
	}
	respond.NoContent(w)
}

// ChangePassword handles PUT /api/v1/users/me/password — a signed-in user
// changes their own password. Body: {"current_password":"…","new_password":"…"}.
//
// Refused for PIN-switched sessions (a profile switch must not reach the
// account password) and for accounts with no local password (SSO / LDAP-only
// accounts, managed profiles): 409 NO_LOCAL_PASSWORD. A wrong current password
// is 403 INVALID_CREDENTIALS and counts toward a per-user lockout (429).
//
// On success every OTHER sign-in of the account ends: their refresh sessions
// are deleted and the session epoch is bumped, so outstanding access and asset
// tokens stop working too. This sign-in keeps its refresh session; its next
// request refreshes onto the new epoch. A token minted before sign-ins carried
// a session id can't tell this sign-in apart from the others, so then every
// session ends, this one included, and the response says signed_out.
func (h *UserHandler) ChangePassword(w http.ResponseWriter, r *http.Request) {
	claims := middleware.ClaimsFromContext(r.Context())
	if claims == nil {
		respond.Unauthorized(w, r)
		return
	}
	if blockSwitchedSession(w, r, "error.pinSession.changePassword") {
		return
	}
	if h.db == nil {
		respond.InternalError(w, r)
		return
	}

	var body struct {
		CurrentPassword string `json:"current_password"`
		NewPassword     string `json:"new_password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		respond.BadRequest(w, r, "invalid request body")
		return
	}
	if body.CurrentPassword == "" {
		respond.BadRequest(w, r, "current_password is required")
		return
	}
	if err := ValidatePassword(body.NewPassword); err != nil {
		badRequestErr(w, r, err)
		return
	}
	if body.NewPassword == body.CurrentPassword {
		respond.BadRequestT(w, r, "error.password.sameAsCurrent", nil)
		return
	}

	ctx := r.Context()
	failKey := "ratelimit:pwchange:" + claims.UserID.String()
	if h.throttle != nil {
		if allowed, _ := h.throttle.CheckFailures(ctx, failKey, passwordChangeMaxFailures); !allowed {
			respond.Fail(w, r, http.StatusTooManyRequests, "RATE_LIMITED", "error.rateLimit.failedAttempts", nil)
			return
		}
	}

	if err := h.users.ChangePassword(ctx, claims.UserID, body.CurrentPassword, body.NewPassword); err != nil {
		switch {
		case errors.Is(err, ErrInvalidCredentials):
			if h.throttle != nil {
				h.throttle.IncrFailure(ctx, failKey, passwordChangeFailWindow)
			}
			respond.Fail(w, r, http.StatusForbidden, "INVALID_CREDENTIALS", "error.password.currentIncorrect", nil)
		case errors.Is(err, ErrNoLocalPassword):
			respond.Fail(w, r, http.StatusConflict, "NO_LOCAL_PASSWORD", "error.password.noLocalPassword", nil)
		default:
			if h.logger != nil {
				h.logger.ErrorContext(ctx, "change password", "user_id", claims.UserID, "err", err)
			}
			respond.InternalError(w, r)
		}
		return
	}
	if h.throttle != nil {
		h.throttle.ResetFailures(ctx, failKey)
	}

	// The password is changed; now end the other sign-ins (see above). A
	// failure here is a 500, so the caller knows the revocation didn't land,
	// but the new password stays in force.
	var revoked int64
	signedOut := claims.SessionID == uuid.Nil
	if signedOut {
		if err := h.db.DeleteSessionsForUser(ctx, claims.UserID); err != nil {
			h.logRevokeFailure(ctx, claims.UserID, err)
			respond.InternalError(w, r)
			return
		}
	} else {
		n, err := h.db.DeleteOtherSessionsForUser(ctx, gen.DeleteOtherSessionsForUserParams{
			UserID: claims.UserID, ID: claims.SessionID,
		})
		if err != nil {
			h.logRevokeFailure(ctx, claims.UserID, err)
			respond.InternalError(w, r)
			return
		}
		revoked = n
	}
	if err := h.db.BumpSessionEpoch(ctx, claims.UserID); err != nil {
		h.logRevokeFailure(ctx, claims.UserID, err)
		respond.InternalError(w, r)
		return
	}
	if h.segTokens != nil {
		if err := h.segTokens.RevokeAllForUser(ctx, claims.UserID); err != nil && h.logger != nil {
			h.logger.WarnContext(ctx, "revoke segment tokens after password change",
				"user_id", claims.UserID, "err", err)
		}
	}
	if h.audit != nil {
		h.audit.Log(ctx, &claims.UserID, audit.ActionPasswordChange, claims.UserID.String(), map[string]any{
			"other_sessions_revoked": revoked,
			"signed_out":             signedOut,
		}, audit.ClientIP(r))
	}
	if signedOut {
		clearAuthCookies(w, r)
	}
	respond.Success(w, r, map[string]any{
		"other_sessions_revoked": revoked,
		"signed_out":             signedOut,
	})
}

func (h *UserHandler) logRevokeFailure(ctx context.Context, userID uuid.UUID, err error) {
	if h.logger != nil {
		h.logger.ErrorContext(ctx, "password changed but other sign-ins not ended",
			"user_id", userID, "err", err)
	}
}

// ── PIN-based user switching ──────────────────────────────────────────────────

// ListSwitchable handles GET /api/v1/users/switchable.
// Returns all users with id, username, is_admin, has_pin (never exposes the hash).
func (h *UserHandler) ListSwitchable(w http.ResponseWriter, r *http.Request) {
	claims := middleware.ClaimsFromContext(r.Context())
	if claims == nil {
		respond.Forbidden(w, r)
		return
	}
	// Scoped to the caller's own managed profiles — never every account on the
	// server. See ListSwitchableUsers in users.sql.
	users, err := h.users.ListSwitchable(r.Context(), claims.UserID)
	if err != nil {
		h.serverError(w, r, "list switchable profiles", err, "user_id", claims.UserID)
		return
	}
	respond.Success(w, r, users)
}

// PINSwitch handles POST /api/v1/auth/pin-switch.
// Body: {"user_id":"...","pin":"1234"}
// Verifies the PIN, then issues a new access token for the target user.
func (h *UserHandler) PINSwitch(w http.ResponseWriter, r *http.Request) {
	if h.tokens == nil {
		respond.InternalError(w, r)
		return
	}

	claims := middleware.ClaimsFromContext(r.Context())
	if claims == nil {
		respond.Unauthorized(w, r)
		return
	}

	// No chaining: a token already minted via PIN-switch cannot initiate
	// another switch. Otherwise profile A could PIN into B, then from B
	// into C, hopping across the whole household from a single login and
	// defeating the per-target brute-force lockout (each hop resets the
	// attacker's vantage point). The legitimate flow always starts from a
	// full credential login, whose token has Switched=false.
	if claims.Switched {
		respond.Fail(w, r, http.StatusForbidden, "PIN_SWITCH_CHAINED", "error.pinSwitch.chained", nil)
		return
	}

	var body struct {
		UserID string `json:"user_id"`
		PIN    string `json:"pin"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		respond.BadRequest(w, r, "invalid request body")
		return
	}

	targetID, err := uuid.Parse(body.UserID)
	if err != nil {
		respond.BadRequest(w, r, "invalid user_id")
		return
	}

	if body.PIN == "" {
		respond.BadRequestT(w, r, "error.pinSwitch.pinRequired", nil)
		return
	}

	// Brute-force lockout, keyed by CALLER and TARGET. The 4-digit PIN mints a
	// token carrying the target's privileges, so an unthrottled guesser could
	// escalate in minutes; this caps failures per pair. CheckFailures reserves a
	// slot, IncrFailure commits it on a confirmed bad PIN, ResetFailures clears
	// the counter on success. Mirrors the per-username login throttle.
	//
	// Why the pair and not the target alone: the household gate in VerifyPIN
	// means only the target's own parent can ever succeed, so the pair still
	// bounds every guess that could matter — but a target-only key let ANY
	// signed-in user who learned a child profile's id burn its lockout with
	// requests that could never succeed, locking the real parent out forever.
	failKey := "ratelimit:pinswitch:" + claims.UserID.String() + ":" + targetID.String()
	if h.throttle != nil {
		// An error means that the request ended before it held a slot. The PIN
		// isn't checked then, but nobody hit the limit.
		allowed, err := h.throttle.CheckFailures(r.Context(), failKey, pinSwitchMaxFailures)
		if !allowed {
			if h.logger != nil && err == nil {
				h.logger.WarnContext(r.Context(), "pin-switch throttle hit", "target_id", targetID)
			}
			respond.Fail(w, r, http.StatusTooManyRequests, "RATE_LIMITED", "error.rateLimit.failedAttempts", nil)
			return
		}
	}

	result, err := h.users.VerifyPIN(r.Context(), claims.UserID, targetID, body.PIN)
	if err != nil {
		if errors.Is(err, ErrBadPIN) || errors.Is(err, ErrInvalidCredentials) {
			if h.throttle != nil {
				h.throttle.IncrFailure(r.Context(), failKey, pinSwitchFailWindow)
			}
			// Not 401: the web app would renew the session and send the PIN
			// again, and it would count twice.
			respond.Fail(w, r, http.StatusForbidden, "INVALID_CREDENTIALS", "error.pinSwitch.invalidPin", nil)
			return
		}
		if h.logger != nil && r.Context().Err() == nil { // not when the client has left
			h.logger.ErrorContext(r.Context(), "pin switch", "err", err)
		}
		respond.InternalError(w, r)
		return
	}
	if h.throttle != nil {
		h.throttle.ResetFailures(r.Context(), failKey)
	}

	// Defense in depth: a 4-digit PIN must never grant admin. VerifyPIN already
	// refuses an admin (or second-factor) target before the PIN is checked, so on
	// the current contract this branch is unreachable and result.IsAdmin is
	// always false here. It is kept so that if VerifyPIN's contract ever changes,
	// the handler still refuses to hand out an admin session.
	if result.IsAdmin {
		respond.Fail(w, r, http.StatusForbidden, "ADMIN_PIN_SWITCH_DISALLOWED", "error.pinSwitch.adminDisallowed", nil)
		return
	}

	// Issue a new access token for the target user. Switched=true brands it
	// so it can't be used to PIN-switch again (the no-chaining guard above).
	switchClaims := auth.Claims{
		UserID:           result.UserID,
		Username:         result.Username,
		IsAdmin:          result.IsAdmin,
		MaxContentRating: result.MaxContentRating,
		BlockedLabels:    result.BlockedLabels,
		AllowedLabels:    result.AllowedLabels,
		SessionEpoch:     result.SessionEpoch,
		Switched:         true,
	}
	accessToken, err := h.tokens.IssueAccessToken(switchClaims)
	if err != nil {
		if h.logger != nil {
			h.logger.ErrorContext(r.Context(), "pin switch: issue access token", "err", err)
		}
		respond.InternalError(w, r)
		return
	}
	assetToken, err := h.tokens.IssueAssetToken(switchClaims)
	if err != nil {
		if h.logger != nil {
			h.logger.ErrorContext(r.Context(), "pin switch: issue asset token", "err", err)
		}
		respond.InternalError(w, r)
		return
	}

	tokenPair := &TokenPair{
		AccessToken:  accessToken,
		RefreshToken: "",
		AssetToken:   assetToken,
		ExpiresAt:    time.Now().Add(auth.AccessTokenTTL),
		UserID:       result.UserID,
		Username:     result.Username,
		IsAdmin:      result.IsAdmin,
	}
	setAuthCookies(w, r, tokenPair)
	respond.Success(w, r, tokenPair)
}

// ── Managed profiles ──────────────────────────────────────────────────────────

type profileResponse struct {
	ID               string  `json:"id"`
	Username         string  `json:"username"`
	AvatarURL        *string `json:"avatar_url,omitempty"`
	HasPIN           bool    `json:"has_pin"`
	CreatedAt        string  `json:"created_at"`
	MaxContentRating *string `json:"max_content_rating,omitempty"`
	// InheritLibraryAccess: when true, the profile sees the parent's
	// library grants (the safe default — admins generally create
	// profiles for their household). When false, the profile uses its
	// own library_access rows so admins can narrow per-profile (kid
	// sees Family Movies only, even though parent has 4K Movies too).
	InheritLibraryAccess bool `json:"inherit_library_access"`
	// The profile's label restriction (inherited from its owner at creation,
	// cascaded on the owner's changes). Always present.
	BlockedLabels []string `json:"blocked_labels"`
	AllowedLabels []string `json:"allowed_labels"`
}

// ListProfiles handles GET /api/v1/profiles.
// Admins receive all profiles across all users including owner metadata.
// Regular users receive only their own profiles.
func (h *UserHandler) ListProfiles(w http.ResponseWriter, r *http.Request) {
	if h.db == nil {
		respond.InternalError(w, r)
		return
	}
	claims := middleware.ClaimsFromContext(r.Context())
	if claims == nil {
		respond.Forbidden(w, r)
		return
	}

	if claims.IsAdmin {
		rows, err := h.db.ListAllManagedProfiles(r.Context())
		if err != nil {
			h.serverError(w, r, "list all managed profiles", err)
			return
		}
		out := make([]profileResponse, len(rows))
		for i, row := range rows {
			out[i] = profileResponse{
				ID:                   row.ID.String(),
				Username:             row.Username,
				AvatarURL:            row.AvatarUrl,
				HasPIN:               row.HasPin == true,
				CreatedAt:            row.CreatedAt.Time.Format(time.RFC3339),
				MaxContentRating:     row.MaxContentRating,
				InheritLibraryAccess: row.InheritLibraryAccess,
				BlockedLabels:        nonNilStrings(row.BlockedLabels),
				AllowedLabels:        nonNilStrings(row.AllowedLabels),
			}
		}
		respond.Success(w, r, out)
		return
	}

	parentPG := pgtype.UUID{Bytes: [16]byte(claims.UserID), Valid: true}
	rows, err := h.db.ListManagedProfiles(r.Context(), parentPG)
	if err != nil {
		h.serverError(w, r, "list managed profiles", err, "user_id", claims.UserID)
		return
	}
	out := make([]profileResponse, len(rows))
	for i, row := range rows {
		out[i] = profileResponse{
			ID:                   row.ID.String(),
			Username:             row.Username,
			AvatarURL:            row.AvatarUrl,
			HasPIN:               row.HasPin == true,
			CreatedAt:            row.CreatedAt.Time.Format(time.RFC3339),
			MaxContentRating:     row.MaxContentRating,
			InheritLibraryAccess: row.InheritLibraryAccess,
			BlockedLabels:        nonNilStrings(row.BlockedLabels),
			AllowedLabels:        nonNilStrings(row.AllowedLabels),
		}
	}
	respond.Success(w, r, out)
}

// CreateProfile handles POST /api/v1/profiles.
// Admins may pass owner_id to create a profile under any user.
func (h *UserHandler) CreateProfile(w http.ResponseWriter, r *http.Request) {
	if h.db == nil {
		respond.InternalError(w, r)
		return
	}
	claims := middleware.ClaimsFromContext(r.Context())
	if claims == nil {
		respond.Forbidden(w, r)
		return
	}
	// A PIN-switched session must not create a profile. Otherwise a member who
	// switched into a household profile could mint a further managed profile
	// under the victim — durable access that outlives the PIN. Because a managed
	// profile is only ever reached via a switch, this closes the UNTRUSTED path
	// to a nested (depth-2) profile, whose deeper levels would escape watch-limit
	// and content-rating resolution (those cascade only one parent hop). An admin
	// can still deliberately nest by passing owner_id below (a trusted-operator
	// footgun, not an escalation) — admins are trusted in the threat model.
	if blockSwitchedSession(w, r, "error.pinSession.createProfile") {
		return
	}
	var body struct {
		Username  string  `json:"username"`
		AvatarURL *string `json:"avatar_url"`
		PIN       *string `json:"pin"`
		OwnerID   *string `json:"owner_id"` // admin only: create profile under another user
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Username == "" {
		respond.BadRequestT(w, r, "error.user.usernameRequired", nil)
		return
	}
	// Same username rule registration enforces. This endpoint accepted any
	// string the UNIQUE constraint would take, which let a caller mint a
	// profile shaped like anything at all — including a directory principal's
	// name, which mattered while federated login could adopt a profile row.
	// That door is closed in isStubUser now; this keeps the namespace sane and
	// stops the two creation paths from disagreeing about what a username is.
	if !usernameRe.MatchString(body.Username) {
		respond.BadRequestT(w, r, "error.user.usernameInvalid", nil)
		return
	}

	// Determine the owning user: admin may specify any user; regular users always own the profile themselves.
	ownerID := claims.UserID
	if body.OwnerID != nil && *body.OwnerID != "" {
		if !claims.IsAdmin {
			respond.Forbidden(w, r)
			return
		}
		parsed, err := uuid.Parse(*body.OwnerID)
		if err != nil {
			respond.BadRequest(w, r, "invalid owner_id")
			return
		}
		ownerID = parsed
	}

	// Per-account cap (maxProfilesPerAccount). Counted, then inserted: two
	// concurrent creates can overshoot by one, which is fine for a bound
	// whose job is to stop a script minting thousands.
	parentPG := pgtype.UUID{Bytes: [16]byte(ownerID), Valid: true}
	existing, err := h.db.ListManagedProfileIDs(r.Context(), parentPG)
	if err != nil {
		h.serverError(w, r, "count managed profiles", err, "owner_id", ownerID)
		return
	}
	if len(existing) >= maxProfilesPerAccount {
		respond.Fail(w, r, http.StatusConflict, "PROFILE_LIMIT", "error.profile.limit",
			i18n.Params{"max": maxProfilesPerAccount})
		return
	}

	var pinHash *string
	if body.PIN != nil && *body.PIN != "" {
		if len(*body.PIN) != 4 {
			respond.BadRequestT(w, r, "error.profile.pinDigits", nil)
			return
		}
		// cost 12 matches the password hasher; the old cost 10 was a
		// defense-in-depth gap on a short input (4-digit PIN is offline-
		// brute-forceable in seconds even at 12, but mismatched costs
		// were the real smell).
		hashed, err := bcrypt.GenerateFromPassword([]byte(*body.PIN), 12)
		if err != nil {
			h.serverError(w, r, "create managed profile: hash pin", err)
			return
		}
		s := string(hashed)
		pinHash = &s
	}
	row, err := h.db.CreateManagedProfile(r.Context(), gen.CreateManagedProfileParams{
		Username:     body.Username,
		ParentUserID: parentPG,
		AvatarUrl:    body.AvatarURL,
		Pin:          pinHash,
	})
	if err != nil {
		if isUsernameTaken(err) {
			respond.Fail(w, r, http.StatusConflict, "CONFLICT", "error.user.usernameTaken", nil)
			return
		}
		h.serverError(w, r, "create managed profile", err, "owner_id", ownerID)
		return
	}
	respond.Created(w, r, profileResponse{
		ID:        row.ID.String(),
		Username:  row.Username,
		AvatarURL: row.AvatarUrl,
		HasPIN:    pinHash != nil,
		CreatedAt: row.CreatedAt.Time.Format(time.RFC3339),
	})
}

// UpdateProfile handles PATCH /api/v1/profiles/{id}.
// Admins can update any profile; regular users can only update their own.
func (h *UserHandler) UpdateProfile(w http.ResponseWriter, r *http.Request) {
	if h.db == nil {
		respond.InternalError(w, r)
		return
	}
	claims := middleware.ClaimsFromContext(r.Context())
	if claims == nil {
		respond.Forbidden(w, r)
		return
	}
	profileID, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		respond.BadRequest(w, r, "invalid profile id")
		return
	}
	var body struct {
		Username  string  `json:"username"`
		AvatarURL *string `json:"avatar_url"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Username == "" {
		respond.BadRequestT(w, r, "error.user.usernameRequired", nil)
		return
	}
	// The same username rule as creating the profile (and registering): a
	// rename was the way around it, to any string the UNIQUE constraint took.
	if !usernameRe.MatchString(body.Username) {
		respond.BadRequestT(w, r, "error.user.usernameInvalid", nil)
		return
	}

	if claims.IsAdmin {
		row, err := h.db.UpdateManagedProfileAdmin(r.Context(), gen.UpdateManagedProfileAdminParams{
			ID:        profileID,
			Username:  body.Username,
			AvatarUrl: body.AvatarURL,
		})
		if err != nil {
			h.profileUpdateError(w, r, profileID, err)
			return
		}
		respond.Success(w, r, profileResponse{
			ID:        row.ID.String(),
			Username:  row.Username,
			AvatarURL: row.AvatarUrl,
			CreatedAt: row.CreatedAt.Time.Format(time.RFC3339),
		})
		return
	}

	parentPG := pgtype.UUID{Bytes: [16]byte(claims.UserID), Valid: true}
	row, err := h.db.UpdateManagedProfile(r.Context(), gen.UpdateManagedProfileParams{
		ID:           profileID,
		Username:     body.Username,
		AvatarUrl:    body.AvatarURL,
		ParentUserID: parentPG,
	})
	if err != nil {
		h.profileUpdateError(w, r, profileID, err)
		return
	}
	respond.Success(w, r, profileResponse{
		ID:        row.ID.String(),
		Username:  row.Username,
		AvatarURL: row.AvatarUrl,
		CreatedAt: row.CreatedAt.Time.Format(time.RFC3339),
	})
}

// profileUpdateError answers a failed profile rename: 404 when no profile the
// caller may edit has that id, 409 when the name is taken (as on create), and
// a logged 500 for anything else.
func (h *UserHandler) profileUpdateError(w http.ResponseWriter, r *http.Request, profileID uuid.UUID, err error) {
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		respond.NotFound(w, r)
	case isUsernameTaken(err):
		respond.Fail(w, r, http.StatusConflict, "CONFLICT", "error.user.usernameTaken", nil)
	default:
		h.serverError(w, r, "update managed profile", err, "profile_id", profileID)
	}
}

// isUsernameTaken reports whether err is the users.username UNIQUE constraint
// (users_username_key) refusing a name another account already has.
func isUsernameTaken(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == "users_username_key"
}

// DeleteProfile handles DELETE /api/v1/profiles/{id}.
// Admins can delete any profile; regular users can only delete their own.
func (h *UserHandler) DeleteProfile(w http.ResponseWriter, r *http.Request) {
	if h.db == nil {
		respond.InternalError(w, r)
		return
	}
	claims := middleware.ClaimsFromContext(r.Context())
	if claims == nil {
		respond.Forbidden(w, r)
		return
	}
	profileID, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		respond.BadRequest(w, r, "invalid profile id")
		return
	}

	// Both deletes are :exec — a profile the caller can't delete is simply no
	// row (204, as before); an error here is a database failure.
	if claims.IsAdmin {
		if err := h.db.DeleteManagedProfileAdmin(r.Context(), profileID); err != nil {
			h.serverError(w, r, "delete managed profile", err, "profile_id", profileID)
			return
		}
		respond.NoContent(w)
		return
	}

	parentPG := pgtype.UUID{Bytes: [16]byte(claims.UserID), Valid: true}
	if err := h.db.DeleteManagedProfile(r.Context(), gen.DeleteManagedProfileParams{
		ID:           profileID,
		ParentUserID: parentPG,
	}); err != nil {
		h.serverError(w, r, "delete managed profile", err, "profile_id", profileID)
		return
	}
	respond.NoContent(w)
}

// ── Language preferences ─────────────────────────────────────────────────────

type preferencesResponse struct {
	PreferredAudioLang    *string `json:"preferred_audio_lang"`
	PreferredSubtitleLang *string `json:"preferred_subtitle_lang"`
	MaxContentRating      *string `json:"max_content_rating"`
	MaxVideoBitrateKbps   *int32  `json:"max_video_bitrate_kbps,omitempty"`
	MaxAudioBitrateKbps   *int32  `json:"max_audio_bitrate_kbps,omitempty"`
	MaxVideoHeight        *int32  `json:"max_video_height,omitempty"`
	PreferredVideoCodec   *string `json:"preferred_video_codec,omitempty"`
	// SubtitleMode says when the preferred subtitle language comes on by
	// itself: "always", "forced" (forced tracks only) or "foreign" (forced
	// while the audio is in that language, the full track when it isn't).
	// Migration 00066; docs/foreign-audio-subtitles.md.
	SubtitleMode string `json:"subtitle_mode"`
	// ForcedSubtitlesOnly is SubtitleMode != "always", for apps that predate
	// subtitle_mode: they treat "foreign" as forced-only.
	ForcedSubtitlesOnly  bool `json:"forced_subtitles_only"`
	EpisodeUseShowPoster bool `json:"episode_use_show_poster"`
	// HasPassword reports whether the caller signs in with a local password
	// (false for SSO / LDAP-only accounts and managed profiles), so the
	// Account page offers PUT /users/me/password only when it can work.
	HasPassword bool `json:"has_password"`
	// HubLayout is the user's hub row customization (order + visibility).
	// Omitted entirely when the user has never customized — clients render
	// their default layout.
	HubLayout []hubRowPref `json:"hub_layout,omitempty"`
	// UILanguage is the interface language the user chose ("en", "es",
	// "zh-Hans"; see SupportedUILanguages). null = no choice: apps follow
	// the device's language. Set with PUT /users/me/ui-language.
	UILanguage *string `json:"ui_language"`
}

// The subtitle modes (users.subtitle_mode, migration 00066).
const (
	subtitleModeAlways  = "always"
	subtitleModeForced  = "forced"
	subtitleModeForeign = "foreign"
)

// SupportedUILanguages are the interface languages the apps ship, as BCP 47
// tags. Mirrors the users.ui_language CHECK (migration 00063).
var SupportedUILanguages = []string{"en", "es", "zh-Hans"}

func supportedUILanguage(tag string) bool {
	for _, l := range SupportedUILanguages {
		if l == tag {
			return true
		}
	}
	return false
}

// hubRowPref is one entry of the per-user hub layout. Key is a row
// identifier shared across clients: "continue_tv", "continue_movies",
// "continue_other", "next_up", "plan_to_watch", "trending", "libraries",
// "library:<uuid>" or "collection:<uuid>" (a promoted collection). Keys are not allow-listed (length-capped only), so a
// client that knows a newer row can save it before this server does. Rows
// present in the hub data but absent from the layout render enabled, after
// the configured ones, in default order — so new libraries appear without
// the user having to re-save. The watch rows added after layouts shipped
// are the exception: GetPreferences places them after the continue rows
// (withDefaultHubRows).
type hubRowPref struct {
	Key     string `json:"key"`
	Enabled bool   `json:"enabled"`
}

// GetPreferences handles GET /api/v1/users/me/preferences.
func (h *UserHandler) GetPreferences(w http.ResponseWriter, r *http.Request) {
	if h.db == nil {
		respond.InternalError(w, r)
		return
	}
	claims := middleware.ClaimsFromContext(r.Context())
	if claims == nil {
		respond.Forbidden(w, r)
		return
	}
	row, err := h.db.GetUserPreferences(r.Context(), claims.UserID)
	if err != nil {
		h.serverError(w, r, "get preferences", err, "user_id", claims.UserID)
		return
	}
	resp := preferencesResponse{
		PreferredAudioLang:    row.PreferredAudioLang,
		PreferredSubtitleLang: row.PreferredSubtitleLang,
		MaxContentRating:      row.MaxContentRating,
		MaxVideoBitrateKbps:   row.MaxVideoBitrateKbps,
		MaxAudioBitrateKbps:   row.MaxAudioBitrateKbps,
		MaxVideoHeight:        row.MaxVideoHeight,
		PreferredVideoCodec:   row.PreferredVideoCodec,
		SubtitleMode:          row.SubtitleMode,
		ForcedSubtitlesOnly:   row.SubtitleMode != subtitleModeAlways,
		EpisodeUseShowPoster:  row.EpisodeUseShowPoster,
		HasPassword:           row.HasPassword,
		UILanguage:            row.UiLanguage,
	}
	if len(row.HubLayout) > 0 {
		// Tolerate a corrupt blob (manual DB edits) by omitting the field —
		// the client falls back to its default layout.
		_ = json.Unmarshal(row.HubLayout, &resp.HubLayout)
		resp.HubLayout = withDefaultHubRows(resp.HubLayout)
	}
	respond.Success(w, r, resp)
}

// SetHubLayout handles PUT /api/v1/users/me/hub-layout. Body is the full
// ordered layout: {"rows": [{"key": "trending", "enabled": false}, ...]}.
// An empty rows array resets to the default layout.
func (h *UserHandler) SetHubLayout(w http.ResponseWriter, r *http.Request) {
	if h.db == nil {
		respond.InternalError(w, r)
		return
	}
	claims := middleware.ClaimsFromContext(r.Context())
	if claims == nil {
		respond.Forbidden(w, r)
		return
	}
	var body struct {
		Rows []hubRowPref `json:"rows"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		respond.BadRequest(w, r, "invalid request body")
		return
	}
	if len(body.Rows) > 200 {
		respond.BadRequest(w, r, "too many rows")
		return
	}
	seen := make(map[string]bool, len(body.Rows))
	for _, row := range body.Rows {
		if row.Key == "" || len(row.Key) > 64 {
			respond.BadRequest(w, r, "invalid row key")
			return
		}
		if seen[row.Key] {
			respond.BadRequest(w, r, "duplicate row key: "+row.Key)
			return
		}
		seen[row.Key] = true
	}

	var blob []byte
	if len(body.Rows) > 0 {
		var err error
		if blob, err = json.Marshal(body.Rows); err != nil {
			h.serverError(w, r, "set hub layout: encode", err)
			return
		}
	}
	if err := h.db.UpdateUserHubLayout(r.Context(), gen.UpdateUserHubLayoutParams{
		ID:        claims.UserID,
		HubLayout: blob, // nil resets to default
	}); err != nil {
		h.serverError(w, r, "set hub layout", err, "user_id", claims.UserID)
		return
	}
	respond.NoContent(w)
}

// SetPreferences handles PUT /api/v1/users/me/preferences.
func (h *UserHandler) SetPreferences(w http.ResponseWriter, r *http.Request) {
	if h.db == nil {
		respond.InternalError(w, r)
		return
	}
	claims := middleware.ClaimsFromContext(r.Context())
	if claims == nil {
		respond.Forbidden(w, r)
		return
	}
	var body struct {
		PreferredAudioLang    *string `json:"preferred_audio_lang"`
		PreferredSubtitleLang *string `json:"preferred_subtitle_lang"`
		EpisodeUseShowPoster  *bool   `json:"episode_use_show_poster"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		respond.BadRequest(w, r, "invalid request body")
		return
	}
	if err := h.db.UpdateUserPreferences(r.Context(), gen.UpdateUserPreferencesParams{
		ID:                    claims.UserID,
		PreferredAudioLang:    body.PreferredAudioLang,
		PreferredSubtitleLang: body.PreferredSubtitleLang,
		EpisodeUseShowPoster:  body.EpisodeUseShowPoster,
	}); err != nil {
		h.serverError(w, r, "set preferences", err, "user_id", claims.UserID)
		return
	}
	respond.NoContent(w)
}

// SetUILanguage handles PUT /api/v1/users/me/ui-language with
// {"ui_language": "es"}. null or "" clears the choice (apps follow the
// device's language). Its own endpoint, like hub-layout, because the
// preferences PUT rewrites both media-language fields on every call.
func (h *UserHandler) SetUILanguage(w http.ResponseWriter, r *http.Request) {
	if h.db == nil {
		respond.InternalError(w, r)
		return
	}
	claims := middleware.ClaimsFromContext(r.Context())
	if claims == nil {
		respond.Forbidden(w, r)
		return
	}
	var body struct {
		UILanguage *string `json:"ui_language"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		respond.BadRequest(w, r, "invalid request body")
		return
	}
	var lang *string
	if body.UILanguage != nil && *body.UILanguage != "" {
		if !supportedUILanguage(*body.UILanguage) {
			respond.BadRequest(w, r, "ui_language must be one of: "+strings.Join(SupportedUILanguages, ", "))
			return
		}
		lang = body.UILanguage
	}
	if err := h.db.UpdateUserUILanguage(r.Context(), gen.UpdateUserUILanguageParams{
		ID:         claims.UserID,
		UiLanguage: lang,
	}); err != nil {
		h.serverError(w, r, "set ui language", err, "user_id", claims.UserID)
		return
	}
	respond.NoContent(w)
}

// SetQualityProfile handles PUT /api/v1/users/me/quality-profile. It
// replaces the whole profile: a null or omitted field clears that limit, so
// a client changing one field echoes the others from GET preferences.
// forced_subtitles_only is a plain bool — it's either on or off. The play
// decision and transcode start apply the profile (see QualityProfile).
// subtitle_mode ("always" | "forced" | "foreign") wins when sent; an app
// that sends only the bool gets the rule in UpdateUserQualityProfile (false
// → always; true keeps forced or foreign), so it can't wipe "foreign".
func (h *UserHandler) SetQualityProfile(w http.ResponseWriter, r *http.Request) {
	if h.db == nil {
		respond.InternalError(w, r)
		return
	}
	claims := middleware.ClaimsFromContext(r.Context())
	if claims == nil {
		respond.Forbidden(w, r)
		return
	}
	var body struct {
		MaxVideoBitrateKbps *int32  `json:"max_video_bitrate_kbps"`
		MaxAudioBitrateKbps *int32  `json:"max_audio_bitrate_kbps"`
		MaxVideoHeight      *int32  `json:"max_video_height"`
		PreferredVideoCodec *string `json:"preferred_video_codec"`
		ForcedSubtitlesOnly bool    `json:"forced_subtitles_only"`
		SubtitleMode        *string `json:"subtitle_mode"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		respond.BadRequest(w, r, "invalid request body")
		return
	}
	if body.SubtitleMode != nil {
		switch *body.SubtitleMode {
		case subtitleModeAlways, subtitleModeForced, subtitleModeForeign:
		case "":
			body.SubtitleMode = nil
		default:
			respond.BadRequest(w, r, "subtitle_mode must be 'always', 'forced' or 'foreign'")
			return
		}
	}
	// Validate codec: empty/nil ok; otherwise must be a known name so we
	// don't store "h.264" garbage that mismatches the capabilities codec
	// list clients see.
	if body.PreferredVideoCodec != nil && *body.PreferredVideoCodec != "" {
		switch *body.PreferredVideoCodec {
		case "h264", "hevc":
		default:
			respond.BadRequest(w, r, "preferred_video_codec must be 'h264' or 'hevc'")
			return
		}
	}
	// The limits are enforced by the play decision and transcode start, so a
	// value too small to play anything is refused rather than stored. null
	// (or 0) means no limit.
	for _, f := range []struct {
		v    *int32
		min  int32
		name string
	}{
		{body.MaxVideoBitrateKbps, 200, "max_video_bitrate_kbps"},
		{body.MaxAudioBitrateKbps, 32, "max_audio_bitrate_kbps"},
		{body.MaxVideoHeight, 144, "max_video_height"},
	} {
		if f.v != nil && *f.v != 0 && *f.v < f.min {
			respond.BadRequest(w, r, fmt.Sprintf("%s must be at least %d, or null for no limit", f.name, f.min))
			return
		}
	}
	if err := h.db.UpdateUserQualityProfile(r.Context(), gen.UpdateUserQualityProfileParams{
		ID:                  claims.UserID,
		MaxVideoBitrateKbps: body.MaxVideoBitrateKbps,
		MaxAudioBitrateKbps: body.MaxAudioBitrateKbps,
		MaxVideoHeight:      body.MaxVideoHeight,
		PreferredVideoCodec: body.PreferredVideoCodec,
		ForcedSubtitlesOnly: body.ForcedSubtitlesOnly,
		SubtitleMode:        body.SubtitleMode,
	}); err != nil {
		h.serverError(w, r, "set quality profile", err, "user_id", claims.UserID)
		return
	}
	respond.NoContent(w)
}

// GetUserLibraries handles GET /api/v1/users/{id}/libraries — returns every
// library paired with whether the target user currently has access. Admins
// are reported as having access to everything.
func (h *UserHandler) GetUserLibraries(w http.ResponseWriter, r *http.Request) {
	if h.libAccess == nil {
		respond.InternalError(w, r)
		return
	}
	targetID, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		respond.BadRequest(w, r, "invalid user id")
		return
	}
	entries, err := h.libAccess.ListAccessForUser(r.Context(), targetID)
	if err != nil {
		h.serverError(w, r, "list user library access", err, "target_id", targetID)
		return
	}
	respond.Success(w, r, entries)
}

// SetUserLibraries handles PUT /api/v1/users/{id}/libraries.
// Body: {"library_ids":["uuid","uuid",...]}
// Replaces the user's grants with exactly the given set.
func (h *UserHandler) SetUserLibraries(w http.ResponseWriter, r *http.Request) {
	if h.libAccess == nil {
		respond.InternalError(w, r)
		return
	}
	claims := middleware.ClaimsFromContext(r.Context())
	if claims == nil {
		respond.Forbidden(w, r)
		return
	}
	targetID, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		respond.BadRequest(w, r, "invalid user id")
		return
	}
	var body struct {
		LibraryIDs []string `json:"library_ids"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		respond.BadRequest(w, r, "invalid request body")
		return
	}
	ids := make([]uuid.UUID, 0, len(body.LibraryIDs))
	for _, s := range body.LibraryIDs {
		id, err := uuid.Parse(s)
		if err != nil {
			respond.BadRequest(w, r, "invalid library id: "+s)
			return
		}
		ids = append(ids, id)
	}
	if err := h.libAccess.ReplaceAccessForUser(r.Context(), targetID, ids); err != nil {
		h.serverError(w, r, "set user library access", err, "target_id", targetID)
		return
	}
	if h.audit != nil {
		h.audit.Log(r.Context(), &claims.UserID, audit.ActionUserRoleChange, targetID.String(),
			map[string]any{"library_ids": body.LibraryIDs}, audit.ClientIP(r))
	}
	respond.NoContent(w)
}

// SetProfileLibraryInherit handles PUT /api/v1/profiles/{id}/library-inherit.
// Toggles the inherit_library_access flag on a managed profile. The
// parent user (owner) and admins can both call it; for non-admins
// the SQL gates by parent ownership and returns 0 rows on a
// mismatch, which we surface as 404 — same shape as the rest of the
// profile endpoints.
func (h *UserHandler) SetProfileLibraryInherit(w http.ResponseWriter, r *http.Request) {
	if h.db == nil {
		respond.InternalError(w, r)
		return
	}
	claims := middleware.ClaimsFromContext(r.Context())
	if claims == nil {
		respond.Forbidden(w, r)
		return
	}
	profileID, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		respond.BadRequest(w, r, "invalid profile id")
		return
	}
	var body struct {
		Inherit bool `json:"inherit"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		respond.BadRequest(w, r, "invalid request body")
		return
	}

	// Admins bypass the ownership check; everyone else may only flip
	// their own profiles' flag (the SQL returns 0 rows on a parent
	// mismatch, which we map to 404).
	var ownerArg pgtype.UUID
	if !claims.IsAdmin {
		ownerArg = pgtype.UUID{Bytes: [16]byte(claims.UserID), Valid: true}
	}
	rows, err := h.db.SetProfileInheritLibraryAccess(r.Context(), gen.SetProfileInheritLibraryAccessParams{
		Inherit: body.Inherit,
		ID:      profileID,
		OwnerID: ownerArg,
	})
	if err != nil {
		if h.logger != nil {
			h.logger.ErrorContext(r.Context(), "set profile library inherit", "profile_id", profileID, "err", err)
		}
		respond.InternalError(w, r)
		return
	}
	if rows == 0 {
		respond.NotFound(w, r)
		return
	}
	respond.NoContent(w)
}

// SetContentRating handles PUT /api/v1/users/{id}/content-rating.
// Only admins can set content ratings on any user.
func (h *UserHandler) SetContentRating(w http.ResponseWriter, r *http.Request) {
	claims := middleware.ClaimsFromContext(r.Context())
	if claims == nil || !claims.IsAdmin {
		respond.Forbidden(w, r)
		return
	}
	targetID, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		respond.BadRequest(w, r, "invalid user id")
		return
	}
	var body struct {
		MaxContentRating *string `json:"max_content_rating"`
	}
	// Reject unknown fields. Without this, a client typo like
	// `content_rating` (instead of `max_content_rating`) silently
	// decodes into nothing, the handler updates the user with
	// MaxContentRating=nil (clearing the ceiling), and returns 204
	// — looking exactly like a successful set from the caller's
	// perspective. The wrong field stays silently broken until
	// someone notices the ceiling isn't enforced.
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&body); err != nil {
		respond.BadRequest(w, r, "invalid request body: "+err.Error())
		return
	}
	// Normalise "" to NULL (no ceiling) and reject anything that is not a
	// recognised rating: an unknown string ranks as the MOST permissive ceiling,
	// so a typo like "PG13" would silently lift the restriction.
	if body.MaxContentRating != nil {
		v := strings.TrimSpace(*body.MaxContentRating)
		if v == "" {
			body.MaxContentRating = nil
		} else if !contentrating.IsKnownCeiling(v) {
			respond.ValidationError(w, r, "unknown content rating "+strconv.Quote(v))
			return
		} else {
			body.MaxContentRating = &v
		}
	}
	if err := h.db.UpdateUserContentRating(r.Context(), gen.UpdateUserContentRatingParams{
		ID:               targetID,
		MaxContentRating: body.MaxContentRating,
	}); err != nil {
		h.serverError(w, r, "set content rating", err, "target_id", targetID)
		return
	}
	if !h.revokeAfterPolicyChange(w, r, targetID, "content-rating change") {
		return
	}
	if h.audit != nil {
		rating := "none"
		if body.MaxContentRating != nil {
			rating = *body.MaxContentRating
		}
		h.audit.Log(r.Context(), &claims.UserID, audit.ActionUserRatingChange, targetID.String(),
			map[string]any{"max_content_rating": rating}, audit.ClientIP(r))
	}
	respond.NoContent(w)
}

// revokeAfterPolicyChange revokes the target's outstanding credentials, and
// those of every managed profile beneath it, after an admin changed a policy
// that is baked into token claims (the content-rating ceiling, the label
// restriction). change names the policy in log lines. false means a response
// was already written.
//
// The policy is baked into the PASETO claims at issue time, so the DB update
// alone changes nothing for tokens already in the wild: the access token rides
// out its TTL and the 24 h asset/stream tokens keep carrying the OLD, looser
// policy for up to a day. An admin tightening a child's parental control
// reasonably expects it to bite immediately, and had no override available.
// Fail the request on error — leaving the policy changed but the old tokens
// live is the worst state to be in.
func (h *UserHandler) revokeAfterPolicyChange(w http.ResponseWriter, r *http.Request, targetID uuid.UUID, change string) bool {
	if err := h.db.BumpSessionEpoch(r.Context(), targetID); err != nil {
		if h.logger != nil {
			h.logger.ErrorContext(r.Context(), "bump session epoch after "+change,
				"target_id", targetID, "err", err)
		}
		respond.InternalError(w, r)
		return false
	}
	if err := h.db.DeleteSessionsForUser(r.Context(), targetID); err != nil {
		if h.logger != nil {
			h.logger.ErrorContext(r.Context(), "delete sessions after "+change,
				"target_id", targetID, "err", err)
		}
		respond.InternalError(w, r)
		return false
	}
	// Segment tokens are a query-string capability with their own Valkey TTL
	// and no session_epoch participation, so they need an explicit revoke or a
	// restricted profile keeps streaming now-refused content for hours.
	if h.segTokens != nil {
		if err := h.segTokens.RevokeAllForUser(r.Context(), targetID); err != nil && h.logger != nil {
			h.logger.WarnContext(r.Context(), "revoke segment tokens after "+change,
				"target_id", targetID, "err", err)
		}
	}
	// The policy UPDATE cascades to managed profiles, so the revocation has to
	// as well — otherwise a child whose policy just tightened keeps a live
	// session and 24 h asset tokens carrying the OLD, looser value, which is
	// precisely the escape the cascade was added to close. Best-effort per
	// child: a failure here leaves that profile on stale claims until its
	// tokens expire, which is worth a log but not worth failing the admin's
	// request after the parent has already been revoked.
	if kids, kerr := h.db.ListManagedProfileIDs(r.Context(), pgtype.UUID{Bytes: [16]byte(targetID), Valid: true}); kerr == nil {
		for _, kid := range kids {
			if err := h.db.BumpSessionEpoch(r.Context(), kid); err != nil && h.logger != nil {
				h.logger.ErrorContext(r.Context(), "bump session epoch for managed profile after "+change,
					"profile_id", kid, "err", err)
			}
			if err := h.db.DeleteSessionsForUser(r.Context(), kid); err != nil && h.logger != nil {
				h.logger.ErrorContext(r.Context(), "delete sessions for managed profile after "+change,
					"profile_id", kid, "err", err)
			}
			if h.segTokens != nil {
				if err := h.segTokens.RevokeAllForUser(r.Context(), kid); err != nil && h.logger != nil {
					h.logger.WarnContext(r.Context(), "revoke segment tokens for managed profile after "+change,
						"profile_id", kid, "err", err)
				}
			}
		}
	} else if h.logger != nil {
		h.logger.ErrorContext(r.Context(), "list managed profiles after "+change+"; their tokens not revoked",
			"target_id", targetID, "err", kerr)
	}
	return true
}

// SetLabelRestrictions handles PUT /api/v1/users/{id}/label-restrictions
// (admin only) with {"blocked_labels": [...], "allowed_labels": [...]}.
// An omitted list keeps its stored value; [] clears it. Labels are
// normalised (lower-case, single-spaced) and de-duplicated; at most
// itemlabel.MaxPerUser per list. Applies to the user and every managed
// profile beneath it (as the rating ceiling does), and revokes their tokens
// so the change bites immediately. Returns the stored lists.
func (h *UserHandler) SetLabelRestrictions(w http.ResponseWriter, r *http.Request) {
	claims := middleware.ClaimsFromContext(r.Context())
	if claims == nil || !claims.IsAdmin {
		respond.Forbidden(w, r)
		return
	}
	targetID, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		respond.BadRequest(w, r, "invalid user id")
		return
	}
	var body struct {
		BlockedLabels *[]string `json:"blocked_labels"`
		AllowedLabels *[]string `json:"allowed_labels"`
	}
	// Unknown fields are refused for the reason SetContentRating gives: a
	// typo must not decode into "no change" and report success.
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&body); err != nil {
		respond.BadRequest(w, r, "invalid request body: "+err.Error())
		return
	}
	current, err := h.db.GetUserLabelRestrictions(r.Context(), targetID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			respond.NotFound(w, r)
			return
		}
		h.serverError(w, r, "get label restrictions", err, "target_id", targetID)
		return
	}
	blocked, allowed := current.BlockedLabels, current.AllowedLabels
	if body.BlockedLabels != nil {
		if blocked, err = itemlabel.NormalizeList(*body.BlockedLabels, itemlabel.MaxPerUser); err != nil {
			labelValidationError(w, r, "blocked_labels", err)
			return
		}
	}
	if body.AllowedLabels != nil {
		if allowed, err = itemlabel.NormalizeList(*body.AllowedLabels, itemlabel.MaxPerUser); err != nil {
			labelValidationError(w, r, "allowed_labels", err)
			return
		}
	}
	blocked, allowed = nonNilStrings(blocked), nonNilStrings(allowed)
	if err := h.db.UpdateUserLabelRestrictions(r.Context(), gen.UpdateUserLabelRestrictionsParams{
		ID:            targetID,
		BlockedLabels: blocked,
		AllowedLabels: allowed,
	}); err != nil {
		h.serverError(w, r, "set label restrictions", err, "target_id", targetID)
		return
	}
	if !h.revokeAfterPolicyChange(w, r, targetID, "label-restriction change") {
		return
	}
	if h.audit != nil {
		h.audit.Log(r.Context(), &claims.UserID, audit.ActionUserLabelRestrictionChange, targetID.String(),
			map[string]any{"blocked_labels": blocked, "allowed_labels": allowed}, audit.ClientIP(r))
	}
	respond.Success(w, r, map[string]any{
		"blocked_labels": blocked,
		"allowed_labels": allowed,
	})
}

// nonNilStrings returns s, or an empty slice for nil, so JSON lists render as
// [] rather than null.
func nonNilStrings(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// GetStreamingLimits returns a user's admin-set streaming caps (admin only).
// GET /api/v1/users/{id}/streaming-limits. null fields = no cap.
func (h *UserHandler) GetStreamingLimits(w http.ResponseWriter, r *http.Request) {
	claims := middleware.ClaimsFromContext(r.Context())
	if claims == nil || !claims.IsAdmin {
		respond.Forbidden(w, r)
		return
	}
	targetID, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		respond.BadRequest(w, r, "invalid user id")
		return
	}
	row, err := h.db.GetUserStreamCaps(r.Context(), targetID)
	if err != nil {
		h.serverError(w, r, "get streaming limits", err, "target_id", targetID)
		return
	}
	respond.Success(w, r, map[string]any{
		"max_concurrent_streams":  row.MaxConcurrentStreams,
		"max_stream_bitrate_kbps": row.MaxStreamBitrateKbps,
		// Internet-only cap (migration 00046); null = none of the user's own
		// (the server-wide internet limit may still apply).
		"max_remote_stream_bitrate_kbps": row.MaxRemoteStreamBitrateKbps,
	})
}

// optionalInt32 tells an absent JSON field from an explicit null: Set is true
// whenever the key was present, Value is nil for null.
type optionalInt32 struct {
	Set   bool
	Value *int32
}

func (o *optionalInt32) UnmarshalJSON(b []byte) error {
	o.Set = true
	if string(b) == "null" {
		o.Value = nil
		return nil
	}
	var v int32
	if err := json.Unmarshal(b, &v); err != nil {
		return err
	}
	o.Value = &v
	return nil
}

// SetStreamingLimits sets a user's admin-enforced streaming caps (admin only).
// PUT /api/v1/users/{id}/streaming-limits with
// {"max_concurrent_streams": N|null, "max_stream_bitrate_kbps": N|null,
// "max_remote_stream_bitrate_kbps": N|null}.
// null = remove the cap. The internet cap is optional in the body: omitted
// keeps the stored value, so a caller that only knows the first two fields
// can't clear it. Enforced server-side at play decision / transcode start
// (read from the DB), so it takes effect on the user's next stream — no
// re-login needed.
func (h *UserHandler) SetStreamingLimits(w http.ResponseWriter, r *http.Request) {
	claims := middleware.ClaimsFromContext(r.Context())
	if claims == nil || !claims.IsAdmin {
		respond.Forbidden(w, r)
		return
	}
	targetID, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		respond.BadRequest(w, r, "invalid user id")
		return
	}
	var body struct {
		MaxConcurrentStreams       *int32        `json:"max_concurrent_streams"`
		MaxStreamBitrateKbps       *int32        `json:"max_stream_bitrate_kbps"`
		MaxRemoteStreamBitrateKbps optionalInt32 `json:"max_remote_stream_bitrate_kbps"`
	}
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil {
		respond.BadRequest(w, r, "invalid request body: "+err.Error())
		return
	}
	// Reject negative caps (0/null both mean "no cap").
	remote := body.MaxRemoteStreamBitrateKbps
	if (body.MaxConcurrentStreams != nil && *body.MaxConcurrentStreams < 0) ||
		(body.MaxStreamBitrateKbps != nil && *body.MaxStreamBitrateKbps < 0) ||
		(remote.Value != nil && *remote.Value < 0) {
		respond.BadRequestT(w, r, "error.user.capsNegative", nil)
		return
	}
	if err := h.db.UpdateUserStreamCaps(r.Context(), gen.UpdateUserStreamCapsParams{
		ID:                         targetID,
		MaxConcurrentStreams:       body.MaxConcurrentStreams,
		MaxStreamBitrateKbps:       body.MaxStreamBitrateKbps,
		SetRemote:                  remote.Set,
		MaxRemoteStreamBitrateKbps: remote.Value,
	}); err != nil {
		h.serverError(w, r, "set streaming limits", err, "target_id", targetID)
		return
	}
	if h.audit != nil {
		detail := map[string]any{
			"max_concurrent_streams":  body.MaxConcurrentStreams,
			"max_stream_bitrate_kbps": body.MaxStreamBitrateKbps,
		}
		if remote.Set {
			detail["max_remote_stream_bitrate_kbps"] = remote.Value
		}
		h.audit.Log(r.Context(), &claims.UserID, audit.ActionUserStreamLimitsChange, targetID.String(),
			detail, audit.ClientIP(r))
	}
	respond.NoContent(w)
}

// SetRequestPermissions sets a user's media-request policy (admin only).
// PUT /api/v1/users/{id}/request-permissions with any of
//
//	{"auto_approve_movies": bool, "auto_approve_tv": bool,
//	 "can_request": bool,
//	 "quota_movies": int|null, "quota_tv": int|null}
//
// Every field is optional but at least one is required; an omitted field keeps
// its stored value (the original two-toggle body still works unchanged). A
// quota of null resets it to the server default, 0 is unlimited, N > 0 is N
// requests per window. The toggles are stored as given even for a user with a
// content-rating ceiling, where they have no effect until the ceiling is
// lifted (requests.Service checks the ceiling first). Read at request time, so
// the change applies to the user's next request with no re-login.
func (h *UserHandler) SetRequestPermissions(w http.ResponseWriter, r *http.Request) {
	claims := middleware.ClaimsFromContext(r.Context())
	if claims == nil || !claims.IsAdmin {
		respond.Forbidden(w, r)
		return
	}
	if h.db == nil {
		respond.InternalError(w, r)
		return
	}
	targetID, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		respond.BadRequest(w, r, "invalid user id")
		return
	}
	var body requestPermissionsBody
	// Unknown fields are rejected for the same reason as SetContentRating: a
	// misspelt key would otherwise decode into nothing and 204.
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil {
		respond.BadRequest(w, r, "invalid request body: "+err.Error())
		return
	}
	params, detail, verr := body.params(targetID)
	if verr != "" {
		respond.ValidationError(w, r, verr)
		return
	}
	n, err := h.db.SetUserRequestPermissions(r.Context(), params)
	if err != nil {
		if h.logger != nil {
			h.logger.ErrorContext(r.Context(), "set request permissions", "target_id", targetID, "err", err)
		}
		respond.InternalError(w, r)
		return
	}
	if n == 0 {
		respond.NotFound(w, r)
		return
	}
	if h.audit != nil {
		// Only the fields this call changed; a nil quota means "server default".
		h.audit.Log(r.Context(), &claims.UserID, audit.ActionUserRequestPermsChange, targetID.String(),
			detail, audit.ClientIP(r))
	}
	respond.NoContent(w)
}
