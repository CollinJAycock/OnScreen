package v1

import (
	"sync"
	"testing"
	"time"
)

// A rung child whose session idled out of Valkey (or was stopped on another
// replica) never reaches cleanupRungChildren here, so its lock entry and
// restart stamp must be swept by age, like abrHeads.
func TestABRLockMap_SweepsIdleEntries(t *testing.T) {
	var l abrLockMap
	t.Cleanup(func() { abrLastRestart.Delete("lm-stale"); abrLastRestart.Delete("lm-fresh") })
	t0 := time.Unix(1_700_000_000, 0)

	l.lock("lm-abandoned", t0)()
	abrLastRestart.Store("lm-stale", t0)
	if n := l.len(); n != 1 {
		t.Fatalf("entries after first lock = %d, want 1", n)
	}

	// Within the idle TTL the entry survives a sweep.
	later := t0.Add(abrLockIdleTTL - time.Minute)
	abrLastRestart.Store("lm-fresh", later)
	l.lock("lm-other", later)()
	if _, ok := l.m.Load("lm-abandoned"); !ok {
		t.Fatal("entry inside the idle TTL was swept")
	}
	if _, ok := abrLastRestart.Load("lm-stale"); ok {
		t.Error("restart stamp older than abrMinRestartInterval was not swept")
	}
	if _, ok := abrLastRestart.Load("lm-fresh"); !ok {
		t.Error("live restart stamp was swept")
	}

	// Past the idle TTL it is dropped; the recently used one stays.
	l.lock("lm-third", t0.Add(abrLockIdleTTL+time.Minute))()
	if _, ok := l.m.Load("lm-abandoned"); ok {
		t.Error("abandoned child's lock entry survived past abrLockIdleTTL")
	}
	if _, ok := l.m.Load("lm-other"); !ok {
		t.Error("recently used entry was swept")
	}
}

// The sweep never drops a mutex someone holds, and a caller that raced a
// sweep still excludes later callers.
func TestABRLockMap_SweepSkipsHeldAndStaysExclusive(t *testing.T) {
	var l abrLockMap
	t0 := time.Unix(1_700_000_000, 0)

	unlock := l.lock("lm-held", t0)
	l.lock("lm-trigger", t0.Add(abrLockIdleTTL+2*time.Minute))()
	if _, ok := l.m.Load("lm-held"); !ok {
		t.Fatal("sweep dropped a held mutex")
	}

	// A second caller must block until the holder releases.
	acquired := make(chan struct{})
	go func() {
		l.lock("lm-held", t0.Add(abrLockIdleTTL+3*time.Minute))()
		close(acquired)
	}()
	select {
	case <-acquired:
		t.Fatal("second caller acquired a held rung lock")
	case <-time.After(50 * time.Millisecond):
	}
	unlock()
	<-acquired

	// Delete while a caller waits: the waiter retries onto the fresh entry,
	// so it and a newcomer still exclude each other.
	unlock = l.lock("lm-del", t0)
	var wg sync.WaitGroup
	var mu sync.Mutex
	inside := 0
	maxInside := 0
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			u := l.lock("lm-del", t0)
			mu.Lock()
			inside++
			if inside > maxInside {
				maxInside = inside
			}
			mu.Unlock()
			time.Sleep(time.Millisecond)
			mu.Lock()
			inside--
			mu.Unlock()
			u()
		}()
	}
	time.Sleep(10 * time.Millisecond)
	l.Delete("lm-del")
	unlock()
	wg.Wait()
	if maxInside > 1 {
		t.Errorf("%d callers held the same rung lock at once", maxInside)
	}
}
