package v1

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/api/middleware"
	"github.com/onscreen/onscreen/internal/auth"
)

type mockTOTPService struct {
	setupURL, setupSecret string
	setupErr              error
	activateCodes         []string
	activateErr           error
	disableErr            error
	verifyResult          *TokenPair
	verifyErr             error
	statusEnabled         bool
	statusRemaining       int
	statusErr             error
	// Step-up: reauthErr is what VerifyReauth answers; reauthCalls records
	// each call's password.
	reauthErr   error
	reauthCalls []string
	setupCalls  int
	// Admin reset.
	resetResult TOTPResetResult
	resetErr    error
	resetCalls  []uuid.UUID
}

func (m *mockTOTPService) VerifyReauth(_ context.Context, _ uuid.UUID, password, _ string) error {
	m.reauthCalls = append(m.reauthCalls, password)
	return m.reauthErr
}
func (m *mockTOTPService) AdminResetTOTP(_ context.Context, id uuid.UUID) (TOTPResetResult, error) {
	m.resetCalls = append(m.resetCalls, id)
	return m.resetResult, m.resetErr
}

func (m *mockTOTPService) SetupTOTP(_ context.Context, _ uuid.UUID, _ string) (string, string, error) {
	m.setupCalls++
	return m.setupURL, m.setupSecret, m.setupErr
}
func (m *mockTOTPService) ActivateTOTP(_ context.Context, _ uuid.UUID, _ string) ([]string, error) {
	return m.activateCodes, m.activateErr
}
func (m *mockTOTPService) DisableTOTP(_ context.Context, _ uuid.UUID, _ string) error {
	return m.disableErr
}
func (m *mockTOTPService) VerifyTOTPLogin(_ context.Context, _, _ string) (*TokenPair, error) {
	if m.verifyErr != nil {
		return nil, m.verifyErr
	}
	return m.verifyResult, nil
}
func (m *mockTOTPService) TOTPStatus(_ context.Context, _ uuid.UUID) (bool, int, error) {
	return m.statusEnabled, m.statusRemaining, m.statusErr
}

func totpReq(method, path, body string, withClaims bool) *http.Request {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if withClaims {
		claims := &auth.Claims{UserID: uuid.New(), Username: "alice"}
		req = req.WithContext(middleware.WithClaims(req.Context(), claims))
	}
	return req
}

func newTOTPHandler(svc TOTPService) *TOTPHandler {
	return NewTOTPHandler(svc, slog.Default())
}

func TestTOTP_Setup_AlreadyEnabled409(t *testing.T) {
	h := newTOTPHandler(&mockTOTPService{setupErr: ErrTOTPAlreadyEnabled})
	rec := httptest.NewRecorder()
	h.Setup(rec, totpReq("POST", "/auth/totp/setup", `{"password":"pw"}`, true))
	if rec.Code != http.StatusConflict {
		t.Errorf("status = %d, want 409", rec.Code)
	}
}

func TestTOTP_Setup_Success(t *testing.T) {
	h := newTOTPHandler(&mockTOTPService{setupURL: "otpauth://totp/x", setupSecret: "SECRET"})
	rec := httptest.NewRecorder()
	h.Setup(rec, totpReq("POST", "/auth/totp/setup", `{"password":"pw"}`, true))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	var resp struct {
		Data struct {
			OtpauthURL string `json:"otpauth_url"`
			Secret     string `json:"secret"`
		} `json:"data"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	if resp.Data.OtpauthURL != "otpauth://totp/x" || resp.Data.Secret != "SECRET" {
		t.Errorf("unexpected body: %s", rec.Body.String())
	}
}

func TestTOTP_Setup_Unauthenticated401(t *testing.T) {
	h := newTOTPHandler(&mockTOTPService{})
	rec := httptest.NewRecorder()
	h.Setup(rec, totpReq("POST", "/auth/totp/setup", "{}", false)) // no claims
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401", rec.Code)
	}
}

func TestTOTP_Activate_BadCode400(t *testing.T) {
	h := newTOTPHandler(&mockTOTPService{activateErr: ErrBadTOTPCode})
	rec := httptest.NewRecorder()
	h.Activate(rec, totpReq("POST", "/auth/totp/activate", `{"code":"000000"}`, true))
	if rec.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", rec.Code)
	}
}

func TestTOTP_Activate_Success_ReturnsRecoveryCodes(t *testing.T) {
	h := newTOTPHandler(&mockTOTPService{activateCodes: []string{"AAAAA-BBBBB", "CCCCC-DDDDD"}})
	rec := httptest.NewRecorder()
	h.Activate(rec, totpReq("POST", "/auth/totp/activate", `{"code":"123456"}`, true))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "AAAAA-BBBBB") {
		t.Errorf("recovery codes missing from body: %s", rec.Body.String())
	}
}

func TestTOTP_Verify_BadCode401(t *testing.T) {
	h := newTOTPHandler(&mockTOTPService{verifyErr: ErrBadTOTPCode})
	rec := httptest.NewRecorder()
	h.Verify(rec, totpReq("POST", "/auth/totp/verify", `{"login_challenge_token":"t","code":"000000"}`, false))
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401", rec.Code)
	}
}

// Past the daily cap the owner's RIGHT code got the same 401 "invalid code"
// as a wrong guess, so they kept retyping it. The cap now has its own code
// (still 401) telling them a recovery code or an admin reset still works;
// every other refusal keeps the generic one.
func TestTOTP_Verify_DailyCapSaysSo(t *testing.T) {
	cases := []struct {
		name string
		err  error
		code string
	}{
		{"daily cap", &TOTPFailedError{UserID: uuid.New(), Username: "alice", Locked: true, DailyCap: true}, "TOTP_LOCKED"},
		{"15-minute cap", &TOTPFailedError{UserID: uuid.New(), Username: "alice", Locked: true}, "UNAUTHORIZED"},
		{"wrong code", &TOTPFailedError{UserID: uuid.New(), Username: "alice"}, "UNAUTHORIZED"},
		{"bad challenge", ErrInvalidTOTPChallenge, "UNAUTHORIZED"},
		{"secret that can't be opened", &TOTPFailedError{UserID: uuid.New(), Username: "alice", SecretUnreadable: true}, "TOTP_SECRET_UNREADABLE"},
		// The service never sends both: a code that can't be checked is
		// refused before the caps. If it ever does, the cap is said.
		{"daily cap and such a secret", &TOTPFailedError{UserID: uuid.New(), Username: "alice", Locked: true, DailyCap: true, SecretUnreadable: true}, "TOTP_LOCKED"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := newTOTPHandler(&mockTOTPService{verifyErr: c.err})
			rec := httptest.NewRecorder()
			h.Verify(rec, totpReq("POST", "/auth/totp/verify", `{"login_challenge_token":"t","code":"123456"}`, false))
			if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), `"code":"`+c.code+`"`) {
				t.Errorf("got %d %s, want 401 %s", rec.Code, rec.Body.String(), c.code)
			}
		})
	}
}

// A refusal that isn't the user's mistake also reads "invalid code" to them, so
// it has to be in the log: a server that couldn't check any code said nothing
// about it anywhere. A client that has left is no such failure.
func TestTOTP_Verify_LogsOnlyWhatIsNotAWrongCode(t *testing.T) {
	cases := []struct {
		name   string
		err    error
		left   bool
		logged bool
	}{
		{"database error", errors.New("verify totp: get user: conn closed"), false, true},
		{"client left", context.Canceled, true, false},
		{"wrong code", &TOTPFailedError{UserID: uuid.New(), Username: "alice"}, false, false},
		{"bad challenge", ErrInvalidTOTPChallenge, false, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var out strings.Builder
			h := NewTOTPHandler(&mockTOTPService{verifyErr: c.err}, slog.New(slog.NewTextHandler(&out, nil)))
			req := totpReq("POST", "/auth/totp/verify", `{"login_challenge_token":"t","code":"123456"}`, false)
			if c.left {
				ctx, cancel := context.WithCancel(req.Context())
				cancel()
				req = req.WithContext(ctx)
			}
			rec := httptest.NewRecorder()
			h.Verify(rec, req)
			if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), `"code":"UNAUTHORIZED"`) {
				t.Errorf("got %d %s, want the generic 401", rec.Code, rec.Body.String())
			}
			if logged := strings.Contains(out.String(), "totp verify"); logged != c.logged {
				t.Errorf("logged = %v, want %v:\n%s", logged, c.logged, out.String())
			}
		})
	}
}

func TestTOTP_Verify_InvalidChallenge401(t *testing.T) {
	h := newTOTPHandler(&mockTOTPService{verifyErr: ErrInvalidTOTPChallenge})
	rec := httptest.NewRecorder()
	h.Verify(rec, totpReq("POST", "/auth/totp/verify", `{"login_challenge_token":"bad","code":"123456"}`, false))
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401", rec.Code)
	}
}

func TestTOTP_Verify_Success_SetsCookieAndReturnsPair(t *testing.T) {
	h := newTOTPHandler(&mockTOTPService{verifyResult: &TokenPair{
		AccessToken: "at", RefreshToken: "rt", UserID: uuid.New(), Username: "alice",
	}})
	rec := httptest.NewRecorder()
	h.Verify(rec, totpReq("POST", "/auth/totp/verify", `{"login_challenge_token":"t","code":"123456"}`, false))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if len(rec.Result().Cookies()) == 0 {
		t.Error("expected auth cookies to be set on successful verify")
	}
	if !strings.Contains(rec.Body.String(), `"access_token":"at"`) {
		t.Errorf("token pair missing from body: %s", rec.Body.String())
	}
}

func TestTOTP_Disable_BadCode400(t *testing.T) {
	h := newTOTPHandler(&mockTOTPService{disableErr: ErrBadTOTPCode})
	rec := httptest.NewRecorder()
	h.Disable(rec, totpReq("POST", "/auth/totp/disable", `{"code":"000000"}`, true))
	if rec.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", rec.Code)
	}
}

// An authenticator code the server can't check says so, where "that code
// didn't match" would have a signed-in owner retyping the right one.
func TestTOTP_Disable_SecretUnreadableSaysSo(t *testing.T) {
	h := newTOTPHandler(&mockTOTPService{disableErr: &TOTPFailedError{UserID: uuid.New(), Username: "alice", SecretUnreadable: true}})
	rec := httptest.NewRecorder()
	h.Disable(rec, totpReq("POST", "/auth/totp/disable", `{"code":"123456"}`, true))
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `"code":"TOTP_SECRET_UNREADABLE"`) {
		t.Errorf("got %d %s, want 400 TOTP_SECRET_UNREADABLE", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "recovery codes") {
		t.Errorf("the message doesn't say what still works: %s", rec.Body.String())
	}
}

func TestTOTP_Status_ReportsEnabledAndRemaining(t *testing.T) {
	h := newTOTPHandler(&mockTOTPService{statusEnabled: true, statusRemaining: 7})
	rec := httptest.NewRecorder()
	h.Status(rec, totpReq("GET", "/auth/totp/status", "", true))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, `"enabled":true`) || !strings.Contains(body, `"recovery_codes_remaining":7`) {
		t.Errorf("unexpected status body: %s", body)
	}
}

// Enrolment takes the account password: a session alone (a stolen cookie or
// bearer, an XSS fetch, an unlocked device) must not be able to enrol its own
// authenticator and lock the owner out. A missing password is refused without
// counting against the step-up budget (old clients post no body), a wrong one
// is refused and audited, and nothing is staged in either case.
func TestTOTP_Setup_RequiresCurrentPassword(t *testing.T) {
	cases := []struct {
		name      string
		body      string
		reauthErr error
		want      int
		wantCode  string
		wantCalls int // VerifyReauth calls
	}{
		{"no body", "", nil, http.StatusBadRequest, "PASSWORD_REQUIRED", 0},
		{"empty password", `{"password":""}`, nil, http.StatusBadRequest, "PASSWORD_REQUIRED", 0},
		{"wrong password", `{"password":"guess"}`, errors.New("invalid password"), http.StatusForbidden, "REAUTH_FAILED", 1},
		{"federated account", `{"password":"x"}`, ErrReauthNoLocalPassword, http.StatusBadRequest, "TOTP_LOCAL_ONLY", 1},
		{"malformed body", `{"password":`, nil, http.StatusBadRequest, "", 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			svc := &mockTOTPService{reauthErr: c.reauthErr, setupURL: "otpauth://totp/x", setupSecret: "S"}
			h := newTOTPHandler(svc)
			rec := httptest.NewRecorder()
			h.Setup(rec, totpReq("POST", "/auth/totp/setup", c.body, true))
			if rec.Code != c.want {
				t.Fatalf("status = %d, want %d: %s", rec.Code, c.want, rec.Body.String())
			}
			if c.wantCode != "" && !strings.Contains(rec.Body.String(), `"code":"`+c.wantCode+`"`) {
				t.Errorf("body %s lacks code %s", rec.Body.String(), c.wantCode)
			}
			if len(svc.reauthCalls) != c.wantCalls {
				t.Errorf("VerifyReauth called %d times, want %d", len(svc.reauthCalls), c.wantCalls)
			}
			if svc.setupCalls != 0 {
				t.Error("a secret was staged without the password")
			}
		})
	}

	// The right password stages the secret, and is what was verified.
	svc := &mockTOTPService{setupURL: "otpauth://totp/x", setupSecret: "S"}
	rec := httptest.NewRecorder()
	newTOTPHandler(svc).Setup(rec, totpReq("POST", "/auth/totp/setup", `{"password":"correct horse"}`, true))
	if rec.Code != http.StatusOK || svc.setupCalls != 1 {
		t.Fatalf("status = %d, setup calls = %d; want 200, 1", rec.Code, svc.setupCalls)
	}
	if len(svc.reauthCalls) != 1 || svc.reauthCalls[0] != "correct horse" {
		t.Errorf("VerifyReauth got %v", svc.reauthCalls)
	}

	// Already enabled: 409 before any step-up (which would otherwise demand,
	// and count a failure against, a second factor).
	svc = &mockTOTPService{statusEnabled: true}
	rec = httptest.NewRecorder()
	newTOTPHandler(svc).Setup(rec, totpReq("POST", "/auth/totp/setup", `{"password":"pw"}`, true))
	if rec.Code != http.StatusConflict || len(svc.reauthCalls) != 0 {
		t.Errorf("status = %d, reauth calls = %d; want 409, 0", rec.Code, len(svc.reauthCalls))
	}
}

func totpAdminReq(t *testing.T, actor uuid.UUID, isAdmin bool, target, body string) *http.Request {
	t.Helper()
	req := httptest.NewRequest("POST", "/users/"+target+"/totp/reset", strings.NewReader(body))
	req = withChiParam(req, "id", target)
	return req.WithContext(middleware.WithClaims(req.Context(), &auth.Claims{UserID: actor, Username: "admin", IsAdmin: isAdmin}))
}

// An admin can reset another account's 2FA (there was no way back before but
// editing the database), behind the acting admin's own step-up.
func TestTOTP_AdminReset(t *testing.T) {
	admin, target := uuid.New(), uuid.New()

	t.Run("resets after step-up", func(t *testing.T) {
		svc := &mockTOTPService{resetResult: TOTPResetResult{UserExists: true, WasEnabled: true, SessionsRevoked: 3}}
		rec := httptest.NewRecorder()
		newTOTPHandler(svc).AdminReset(rec, totpAdminReq(t, admin, true, target.String(), `{"password":"pw","totp_code":"123456"}`))
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
		}
		if len(svc.resetCalls) != 1 || svc.resetCalls[0] != target {
			t.Errorf("reset calls = %v, want [%s]", svc.resetCalls, target)
		}
		if !strings.Contains(rec.Body.String(), `"sessions_revoked":3`) || !strings.Contains(rec.Body.String(), `"was_enabled":true`) {
			t.Errorf("body = %s", rec.Body.String())
		}
	})
	t.Run("wrong step-up refused", func(t *testing.T) {
		svc := &mockTOTPService{reauthErr: errors.New("invalid password")}
		rec := httptest.NewRecorder()
		newTOTPHandler(svc).AdminReset(rec, totpAdminReq(t, admin, true, target.String(), `{"password":"guess"}`))
		if rec.Code != http.StatusForbidden || len(svc.resetCalls) != 0 {
			t.Errorf("status = %d, reset calls = %d; want 403, 0", rec.Code, len(svc.resetCalls))
		}
	})
	t.Run("federated admin proceeds", func(t *testing.T) {
		svc := &mockTOTPService{reauthErr: ErrReauthNoLocalPassword, resetResult: TOTPResetResult{UserExists: true}}
		rec := httptest.NewRecorder()
		newTOTPHandler(svc).AdminReset(rec, totpAdminReq(t, admin, true, target.String(), `{}`))
		if rec.Code != http.StatusOK || len(svc.resetCalls) != 1 {
			t.Errorf("status = %d, reset calls = %d; want 200, 1", rec.Code, len(svc.resetCalls))
		}
	})
	t.Run("own account refused", func(t *testing.T) {
		svc := &mockTOTPService{}
		rec := httptest.NewRecorder()
		newTOTPHandler(svc).AdminReset(rec, totpAdminReq(t, admin, true, admin.String(), `{"password":"pw"}`))
		if rec.Code != http.StatusBadRequest || len(svc.resetCalls) != 0 || len(svc.reauthCalls) != 0 {
			t.Errorf("status = %d, reset calls = %d; want 400, 0", rec.Code, len(svc.resetCalls))
		}
	})
	t.Run("non-admin refused", func(t *testing.T) {
		svc := &mockTOTPService{}
		rec := httptest.NewRecorder()
		newTOTPHandler(svc).AdminReset(rec, totpAdminReq(t, admin, false, target.String(), `{"password":"pw"}`))
		if rec.Code != http.StatusForbidden || len(svc.resetCalls) != 0 {
			t.Errorf("status = %d, reset calls = %d; want 403, 0", rec.Code, len(svc.resetCalls))
		}
	})
	t.Run("unknown user", func(t *testing.T) {
		svc := &mockTOTPService{resetResult: TOTPResetResult{UserExists: false}}
		rec := httptest.NewRecorder()
		newTOTPHandler(svc).AdminReset(rec, totpAdminReq(t, admin, true, target.String(), `{"password":"pw"}`))
		if rec.Code != http.StatusNotFound {
			t.Errorf("status = %d, want 404", rec.Code)
		}
	})
}
