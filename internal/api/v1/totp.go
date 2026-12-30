package v1

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/api/middleware"
	"github.com/onscreen/onscreen/internal/api/respond"
	"github.com/onscreen/onscreen/internal/audit"
	"github.com/onscreen/onscreen/internal/auth"
)

// TOTP error sentinels — the service returns these so the handler can map
// to the right status code without leaking which step failed.
var (
	// ErrBadTOTPCode — the submitted 6-digit code (or recovery code) did
	// not validate.
	ErrBadTOTPCode = errors.New("totp: invalid code")
	// ErrTOTPNotPending — activate called with no secret staged by setup.
	ErrTOTPNotPending = errors.New("totp: no pending setup")
	// ErrTOTPAlreadyEnabled — setup called while 2FA is already active;
	// the caller must disable first so a stray setup can't silently
	// rotate the secret and lock the user out.
	ErrTOTPAlreadyEnabled = errors.New("totp: already enabled")
	// ErrInvalidTOTPChallenge — the login challenge token is missing,
	// malformed, expired, or not a totp_challenge token.
	ErrInvalidTOTPChallenge = errors.New("totp: invalid login challenge")
	// ErrTOTPLocalOnly — setup attempted on a passwordless (federated)
	// account. Those users authenticate at their IdP, where 2FA belongs;
	// a local secret would never be checked and give a false sense of
	// security.
	ErrTOTPLocalOnly = errors.New("totp: local password accounts only")
)

// TOTPFailedError is a refused login second factor for a known account (the
// challenge was valid). It matches ErrBadTOTPCode, and carries who it was
// for so the handler can audit it; Locked means a guess cap refused the
// attempt before the code was checked. DailyCap means the long-horizon cap
// did: no authenticator code is accepted now, the right one included, until
// a day passes without a miss; a recovery code or an admin's reset still
// gets the owner in, and the handler says so (TOTP_LOCKED).
//
// SecretUnreadable means an authenticator code was refused because the
// account's stored secret doesn't open with this server's SECRET_KEY (the key
// was changed without rotate-key, or the database comes from another server).
// No authenticator code can be checked then, the right one included; a
// recovery code or an admin's reset still works, and the handler says so
// (TOTP_SECRET_UNREADABLE). Turning 2FA off answers the same.
type TOTPFailedError struct {
	UserID           uuid.UUID
	Username         string
	Locked           bool
	DailyCap         bool
	SecretUnreadable bool
}

func (e *TOTPFailedError) Error() string { return ErrBadTOTPCode.Error() }

// Is makes errors.Is(err, ErrBadTOTPCode) hold.
func (e *TOTPFailedError) Is(target error) bool { return target == ErrBadTOTPCode }

// TOTPResetResult is what AdminResetTOTP did: UserExists false means no such
// user (nothing changed); WasEnabled whether 2FA was on before the reset;
// SessionsRevoked how many sign-ins it ended.
type TOTPResetResult struct {
	UserExists      bool
	WasEnabled      bool
	SessionsRevoked int64
}

// TOTPService is the domain surface for two-factor auth. Implemented by
// the cmd/server authService (it already holds the DB, token maker, and
// encryptor the TOTP flow needs).
type TOTPService interface {
	// ReauthVerifier is the current-password (plus second factor when one is
	// enrolled) step-up: enrolment asks the account's own password, and an
	// admin's two-factor reset asks the acting admin's.
	ReauthVerifier
	// AdminResetTOTP turns another account's 2FA off for an admin: clears the
	// secret and recovery codes, ends every sign-in and bumps the session
	// epoch, atomically.
	AdminResetTOTP(ctx context.Context, userID uuid.UUID) (TOTPResetResult, error)
	// SetupTOTP stages a fresh secret (totp_enabled stays false) and
	// returns the otpauth:// URI + base32 secret for the client to render
	// as a QR / manual-entry string. Returns ErrTOTPAlreadyEnabled if 2FA
	// is already active.
	SetupTOTP(ctx context.Context, userID uuid.UUID, accountName string) (otpauthURL, secret string, err error)
	// ActivateTOTP confirms the staged secret with a live code, flips
	// totp_enabled true, and returns freshly-minted single-use recovery
	// codes (shown to the user exactly once).
	ActivateTOTP(ctx context.Context, userID uuid.UUID, code string) (recoveryCodes []string, err error)
	// DisableTOTP turns 2FA off after re-proving possession (a current
	// code or recovery code) and wipes the secret + recovery codes.
	DisableTOTP(ctx context.Context, userID uuid.UUID, code string) error
	// VerifyTOTPLogin completes a two-step login: validates the challenge
	// token + second factor and returns the real token pair.
	VerifyTOTPLogin(ctx context.Context, challengeToken, code string) (*TokenPair, error)
	// TOTPStatus reports whether 2FA is on for the user and how many
	// unused recovery codes remain.
	TOTPStatus(ctx context.Context, userID uuid.UUID) (enabled bool, recoveryRemaining int, err error)
}

// TOTPHandler serves the /auth/totp/* endpoints.
type TOTPHandler struct {
	svc    TOTPService
	logger *slog.Logger
	audit  *audit.Logger
}

func NewTOTPHandler(svc TOTPService, logger *slog.Logger) *TOTPHandler {
	return &TOTPHandler{svc: svc, logger: logger}
}

// WithAudit attaches an audit logger (login-success on the verify step).
func (h *TOTPHandler) WithAudit(a *audit.Logger) *TOTPHandler {
	h.audit = a
	return h
}

// Status — GET /auth/totp/status (authenticated). Drives the Settings →
// Security toggle (Enable vs Disable) and the "N recovery codes left"
// hint.
func (h *TOTPHandler) Status(w http.ResponseWriter, r *http.Request) {
	claims := middleware.ClaimsFromContext(r.Context())
	if claims == nil {
		respond.Unauthorized(w, r)
		return
	}
	enabled, remaining, err := h.svc.TOTPStatus(r.Context(), claims.UserID)
	if err != nil {
		h.logErr(r, "totp status", err)
		respond.InternalError(w, r)
		return
	}
	respond.Success(w, r, map[string]any{
		"enabled":                  enabled,
		"recovery_codes_remaining": remaining,
	})
}

// maxStepUpBody bounds the JSON body of the password step-up endpoints
// (2FA setup, admin 2FA reset): a password and a code.
const maxStepUpBody = 8 << 10

// stepUpBody is the step-up credential a request carries: the current
// password and, when 2FA is enrolled, a code (TOTP or recovery code).
type stepUpBody struct {
	Password string `json:"password"`
	TOTPCode string `json:"totp_code"`
}

// decodeStepUpBody reads an optional step-up body. An empty body (clients
// that predate the step-up post none) decodes to empty fields, which the
// caller answers with PASSWORD_REQUIRED; malformed JSON is a 400.
func decodeStepUpBody(w http.ResponseWriter, r *http.Request) (stepUpBody, bool) {
	var body stepUpBody
	r.Body = http.MaxBytesReader(w, r.Body, maxStepUpBody)
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil && !errors.Is(err, io.EOF) {
		respond.BadRequest(w, r, "invalid request body")
		return body, false
	}
	return body, true
}

// Setup — POST /auth/totp/setup (authenticated). Stages a secret and
// returns the provisioning details; does not enable 2FA yet.
//
// Body: {"password": "<current password>"}. Enrolment decides how the account
// signs in from here on, so it takes the account password, not just a
// session: otherwise anyone holding a session for a moment (a stolen cookie
// or bearer, an XSS fetch, an unlocked device) could enrol their own
// authenticator, keep the recovery codes and sign the owner out everywhere,
// leaving an account whose password no longer works without a code the owner
// never had. Activate needs no password: it only confirms the secret this
// step returned to the caller.
func (h *TOTPHandler) Setup(w http.ResponseWriter, r *http.Request) {
	claims := middleware.ClaimsFromContext(r.Context())
	if claims == nil {
		respond.Unauthorized(w, r)
		return
	}
	// 2FA enrolment decides how the account authenticates from here on. A
	// PIN-switched session could otherwise enrol its own authenticator on
	// someone else's profile and lock the real owner out.
	if blockSwitchedSession(w, r, "error.pinSession.setUpTwoFactor") {
		return
	}
	body, ok := decodeStepUpBody(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	// Already on: answer 409 before the step-up, which would otherwise ask
	// for (and count a failure against) a second factor nobody meant to give.
	enabled, _, err := h.svc.TOTPStatus(ctx, claims.UserID)
	if err != nil {
		h.logErr(r, "totp setup: status", err)
		respond.InternalError(w, r)
		return
	}
	if enabled {
		respond.Fail(w, r, http.StatusConflict, "TOTP_ALREADY_ENABLED", "error.totp.alreadyEnabled", nil)
		return
	}
	if body.Password == "" {
		// Not counted as a failed step-up: an outdated client sends no
		// password at all, and must not burn the user's step-up budget.
		respond.Fail(w, r, http.StatusBadRequest, "PASSWORD_REQUIRED", "error.totp.passwordRequired", nil)
		return
	}
	switch err := h.svc.VerifyReauth(ctx, claims.UserID, body.Password, ""); {
	case err == nil:
	case errors.Is(err, ErrReauthNoLocalPassword):
		respond.Fail(w, r, http.StatusBadRequest, "TOTP_LOCAL_ONLY", "error.totp.localOnly", nil)
		return
	default:
		if h.audit != nil {
			uid := claims.UserID
			h.audit.Log(ctx, &uid, audit.ActionTOTPSetupDenied, uid.String(), nil, audit.ClientIP(r))
		}
		// 403, not 401: a wrong password is not a dead session, and a 401
		// sends clients into their refresh-and-retry path.
		respond.Fail(w, r, http.StatusForbidden, "REAUTH_FAILED", "error.reauth.passwordIncorrect", nil)
		return
	}
	url, secret, err := h.svc.SetupTOTP(ctx, claims.UserID, claims.Username)
	if err != nil {
		if errors.Is(err, ErrTOTPAlreadyEnabled) {
			respond.Fail(w, r, http.StatusConflict, "TOTP_ALREADY_ENABLED", "error.totp.alreadyEnabled", nil)
			return
		}
		if errors.Is(err, ErrTOTPLocalOnly) {
			respond.Fail(w, r, http.StatusBadRequest, "TOTP_LOCAL_ONLY", "error.totp.localOnly", nil)
			return
		}
		h.logErr(r, "totp setup", err)
		respond.InternalError(w, r)
		return
	}
	// Render the QR server-side so native clients don't each need a QR
	// encoder; web ignores it and renders its own from otpauth_url. A
	// render failure is non-fatal — clients can still scan via the URL or
	// type the secret manually.
	resp := map[string]any{"otpauth_url": url, "secret": secret}
	if png, err := auth.RenderTOTPQRPNG(url); err == nil {
		resp["qr_png"] = base64.StdEncoding.EncodeToString(png)
	} else {
		h.logErr(r, "totp qr render", err)
	}
	respond.Success(w, r, resp)
}

// Activate — POST /auth/totp/activate (authenticated). Confirms the
// staged secret with a live code and returns one-time recovery codes.
func (h *TOTPHandler) Activate(w http.ResponseWriter, r *http.Request) {
	claims := middleware.ClaimsFromContext(r.Context())
	if claims == nil {
		respond.Unauthorized(w, r)
		return
	}
	// 2FA enrolment decides how the account authenticates from here on. A
	// PIN-switched session could otherwise enrol its own authenticator on
	// someone else's profile and lock the real owner out.
	if blockSwitchedSession(w, r, "error.pinSession.activateTwoFactor") {
		return
	}
	var body struct {
		Code string `json:"code"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		respond.BadRequest(w, r, "invalid request body")
		return
	}
	codes, err := h.svc.ActivateTOTP(r.Context(), claims.UserID, body.Code)
	if err != nil {
		switch {
		case errors.Is(err, ErrBadTOTPCode):
			respond.Fail(w, r, http.StatusBadRequest, "TOTP_BAD_CODE", "error.totp.badCodeRetry", nil)
		case errors.Is(err, ErrTOTPNotPending):
			respond.Fail(w, r, http.StatusBadRequest, "TOTP_NOT_PENDING", "error.totp.notPending", nil)
		default:
			h.logErr(r, "totp activate", err)
			respond.InternalError(w, r)
		}
		return
	}
	if h.audit != nil {
		uid := claims.UserID
		h.audit.Log(r.Context(), &uid, audit.ActionTOTPEnable, uid.String(), nil, audit.ClientIP(r))
	}
	respond.Success(w, r, map[string]any{"recovery_codes": codes})
}

// Disable — POST /auth/totp/disable (authenticated). Requires a current
// code (or recovery code) to prove possession before turning 2FA off.
func (h *TOTPHandler) Disable(w http.ResponseWriter, r *http.Request) {
	claims := middleware.ClaimsFromContext(r.Context())
	if claims == nil {
		respond.Unauthorized(w, r)
		return
	}
	// 2FA enrolment decides how the account authenticates from here on. A
	// PIN-switched session could otherwise enrol its own authenticator on
	// someone else's profile and lock the real owner out.
	if blockSwitchedSession(w, r, "error.pinSession.changeTwoFactor") {
		return
	}
	var body struct {
		Code string `json:"code"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		respond.BadRequest(w, r, "invalid request body")
		return
	}
	if err := h.svc.DisableTOTP(r.Context(), claims.UserID, body.Code); err != nil {
		var fe *TOTPFailedError
		if errors.As(err, &fe) && fe.SecretUnreadable {
			respond.Fail(w, r, http.StatusBadRequest, "TOTP_SECRET_UNREADABLE", "error.totp.secretUnreadable", nil)
			return
		}
		if errors.Is(err, ErrBadTOTPCode) {
			respond.Fail(w, r, http.StatusBadRequest, "TOTP_BAD_CODE", "error.totp.badCodeStillOn", nil)
			return
		}
		h.logErr(r, "totp disable", err)
		respond.InternalError(w, r)
		return
	}
	if h.audit != nil {
		uid := claims.UserID
		h.audit.Log(r.Context(), &uid, audit.ActionTOTPDisable, uid.String(), nil, audit.ClientIP(r))
	}
	respond.Success(w, r, map[string]any{"enabled": false})
}

// AdminReset — POST /users/{id}/totp/reset (admin). Turns another account's
// two-factor off so its owner can sign in with the password alone, and ends
// every sign-in the account has: the recovery for an owner who lost their
// authenticator, and for an account a hijacked session enrolled its own
// authenticator on and then signed the owner out of (only the hijacker's
// session would survive otherwise). The secret, recovery codes, sign-ins and
// epoch change in one statement.
//
// Body: {"password", "totp_code"}: the ACTING admin's step-up. With an
// admin's password reset, this reset takes over any account, so an admin
// session alone (a stolen cookie, an XSS request) must not be enough. A
// federated admin, who has no local password, proceeds like a restore does
// (recorded). An admin's own 2FA is changed from Settings > Security instead,
// which asks for a code.
func (h *TOTPHandler) AdminReset(w http.ResponseWriter, r *http.Request) {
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
	if targetID == claims.UserID {
		respond.Fail(w, r, http.StatusBadRequest, "TOTP_RESET_SELF", "error.totp.resetSelf", nil)
		return
	}
	body, ok := decodeStepUpBody(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	actor := claims.UserID
	stepUp := "verified"
	switch err := h.svc.VerifyReauth(ctx, actor, body.Password, body.TOTPCode); {
	case err == nil:
	case errors.Is(err, ErrReauthNoLocalPassword):
		stepUp = "skipped_federated_admin"
		if h.logger != nil {
			h.logger.WarnContext(ctx, "totp reset: step-up skipped for federated admin (no local password)",
				"user_id", actor)
		}
	default:
		if h.audit != nil {
			h.audit.Log(ctx, &actor, audit.ActionTOTPResetDenied, targetID.String(), nil, audit.ClientIP(r))
		}
		respond.Fail(w, r, http.StatusForbidden, "REAUTH_FAILED", "error.reauth.incorrectParens", nil)
		return
	}
	res, err := h.svc.AdminResetTOTP(ctx, targetID)
	if err != nil {
		h.logErr(r, "totp admin reset", err)
		respond.InternalError(w, r)
		return
	}
	if !res.UserExists {
		respond.NotFound(w, r)
		return
	}
	if h.audit != nil {
		h.audit.Log(ctx, &actor, audit.ActionTOTPReset, targetID.String(), map[string]any{
			"was_enabled":      res.WasEnabled,
			"sessions_revoked": res.SessionsRevoked,
			"step_up":          stepUp,
		}, audit.ClientIP(r))
	}
	respond.Success(w, r, map[string]any{
		"was_enabled":      res.WasEnabled,
		"sessions_revoked": res.SessionsRevoked,
	})
}

// Verify — POST /auth/totp/verify (public). Second step of a two-step
// login: exchanges the challenge token + code for a real token pair.
func (h *TOTPHandler) Verify(w http.ResponseWriter, r *http.Request) {
	var body struct {
		LoginChallengeToken string `json:"login_challenge_token"`
		Code                string `json:"code"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		respond.BadRequest(w, r, "invalid request body")
		return
	}
	pair, err := h.svc.VerifyTOTPLogin(r.Context(), body.LoginChallengeToken, body.Code)
	if errors.Is(err, ErrOutpostOffline) {
		respond.Fail(w, r, http.StatusServiceUnavailable, "OUTPOST_OFFLINE", "outposts.signInOffline", nil)
		return
	}
	if err != nil {
		// A wrong (or capped) second factor for a real account is audited:
		// whoever is guessing already has the password. A bad challenge names
		// nobody and stays out of the log.
		var fe *TOTPFailedError
		isFailed := errors.As(err, &fe)
		if isFailed && h.audit != nil {
			detail := map[string]any{"locked": fe.Locked}
			if fe.DailyCap {
				detail["daily_cap"] = true
			}
			if fe.SecretUnreadable {
				detail["secret_unreadable"] = true
			}
			h.audit.Log(r.Context(), &fe.UserID, audit.ActionTOTPFailed, fe.Username, detail, audit.ClientIP(r))
		}
		// Past the daily cap the owner's RIGHT code is refused too, so
		// "invalid code" would have them retyping it forever. Say what
		// still works. Only someone who got past the password step with a
		// live challenge sees this, and the lock is no secret from them:
		// it is what stops their guessing.
		if isFailed && fe.DailyCap {
			respond.Fail(w, r, http.StatusUnauthorized, "TOTP_LOCKED", "error.totp.locked", nil)
			return
		}
		// The same goes for a server that can't open the account's secret.
		if isFailed && fe.SecretUnreadable {
			respond.Fail(w, r, http.StatusUnauthorized, "TOTP_SECRET_UNREADABLE", "error.totp.secretUnreadable", nil)
			return
		}
		// Neither a wrong code nor a bad challenge: the database, say. The
		// answer below stays the generic one, so only the log can tell.
		// Not logged when the client has left: that is what failed then.
		if !errors.Is(err, ErrBadTOTPCode) && !errors.Is(err, ErrInvalidTOTPChallenge) && r.Context().Err() == nil {
			h.logErr(r, "totp verify", err)
		}
		// Both bad-code and bad-challenge collapse to 401 — the client
		// only needs "try again / restart login", and distinguishing them
		// would tell an attacker holding a challenge token whether their
		// guessed code was the only thing wrong.
		respond.Fail(w, r, http.StatusUnauthorized, "UNAUTHORIZED", "error.totp.invalidCode", nil)
		return
	}
	if h.audit != nil {
		h.audit.Log(r.Context(), &pair.UserID, audit.ActionLoginSuccess, pair.Username, nil, audit.ClientIP(r))
	}
	setAuthCookies(w, r, pair)
	respond.Success(w, r, pair)
}

func (h *TOTPHandler) logErr(r *http.Request, msg string, err error) {
	if h.logger != nil {
		h.logger.ErrorContext(r.Context(), msg, "err", err)
	}
}
