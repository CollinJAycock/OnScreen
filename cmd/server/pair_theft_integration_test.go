//go:build integration

// The refresh-token theft response against a device a thief paired with the
// stolen session, on a real Postgres: with a stolen session S1 the thief
// claims a pairing PIN from their own device, the device's poll mints an
// independent session S2, and an API key minted from S2 named S2, so the
// reuse burn (which revoked only keys with created_session_id = S1) left it
// working. The paired session now records S1, and each key the chain of the
// session it was minted from, so the burn reaches it: even after the thief
// signs S2 out, and through a second hop of pairing. A claim the thief left
// uncollected can't be collected once S1 is burned.
//
// Run with: go test -tags 'dev integration' -p 1 -run PairTheft ./cmd/server/
package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/jackc/pgx/v5/pgtype"
	"golang.org/x/crypto/bcrypt"

	"github.com/onscreen/onscreen/internal/api/middleware"
	v1 "github.com/onscreen/onscreen/internal/api/v1"
	"github.com/onscreen/onscreen/internal/auth"
	"github.com/onscreen/onscreen/internal/db/gen"
	"github.com/onscreen/onscreen/internal/testdb"
	"github.com/onscreen/onscreen/internal/valkey"
)

func TestPairTheft_ReuseBurnRevokesKeysOfPairedDevices_Integration(t *testing.T) {
	pool := testdb.New(t)
	q := gen.New(pool)
	ctx := context.Background()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	tm, err := auth.NewTokenMaker(auth.DeriveKey32("test-secret-key-that-is-32-bytes!"))
	if err != nil {
		t.Fatalf("NewTokenMaker: %v", err)
	}
	var skew time.Duration
	svc := &authService{db: q, tokens: tm, logger: logger,
		now: func() time.Time { return time.Now().Add(skew) }}

	mr := miniredis.RunT(t)
	vc, err := valkey.New(ctx, "redis://"+mr.Addr())
	if err != nil {
		t.Fatalf("valkey: %v", err)
	}
	t.Cleanup(func() { _ = vc.Close() })
	pair := v1.NewPairHandler(&pairStore{v: vc}, pairTokenIssuer(svc, q), logger)

	hash, _ := bcrypt.GenerateFromPassword([]byte("pw-123456"), bcrypt.MinCost)
	hs := string(hash)
	if _, err := q.CreateUser(ctx, gen.CreateUserParams{Username: "pair-victim", PasswordHash: &hs}); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	login := func() *v1.TokenPair {
		t.Helper()
		p, err := svc.LoginLocal(ctx, "pair-victim", "pw-123456")
		if err != nil {
			t.Fatalf("LoginLocal: %v", err)
		}
		return p
	}
	claimsOf := func(p *v1.TokenPair) *auth.Claims {
		t.Helper()
		c, err := tm.ValidateAccessToken(p.AccessToken)
		if err != nil {
			t.Fatalf("ValidateAccessToken: %v", err)
		}
		return c
	}
	// requestCode is a device asking for a PIN; claim is someone signed in as
	// `by` authorising it; poll is the device collecting its tokens.
	requestCode := func() (pin, device string) {
		t.Helper()
		rec := httptest.NewRecorder()
		pair.CreateCode(rec, httptest.NewRequest("POST", "/api/v1/auth/pair/code", nil))
		var env struct {
			Data struct {
				PIN         string `json:"pin"`
				DeviceToken string `json:"device_token"`
			} `json:"data"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil || env.Data.PIN == "" {
			t.Fatalf("create code: %d %s", rec.Code, rec.Body.String())
		}
		return env.Data.PIN, env.Data.DeviceToken
	}
	claim := func(by *v1.TokenPair, pin string) {
		t.Helper()
		req := httptest.NewRequest("POST", "/api/v1/auth/pair/claim", strings.NewReader(`{"pin":"`+pin+`"}`))
		req = req.WithContext(middleware.WithClaims(req.Context(), claimsOf(by)))
		rec := httptest.NewRecorder()
		pair.Claim(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("claim: %d %s", rec.Code, rec.Body.String())
		}
	}
	poll := func(device string) (*v1.TokenPair, int) {
		t.Helper()
		req := httptest.NewRequest("GET", "/api/v1/auth/pair/poll", nil)
		req.Header.Set("Authorization", "Bearer "+device)
		rec := httptest.NewRecorder()
		pair.Poll(rec, req)
		if rec.Code != http.StatusOK {
			return nil, rec.Code
		}
		var env struct {
			Data v1.TokenPair `json:"data"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
			t.Fatalf("poll body: %v", err)
		}
		return &env.Data, rec.Code
	}
	pairDevice := func(by *v1.TokenPair) *v1.TokenPair {
		t.Helper()
		pin, device := requestCode()
		claim(by, pin)
		p, code := poll(device)
		if p == nil {
			t.Fatalf("poll: %d", code)
		}
		return p
	}
	// mintKey is what POST /users/me/api-keys stores for the caller.
	mintKey := func(by *v1.TokenPair, name string) {
		t.Helper()
		c := claimsOf(by)
		if _, err := q.CreateAPIKey(ctx, gen.CreateAPIKeyParams{
			UserID: c.UserID, Name: name, KeyHash: name, KeyPrefix: "osk_test", Scope: auth.APIKeyScopeFull,
			CreatedSessionID: pgtype.UUID{Bytes: c.SessionID, Valid: true},
		}); err != nil {
			t.Fatalf("CreateAPIKey %s: %v", name, err)
		}
	}
	keyLive := func(name string) bool {
		_, err := q.GetAPIKeyAuth(ctx, name)
		return err == nil
	}

	victim := login() // S1: the thief holds a copy of its refresh token
	owner := login()  // another of the owner's sign-ins
	mintKey(owner, "owner-key")

	// The thief refreshes S1 first, then pairs a device of their own (S2) and
	// mints keys there; S2 pairs another device (S3), which mints one too.
	thief, err := svc.Refresh(ctx, victim.RefreshToken)
	if err != nil {
		t.Fatalf("thief's refresh: %v", err)
	}
	s2 := pairDevice(thief)
	if claimsOf(s2).SessionID == claimsOf(thief).SessionID {
		t.Fatal("the paired device shares the stolen session; it must have its own")
	}
	mintKey(s2, "thief-device-key")
	s3 := pairDevice(s2)
	mintKey(s3, "thief-second-hop-key")
	// The thief signs the paired devices out, hoping that hides their keys,
	// and leaves one more claim made with the stolen session uncollected.
	if err := q.DeleteSession(ctx, claimsOf(s2).SessionID); err != nil {
		t.Fatalf("DeleteSession: %v", err)
	}
	if err := q.DeleteSession(ctx, claimsOf(s3).SessionID); err != nil {
		t.Fatalf("DeleteSession: %v", err)
	}
	pendingPIN, pendingDevice := requestCode()
	claim(thief, pendingPIN)

	// The owner's client presents S1's retired refresh token after the grace
	// window: the theft response.
	skew = refreshReuseGrace + time.Minute
	_, err = svc.Refresh(ctx, victim.RefreshToken)
	var reuse *v1.RefreshReuseError
	if !errors.As(err, &reuse) || !reuse.SessionsDeleted || !reuse.APIKeysRevokeOK {
		t.Fatalf("reuse of S1's retired token: err = %v, want a completed burn", err)
	}
	if reuse.APIKeysRevoked != 2 {
		t.Errorf("APIKeysRevoked = %d, want 2 (the paired devices' keys)", reuse.APIKeysRevoked)
	}
	for _, k := range []string{"thief-device-key", "thief-second-hop-key"} {
		if keyLive(k) {
			t.Errorf("key %s, minted on a device the stolen session paired, survived the burn", k)
		}
	}
	if !keyLive("owner-key") {
		t.Error("the owner's key from another sign-in was revoked")
	}
	// The claim the thief left uncollected no longer signs a device in.
	if p, code := poll(pendingDevice); p != nil || code != http.StatusGone {
		t.Fatalf("collecting a claim made by the burned session: %d, want 410 and no tokens", code)
	}
	rows, err := q.ListActiveSessionsForUser(ctx, claimsOf(owner).UserID)
	if err != nil || len(rows) != 0 {
		t.Fatalf("sessions after the burn: %d (%v), want none", len(rows), err)
	}
}

// An owner's ordinary pairing still works, and a chain of pairings deeper
// than the limit is refused rather than recorded short.
func TestPairTheft_PairingChainDepth_Integration(t *testing.T) {
	pool := testdb.New(t)
	q := gen.New(pool)
	ctx := context.Background()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	tm, err := auth.NewTokenMaker(auth.DeriveKey32("test-secret-key-that-is-32-bytes!"))
	if err != nil {
		t.Fatalf("NewTokenMaker: %v", err)
	}
	svc := &authService{db: q, tokens: tm, logger: logger}
	user, err := q.CreateUser(ctx, gen.CreateUserParams{Username: "pair-chain"})
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	u, err := q.GetUser(ctx, user.ID)
	if err != nil {
		t.Fatalf("GetUser: %v", err)
	}
	p, err := svc.issueTokenPair(ctx, u)
	if err != nil {
		t.Fatalf("issueTokenPair: %v", err)
	}
	parent, err := tm.ValidateAccessToken(p.AccessToken)
	if err != nil {
		t.Fatal(err)
	}
	sid := parent.SessionID
	for depth := 1; depth <= 8; depth++ {
		p, err := svc.issuePairedTokenPair(ctx, u, sid)
		if err != nil {
			t.Fatalf("pairing at depth %d: %v", depth, err)
		}
		c, _ := tm.ValidateAccessToken(p.AccessToken)
		sid = c.SessionID
	}
	if _, err := svc.issuePairedTokenPair(ctx, u, sid); !errors.Is(err, v1.ErrPairClaimRevoked) {
		t.Fatalf("pairing at depth 9: %v, want ErrPairClaimRevoked", err)
	}
}
