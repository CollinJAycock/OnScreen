//go:build integration

// Round-trips migration 00068 (api_keys.created_session_id) and
// DeleteAPIKeysForSession, the API-key leg of refresh-token reuse detection:
// only the keys the burned sign-in minted go, never the owner's keys from other
// sign-ins, keys with no recorded sign-in, or another user's keys.
//
// Run with: go test -tags 'dev integration' -p 1 -run APIKeysForSession ./internal/db/gen/
package gen_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/onscreen/onscreen/internal/db/gen"
	"github.com/onscreen/onscreen/internal/testdb"
)

func TestDeleteAPIKeysForSession_Integration(t *testing.T) {
	pool := testdb.New(t)
	q := gen.New(pool)
	ctx := context.Background()

	victim := seedUser(ctx, t, q, "key_victim")
	other := seedUser(ctx, t, q, "key_other")
	stolen, ownDevice := uuid.New(), uuid.New()
	sid := func(id uuid.UUID) pgtype.UUID { return pgtype.UUID{Bytes: id, Valid: true} }

	keys := []struct {
		user uuid.UUID
		hash string
		sess pgtype.UUID
	}{
		{victim, "thief-1", sid(stolen)},
		{victim, "thief-2", sid(stolen)},
		{victim, "own-device", sid(ownDevice)},
		{victim, "legacy", pgtype.UUID{}},
		// Same session id under another user can't happen in practice; the
		// user filter still keeps the delete inside the victim's account.
		{other, "other-user", sid(stolen)},
	}
	for _, k := range keys {
		if _, err := q.CreateAPIKey(ctx, gen.CreateAPIKeyParams{
			UserID: k.user, Name: k.hash, KeyHash: k.hash, KeyPrefix: "osk_test", Scope: "full",
			CreatedSessionID: k.sess,
		}); err != nil {
			t.Fatalf("create %s: %v", k.hash, err)
		}
	}

	n, err := q.DeleteAPIKeysForSession(ctx, gen.DeleteAPIKeysForSessionParams{UserID: victim, SessionID: stolen})
	if err != nil || n != 2 {
		t.Fatalf("DeleteAPIKeysForSession = %d, %v; want 2", n, err)
	}
	for _, h := range []string{"thief-1", "thief-2"} {
		if _, err := q.GetAPIKeyAuth(ctx, h); err == nil {
			t.Errorf("key %s minted by the burned session still authenticates", h)
		}
	}
	for _, h := range []string{"own-device", "legacy", "other-user"} {
		if _, err := q.GetAPIKeyAuth(ctx, h); err != nil {
			t.Errorf("key %s was revoked: %v", h, err)
		}
	}
}
