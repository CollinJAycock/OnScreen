package main

import (
	"context"
	"testing"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/api/middleware"
	"github.com/onscreen/onscreen/internal/auth"
	"github.com/onscreen/onscreen/internal/db/gen"
)

// Logout bumped the user's session epoch after deleting the session. Every
// token now names its session (sid), so the delete alone ends this device's
// tokens; the bump also killed every OTHER device's access and stream tokens
// — a direct-play stream on the living-room TV died when the phone signed
// out, and every device refreshed at once into the shared per-IP limit.
func TestLogout_DoesNotBumpEpochForSidSessions(t *testing.T) {
	f := newStepUpFixture(t)
	sid := uuid.New()
	f.db.sessionByTH = gen.Session{ID: sid, UserID: f.userID}

	// No access token presented (it had expired), and a sid-bearing one.
	ctxs := map[string]context.Context{
		"no access token": context.Background(),
		"sid-bearing access token": middleware.WithClaims(context.Background(),
			&auth.Claims{UserID: f.userID, SessionID: sid, SessionEpoch: 1}),
	}
	for name, ctx := range ctxs {
		if err := f.svc.Logout(ctx, "refresh-token"); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if len(f.db.epochBumps) != 0 {
			t.Fatalf("%s: logout bumped the epoch for %v; other devices lose their streams", name, f.db.epochBumps)
		}
	}
}

// A device still holding a token minted before tokens carried a sid (a
// server upgraded from before v2.6.0, within the token's TTL) can only be
// cut by the epoch, so that case keeps the bump.
func TestLogout_BumpsEpochForLegacyToken(t *testing.T) {
	f := newStepUpFixture(t)
	f.db.sessionByTH = gen.Session{ID: uuid.New(), UserID: f.userID}
	ctx := middleware.WithClaims(context.Background(), &auth.Claims{UserID: f.userID, SessionEpoch: 1})
	if err := f.svc.Logout(ctx, "refresh-token"); err != nil {
		t.Fatal(err)
	}
	if len(f.db.epochBumps) != 1 || f.db.epochBumps[0] != f.userID {
		t.Fatalf("epoch bumps = %v, want one for the user", f.db.epochBumps)
	}
}
