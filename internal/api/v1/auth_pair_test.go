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
	"github.com/onscreen/onscreen/internal/linkshare"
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

// ── Outposts ──────────────────────────────────────────────────────────────────

// throughLink is an outpost's way to its main server.
type throughLink struct {
	main    *PairHandler
	outpost uuid.UUID
	cut     bool
}

func (l *throughLink) StartPairing(ctx context.Context, device, ip string) (string, string, error) {
	if l.cut {
		return "", "", linkshare.ErrOffline
	}
	return l.main.StartOutpostPairing(ctx, l.outpost, "Cabin", device, ip)
}

func (l *throughLink) PollPairing(ctx context.Context, token string) (uuid.UUID, error) {
	if l.cut {
		return uuid.Nil, linkshare.ErrOffline
	}
	return l.main.PollOutpostPairing(ctx, l.outpost, token)
}

// An app that found the outpost at home approves its code by itself, and nobody looks at it.
// Somebody who poses as the outpost passes on a code of the main server: that one isn't approved.
func TestPair_AnAppApproves(t *testing.T) {
	anna, cabin := uuid.New(), uuid.New()
	main := newPairHandler(newMemPairStore(), func(context.Context, uuid.UUID, uuid.UUID) (*TokenPair, error) {
		t.Error("the main server signs somebody in")
		return nil, errors.New("no")
	}).WithHousehold(func(context.Context, uuid.UUID, uuid.UUID) (bool, error) { return true, nil }, func(context.Context, uuid.UUID, uuid.UUID) (bool, error) { return true, nil })
	claim := func(pin, outpost string) int {
		req := httptest.NewRequest("POST", "/api/v1/auth/pair/claim", strings.NewReader(`{"pin":"`+pin+`","outpost":"`+outpost+`"}`))
		rec := httptest.NewRecorder()
		main.Claim(rec, req.WithContext(middleware.WithClaims(req.Context(), &auth.Claims{UserID: anna, SessionID: uuid.New()})))
		return rec.Code
	}
	rec := httptest.NewRecorder()
	main.CreateCode(rec, httptest.NewRequest("POST", "/api/v1/auth/pair/code", nil))
	own := decodePairData(t, rec.Body.Bytes())
	for _, outpost := range []string{cabin.String(), uuid.Nil.String()} {
		if code := claim(own["pin"].(string), outpost); code != http.StatusNotFound {
			t.Errorf("a code of the main server itself, for %s: %d", outpost, code)
		}
	}
	rec = httptest.NewRecorder()
	if main.Poll(rec, pollRequest(own["device_token"].(string))); rec.Code != http.StatusAccepted {
		t.Errorf("whoever made it hears %d %s", rec.Code, rec.Body.String())
	}
	pin, token, err := main.StartOutpostPairing(t.Context(), cabin, "Cabin", "TV", "192.168.1.5")
	if err != nil {
		t.Fatal(err)
	}
	if code := claim(pin, uuid.NewString()); code != http.StatusNotFound {
		t.Errorf("a code of another outpost: %d", code)
	}
	if code := claim(pin, cabin.String()); code != http.StatusOK {
		t.Errorf("the right one: %d", code)
	}
	if who, err := main.PollOutpostPairing(t.Context(), cabin, token); err != nil || who != anna {
		t.Errorf("the outpost hears %v, %v", who, err)
	}
}

func TestPair_OnOutpost(t *testing.T) {
	anna, cleo := uuid.New(), uuid.New()
	cabin, other := uuid.New(), uuid.New()
	issue := func(_ context.Context, uid, by uuid.UUID) (*TokenPair, error) {
		if by != uuid.Nil {
			t.Errorf("signed in by session %v, which is one of the main server's", by)
		}
		return &TokenPair{AccessToken: "at", RefreshToken: "rt", UserID: uid, ExpiresAt: time.Now().Add(time.Hour)}, nil
	}
	burned := false
	setup := func() (box, main *PairHandler, line *throughLink) {
		main = newPairHandler(newMemPairStore(), func(context.Context, uuid.UUID, uuid.UUID) (*TokenPair, error) {
			t.Error("the main server signs somebody in")
			return nil, errors.New("no")
		}).WithHousehold(func(_ context.Context, o, u uuid.UUID) (bool, error) { return o == cabin && u == anna, nil },
			func(_ context.Context, u, by uuid.UUID) (bool, error) {
				return u == anna && by != uuid.Nil && !burned, nil
			})
		line = &throughLink{main: main, outpost: cabin}
		return newPairHandler(newMemPairStore(), issue).OnOutpost(line), main, line
	}
	create := func(h *PairHandler, body string) (pin, dev string, onMain bool) {
		rec := httptest.NewRecorder()
		h.CreateCode(rec, httptest.NewRequest("POST", "/api/v1/auth/pair/code", strings.NewReader(body)))
		d := decodePairData(t, rec.Body.Bytes())
		return d["pin"].(string), d["device_token"].(string), d["on_main"].(bool)
	}
	claim := func(h *PairHandler, who uuid.UUID, pin string) int {
		req := httptest.NewRequest("POST", "/api/v1/auth/pair/claim", strings.NewReader(`{"pin":"`+pin+`"}`))
		rec := httptest.NewRecorder()
		h.Claim(rec, req.WithContext(middleware.WithClaims(req.Context(), &auth.Claims{UserID: who, SessionID: uuid.New()})))
		return rec.Code
	}
	poll := func(h *PairHandler, dev string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h.Poll(rec, pollRequest(dev))
		return rec
	}

	t.Run("approved on the main server", func(t *testing.T) {
		box, main, _ := setup()
		pin, dev, onMain := create(box, `{"web":true}`)
		if !onMain {
			t.Fatal("the main server doesn't know the code")
		}
		if c := poll(box, dev).Code; c != http.StatusAccepted {
			t.Fatalf("before anybody approved it: %d", c)
		}
		if c := claim(main, cleo, pin); c != http.StatusForbidden {
			t.Errorf("somebody who isn't of the household: %d, want 403", c)
		}
		if c := claim(main, anna, pin); c != http.StatusOK {
			t.Fatalf("anna approves it: %d", c)
		}
		rec := poll(box, dev)
		if rec.Code != http.StatusOK || decodePairData(t, rec.Body.Bytes())["user_id"] != anna.String() {
			t.Fatalf("poll: %d %s", rec.Code, rec.Body)
		}
		if len(rec.Result().Cookies()) == 0 {
			t.Error("the browser got no cookies")
		}
		if c := poll(box, dev).Code; c != http.StatusGone {
			t.Errorf("a second time: %d, want 410", c)
		}
	})
	t.Run("the sign-in that approved it was ended", func(t *testing.T) {
		box, main, _ := setup()
		pin, dev, _ := create(box, "")
		claim(main, anna, pin)
		burned = true
		defer func() { burned = false }()
		if c := poll(box, dev).Code; c != http.StatusAccepted {
			t.Errorf("poll: %d; want nobody signed in", c)
		}
	})
	t.Run("the account is still on its way", func(t *testing.T) {
		box, main, line := setup()
		there := false
		box.issuer = func(_ context.Context, uid, _ uuid.UUID) (*TokenPair, error) {
			if !there {
				return nil, errors.New("no such account")
			}
			return &TokenPair{UserID: uid}, nil
		}
		pin, dev, _ := create(box, "")
		claim(main, anna, pin)
		for range 2 {
			if c := poll(box, dev).Code; c != http.StatusAccepted {
				t.Fatalf("not here yet: %d, want to go on waiting", c)
			}
		}
		there, line.cut = true, true
		if c := poll(box, dev).Code; c != http.StatusOK {
			t.Errorf("here now: %d", c)
		}
	})
	t.Run("approved here", func(t *testing.T) {
		box, _, _ := setup()
		box.issuer = func(_ context.Context, uid, _ uuid.UUID) (*TokenPair, error) { return &TokenPair{UserID: uid}, nil }
		pin, dev, _ := create(box, "")
		if c := claim(box, anna, pin); c != http.StatusOK {
			t.Fatalf("claim: %d", c)
		}
		if rec := poll(box, dev); rec.Code != http.StatusOK || len(rec.Result().Cookies()) != 0 {
			t.Errorf("poll: %d, cookies %v; a TV gets none", rec.Code, rec.Result().Cookies())
		}
	})
	t.Run("offline", func(t *testing.T) {
		box, _, line := setup()
		line.cut = true
		pin, dev, onMain := create(box, "")
		if onMain || !validPIN(pin) || poll(box, dev).Code != http.StatusAccepted {
			t.Errorf("offline: %q, on the main server %v", pin, onMain)
		}
		// It drops while the code is on the screen.
		line.cut = false
		pin, dev, _ = create(box, "")
		line.cut = true
		if c := poll(box, dev).Code; c != http.StatusAccepted {
			t.Errorf("dropped meanwhile: %d, want to go on waiting", c)
		}
		_ = pin
	})
	t.Run("the outpost's token is worth nothing on the main server", func(t *testing.T) {
		_, main, _ := setup()
		pin, token, err := main.StartOutpostPairing(t.Context(), cabin, "Cabin", "TV", "192.168.1.5")
		if err != nil || claim(main, anna, pin) != http.StatusOK {
			t.Fatal(err)
		}
		if c := poll(main, token).Code; c != http.StatusGone {
			t.Errorf("polled there: %d, want 410", c)
		}
		if _, err := main.PollOutpostPairing(t.Context(), other, token); !errors.Is(err, linkshare.ErrPairingOver) {
			t.Errorf("another outpost asks: %v", err)
		}
		// And the other way round: a TV's own code can't be picked up by an outpost.
		pin, dev, _ := create(main, "")
		claim(main, anna, pin)
		if _, err := main.PollOutpostPairing(t.Context(), cabin, dev); !errors.Is(err, linkshare.ErrPairingOver) {
			t.Errorf("an outpost asks for a TV's code: %v", err)
		}
		if _, err := main.PollOutpostPairing(t.Context(), uuid.Nil, dev); err == nil {
			t.Error("nobody asks for a TV's code, and gets it")
		}
	})
	t.Run("too many", func(t *testing.T) {
		_, main, _ := setup()
		n := 0
		for range 100 {
			if _, _, err := main.StartOutpostPairing(t.Context(), cabin, "Cabin", "", ""); err == nil {
				n++
			}
		}
		if n < 10 || n > outpostCodes+1 {
			t.Errorf("one outpost got %d codes", n)
		}
		if _, _, err := main.StartOutpostPairing(t.Context(), other, "Other", "", ""); err != nil {
			t.Errorf("and another one none: %v", err)
		}
	})
	t.Run("the code is taken here", func(t *testing.T) {
		box, main, _ := setup()
		defer func(f func() (string, error)) { pinSource = f }(pinSource)
		pins := []string{"111111", "222222"} // the main server's, and the next try
		pinSource = func() (string, error) { p := pins[0]; pins = pins[1:]; return p, nil }
		_ = box.store.Set(t.Context(), pairKeyPIN+"111111", "another TV", time.Minute)
		pin, _, onMain := create(box, "")
		if pin != "222222" || onMain {
			t.Errorf("code %s, on the main server %v; it doesn't know that one", pin, onMain)
		}
		if v, _ := box.store.Get(t.Context(), pairKeyPIN+"111111"); v != "another TV" {
			t.Error("the other TV's code was taken over")
		}
		_ = main
	})
}
