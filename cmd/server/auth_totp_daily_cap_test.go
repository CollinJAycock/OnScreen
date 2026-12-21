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
