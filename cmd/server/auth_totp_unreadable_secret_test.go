package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/pquerna/otp/totp"

	"github.com/onscreen/onscreen/internal/api/middleware"
	v1 "github.com/onscreen/onscreen/internal/api/v1"
	"github.com/onscreen/onscreen/internal/auth"
	"github.com/onscreen/onscreen/internal/db/gen"
	"github.com/onscreen/onscreen/internal/secretseal"
)

// The server runs with another SECRET_KEY than the one alice's authenticator
// secret was sealed with: a backup restored on a new install, or a key that was
// replaced without rotate-key. The secret can't be opened any more. That used
// to fail the whole second factor, before the code was looked at: recovery
// codes, stored as hashes that don't depend on the key, were refused too, and
// every account with 2FA was locked out for good.

// oneTimeCodesDB is challengeFakeDB with real recovery codes: each works once.
type oneTimeCodesDB struct {
	*challengeFakeDB
	codeMu sync.Mutex
	unused map[string]bool // code hash
}

func (d *oneTimeCodesDB) ConsumeTOTPRecoveryCode(_ context.Context, arg gen.ConsumeTOTPRecoveryCodeParams) (int64, error) {
	d.codeMu.Lock()
	defer d.codeMu.Unlock()
	if !d.unused[arg.CodeHash] {
		return 0, nil
	}
	delete(d.unused, arg.CodeHash)
	return 1, nil
}

type otherKeyFixture struct {
	*stepUpFixture
	codes  []string // recovery codes, none used yet
	log    *bytes.Buffer
	oldEnc *auth.Encryptor
}

// newOtherKeyFixture is alice's account on a server whose SECRET_KEY changed
// after she enrolled. bound picks the form her secret is stored in: bound to
// her row, or the one from before v3.2.
func newOtherKeyFixture(t *testing.T, bound bool) *otherKeyFixture {
	t.Helper()
	f, db := newChallengeFixture(t)
	if bound {
		sealed, err := secretseal.Seal(f.svc.enc, f.secret, secretseal.TOTPContext(f.userID))
		if err != nil {
			t.Fatal(err)
		}
		u := f.db.users[f.userID]
		u.TotpSecret = &sealed
		f.db.users[f.userID] = u
	}
	codes, hashes, err := auth.GenerateRecoveryCodes(auth.RecoveryCodeCount)
	if err != nil {
		t.Fatal(err)
	}
	unused := map[string]bool{}
	for _, h := range hashes {
		unused[h] = true
	}
	o := &otherKeyFixture{stepUpFixture: f, codes: codes, log: &bytes.Buffer{}, oldEnc: f.svc.enc}

	key := auth.DeriveKey32("another-secret-key-of-32-bytes!!")
	if f.svc.enc, err = auth.NewEncryptor(key); err != nil {
		t.Fatal(err)
	}
	if f.svc.tokens, err = auth.NewTokenMaker(key); err != nil {
		t.Fatal(err)
	}
	f.svc.db = &oneTimeCodesDB{challengeFakeDB: db, unused: unused}
	f.svc.logger = slog.New(slog.NewTextHandler(o.log, &slog.HandlerOptions{
		ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
			if a.Key == slog.TimeKey {
				return slog.Attr{}
			}
			return a
		},
	}))
	return o
}

// misses returns the failures counted at key.
func (o *otherKeyFixture) misses(t *testing.T, key string) int {
	t.Helper()
	n, err := o.svc.rateLimiter.Failures(context.Background(), key)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// wantRefused fails unless err is the refusal of a wrong code, with or without
// the word that the server can't check authenticator codes.
func wantRefused(t *testing.T, what string, err error, unreadable bool) {
	t.Helper()
	if !errors.Is(err, v1.ErrBadTOTPCode) {
		t.Fatalf("%s: got %v, want a refused code", what, err)
	}
	var fe *v1.TOTPFailedError
	if got := errors.As(err, &fe) && fe.SecretUnreadable; got != unreadable {
		t.Errorf("%s: SecretUnreadable = %v, want %v", what, got, unreadable)
	}
	if fe != nil && (fe.Locked || fe.DailyCap || fe.Username != "alice") {
		t.Errorf("%s: refusal %+v, want alice's, not locked", what, *fe)
	}
}

func TestOtherSecretKey_RecoveryCodeSignsIn(t *testing.T) {
	for name, bound := range map[string]bool{"secret bound to its row": true, "secret from before v3.2": false} {
		t.Run(name, func(t *testing.T) {
			o := newOtherKeyFixture(t, bound)
			ctx := context.Background()

			pair, err := o.svc.VerifyTOTPLogin(ctx, o.login(t), o.codes[0])
			if err != nil {
				t.Fatalf("sign-in with an unused recovery code: %v", err)
			}
			if pair.AccessToken == "" || pair.RefreshToken == "" {
				t.Fatal("sign-in returned no token pair")
			}
			// It stays single-use, and the next one works.
			_, err = o.svc.VerifyTOTPLogin(ctx, o.login(t), o.codes[0])
			wantRefused(t, "the same recovery code again", err, false)
			if _, err := o.svc.VerifyTOTPLogin(ctx, o.login(t), o.codes[1]); err != nil {
				t.Fatalf("the next recovery code: %v", err)
			}
		})
	}
}

// Nobody can check an authenticator code in that state. The right one is
// refused, the refusal says why, and it isn't counted as a guess: if it were,
// ten tries would lock out the recovery code, the one way in, as well.
func TestOtherSecretKey_AuthenticatorCodeIsRefusedNotCounted(t *testing.T) {
	o := newOtherKeyFixture(t, true)
	ctx := context.Background()
	challenge := o.login(t)
	for i := range MaxTOTPFailuresPerDay + 5 {
		code := []string{o.code(t), "000000", " 123 456 "}[i%3]
		_, err := o.svc.VerifyTOTPLogin(ctx, challenge, code)
		wantRefused(t, "authenticator code", err, true)
	}
	if a, b := o.misses(t, loginTOTPFailureKey(o.userID)), o.misses(t, totpDailyKey(o.userID)); a != 0 || b != 0 {
		t.Errorf("counted %d and %d misses, want none", a, b)
	}
	if _, err := o.svc.VerifyTOTPLogin(ctx, challenge, o.codes[0]); err != nil {
		t.Fatalf("recovery code on the same challenge right after: %v", err)
	}
}

// Whatever isn't six digits can only be meant as a recovery code, half of one
// too (a double click selects only its first part). It gets the ordinary answer,
// not the one about authenticator apps, and counts against both caps as ever.
func TestOtherSecretKey_WrongRecoveryCodeIsAnOrdinaryMiss(t *testing.T) {
	o := newOtherKeyFixture(t, true)
	ctx := context.Background()
	challenge := o.login(t)
	inputs := []string{"ZZZZZ-ZZZZZ", "ABCDE", "ABCDE-F", "", "12345", "1234567"}
	for i, code := range inputs {
		_, err := o.svc.VerifyTOTPLogin(ctx, challenge, code)
		wantRefused(t, "input "+code, err, false)
		if a, b := o.misses(t, loginTOTPFailureKey(o.userID)), o.misses(t, totpDailyKey(o.userID)); a != i+1 || b != i+1 {
			t.Errorf("after %d wrong recovery codes: %d and %d misses", i+1, a, b)
		}
	}
	for range MaxTOTPFailuresPerUser - len(inputs) {
		_, _ = o.svc.VerifyTOTPLogin(ctx, challenge, "ZZZZZ-ZZZZZ")
	}
	_, err := o.svc.VerifyTOTPLogin(ctx, challenge, o.codes[0])
	var fe *v1.TOTPFailedError
	if !errors.As(err, &fe) || !fe.Locked {
		t.Fatalf("a good recovery code after %d wrong ones: got %v, want the 15-minute lock", MaxTOTPFailuresPerUser, err)
	}
}

// Turning 2FA off: an authenticator code is refused with the reason and not
// counted, a recovery code does it.
func TestOtherSecretKey_Disable(t *testing.T) {
	o := newOtherKeyFixture(t, true)
	ctx := context.Background()
	for range MaxTOTPFailuresPerUser + 2 {
		wantRefused(t, "authenticator code", o.svc.DisableTOTP(ctx, o.userID, o.code(t)), true)
	}
	if n := o.misses(t, stepUpFailureKey(o.userID)); n != 0 {
		t.Errorf("counted %d misses, want none", n)
	}
	wantRefused(t, "wrong recovery code", o.svc.DisableTOTP(ctx, o.userID, "ZZZZZ-ZZZZZ"), false)
	if n := o.misses(t, stepUpFailureKey(o.userID)); n != 1 {
		t.Errorf("a wrong recovery code counted %d misses, want 1", n)
	}
	if o.db.totpOff {
		t.Fatal("2FA was turned off by a refused code")
	}
	if err := o.svc.DisableTOTP(ctx, o.userID, o.codes[0]); err != nil || !o.db.totpOff {
		t.Fatalf("recovery code: err %v, 2FA off %v", err, o.db.totpOff)
	}
}

// adminReset runs the "reset two-factor" endpoint, whose step-up is alice's, and
// returns the answer and what was logged meanwhile.
func (o *otherKeyFixture) adminReset(t *testing.T, password, code string) (answer, logged string) {
	t.Helper()
	target := uuid.New()
	req := httptest.NewRequest("POST", "/users/"+target.String()+"/totp/reset",
		strings.NewReader(`{"password":"`+password+`","totp_code":"`+code+`"}`))
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("id", target.String())
	ctx := context.WithValue(req.Context(), chi.RouteCtxKey, rctx)
	ctx = middleware.WithClaims(ctx, &auth.Claims{UserID: o.userID, Username: "alice", IsAdmin: true})
	rec := httptest.NewRecorder()
	o.log.Reset()
	v1.NewTOTPHandler(o.svc, o.svc.logger).AdminReset(rec, req.WithContext(ctx))
	return http.StatusText(rec.Code) + " " + rec.Body.String(), o.log.String()
}

// A step-up takes a recovery code too, and says nothing special about an
// authenticator code: neither the answer nor the log, which an admin session
// can read, may tell a stolen session that the password was right.
func TestOtherSecretKey_StepUpTellsNothing(t *testing.T) {
	o := newOtherKeyFixture(t, true)
	ctx := context.Background()
	for i := range MaxTOTPFailuresPerUser / 2 {
		wrong, wrongLog := o.adminReset(t, "hunter2", o.code(t))
		right, rightLog := o.adminReset(t, stepUpPassword, o.code(t))
		if right != wrong || !strings.Contains(right, `"code":"REAUTH_FAILED"`) {
			t.Fatalf("round %d: right password answered %q, wrong one %q", i, right, wrong)
		}
		if rightLog != wrongLog || !strings.Contains(rightLog, "user_id="+o.userID.String()) {
			t.Fatalf("round %d: right password logged\n%s\nwrong one\n%s", i, rightLog, wrongLog)
		}
	}
	// Both kinds count alike, so the cap comes at the same moment too; but a
	// code that can't be checked is no guess at one.
	if n := o.misses(t, stepUpFailureKey(o.userID)); n != MaxTOTPFailuresPerUser {
		t.Errorf("15-minute count = %d, want %d", n, MaxTOTPFailuresPerUser)
	}
	if n := o.misses(t, totpDailyKey(o.userID)); n != 0 {
		t.Errorf("daily count = %d, want 0", n)
	}

	o.mr.FastForward(totpFailureWindow + time.Minute)
	if err := o.svc.VerifyReauth(ctx, o.userID, stepUpPassword, "ZZZZZ-ZZZZZ"); err == nil {
		t.Fatal("step-up accepted a wrong recovery code")
	}
	if n := o.misses(t, totpDailyKey(o.userID)); n != 1 {
		t.Errorf("daily count after a wrong recovery code = %d, want 1", n)
	}
	if err := o.svc.VerifyReauth(ctx, o.userID, stepUpPassword, o.codes[0]); err != nil {
		t.Fatalf("step-up with a recovery code: %v", err)
	}
	if err := o.svc.VerifyReauth(ctx, o.userID, stepUpPassword, o.codes[0]); err == nil {
		t.Fatal("step-up accepted a recovery code twice")
	}
}

// Once the old key is back, the right code works at once, however often it was
// tried in vain meanwhile.
func TestOtherSecretKey_OldKeyBack(t *testing.T) {
	o := newOtherKeyFixture(t, true)
	ctx := context.Background()
	challenge := o.login(t)
	for i := range MaxTOTPFailuresPerDay + 5 {
		_, _ = o.svc.VerifyTOTPLogin(ctx, challenge, o.code(t))
		if i%MaxTOTPFailuresPerUser == 0 {
			o.mr.FastForward(totpFailureWindow + time.Minute)
		}
		_ = o.svc.VerifyReauth(ctx, o.userID, stepUpPassword, o.code(t))
	}
	o.svc.enc = o.oldEnc
	if _, err := o.svc.VerifyTOTPLogin(ctx, o.login(t), o.code(t)); err != nil {
		t.Fatalf("right code after the old key is back: %v", err)
	}
}

// An admin finds the cause in the log, and neither the code nor the secret.
func TestOtherSecretKey_IsLogged(t *testing.T) {
	o := newOtherKeyFixture(t, true)
	ctx := context.Background()
	code := o.code(t)
	_, _ = o.svc.VerifyTOTPLogin(ctx, o.login(t), code)
	_, _ = o.svc.VerifyTOTPLogin(ctx, o.login(t), o.codes[0])

	out := o.log.String()
	for _, want := range []string{"SECRET_KEY", "docs/key-rotation.md", "user_id=" + o.userID.String()} {
		if !strings.Contains(out, want) {
			t.Errorf("log lacks %q:\n%s", want, out)
		}
	}
	for what, secret := range map[string]string{
		"the authenticator code":        code,
		"the recovery code":             o.codes[0],
		"the recovery code, normalised": auth.NormalizeRecoveryCode(o.codes[0]),
		"the TOTP secret":               o.secret,
		"the sealed secret":             *o.db.users[o.userID].TotpSecret,
	} {
		if strings.Contains(out, secret) {
			t.Errorf("log contains %s:\n%s", what, out)
		}
	}
}

// An account with 2FA on and no stored secret, which the database allows, has no
// authenticator code: the one of an empty secret, which anyone can compute, gets
// nobody in. Its recovery codes work.
func TestNoStoredSecret_CodeOfAnEmptySecretIsRefused(t *testing.T) {
	o := newOtherKeyFixture(t, true)
	ctx := context.Background()
	u := o.db.users[o.userID]
	u.TotpSecret = nil
	o.db.users[o.userID] = u
	code, err := totp.GenerateCode("", *o.clock)
	if err != nil {
		t.Fatal(err)
	}
	_, err = o.svc.VerifyTOTPLogin(ctx, o.login(t), code)
	wantRefused(t, "sign-in", err, false)
	wantRefused(t, "turning 2FA off", o.svc.DisableTOTP(ctx, o.userID, code), false)
	if err := o.svc.VerifyReauth(ctx, o.userID, stepUpPassword, code); err == nil {
		t.Error("step-up accepted the code of an empty secret")
	}
	if _, err := o.svc.VerifyTOTPLogin(ctx, o.login(t), o.codes[0]); err != nil {
		t.Errorf("recovery code: %v", err)
	}
}

// With the right key nothing changes: a wrong code is a wrong code, and nothing
// is logged about it.
func TestRightSecretKey_WrongCodeHasNoHint(t *testing.T) {
	f, _ := newChallengeFixture(t)
	var log bytes.Buffer
	f.svc.logger = slog.New(slog.NewTextHandler(&log, nil))
	_, err := f.svc.VerifyTOTPLogin(context.Background(), f.login(t), "000000")
	wantRefused(t, "sign-in", err, false)
	wantRefused(t, "turning 2FA off", f.svc.DisableTOTP(context.Background(), f.userID, "000000"), false)
	if log.Len() != 0 {
		t.Errorf("logged:\n%s", log.String())
	}
}

// A database that can't answer is neither a bad challenge nor a wrong code, and
// the handler logs whatever is neither; an account deleted since the password
// step is a dead challenge. Neither uses the challenge up.
func TestVerifyTOTPLogin_UserLookupError(t *testing.T) {
	f, _ := newChallengeFixture(t)
	ctx := context.Background()
	challenge := f.login(t)
	down := errors.New("connection refused")
	f.db.userErr = down
	_, err := f.svc.VerifyTOTPLogin(ctx, challenge, f.code(t))
	if !errors.Is(err, down) || errors.Is(err, v1.ErrInvalidTOTPChallenge) || errors.Is(err, v1.ErrBadTOTPCode) {
		t.Fatalf("database down: got %v, want the database's error", err)
	}
	f.db.userErr = pgx.ErrNoRows
	if _, err := f.svc.VerifyTOTPLogin(ctx, challenge, f.code(t)); !errors.Is(err, v1.ErrInvalidTOTPChallenge) {
		t.Fatalf("account deleted: got %v, want ErrInvalidTOTPChallenge", err)
	}
	f.db.userErr = nil
	if _, err := f.svc.VerifyTOTPLogin(ctx, challenge, f.code(t)); err != nil {
		t.Fatalf("after the database is back: %v", err)
	}
}
