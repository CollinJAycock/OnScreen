package main

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	v1 "github.com/onscreen/onscreen/internal/api/v1"
	"github.com/onscreen/onscreen/internal/db/gen"
)

func (f *stepUpFakeDB) GetUserByUsername(_ context.Context, name string) (gen.User, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, u := range f.users {
		if u.Username == name {
			return u, nil
		}
	}
	return gen.User{}, pgx.ErrNoRows
}

func fromIP(t *testing.T, ip string) context.Context {
	t.Helper()
	a := netip.MustParseAddr(ip)
	return v1.WithSessionClient(context.Background(), v1.SessionClient{IP: &a})
}

// recordingSleep stands in for the per-account delay so the tests don't wait.
type recordingSleep struct {
	mu    sync.Mutex
	waits []time.Duration
}

func (r *recordingSleep) sleep(_ context.Context, d time.Duration) {
	r.mu.Lock()
	r.waits = append(r.waits, d)
	r.mu.Unlock()
}

// An anonymous client that knows a username used to lock its owner out
// indefinitely: ten wrong passwords every 15 minutes, and the owner's CORRECT
// password was refused. The hard cap is now per (username, source network).
func TestLoginLocal_StrangerCannotLockOwnerOut(t *testing.T) {
	f := newStepUpFixture(t)
	rs := &recordingSleep{}
	f.svc.loginSleep = rs.sleep
	attacker := fromIP(t, "198.51.100.23")
	for i := 0; i < v1.MaxLoginFailuresPerSource; i++ {
		if _, err := f.svc.LoginLocal(attacker, "alice", "wrong"); err == nil || errors.Is(err, v1.ErrLoginThrottled) {
			t.Fatalf("attempt %d: got %v, want a plain failure", i, err)
		}
	}
	// The attacker's network is now refused, even with the right password...
	if _, err := f.svc.LoginLocal(fromIP(t, "198.51.100.200"), "alice", stepUpPassword); !errors.Is(err, v1.ErrLoginThrottled) {
		t.Fatalf("same /24 after the cap: got %v, want ErrLoginThrottled", err)
	}
	// ...but the owner, elsewhere, still signs in.
	pair, err := f.svc.LoginLocal(fromIP(t, "203.0.113.7"), "alice", stepUpPassword)
	if err != nil {
		t.Fatalf("owner from another network: %v", err)
	}
	if !pair.TOTPRequired {
		t.Fatalf("expected the TOTP step for alice, got %+v", pair)
	}
	// The owner waited (the account is under attack) but was not refused.
	if len(rs.waits) == 0 {
		t.Error("no delay applied on an account with recent failures")
	}
}

// Across all sources there is still a cap: a botnet can't grind one account.
func TestLoginLocal_AccountCapAcrossSources(t *testing.T) {
	f := newStepUpFixture(t)
	rs := &recordingSleep{}
	f.svc.loginSleep = rs.sleep
	for i := 0; i < v1.MaxLoginFailuresPerAccount; i++ {
		ctx := fromIP(t, fmt.Sprintf("10.%d.%d.1", i/200, i%200)) // a new /24 each time
		if _, err := f.svc.LoginLocal(ctx, "alice", "wrong"); err == nil || errors.Is(err, v1.ErrLoginThrottled) {
			t.Fatalf("attempt %d: got %v, want a plain failure", i, err)
		}
	}
	_, err := f.svc.LoginLocal(fromIP(t, "203.0.113.7"), "alice", stepUpPassword)
	var te *v1.LoginThrottledError
	if !errors.As(err, &te) || te.Scope != "account" {
		t.Fatalf("after %d failures from many networks: got %v, want an account-scope throttle", v1.MaxLoginFailuresPerAccount, err)
	}
	// The delay grew with the failures and stayed bounded.
	var maxWait time.Duration
	for _, w := range rs.waits {
		if w > maxWait {
			maxWait = w
		}
	}
	if maxWait <= 250*time.Millisecond || maxWait > 4*time.Second {
		t.Errorf("max delay = %v, want growing and at most 4s", maxWait)
	}
}

// A success clears the counters, so a typo or two never builds toward a lock.
func TestLoginLocal_SuccessClearsFailures(t *testing.T) {
	f := newStepUpFixture(t)
	f.svc.loginSleep = (&recordingSleep{}).sleep
	ctx := fromIP(t, "203.0.113.7")
	for round := 0; round < 3; round++ {
		for i := 0; i < v1.MaxLoginFailuresPerSource-1; i++ {
			_, _ = f.svc.LoginLocal(ctx, "alice", "wrong")
		}
		if _, err := f.svc.LoginLocal(ctx, "alice", stepUpPassword); err != nil {
			t.Fatalf("round %d: %v", round, err)
		}
	}
}
