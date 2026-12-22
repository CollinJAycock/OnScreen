package middleware

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"
)

// One IPv6 subscriber owns a whole /64 (often a /56 or /48), so a per-address
// bucket let a single client rotate addresses and make every anonymous limit
// per-request. Every address in a /64 must share one bucket.
func TestIPKey_GroupsIPv6By64(t *testing.T) {
	rl := newTestRateLimiter(t)
	mw := RateLimit(rl, RateLimitConfig{Limit: 1, Window: time.Minute}, IPKey("ip"))
	handler := mw(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))

	if rec := sendRequest(handler, "[2001:db8:1:2::1]:1111"); rec.Code != http.StatusOK {
		t.Fatalf("first: %d", rec.Code)
	}
	if rec := sendRequest(handler, "[2001:db8:1:2:ffff:abcd:1:2]:2222"); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("another address in the same /64: got %d, want 429", rec.Code)
	}
	if rec := sendRequest(handler, "[2001:db8:1:3::1]:3333"); rec.Code != http.StatusOK {
		t.Errorf("a different /64 must have its own bucket; got %d", rec.Code)
	}
}

func TestRateLimitBucket(t *testing.T) {
	cases := map[string]string{
		"192.0.2.7":                 "192.0.2.7",
		"::ffff:192.0.2.7":          "192.0.2.7", // IPv4-mapped is the IPv4 client
		"2001:db8:1:2:3:4:5:6":      "2001:db8:1:2::/64",
		"2001:db8:1:2::9":           "2001:db8:1:2::/64",
		"fe80::1%eth0":              "fe80::/64",
		"not-an-ip":                 "not-an-ip",
		"2001:db8:abcd:12:1:2:3:44": "2001:db8:abcd:12::/64",
	}
	for in, want := range cases {
		if got := RateLimitBucket(in); got != want {
			t.Errorf("RateLimitBucket(%q) = %q, want %q", in, got, want)
		}
	}
	if got := RateLimitSite("2001:db8:abcd:12:1:2:3:44"); got != "2001:db8:abcd::/48" {
		t.Errorf("RateLimitSite IPv6 = %q, want the /48", got)
	}
	if got := RateLimitSite("192.0.2.7"); got != "" {
		t.Errorf("RateLimitSite IPv4 = %q, want empty (no site tier for IPv4)", got)
	}
}

// The /48 tier catches a client that rotates across the /64s of its site.
func TestIPSiteKey_SecondTierAcrossSubnets(t *testing.T) {
	rl := newTestRateLimiter(t)
	site := RateLimit(rl, RateLimitConfig{Limit: 2, Window: time.Minute}, IPSiteKey("site"))
	handler := site(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))

	for _, addr := range []string{"[2001:db8:7:1::1]:1", "[2001:db8:7:2::1]:1"} {
		if rec := sendRequest(handler, addr); rec.Code != http.StatusOK {
			t.Fatalf("%s: %d", addr, rec.Code)
		}
	}
	if rec := sendRequest(handler, "[2001:db8:7:3::1]:1"); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("third /64 in the same /48: got %d, want 429", rec.Code)
	}
	// IPv4 has no site tier: the key is empty and the limit is skipped.
	for i := 0; i < 5; i++ {
		if rec := sendRequest(handler, "192.0.2.1:1"); rec.Code != http.StatusOK {
			t.Fatalf("IPv4 request %d: got %d, want 200 (no site tier)", i, rec.Code)
		}
	}
}

func pairCodeGuardForTest(t *testing.T, cfg PairCodeLimits) http.Handler {
	t.Helper()
	rl := newTestRateLimiter(t)
	return PairCodeGuard(rl, cfg)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusCreated)
	}))
}

// Outstanding codes are capped per /64 (or IPv4 address) and per /48, so one
// prefix can't hold the PIN space.
func TestPairCodeGuard_CapsOutstandingCodesPerPrefix(t *testing.T) {
	h := pairCodeGuardForTest(t, PairCodeLimits{PerPrefix: 2, PerSite: 3, Global: 1000, PressureHeavy: 1, Window: 10 * time.Minute})

	for i := 0; i < 2; i++ {
		if rec := sendRequest(h, "[2001:db8:9:1::1]:1"); rec.Code != http.StatusCreated {
			t.Fatalf("code %d: %d", i, rec.Code)
		}
	}
	if rec := sendRequest(h, "[2001:db8:9:1::abcd]:1"); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("third code from the same /64: got %d, want 429", rec.Code)
	}
	if rec := sendRequest(h, "[2001:db8:9:2::1]:1"); rec.Code != http.StatusCreated {
		t.Fatalf("another /64 in the site: %d", rec.Code)
	}
	if rec := sendRequest(h, "[2001:db8:9:3::1]:1"); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("fourth code from the same /48: got %d, want 429", rec.Code)
	}
	if rec := sendRequest(h, "192.0.2.10:1"); rec.Code != http.StatusCreated {
		t.Fatalf("unrelated IPv4 client: %d", rec.Code)
	}
}

// When the server as a whole holds many codes, prefixes that already hold
// several are refused but a household asking for its first code still gets
// one: a global cap that refused everyone would itself be the DoS lever.
func TestPairCodeGuard_GlobalPressureRefusesOnlyHeavyPrefixes(t *testing.T) {
	h := pairCodeGuardForTest(t, PairCodeLimits{PerPrefix: 10, PerSite: 100, Global: 3, PressureHeavy: 1, Window: 10 * time.Minute})

	// The attacker fills the global budget from one prefix.
	for i := 0; i < 3; i++ {
		if rec := sendRequest(h, "198.51.100.1:1"); rec.Code != http.StatusCreated {
			t.Fatalf("attacker code %d: %d", i, rec.Code)
		}
	}
	rec := sendRequest(h, "198.51.100.1:1")
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("heavy prefix under pressure: got %d, want 503", rec.Code)
	}
	var env struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &env)
	if env.Error.Code != "PAIR_BUSY" {
		t.Errorf("error code = %q, want PAIR_BUSY; body=%s", env.Error.Code, rec.Body.String())
	}
	// A light prefix still gets its code.
	if rec := sendRequest(h, "203.0.113.50:1"); rec.Code != http.StatusCreated {
		t.Fatalf("light prefix under pressure: got %d, want 201", rec.Code)
	}
	// ...but only up to the pressure allowance.
	if rec := sendRequest(h, "203.0.113.50:1"); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("second code for the light prefix under pressure: got %d, want 503", rec.Code)
	}
}

func TestRateLimit_EmptyKeySkipsTheLimit(t *testing.T) {
	rl := newTestRateLimiter(t)
	mw := RateLimit(rl, RateLimitConfig{Limit: 1, Window: time.Minute}, func(*http.Request) string { return "" })
	handler := mw(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	for i := 0; i < 3; i++ {
		if rec := sendRequest(handler, "192.0.2.1:1"); rec.Code != http.StatusOK {
			t.Fatalf("request %d: %d", i, rec.Code)
		}
	}
}
