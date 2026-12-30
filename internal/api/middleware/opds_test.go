package middleware

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/onscreen/onscreen/internal/auth"
)

// countingFailures is a FailureCounter that only counts.
type countingFailures struct{ n int }

func (c *countingFailures) Failures(context.Context, string) (int, error)      { return c.n, nil }
func (c *countingFailures) IncrFailure(context.Context, string, time.Duration) { c.n++ }

// Only a key that doesn't exist counts toward the lockout. An e-reader drops
// cover requests while its owner scrolls, and those must not lock a good key
// out; nor must a database that was down for a moment.
func TestOPDSRequired_CountsOnlyUnknownKeys(t *testing.T) {
	store := &fakeKeyStore{}
	good, _ := store.add(auth.APIKeyScopeReadOnly)
	unknown, _, _, _ := auth.GenerateAPIKey()
	counted := &countingFailures{}
	h := (&Authenticator{keys: store}).OPDSRequired(counted, false)(
		http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	get := func(key string) int {
		req := httptest.NewRequest(http.MethodGet, "/opds", nil)
		req.SetBasicAuth("reader", key)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}

	for _, err := range []error{context.Canceled, errors.New("connection refused")} {
		store.err = err
		for range opdsMaxFailures + 2 {
			if got := get(good); got != http.StatusUnauthorized {
				t.Fatalf("%v: %d, want 401", err, got)
			}
		}
	}
	store.err = nil
	if counted.n != 0 {
		t.Errorf("counted %d lookups that got no answer", counted.n)
	}
	if got := get(good); got != http.StatusOK {
		t.Fatalf("good key afterwards: %d, want 200", got)
	}

	for i, key := range []string{unknown, "no key at all"} {
		if got := get(key); got != http.StatusUnauthorized || counted.n != i+1 {
			t.Errorf("wrong key %d: %d, %d counted, want 401 and %d", i, got, counted.n, i+1)
		}
	}
	counted.n = opdsMaxFailures
	if got := get(good); got != http.StatusTooManyRequests {
		t.Errorf("past the cap: %d, want 429", got)
	}
}
