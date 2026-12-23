package v1

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/api/middleware"
	"github.com/onscreen/onscreen/internal/auth"
)

// memPairStore is an in-memory PairStore used by the pairing tests.
type memPairStore struct {
	mu   sync.Mutex
	data map[string]string
	// failGet, failSet let individual tests force store errors.
	failGet bool
	failSet bool
}

func newMemPairStore() *memPairStore {
	return &memPairStore{data: map[string]string{}}
}

func (m *memPairStore) Set(_ context.Context, key, value string, _ time.Duration) error {
	if m.failSet {
		return errors.New("set failed")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.data[key] = value
	return nil
}

func (m *memPairStore) Get(_ context.Context, key string) (string, error) {
	if m.failGet {
		return "", errors.New("get failed")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	v, ok := m.data[key]
	if !ok {
		return "", ErrPairNotFound
	}
	return v, nil
}

func (m *memPairStore) SetNX(_ context.Context, key, value string, _ time.Duration) (bool, error) {
	if m.failSet {
		return false, errors.New("set failed")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, taken := m.data[key]; taken {
		return false, nil
	}
	m.data[key] = value
	return true, nil
}

func (m *memPairStore) Del(_ context.Context, keys ...string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, k := range keys {
		delete(m.data, k)
	}
	return nil
}

func newPairHandler(store PairStore, issuer PairTokenIssuer) *PairHandler {
	return NewPairHandler(store, issuer, slog.Default())
}

func decodePairData(t *testing.T, body []byte) map[string]any {
	t.Helper()
	var env map[string]json.RawMessage
	if err := json.Unmarshal(body, &env); err != nil {
		t.Fatalf("decode envelope: %v", err)
	}
	raw, ok := env["data"]
	if !ok {
		t.Fatalf("response missing data envelope: %s", body)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode data: %v", err)
	}
	return out
}

// ── CreateCode ────────────────────────────────────────────────────────────────

func TestPair_CreateCode_ReturnsPINAndDeviceToken(t *testing.T) {
	store := newMemPairStore()
	h := newPairHandler(store, nil)
	rec := httptest.NewRecorder()
	h.CreateCode(rec, httptest.NewRequest("POST", "/api/v1/auth/pair/code", nil))
	if rec.Code != http.StatusCreated {
		t.Fatalf("status: got %d, want 201; body=%s", rec.Code, rec.Body.String())
	}
	data := decodePairData(t, rec.Body.Bytes())
	pin, _ := data["pin"].(string)
	if !validPIN(pin) {
		t.Errorf("pin %q is not 6 digits", pin)
	}
	dev, _ := data["device_token"].(string)
	if dev == "" {
		t.Errorf("device_token missing")
	}
	// Both keys must be present in store under their conventional prefixes.
	if _, err := store.Get(context.Background(), pairKeyPIN+pin); err != nil {
		t.Errorf("pin index not stored: %v", err)
	}
	if _, err := store.Get(context.Background(), pairKeyDev+dev); err != nil {
		t.Errorf("device record not stored: %v", err)
	}
}

// racyPairStore hides PIN reservations from Get, the way a reservation made by
// a concurrent CreateCode between our Get and Set would be invisible.
type racyPairStore struct{ *memPairStore }

func (s racyPairStore) Get(ctx context.Context, key string) (string, error) {
	if strings.HasPrefix(key, pairKeyPIN) {
		return "", ErrPairNotFound
	}
	return s.memPairStore.Get(ctx, key)
}

// The PIN reservation must be one atomic SET NX. With Get-then-Set, a code
// created in the gap overwrote a live PIN's reverse index, pointing the PIN
// someone else's TV is showing at the new device token.
func TestPair_CreateCode_NeverOverwritesALivePIN(t *testing.T) {
	mem := newMemPairStore()
	mem.data[pairKeyPIN+"111111"] = "token-of-the-tv-showing-111111"
	h := newPairHandler(racyPairStore{mem}, nil)

	pins := []string{"111111", "222222"}
	orig := pinSource
	pinSource = func() (string, error) {
		p := pins[0]
		pins = pins[1:]
		return p, nil
	}
	t.Cleanup(func() { pinSource = orig })

	rec := httptest.NewRecorder()
	h.CreateCode(rec, httptest.NewRequest("POST", "/api/v1/auth/pair/code", nil))
	if rec.Code != http.StatusCreated {
		t.Fatalf("status: got %d, want 201; body=%s", rec.Code, rec.Body.String())
	}
	if got := mem.data[pairKeyPIN+"111111"]; got != "token-of-the-tv-showing-111111" {
		t.Fatalf("live PIN 111111 was re-pointed at %q", got)
	}
	if pin, _ := decodePairData(t, rec.Body.Bytes())["pin"].(string); pin != "222222" {
		t.Errorf("pin = %q, want the next free candidate 222222", pin)
	}
}

// TestPair_Pending_ReturnsDeviceInfo is the regression test for the broken
// confirmation screen: Pending must resolve PIN -> device token -> JSON record
// and surface the requesting device's IP / user-agent, not 404. Previously it
// unmarshalled the raw token string as a record and always 404'd, leaving the
// user with only the attacker-suppliable device_name to judge a pairing by.
func TestPair_Pending_ReturnsDeviceInfo(t *testing.T) {
	store := newMemPairStore()
	h := newPairHandler(store, nil)

	// Create a pending code from a specific client.
	create := httptest.NewRequest("POST", "/api/v1/auth/pair/code", nil)
	create.RemoteAddr = "203.0.113.9:5555"
	create.Header.Set("User-Agent", "LivingRoomTV/1.2")
	crec := httptest.NewRecorder()
	h.CreateCode(crec, create)
	if crec.Code != http.StatusCreated {
		t.Fatalf("CreateCode status %d: %s", crec.Code, crec.Body.String())
	}
	pin, _ := decodePairData(t, crec.Body.Bytes())["pin"].(string)

	// Pending requires an authenticated caller (the person confirming).
	req := httptest.NewRequest("GET", "/api/v1/auth/pair/pending?pin="+pin, nil)
	req = req.WithContext(middleware.WithClaims(req.Context(), &auth.Claims{UserID: uuid.New()}))
	rec := httptest.NewRecorder()
	h.Pending(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("Pending status: got %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	data := decodePairData(t, rec.Body.Bytes())
	if ip, _ := data["ip"].(string); ip != "203.0.113.9" {
		t.Errorf("ip = %q, want the requesting client 203.0.113.9", ip)
	}
	if ua, _ := data["user_agent"].(string); ua != "LivingRoomTV/1.2" {
		t.Errorf("user_agent = %q, want LivingRoomTV/1.2", ua)
	}
}

// TestPair_Pending_UnknownPIN404 keeps the not-found path intact.
func TestPair_Pending_UnknownPIN404(t *testing.T) {
	store := newMemPairStore()
	h := newPairHandler(store, nil)
	req := httptest.NewRequest("GET", "/api/v1/auth/pair/pending?pin=000000", nil)
	req = req.WithContext(middleware.WithClaims(req.Context(), &auth.Claims{UserID: uuid.New()}))
	rec := httptest.NewRecorder()
	h.Pending(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Errorf("unknown pin: got %d, want 404", rec.Code)
	}
}

func TestPair_CreateCode_StoreFailureReturns500(t *testing.T) {
	store := newMemPairStore()
	store.failSet = true
	h := newPairHandler(store, nil)
	rec := httptest.NewRecorder()
	h.CreateCode(rec, httptest.NewRequest("POST", "/api/v1/auth/pair/code", nil))
	if rec.Code != http.StatusInternalServerError {
		t.Errorf("status: got %d, want 500", rec.Code)
	}
}

// ── Poll ──────────────────────────────────────────────────────────────────────

func TestPair_Poll_Pending(t *testing.T) {
	store := newMemPairStore()
	h := newPairHandler(store, nil)

	// Seed a pending record.
	rec := httptest.NewRecorder()
	h.CreateCode(rec, httptest.NewRequest("POST", "/api/v1/auth/pair/code", nil))
	dev, _ := decodePairData(t, rec.Body.Bytes())["device_token"].(string)

	rec = httptest.NewRecorder()
	h.Poll(rec, pollRequest(dev))
	if rec.Code != http.StatusAccepted {
		t.Errorf("status: got %d, want 202; body=%s", rec.Code, rec.Body.String())
	}
}

func TestPair_Poll_MissingToken(t *testing.T) {
	h := newPairHandler(newMemPairStore(), nil)
	rec := httptest.NewRecorder()
	h.Poll(rec, httptest.NewRequest("GET", "/api/v1/auth/pair/poll", nil))
	if rec.Code != http.StatusBadRequest {
		t.Errorf("status: got %d, want 400", rec.Code)
	}
}

func TestPair_Poll_UnknownToken(t *testing.T) {
	h := newPairHandler(newMemPairStore(), nil)
	rec := httptest.NewRecorder()
	h.Poll(rec, pollRequest("nope"))
	if rec.Code != http.StatusGone {
		t.Errorf("status: got %d, want 410", rec.Code)
	}
}

// Chromium keeps a 410 with no freshness information as fresh for good, and
// the poll URL is the same for every device: a cached "expired" answered
// every later poll from disk, and the TV app looped on new codes. No answer
// may be stored, the 200's token pair included.
func TestPair_Poll_NeverCached(t *testing.T) {
	userID := uuid.New()
	issuer := func(_ context.Context, uid, _ uuid.UUID) (*TokenPair, error) {
		return &TokenPair{AccessToken: "at", RefreshToken: "rt", UserID: uid}, nil
	}
	h := newPairHandler(newMemPairStore(), issuer)
	check := func(name string, rec *httptest.ResponseRecorder, want int) {
		t.Helper()
		if rec.Code != want {
			t.Fatalf("%s: status %d, want %d; body=%s", name, rec.Code, want, rec.Body.String())
		}
		if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
			t.Errorf("%s: Cache-Control %q, want no-store", name, cc)
		}
	}

	rec := httptest.NewRecorder()
	h.Poll(rec, pollRequest(""))
	check("no token", rec, http.StatusBadRequest)

	rec = httptest.NewRecorder()
	h.Poll(rec, pollRequest("nope"))
	check("unknown token", rec, http.StatusGone)

	rec = httptest.NewRecorder()
	h.CreateCode(rec, httptest.NewRequest("POST", "/api/v1/auth/pair/code", nil))
	data := decodePairData(t, rec.Body.Bytes())
	pin, _ := data["pin"].(string)
	dev, _ := data["device_token"].(string)

	rec = httptest.NewRecorder()
	h.Poll(rec, pollRequest(dev))
	check("pending", rec, http.StatusAccepted)

	req := httptest.NewRequest("POST", "/api/v1/auth/pair/claim",
		strings.NewReader(`{"pin":"`+pin+`","device_name":"TV"}`))
	req = req.WithContext(middleware.WithClaims(req.Context(), &auth.Claims{UserID: userID, Username: "alice"}))
	rec = httptest.NewRecorder()
	h.Claim(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("claim: status %d; body=%s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	h.Poll(rec, pollRequest(dev))
	check("claimed", rec, http.StatusOK)

	rec = httptest.NewRecorder()
	h.Poll(rec, pollRequest(dev))
	check("collected", rec, http.StatusGone)
}

// pollRequest builds a poll request that carries the device token via
// the Authorization header — the only accepted carrier after the
// `?device_token=` query fallback was removed for log-leak hygiene.
func pollRequest(dev string) *http.Request {
	req := httptest.NewRequest("GET", "/api/v1/auth/pair/poll", nil)
	if dev != "" {
		req.Header.Set("Authorization", "Bearer "+dev)
	}
	return req
}

// ── Claim → Poll happy path ───────────────────────────────────────────────────

func TestPair_ClaimThenPoll_IssuesTokens(t *testing.T) {
	store := newMemPairStore()
	userID := uuid.New()
	issued := false
	issuer := func(_ context.Context, uid, _ uuid.UUID) (*TokenPair, error) {
		if uid != userID {
			t.Errorf("issuer got uid %s, want %s", uid, userID)
		}
		issued = true
		return &TokenPair{AccessToken: "at", RefreshToken: "rt", UserID: uid, Username: "alice"}, nil
	}
	h := newPairHandler(store, issuer)

	// Step 1: device requests a code.
	rec := httptest.NewRecorder()
	h.CreateCode(rec, httptest.NewRequest("POST", "/api/v1/auth/pair/code", nil))
	data := decodePairData(t, rec.Body.Bytes())
	pin, _ := data["pin"].(string)
	dev, _ := data["device_token"].(string)

	// Step 2: browser-authenticated user claims the PIN.
	claims := &auth.Claims{UserID: userID, Username: "alice"}
	body := strings.NewReader(`{"pin":"` + pin + `","device_name":"Living Room TV"}`)
	req := httptest.NewRequest("POST", "/api/v1/auth/pair/claim", body)
	req = req.WithContext(middleware.WithClaims(req.Context(), claims))
	rec = httptest.NewRecorder()
	h.Claim(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("claim status: got %d, want 200; body=%s", rec.Code, rec.Body.String())
	}

	// Step 3: device polls and receives tokens.
	rec = httptest.NewRecorder()
	h.Poll(rec, pollRequest(dev))
	if rec.Code != http.StatusOK {
		t.Fatalf("poll status: got %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	if !issued {
		t.Error("token issuer was not invoked")
	}
	got := decodePairData(t, rec.Body.Bytes())
	if got["access_token"] != "at" {
		t.Errorf("access_token: got %v, want \"at\"", got["access_token"])
	}

	// Step 4: second poll should be Gone — record is one-shot.
	rec = httptest.NewRecorder()
	h.Poll(rec, pollRequest(dev))
	if rec.Code != http.StatusGone {
		t.Errorf("repeat poll status: got %d, want 410", rec.Code)
	}
}

// ── Claim error paths ─────────────────────────────────────────────────────────

func TestPair_Claim_RequiresAuth(t *testing.T) {
	h := newPairHandler(newMemPairStore(), nil)
	rec := httptest.NewRecorder()
	h.Claim(rec, httptest.NewRequest("POST", "/api/v1/auth/pair/claim",
		strings.NewReader(`{"pin":"123456"}`)))
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("status: got %d, want 401", rec.Code)
	}
}

func TestPair_Claim_RejectsBadPIN(t *testing.T) {
	h := newPairHandler(newMemPairStore(), nil)
	claims := &auth.Claims{UserID: uuid.New(), Username: "alice"}
	cases := []string{"abcdef", "12345", "1234567", ""}
	for _, p := range cases {
		req := httptest.NewRequest("POST", "/api/v1/auth/pair/claim",
			strings.NewReader(`{"pin":"`+p+`"}`))
		req = req.WithContext(middleware.WithClaims(req.Context(), claims))
		rec := httptest.NewRecorder()
		h.Claim(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("pin %q: status %d, want 400", p, rec.Code)
		}
	}
}

func TestPair_Claim_UnknownPIN(t *testing.T) {
	h := newPairHandler(newMemPairStore(), nil)
	claims := &auth.Claims{UserID: uuid.New(), Username: "alice"}
	req := httptest.NewRequest("POST", "/api/v1/auth/pair/claim",
		strings.NewReader(`{"pin":"999999"}`))
	req = req.WithContext(middleware.WithClaims(req.Context(), claims))
	rec := httptest.NewRecorder()
	h.Claim(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Errorf("status: got %d, want 404", rec.Code)
	}
}

// ── Helpers ──────────────────────────────────────────────────────────────────

// TestRandomPIN_FormatAndDistribution spot-checks the rejection-sampled
// PIN generator: every output is exactly six ASCII digits and over many
// iterations we actually see values across the full 0..999_999 range.
func TestRandomPIN_FormatAndDistribution(t *testing.T) {
	seen := make(map[string]struct{}, 10000)
	const iterations = 10000
	minVal, maxVal := 999999, 0
	for i := 0; i < iterations; i++ {
		p, err := randomPIN()
		if err != nil {
			t.Fatalf("randomPIN: %v", err)
		}
		if !validPIN(p) {
			t.Fatalf("randomPIN returned %q, not 6 digits", p)
		}
		seen[p] = struct{}{}
		n := 0
		for _, c := range p {
			n = n*10 + int(c-'0')
		}
		if n < minVal {
			minVal = n
		}
		if n > maxVal {
			maxVal = n
		}
	}
	// With 10k samples across a 1M space, collision rate is ~5%, so we
	// expect ≥9000 uniques. A broken generator that returns the same
	// value or a tiny sub-range would miss this floor by a mile.
	if len(seen) < 9000 {
		t.Errorf("randomPIN produced only %d uniques in %d draws", len(seen), iterations)
	}
	// Uniform-ish distribution: max should be well above 900000 and min
	// well below 100000 after 10k samples. This catches modulo-bias
	// regressions that shift the distribution.
	if maxVal < 900000 {
		t.Errorf("randomPIN max=%d, expected ≥900000 after %d draws", maxVal, iterations)
	}
	if minVal > 100000 {
		t.Errorf("randomPIN min=%d, expected ≤100000 after %d draws", minVal, iterations)
	}
}

func TestExtractDeviceToken_ReadsBearerHeader(t *testing.T) {
	req := httptest.NewRequest("GET", "/poll", nil)
	req.Header.Set("Authorization", "Bearer from-header")
	if got := extractDeviceToken(req); got != "from-header" {
		t.Errorf("expected from-header, got %q", got)
	}
}

func TestExtractDeviceToken_IgnoresQueryParam(t *testing.T) {
	// Query-string carry was removed for log-leak hygiene. Tokens passed
	// in the URL must NOT authenticate.
	req := httptest.NewRequest("GET", "/poll?device_token=from-query", nil)
	if got := extractDeviceToken(req); got != "" {
		t.Errorf("query param must not authenticate, got %q", got)
	}
}

func TestExtractDeviceToken_EmptyWhenNeitherPresent(t *testing.T) {
	req := httptest.NewRequest("GET", "/poll", nil)
	if got := extractDeviceToken(req); got != "" {
		t.Errorf("expected empty string, got %q", got)
	}
}

func TestExtractDeviceToken_IgnoresNonBearerAuthorization(t *testing.T) {
	req := httptest.NewRequest("GET", "/poll", nil)
	req.Header.Set("Authorization", "Basic user:pass")
	if got := extractDeviceToken(req); got != "" {
		t.Errorf("non-Bearer auth must not authenticate, got %q", got)
	}
}

func TestPair_Poll_AcceptsBearerHeader(t *testing.T) {
	store := newMemPairStore()
	h := newPairHandler(store, nil)

	// Seed a pending record and grab its device token.
	rec := httptest.NewRecorder()
	h.CreateCode(rec, httptest.NewRequest("POST", "/api/v1/auth/pair/code", nil))
	dev, _ := decodePairData(t, rec.Body.Bytes())["device_token"].(string)

	// Poll using the header form (no ?device_token in the URL).
	rec = httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/api/v1/auth/pair/poll", nil)
	req.Header.Set("Authorization", "Bearer "+dev)
	h.Poll(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Errorf("bearer-header poll: got %d, want 202; body=%s", rec.Code, rec.Body.String())
	}
}

// ── Already-claimed edge case ────────────────────────────────────────────────

func TestPair_Claim_AlreadyClaimedReturns409(t *testing.T) {
	store := newMemPairStore()
	issuer := func(_ context.Context, uid, _ uuid.UUID) (*TokenPair, error) {
		return &TokenPair{AccessToken: "at", UserID: uid}, nil
	}
	h := newPairHandler(store, issuer)
	claims := &auth.Claims{UserID: uuid.New(), Username: "alice"}

	// Create + claim once.
	rec := httptest.NewRecorder()
	h.CreateCode(rec, httptest.NewRequest("POST", "/api/v1/auth/pair/code", nil))
	pin, _ := decodePairData(t, rec.Body.Bytes())["pin"].(string)
	req := httptest.NewRequest("POST", "/api/v1/auth/pair/claim",
		strings.NewReader(`{"pin":"`+pin+`"}`))
	req = req.WithContext(middleware.WithClaims(req.Context(), claims))
	rec = httptest.NewRecorder()
	h.Claim(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("first claim: %d", rec.Code)
	}

	// PIN reverse-index is gone after first claim, so second claim with same
	// PIN gets 404 (the cleaner failure mode); to provoke the "already
	// claimed" path we need to look up the device token directly. Easiest
	// path: re-add the PIN reverse-index pointing at the same device.
	// (Real-world this can't happen — the first claim removed the index.)
	for k, v := range store.data {
		if strings.HasPrefix(k, pairKeyDev+"") {
			// derive devToken from key
			devToken := strings.TrimPrefix(k, pairKeyDev)
			_ = v
			_ = store.Set(context.Background(), pairKeyPIN+pin, devToken, time.Minute)
			break
		}
	}
	rec = httptest.NewRecorder()
	req = httptest.NewRequest("POST", "/api/v1/auth/pair/claim",
		strings.NewReader(`{"pin":"`+pin+`"}`))
	req = req.WithContext(middleware.WithClaims(req.Context(), claims))
	h.Claim(rec, req)
	if rec.Code != http.StatusConflict {
		t.Errorf("repeat claim: got %d, want 409; body=%s", rec.Code, rec.Body.String())
	}
}

// A stolen session could claim a PIN from the thief's own device, whose poll
// minted an independent session: its API keys named that session, so the
// refresh-reuse burn of the stolen one never reached them. The claim now
// records the claiming session and Poll hands it to the issuer, which ties
// the device's session to it (and refuses once it is gone).
func TestPair_ClaimRecordsTheClaimingSession(t *testing.T) {
	store := newMemPairStore()
	userID, claimingSession := uuid.New(), uuid.New()
	var gotClaimedBy uuid.UUID
	revoked := false
	issuer := func(_ context.Context, uid, claimedBy uuid.UUID) (*TokenPair, error) {
		gotClaimedBy = claimedBy
		if revoked {
			return nil, ErrPairClaimRevoked
		}
		return &TokenPair{AccessToken: "at", UserID: uid}, nil
	}
	h := newPairHandler(store, issuer)
	claimAndPoll := func() *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h.CreateCode(rec, httptest.NewRequest("POST", "/api/v1/auth/pair/code", nil))
		data := decodePairData(t, rec.Body.Bytes())
		pin, _ := data["pin"].(string)
		dev, _ := data["device_token"].(string)
		req := httptest.NewRequest("POST", "/api/v1/auth/pair/claim", strings.NewReader(`{"pin":"`+pin+`"}`))
		req = req.WithContext(middleware.WithClaims(req.Context(),
			&auth.Claims{UserID: userID, Username: "alice", SessionID: claimingSession}))
		rec = httptest.NewRecorder()
		h.Claim(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("claim: %d %s", rec.Code, rec.Body.String())
		}
		rec = httptest.NewRecorder()
		h.Poll(rec, pollRequest(dev))
		return rec
	}

	if rec := claimAndPoll(); rec.Code != http.StatusOK {
		t.Fatalf("poll: %d %s", rec.Code, rec.Body.String())
	}
	if gotClaimedBy != claimingSession {
		t.Errorf("issuer got claimedBy %v, want the claiming session %v", gotClaimedBy, claimingSession)
	}

	// The claiming session was burned between claim and poll: no tokens, and
	// the device is told to start over the way an expired code is.
	revoked = true
	rec := claimAndPoll()
	if rec.Code != http.StatusGone || !strings.Contains(rec.Body.String(), "PAIR_EXPIRED") {
		t.Fatalf("poll after the claiming session was burned: %d %s, want 410 PAIR_EXPIRED", rec.Code, rec.Body.String())
	}
	for k := range store.data {
		if strings.HasPrefix(k, pairKeyDev) {
			t.Errorf("refused record %s left behind", k)
		}
	}
}
