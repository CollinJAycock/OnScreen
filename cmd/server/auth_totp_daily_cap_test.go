package main

import (
	"context"
	"errors"
	"testing"
	"time"

	v1 "github.com/onscreen/onscreen/internal/api/v1"
)

// The login second factor allowed 10 misses per 15 minutes forever: about
// 960 guesses a day against 3 live codes, so someone holding the password
// had ~65% odds within a year. Past a daily cap a TOTP code is no longer
// accepted (a recovery code still is), until a day passes without a miss.
func TestVerifyTOTPLogin_DailyCapLocksTOTPButNotRecoveryCodes(t *testing.T) {
	f, _ := newChallengeFixture(t)
	ctx := context.Background()
	challenge := f.login(t)

	for i := 0; i < MaxTOTPFailuresPerDay; i++ {
		if i > 0 && i%MaxTOTPFailuresPerUser == 0 {
			f.mr.FastForward(totpFailureWindow + time.Minute) // the short window lapses
		}
		_, err := f.svc.VerifyTOTPLogin(ctx, challenge, "000000")
		var fe *v1.TOTPFailedError
		if !errors.As(err, &fe) || fe.Locked || !errors.Is(err, v1.ErrBadTOTPCode) {
			t.Fatalf("miss %d: got %v, want an unlocked bad-code failure", i, err)
		}
		if fe.UserID != f.userID || fe.Username != "alice" {
			t.Fatalf("miss %d: failure names %v/%q, want alice", i, fe.UserID, fe.Username)
		}
	}
	f.mr.FastForward(totpFailureWindow + time.Minute)

	// The short window has lapsed, but the day's budget is spent: even the
	// right code is refused, and the refusal says so (for the audit row).
	_, err := f.svc.VerifyTOTPLogin(ctx, challenge, f.code(t))
	var fe *v1.TOTPFailedError
	if !errors.As(err, &fe) || !fe.Locked || !fe.DailyCap {
		t.Fatalf("correct code after %d misses: got %v, want a daily-cap refusal", MaxTOTPFailuresPerDay, err)
	}
	// A recovery code still gets the owner in.
	if _, err := f.svc.VerifyTOTPLogin(ctx, challenge, challengeRecoveryCode); err != nil {
		t.Fatalf("recovery code under the daily lock: %v", err)
	}
}

// Wrong recovery codes spend the same budget as wrong TOTP codes.
func TestVerifyTOTPLogin_RecoveryGuessesCount(t *testing.T) {
	f, _ := newChallengeFixture(t)
	ctx := context.Background()
	challenge := f.login(t)
	for i := 0; i < MaxTOTPFailuresPerUser; i++ {
		_, _ = f.svc.VerifyTOTPLogin(ctx, challenge, "ZZZZZ-ZZZZZ")
	}
	_, err := f.svc.VerifyTOTPLogin(ctx, challenge, f.code(t))
	var fe *v1.TOTPFailedError
	if !errors.As(err, &fe) || !fe.Locked {
		t.Fatalf("after %d wrong recovery codes: got %v, want a locked refusal", MaxTOTPFailuresPerUser, err)
	}
	// The 15-minute cap, not the daily one: a recovery code doesn't help
	// there either, so it isn't reported as TOTP_LOCKED.
	if fe.DailyCap {
		t.Error("15-minute lock reported as the daily cap")
	}
}

// missReauth spends n wrong authenticator codes on step-up with the right
// password, letting the 15-minute step-up window lapse whenever it fills (it
// is not what these tests are about).
func missReauth(t *testing.T, f *stepUpFixture, n int) {
	t.Helper()
	for i := 0; i < n; i++ {
		if i > 0 && i%MaxTOTPFailuresPerUser == 0 {
			f.mr.FastForward(totpFailureWindow + time.Minute)
		}
		err := f.svc.VerifyReauth(context.Background(), f.userID, stepUpPassword, "000000")
		if err == nil || errors.Is(err, errStepUpLocked) || errors.Is(err, errTOTPDailyLocked) {
			t.Fatalf("step-up miss %d: got %v, want a plain wrong-code failure", i, err)
		}
	}
	f.mr.FastForward(totpFailureWindow + time.Minute)
}

// Step-up (backup ticket, admin 2FA reset, the worker-credentials reveal)
// checks a code after the password. Its 10-per-15-minutes cap re-armed
// forever, as the sign-in one did before the daily cap: a live session plus
// the password was ~960 code guesses a day. Step-up now spends the same daily
// budget as sign-in, and is refused once it is spent.
func TestVerifyReauth_SharesDailyTOTPCap(t *testing.T) {
	f, _ := newChallengeFixture(t)
	ctx := context.Background()
	missReauth(t, f, MaxTOTPFailuresPerDay)

	// The right password and code: refused on step-up...
	if err := f.svc.VerifyReauth(ctx, f.userID, stepUpPassword, f.code(t)); !errors.Is(err, errTOTPDailyLocked) {
		t.Fatalf("right code after %d step-up misses: got %v, want errTOTPDailyLocked", MaxTOTPFailuresPerDay, err)
	}
	// ...and at sign-in, which says so (TOTP_LOCKED).
	_, err := f.svc.VerifyTOTPLogin(ctx, f.login(t), f.code(t))
	var fe *v1.TOTPFailedError
	if !errors.As(err, &fe) || !fe.DailyCap {
		t.Fatalf("sign-in after %d step-up misses: got %v, want the daily-cap refusal", MaxTOTPFailuresPerDay, err)
	}
	// A recovery code still passes step-up, as it still signs in.
	if err := f.svc.VerifyReauth(ctx, f.userID, stepUpPassword, challengeRecoveryCode); err != nil {
		t.Fatalf("recovery code under the daily lock: %v", err)
	}
}

// The other way round: misses at sign-in lock step-up codes too, so the two
// paths can't each be given their own day's worth of guesses.
func TestVerifyReauth_SignInMissesSpendTheSameBudget(t *testing.T) {
	f, _ := newChallengeFixture(t)
	ctx := context.Background()
	challenge := f.login(t)
	for i := 0; i < MaxTOTPFailuresPerDay; i++ {
		if i > 0 && i%MaxTOTPFailuresPerUser == 0 {
			f.mr.FastForward(totpFailureWindow + time.Minute)
		}
		_, _ = f.svc.VerifyTOTPLogin(ctx, challenge, "000000")
	}
	f.mr.FastForward(totpFailureWindow + time.Minute)
	if err := f.svc.VerifyReauth(ctx, f.userID, stepUpPassword, f.code(t)); !errors.Is(err, errTOTPDailyLocked) {
		t.Fatalf("step-up after %d sign-in misses: got %v, want errTOTPDailyLocked", MaxTOTPFailuresPerDay, err)
	}
}

// Step-up is reachable from any live session, so only a code checked AFTER
// the right password may count: a stolen session without the password must
// not be able to spend the owner's daily budget and lock them out of
// signing in with their authenticator.
func TestVerifyReauth_WrongPasswordDoesNotSpendDailyBudget(t *testing.T) {
	f, _ := newChallengeFixture(t)
	ctx := context.Background()
	for i := 0; i < MaxTOTPFailuresPerDay+MaxTOTPFailuresPerUser; i++ {
		if i > 0 && i%MaxTOTPFailuresPerUser == 0 {
			f.mr.FastForward(totpFailureWindow + time.Minute)
		}
		_ = f.svc.VerifyReauth(ctx, f.userID, "wrong", "000000")
	}
	f.mr.FastForward(totpFailureWindow + time.Minute)
	if _, err := f.svc.VerifyTOTPLogin(ctx, f.login(t), f.code(t)); err != nil {
		t.Fatalf("sign-in after wrong-password step-ups: %v", err)
	}
}

// A step-up that passes clears the day's misses, as a sign-in does.
func TestVerifyReauth_SuccessResetsDailyBudget(t *testing.T) {
	f, _ := newChallengeFixture(t)
	ctx := context.Background()
	missReauth(t, f, MaxTOTPFailuresPerDay-1)
	if err := f.svc.VerifyReauth(ctx, f.userID, stepUpPassword, f.code(t)); err != nil {
		t.Fatalf("right code under the daily cap: %v", err)
	}
	missReauth(t, f, MaxTOTPFailuresPerDay-1)
	f.nextStep()
	if err := f.svc.VerifyReauth(ctx, f.userID, stepUpPassword, f.code(t)); err != nil {
		t.Fatalf("right code after a success and %d more misses: %v", MaxTOTPFailuresPerDay-1, err)
	}
}
