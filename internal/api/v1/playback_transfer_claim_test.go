package v1

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/notification"
	"github.com/onscreen/onscreen/internal/testvalkey"
	"github.com/onscreen/onscreen/internal/valkey"
)

// A transfer is left for /playback/transfer/claim as well as published:
// the polling client (a Roku) gets it once, by its own name, within the
// TTL, and nobody else's.

func transferTo(t *testing.T, h *PlaybackHandler, user uuid.UUID, item uuid.UUID, pos int64, target string) {
	t.Helper()
	body, _ := json.Marshal(TransferRequest{ItemID: item.String(), PositionMS: pos, TargetClientName: target})
	rec := httptest.NewRecorder()
	h.Transfer(rec, withClaimsForUser(httptest.NewRequest("POST", "/api/v1/playback/transfer", bytes.NewReader(body)), user))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("transfer: status %d body=%s", rec.Code, rec.Body.String())
	}
}

func claim(h *PlaybackHandler, user uuid.UUID, name string) *httptest.ResponseRecorder {
	body, _ := json.Marshal(ClaimTransferRequest{ClientName: name})
	rec := httptest.NewRecorder()
	h.ClaimTransfer(rec, withClaimsForUser(httptest.NewRequest("POST", "/api/v1/playback/transfer/claim", bytes.NewReader(body)), user))
	return rec
}

func claimedPayload(t *testing.T, rec *httptest.ResponseRecorder) TransferPayload {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("claim: status %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	var env struct {
		Data TransferPayload `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("claim body: %v", err)
	}
	return env.Data
}

func TestPlayback_ClaimTransfer_OnceByName(t *testing.T) {
	h := NewPlaybackHandler(nil, notification.NewBroker(), slog.Default())
	user, item := uuid.New(), uuid.New()
	transferTo(t, h, user, item, 61000, "Roku")

	if rec := claim(h, user, "Living Room TV"); rec.Code != http.StatusNoContent {
		t.Fatalf("another name: status %d, want 204", rec.Code)
	}
	got := claimedPayload(t, claim(h, user, " roku "))
	if got.ItemID != item.String() || got.PositionMS != 61000 || got.TargetClientName != "Roku" {
		t.Errorf("claimed %+v", got)
	}
	if rec := claim(h, user, "Roku"); rec.Code != http.StatusNoContent {
		t.Errorf("second claim: status %d, want 204 (a transfer plays once)", rec.Code)
	}
}

func TestPlayback_ClaimTransfer_OtherUserNeverSeesIt(t *testing.T) {
	h := NewPlaybackHandler(nil, notification.NewBroker(), slog.Default())
	owner := uuid.New()
	transferTo(t, h, owner, uuid.New(), 0, "Roku")
	if rec := claim(h, uuid.New(), "Roku"); rec.Code != http.StatusNoContent {
		t.Fatalf("other user: status %d, want 204", rec.Code)
	}
	claimedPayload(t, claim(h, owner, "Roku"))
}

func TestPlayback_ClaimTransfer_NewerReplacesOlder(t *testing.T) {
	h := NewPlaybackHandler(nil, notification.NewBroker(), slog.Default())
	user, second := uuid.New(), uuid.New()
	transferTo(t, h, user, uuid.New(), 0, "Roku")
	transferTo(t, h, user, second, 5000, "Roku")
	if got := claimedPayload(t, claim(h, user, "Roku")); got.ItemID != second.String() {
		t.Errorf("claimed %s, want the newer %s", got.ItemID, second)
	}
}

func TestPlayback_ClaimTransfer_ExpiresAfterTTL(t *testing.T) {
	h := NewPlaybackHandler(nil, notification.NewBroker(), slog.Default())
	now := time.Now()
	h.pending.now = func() time.Time { return now }
	user := uuid.New()
	transferTo(t, h, user, uuid.New(), 0, "Roku")
	now = now.Add(pendingTransferTTL)
	if rec := claim(h, user, "Roku"); rec.Code != http.StatusNoContent {
		t.Fatalf("stale: status %d, want 204", rec.Code)
	}
}

func TestPlayback_ClaimTransfer_SweepDropsStale(t *testing.T) {
	h := NewPlaybackHandler(nil, notification.NewBroker(), slog.Default())
	now := time.Now()
	h.pending.now = func() time.Time { return now }
	transferTo(t, h, uuid.New(), uuid.New(), 0, "Old TV")
	now = now.Add(pendingTransferTTL + time.Second)
	transferTo(t, h, uuid.New(), uuid.New(), 0, "Roku")
	if n := len(h.pending.m); n != 1 {
		t.Errorf("users with pending transfers: %d, want 1 (the stale one swept)", n)
	}
}

func TestPlayback_ClaimTransfer_BadRequests(t *testing.T) {
	h := NewPlaybackHandler(nil, notification.NewBroker(), slog.Default())
	if rec := claim(h, uuid.New(), "  "); rec.Code != http.StatusBadRequest {
		t.Errorf("blank name: status %d, want 400", rec.Code)
	}
	rec := httptest.NewRecorder()
	h.ClaimTransfer(rec, withClaimsForUser(httptest.NewRequest("POST", "/api/v1/playback/transfer/claim", bytes.NewBufferString("{")), uuid.New()))
	if rec.Code != http.StatusBadRequest {
		t.Errorf("bad json: status %d, want 400", rec.Code)
	}
	rec = httptest.NewRecorder()
	h.ClaimTransfer(rec, httptest.NewRequest("POST", "/api/v1/playback/transfer/claim", bytes.NewBufferString(`{"client_name":"Roku"}`)))
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("no claims: status %d, want 401", rec.Code)
	}
}

// Two API instances behind a load balancer: the transfer reaches one, the
// Roku's claim another.

func TestPlayback_ClaimTransfer_SharedAcrossInstances(t *testing.T) {
	v := testvalkey.New(t)
	a := NewPlaybackHandler(nil, notification.NewBroker(), slog.Default()).WithTransferStore(v)
	b := NewPlaybackHandler(nil, notification.NewBroker(), slog.Default()).WithTransferStore(v)
	user, item := uuid.New(), uuid.New()
	transferTo(t, a, user, item, 61000, "Roku")

	got := claimedPayload(t, claim(b, user, " roku "))
	if got.ItemID != item.String() || got.PositionMS != 61000 || got.TargetClientName != "Roku" {
		t.Errorf("claimed %+v", got)
	}
	// a still holds its own copy; b's claim took the shared one, so a
	// must not hand it out again.
	if rec := claim(a, user, "Roku"); rec.Code != http.StatusNoContent {
		t.Errorf("claim on the sending instance after b's: status %d, want 204 (a transfer plays once)", rec.Code)
	}
	if rec := claim(b, user, "Roku"); rec.Code != http.StatusNoContent {
		t.Errorf("second claim: status %d, want 204", rec.Code)
	}
}

func TestPlayback_ClaimTransfer_SharedNewerReplacesOlder(t *testing.T) {
	v := testvalkey.New(t)
	a := NewPlaybackHandler(nil, notification.NewBroker(), slog.Default()).WithTransferStore(v)
	b := NewPlaybackHandler(nil, notification.NewBroker(), slog.Default()).WithTransferStore(v)
	user, second := uuid.New(), uuid.New()
	transferTo(t, a, user, uuid.New(), 0, "Roku")
	transferTo(t, b, user, second, 5000, "Roku")
	if got := claimedPayload(t, claim(a, user, "Roku")); got.ItemID != second.String() {
		t.Errorf("claimed %s, want the newer %s", got.ItemID, second)
	}
	for name, h := range map[string]*PlaybackHandler{"a": a, "b": b} {
		if rec := claim(h, user, "Roku"); rec.Code != http.StatusNoContent {
			t.Errorf("claim on %s afterwards: status %d, want 204 (the older one is gone too)", name, rec.Code)
		}
	}
}

func TestPlayback_ClaimTransfer_SharedKeyExpiresAndHidesTheName(t *testing.T) {
	v := testvalkey.New(t)
	h := NewPlaybackHandler(nil, notification.NewBroker(), slog.Default()).WithTransferStore(v)
	user := uuid.New()
	// The longest name Transfer accepts still makes a short key.
	transferTo(t, h, user, uuid.New(), 0, strings.Repeat("Living Room ", maxTransferTargetNameBytes/len("Living Room ")))
	keys, err := v.Scan(context.Background(), pendingTransferKeyPrefix+"*")
	if err != nil || len(keys) != 1 {
		t.Fatalf("shared keys %v (err %v), want 1", keys, err)
	}
	if !strings.HasPrefix(keys[0], pendingTransferKeyPrefix+user.String()+":") || len(keys[0]) > 80 || strings.Contains(strings.ToLower(keys[0]), "living") {
		t.Errorf("key %q: want xfer:<user>:<short hash>", keys[0])
	}
	ttl, err := v.Raw().TTL(context.Background(), keys[0]).Result()
	if err != nil || ttl <= 0 || ttl > pendingTransferTTL {
		t.Errorf("TTL %v (err %v), want (0, %v]", ttl, err, pendingTransferTTL)
	}
}

// Valkey unreachable: each instance still hands out what it recorded.

func TestPlayback_ClaimTransfer_ValkeyDownFallsBackToMemory(t *testing.T) {
	mr := miniredis.RunT(t)
	v, err := valkey.New(context.Background(), fmt.Sprintf("redis://%s", mr.Addr()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = v.Close() })
	h := NewPlaybackHandler(nil, notification.NewBroker(), slog.Default()).WithTransferStore(v)
	user, item := uuid.New(), uuid.New()

	mr.Close()
	transferTo(t, h, user, item, 1000, "Roku")
	if got := claimedPayload(t, claim(h, user, "Roku")); got.ItemID != item.String() {
		t.Errorf("claimed %s during the outage, want %s", got.ItemID, item)
	}
	if rec := claim(h, user, "Roku"); rec.Code != http.StatusNoContent {
		t.Errorf("second claim during the outage: status %d, want 204", rec.Code)
	}

	// Recorded during the outage, claimed after it: Valkey has nothing,
	// and the copy here was never shared, so it is still owed.
	later := uuid.New()
	transferTo(t, h, user, later, 0, "Roku")
	if err := mr.Restart(); err != nil {
		t.Fatal(err)
	}
	if got := claimedPayload(t, claim(h, user, "Roku")); got.ItemID != later.String() {
		t.Errorf("claimed %s after the outage, want %s", got.ItemID, later)
	}
}

// target_client_name was bounded only by the 1 MiB body cap, and each
// transfer parks the name in memory and Valkey and sends it in an SSE event:
// a signed-in account could hold GBs a thousand requests a minute.
func TestPlayback_Transfer_RejectsOverlongTarget(t *testing.T) {
	h := NewPlaybackHandler(nil, notification.NewBroker(), slog.Default())
	user := uuid.New()
	long := strings.Repeat("x", maxTransferTargetNameBytes+1)
	body, _ := json.Marshal(TransferRequest{ItemID: uuid.NewString(), TargetClientName: long})
	rec := httptest.NewRecorder()
	h.Transfer(rec, withClaimsForUser(httptest.NewRequest("POST", "/api/v1/playback/transfer", bytes.NewReader(body)), user))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("overlong target: status %d, want 400", rec.Code)
	}
	if n := len(h.pending.m); n != 0 {
		t.Fatalf("an overlong target was recorded (%d users pending)", n)
	}
	// At the limit it still goes through, and a claim by an overlong name
	// finds nothing rather than failing.
	atLimit := strings.Repeat("y", maxTransferTargetNameBytes)
	transferTo(t, h, user, uuid.New(), 0, atLimit)
	claimedPayload(t, claim(h, user, atLimit))
	if rec := claim(h, user, long); rec.Code != http.StatusNoContent {
		t.Fatalf("overlong claim: status %d, want 204", rec.Code)
	}
}

// One user's waiting transfers are capped in memory; the oldest goes first.
func TestPlayback_ClaimTransfer_PerUserCap(t *testing.T) {
	h := NewPlaybackHandler(nil, notification.NewBroker(), slog.Default())
	now := time.Now()
	h.pending.now = func() time.Time { return now }
	user := uuid.New()
	total := maxPendingTransfersPerUser + 4
	for i := 0; i < total; i++ {
		transferTo(t, h, user, uuid.New(), 0, fmt.Sprintf("Device %d", i))
		now = now.Add(time.Millisecond)
	}
	if n := len(h.pending.m[user]); n != maxPendingTransfersPerUser {
		t.Fatalf("pending for one user: %d, want %d", n, maxPendingTransfersPerUser)
	}
	for i := 0; i < total; i++ {
		rec := claim(h, user, fmt.Sprintf("Device %d", i))
		evicted := i < total-maxPendingTransfersPerUser
		if evicted && rec.Code != http.StatusNoContent {
			t.Errorf("Device %d: status %d, want 204 (oldest dropped)", i, rec.Code)
		}
		if !evicted && rec.Code != http.StatusOK {
			t.Errorf("Device %d: status %d, want 200", i, rec.Code)
		}
	}
	// Another user is unaffected by the first one's cap.
	other := uuid.New()
	transferTo(t, h, other, uuid.New(), 0, "Roku")
	claimedPayload(t, claim(h, other, "Roku"))
}
