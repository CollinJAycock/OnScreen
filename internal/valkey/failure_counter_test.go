package valkey

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// A concurrent burst must consume one slot per attempt. The old gate only
// READ the counter and incremented after the (slow) credential check, so every
// goroutine in a burst saw the same under-cap count and all got through.
func TestCheckFailures_ConcurrentBurstConsumesSlots(t *testing.T) {
	r, _, _ := newTestLimiter(t)
	ctx := context.Background()
	const limit, attempts = 10, 60

	var allowed atomic.Int64
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < attempts; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if ok, err := r.CheckFailures(ctx, "burst", limit); err == nil && ok {
				allowed.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()

	if got := allowed.Load(); got != limit {
		t.Fatalf("concurrent burst: %d attempts admitted, want exactly %d (the cap)", got, limit)
	}
}

// Every admitted attempt that fails commits; once the cap of failures is
// reached further attempts are refused until a success resets the counter.
func TestCheckFailures_CommittedFailuresLockOut(t *testing.T) {
	r, _, _ := newTestLimiter(t)
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		if ok, _ := r.CheckFailures(ctx, "k", 3); !ok {
			t.Fatalf("attempt %d should be admitted", i)
		}
		r.IncrFailure(ctx, "k", time.Minute)
	}
	if ok, _ := r.CheckFailures(ctx, "k", 3); ok {
		t.Fatal("4th attempt after 3 failures must be refused")
	}
	r.ResetFailures(ctx, "k")
	if ok, _ := r.CheckFailures(ctx, "k", 3); !ok {
		t.Fatal("after ResetFailures the caller must be admitted again")
	}
}

// Successes (Check + Reset) must never accumulate toward the lockout — that
// was the original reason the gate didn't simply increment.
func TestCheckFailures_SuccessesNeverLockOut(t *testing.T) {
	r, _, _ := newTestLimiter(t)
	ctx := context.Background()
	for i := 0; i < 25; i++ {
		if ok, _ := r.CheckFailures(ctx, "k", 3); !ok {
			t.Fatalf("successful attempt %d was refused — successes are being counted", i)
		}
		r.ResetFailures(ctx, "k")
	}
}

// An admitted attempt that ends in neither IncrFailure nor ResetFailures (an
// infra error path) must not hold its slot forever.
func TestCheckFailures_AbandonedReservationExpires(t *testing.T) {
	r, _, _ := newTestLimiter(t)
	ctx := context.Background()
	now := time.Now()
	r.now = func() time.Time { return now }

	if ok, _ := r.CheckFailures(ctx, "k", 1); !ok {
		t.Fatal("first attempt should be admitted")
	}
	if ok, _ := r.CheckFailures(ctx, "k", 1); ok {
		t.Fatal("slot is reserved by the in-flight attempt; second must be refused")
	}
	now = now.Add(failurePendingTTL + time.Second)
	if ok, _ := r.CheckFailures(ctx, "k", 1); !ok {
		t.Fatal("abandoned reservation should have expired and freed the slot")
	}
}

// A client that hangs up while its password is being checked ends the request's
// context. The failure counts all the same, and a success clears the count.
func TestFailures_WrittenAfterTheRequestEnded(t *testing.T) {
	r, mr, _ := newTestLimiter(t)
	for i := range 3 {
		ctx, cancel := context.WithCancel(context.Background())
		if ok, err := r.CheckFailures(ctx, "k", 3); !ok || err != nil {
			t.Fatalf("attempt %d: admitted=%v err=%v", i, ok, err)
		}
		cancel()
		r.IncrFailure(ctx, "k", time.Minute)
	}
	if n, _ := r.Failures(context.Background(), "k"); n != 3 {
		t.Fatalf("%d failures counted, want 3", n)
	}
	if mr.Exists(failurePendingKey("k")) {
		t.Error("the failures left their reservations behind")
	}
	if ok, _ := r.CheckFailures(context.Background(), "k", 3); ok {
		t.Fatal("4th attempt admitted")
	}

	ended, cancel := context.WithCancel(context.Background())
	cancel()
	r.ResetFailures(ended, "k")
	if n, _ := r.Failures(context.Background(), "k"); n != 0 {
		t.Errorf("%d failures left after a success, want 0", n)
	}
	// The gate itself stays shut on an ended context: whatever is checked has
	// to hold a slot.
	if ok, err := r.CheckFailures(ended, "k", 3); ok || err == nil {
		t.Errorf("ended context: admitted=%v err=%v, want a refusal", ok, err)
	}
}

// INCR and its TTL are one atomic step: a committed counter always expires.
func TestIncrFailure_CounterAlwaysHasTTL(t *testing.T) {
	r, mr, _ := newTestLimiter(t)
	ctx := context.Background()
	if ok, _ := r.CheckFailures(ctx, "k", 5); !ok {
		t.Fatal("should be admitted")
	}
	r.IncrFailure(ctx, "k", 15*time.Minute)
	if ttl := mr.TTL("k"); ttl <= 0 || ttl > 15*time.Minute {
		t.Fatalf("failure counter TTL = %v, want (0, 15m]", ttl)
	}
	// The reservation was converted, not double-counted.
	if n, _ := mr.ZMembers(failurePendingKey("k")); len(n) != 0 {
		t.Fatalf("in-flight reservations after commit = %d, want 0", len(n))
	}
	if v, _ := mr.Get("k"); v != "1" {
		t.Fatalf("committed failures = %q, want 1", v)
	}
}

// Failures reads the committed count without reserving: any number of reads
// leave the count where IncrFailure put it, and a missing key reads as zero.
func TestFailures_ReadsWithoutReserving(t *testing.T) {
	r, mr, counter := newTestLimiter(t)
	ctx := context.Background()
	if n, err := r.Failures(ctx, "k"); err != nil || n != 0 {
		t.Fatalf("empty: n=%d err=%v", n, err)
	}
	r.IncrFailure(ctx, "k", time.Minute)
	r.IncrFailure(ctx, "k", time.Minute)
	for i := 0; i < 20; i++ {
		if n, err := r.Failures(ctx, "k"); err != nil || n != 2 {
			t.Fatalf("read %d: n=%d err=%v", i, n, err)
		}
	}
	if mr.Exists(failurePendingKey("k")) {
		t.Error("Failures left a reservation behind")
	}
	takeDown(mr)
	if n, err := r.Failures(ctx, "k"); err != nil || n != 0 || counter.Load() != 1 {
		t.Fatalf("valkey down must fail open: n=%d err=%v failopen=%d", n, err, counter.Load())
	}
}

func TestCheckFailures_FailsOpenWhenValkeyDown(t *testing.T) {
	r, mr, counter := newTestLimiter(t)
	takeDown(mr)
	ok, err := r.CheckFailures(context.Background(), "k", 1)
	if err != nil || !ok {
		t.Fatalf("CheckFailures must fail open (ADR-015): ok=%v err=%v", ok, err)
	}
	if counter.Load() != 1 {
		t.Errorf("failOpenCounter = %d, want 1", counter.Load())
	}
}

// RememberMember / HasMember: a member is known for its ttl from the last
// time it was remembered, each member ages out on its own, the set keeps at
// most max members, and an unreachable Valkey answers "not known".
func TestRememberMember_KnownForTTLAndBounded(t *testing.T) {
	r, mr, _ := newTestLimiter(t)
	ctx := context.Background()
	now := time.Unix(1_700_000_000, 0)
	r.now = func() time.Time { return now }

	if ok, err := r.HasMember(ctx, "set", "a"); ok || err != nil {
		t.Fatalf("empty set: ok=%v err=%v", ok, err)
	}
	r.RememberMember(ctx, "set", "a", time.Hour, 3)
	now = now.Add(30 * time.Minute)
	r.RememberMember(ctx, "set", "b", time.Hour, 3)
	if ok, _ := r.HasMember(ctx, "set", "a"); !ok {
		t.Fatal("a should be known within its ttl")
	}
	now = now.Add(31 * time.Minute) // a's hour is up, b's isn't
	if ok, _ := r.HasMember(ctx, "set", "a"); ok {
		t.Error("a should have aged out")
	}
	if ok, _ := r.HasMember(ctx, "set", "b"); !ok {
		t.Error("b should still be known")
	}
	if ttl := mr.TTL("set"); ttl <= 0 || ttl > time.Hour {
		t.Errorf("set TTL = %v, want (0, 1h]", ttl)
	}

	for _, m := range []string{"c", "d", "e"} {
		now = now.Add(time.Second)
		r.RememberMember(ctx, "set", m, time.Hour, 3)
	}
	if n, _ := mr.ZMembers("set"); len(n) != 3 {
		t.Fatalf("set holds %d members, want at most 3", len(n))
	}
	if ok, _ := r.HasMember(ctx, "set", "b"); ok {
		t.Error("b (the oldest) should have been dropped for the cap")
	}

	takeDown(mr)
	if ok, err := r.HasMember(ctx, "set", "e"); ok || err == nil {
		t.Errorf("valkey down: ok=%v err=%v, want false with an error", ok, err)
	}
}
