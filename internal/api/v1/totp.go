package v1

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"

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
// attempt before the code was checked.
type TOTPFailedError struct {
	UserID   uuid.UUID
	Username string
	Locked   bool
}

func (e *TOTPFailedError) Error() string { return ErrBadTOTPCode.Error() }

// Is makes errors.Is(err, ErrBadTOTPCode) hold.
func (e *TOTPFailedError) Is(target error) bool { return target == ErrBadTOTPCode }

// TOTPService is the domain surface for two-factor auth. Implemented by
// the cmd/server authService (it already holds the DB, token maker, and
// encryptor the TOTP flow needs).
type TOTPService interface {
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

// Setup — POST /auth/totp/setup (authenticated). Stages a secret and
// returns the provisioning details; does not enable 2FA yet.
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
	url, secret, err := h.svc.SetupTOTP(r.Context(), claims.UserID, claims.Username)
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
		if errors.Is(err, ErrBadTOTPCode) {
			respond.Fail(w, r, http.StatusBadRequest, "TOTP_BAD_CODE", "error.totp.badCodeStillOn", nil)
			return
		}
		h.logErr(r, "totp disable", err)
		respond.InternalError(w, r)
		return
	}
	respond.Success(w, r, map[string]any{"enabled": false})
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
	if err != nil {
		// A wrong (or capped) second factor for a real account is audited:
		// whoever is guessing already has the password. A bad challenge names
		// nobody and stays out of the log.
		var fe *TOTPFailedError
		if errors.As(err, &fe) && h.audit != nil {
			h.audit.Log(r.Context(), &fe.UserID, audit.ActionTOTPFailed, fe.Username,
				map[string]any{"locked": fe.Locked}, audit.ClientIP(r))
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
