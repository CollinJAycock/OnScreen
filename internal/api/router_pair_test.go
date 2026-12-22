package api

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/onscreen/onscreen/internal/api/middleware"
	v1 "github.com/onscreen/onscreen/internal/api/v1"
)

// routerPairStore is an empty in-memory pair store: every PIN is unknown.
type routerPairStore struct {
	mu   sync.Mutex
	data map[string]string
}

func (s *routerPairStore) Set(_ context.Context, k, v string, _ time.Duration) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.data[k] = v
	return nil
}

func (s *routerPairStore) SetNX(_ context.Context, k, v string, _ time.Duration) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.data[k]; ok {
		return false, nil
	}
	s.data[k] = v
	return true, nil
}

func (s *routerPairStore) Get(_ context.Context, k string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.data[k]
	if !ok {
		return "", v1.ErrPairNotFound
	}
	return v, nil
}

func (s *routerPairStore) Del(_ context.Context, keys ...string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, k := range keys {
		delete(s.data, k)
	}
	return nil
}

// The pair page looks a code up (/auth/pair/pending) before every Authorise,
// and the lookup shared the claim's 10/min bucket: a user who mistyped a few
// codes had spent the claim's budget on lookups and was refused the claim
// itself. The lookup has its own bucket now.
func TestRouter_PairPendingHasItsOwnBucket(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	router, _, tok := newTestRouterWith(t, t.TempDir(), func(h *Handlers) {
		h.Pair = v1.NewPairHandler(&routerPairStore{data: map[string]string{}}, nil, logger)
	})
	do := func(method, path, body string) int {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec.Code
	}
	for i := 0; i < middleware.AuthLimit.Limit; i++ {
		if code := do(http.MethodGet, "/api/v1/auth/pair/pending?pin=123456", ""); code != http.StatusNotFound {
			t.Fatalf("lookup %d = %d, want 404", i, code)
		}
	}
	if code := do(http.MethodGet, "/api/v1/auth/pair/pending?pin=123456", ""); code != http.StatusTooManyRequests {
		t.Fatalf("lookup past the limit = %d, want 429", code)
	}
	// The claim's own bucket is untouched: an unknown PIN, not a 429.
	if code := do(http.MethodPost, "/api/v1/auth/pair/claim", `{"pin":"123456"}`); code != http.StatusNotFound {
		t.Fatalf("claim after the lookups = %d, want 404 (its own bucket)", code)
	}
}
