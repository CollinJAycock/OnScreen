//go:build integration

// Round-trips AdminResetUserTOTP, an admin's "reset two-factor": in one
// statement the target's secret and flag are cleared, its recovery codes and
// sign-ins deleted and its session epoch bumped, and nobody else is touched.
//
// Run with: go test -tags 'dev integration' -p 1 -run AdminResetUserTOTP ./internal/db/gen/
package gen_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/onscreen/onscreen/internal/db/gen"
	"github.com/onscreen/onscreen/internal/testdb"
)

func TestAdminResetUserTOTP_Integration(t *testing.T) {
	pool := testdb.New(t)
	q := gen.New(pool)
	ctx := context.Background()

	enrol := func(id uuid.UUID, tok string) {
		t.Helper()
		secret := "encrypted-secret"
		if err := q.SetUserTOTPSecret(ctx, gen.SetUserTOTPSecretParams{ID: id, TotpSecret: &secret}); err != nil {
			t.Fatal(err)
		}
		if err := q.ActivateUserTOTP(ctx, id); err != nil {
			t.Fatal(err)
		}
		for _, h := range []string{"code-a", "code-b"} {
			if err := q.InsertTOTPRecoveryCode(ctx, gen.InsertTOTPRecoveryCodeParams{UserID: id, CodeHash: tok + h}); err != nil {
				t.Fatal(err)
			}
		}
		for _, s := range []string{"-1", "-2"} {
			if _, err := q.CreateSession(ctx, gen.CreateSessionParams{
				UserID: id, TokenHash: tok + s,
				ExpiresAt: pgtype.Timestamptz{Time: time.Now().Add(time.Hour), Valid: true},
			}); err != nil {
				t.Fatal(err)
			}
		}
	}

	target := seedUser(ctx, t, q, "totp_reset_target")
	bystander := seedUser(ctx, t, q, "totp_reset_bystander")
	enrol(target, "target")
	enrol(bystander, "bystander")
	epoch0, _ := q.GetSessionEpoch(ctx, target)
	bystanderEpoch, _ := q.GetSessionEpoch(ctx, bystander)

	res, err := q.AdminResetUserTOTP(ctx, target)
	if err != nil {
		t.Fatal(err)
	}
	if !res.UserExists || !res.WasEnabled || res.SessionsRevoked != 2 {
		t.Fatalf("reset = %+v, want user_exists, was_enabled, 2 sessions", res)
	}
	u, err := q.GetUser(ctx, target)
	if err != nil {
		t.Fatal(err)
	}
	if u.TotpEnabled || u.TotpSecret != nil {
		t.Errorf("target still has 2FA: enabled=%v secret=%v", u.TotpEnabled, u.TotpSecret)
	}
	if n, _ := q.CountUnusedTOTPRecoveryCodes(ctx, target); n != 0 {
		t.Errorf("target keeps %d recovery codes", n)
	}
	if rows, _ := q.ListActiveSessionsForUser(ctx, target); len(rows) != 0 {
		t.Errorf("target keeps %d sign-ins", len(rows))
	}
	if e, _ := q.GetSessionEpoch(ctx, target); e != epoch0+1 {
		t.Errorf("target epoch %d -> %d, want one bump", epoch0, e)
	}

	// Nobody else is touched.
	b, _ := q.GetUser(ctx, bystander)
	if !b.TotpEnabled || b.TotpSecret == nil {
		t.Error("the bystander's 2FA was reset")
	}
	if n, _ := q.CountUnusedTOTPRecoveryCodes(ctx, bystander); n != 2 {
		t.Errorf("bystander has %d recovery codes, want 2", n)
	}
	if rows, _ := q.ListActiveSessionsForUser(ctx, bystander); len(rows) != 2 {
		t.Errorf("bystander has %d sign-ins, want 2", len(rows))
	}
	if e, _ := q.GetSessionEpoch(ctx, bystander); e != bystanderEpoch {
		t.Errorf("bystander epoch moved %d -> %d", bystanderEpoch, e)
	}

	// Again: 2FA is already off, still a success (idempotent), nothing to end.
	res, err = q.AdminResetUserTOTP(ctx, target)
	if err != nil || !res.UserExists || res.WasEnabled || res.SessionsRevoked != 0 {
		t.Errorf("second reset = %+v, %v; want user_exists only", res, err)
	}

	// Unknown user: nothing happens.
	res, err = q.AdminResetUserTOTP(ctx, uuid.New())
	if err != nil || res.UserExists {
		t.Errorf("unknown user reset = %+v, %v; want user_exists=false", res, err)
	}
}
