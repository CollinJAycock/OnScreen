package v1

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/onscreen/onscreen/internal/db/gen"
	"github.com/onscreen/onscreen/internal/itemlabel"
)

func TestTrendingCache_HitSkipsFetch(t *testing.T) {
	c := newTrendingCache(time.Minute)
	calls := 0
	fetch := func(context.Context) ([]gen.ListTrendingRow, error) {
		calls++
		return []gen.ListTrendingRow{{Title: "A"}}, nil
	}
	if _, err := c.get(context.Background(), nil, itemlabel.Filter{}, fetch); err != nil {
		t.Fatal(err)
	}
	if _, err := c.get(context.Background(), nil, itemlabel.Filter{}, fetch); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("expected 1 fetch, got %d", calls)
	}
}

func TestTrendingCache_StaleServedWhileRefreshing(t *testing.T) {
	// Past the TTL the old rows come back at once and one background fetch
	// replaces them — the hub fetch that noticed must not wait on the query.
	c := newTrendingCache(50 * time.Millisecond)
	var calls atomic.Int32
	release := make(chan struct{})
	fetch := func(context.Context) ([]gen.ListTrendingRow, error) {
		if calls.Add(1) > 1 {
			<-release
			return []gen.ListTrendingRow{{Title: "new"}}, nil
		}
		return []gen.ListTrendingRow{{Title: "old"}}, nil
	}
	_, _ = c.get(context.Background(), nil, itemlabel.Filter{}, fetch)
	time.Sleep(60 * time.Millisecond)

	for i := range 3 { // several stale hits start only one refresh
		rows, err := c.get(context.Background(), nil, itemlabel.Filter{}, fetch)
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) != 1 || rows[0].Title != "old" {
			t.Fatalf("stale hit %d: want the old rows, got %+v", i, rows)
		}
	}
	close(release)
	waitFor(t, func() bool {
		rows, _ := c.get(context.Background(), nil, itemlabel.Filter{}, fetch)
		return len(rows) == 1 && rows[0].Title == "new"
	})
	if n := calls.Load(); n != 2 {
		t.Fatalf("expected 1 initial + 1 background fetch, got %d", n)
	}
}

func TestTrendingCache_VeryOldEntryFetchedInline(t *testing.T) {
	// Past the stale window the entry is not served at all.
	c := newTrendingCache(time.Millisecond)
	calls := 0
	fetch := func(context.Context) ([]gen.ListTrendingRow, error) {
		calls++
		return []gen.ListTrendingRow{{Title: "v" + string(rune('0'+calls))}}, nil
	}
	_, _ = c.get(context.Background(), nil, itemlabel.Filter{}, fetch)
	time.Sleep(trendingStaleFactor*time.Millisecond + 10*time.Millisecond)
	rows, _ := c.get(context.Background(), nil, itemlabel.Filter{}, fetch)
	if calls != 2 || rows[0].Title != "v2" {
		t.Fatalf("expected an inline refetch returning v2, got %d calls, rows %+v", calls, rows)
	}
}

func TestTrendingCache_ZeroTTLAlwaysFetches(t *testing.T) {
	c := newTrendingCache(0)
	calls := 0
	fetch := func(context.Context) ([]gen.ListTrendingRow, error) {
		calls++
		return nil, nil
	}
	_, _ = c.get(context.Background(), nil, itemlabel.Filter{}, fetch)
	_, _ = c.get(context.Background(), nil, itemlabel.Filter{}, fetch)
	if calls != 2 {
		t.Fatalf("expected a fetch per call with TTL 0, got %d", calls)
	}
}

func TestTrendingCache_InvalidateDropsInFlightRefresh(t *testing.T) {
	// A refresh that started before an item edit must not write its
	// pre-edit rows over the invalidation, and an invalidated entry is
	// fetched inline rather than served stale.
	c := newTrendingCache(50 * time.Millisecond)
	var calls atomic.Int32
	release := make(chan struct{})
	fetch := func(context.Context) ([]gen.ListTrendingRow, error) {
		switch calls.Add(1) {
		case 1:
			return []gen.ListTrendingRow{{Title: "first"}}, nil
		case 2:
			<-release
			return []gen.ListTrendingRow{{Title: "pre-edit"}}, nil
		default:
			return []gen.ListTrendingRow{{Title: "post-edit"}}, nil
		}
	}
	_, _ = c.get(context.Background(), nil, itemlabel.Filter{}, fetch)
	time.Sleep(60 * time.Millisecond)
	_, _ = c.get(context.Background(), nil, itemlabel.Filter{}, fetch) // starts refresh #2
	waitFor(t, func() bool { return calls.Load() == 2 })               // #2 is now blocked in fetch
	c.invalidate()
	rows, _ := c.get(context.Background(), nil, itemlabel.Filter{}, fetch) // inline #3
	if rows[0].Title != "post-edit" {
		t.Fatalf("after invalidate want post-edit rows inline, got %+v", rows)
	}
	close(release)
	waitFor(t, func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		return !c.refreshing[trendingKeyFor(nil, itemlabel.Filter{})]
	})
	rows, _ = c.get(context.Background(), nil, itemlabel.Filter{}, fetch)
	if rows[0].Title != "post-edit" {
		t.Fatalf("stale refresh overwrote the invalidated entry: %+v", rows)
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met within 2s")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestTrendingCache_RatingRankSeparatesEntries(t *testing.T) {
	// Admins (nil) and rating-0 users must NOT share a cache entry —
	// rating=0 is a valid configured ceiling, not "unrestricted."
	c := newTrendingCache(time.Minute)
	calls := 0
	fetch := func(context.Context) ([]gen.ListTrendingRow, error) {
		calls++
		return nil, nil
	}
	zero := int32(0)
	_, _ = c.get(context.Background(), nil, itemlabel.Filter{}, fetch)   // admin
	_, _ = c.get(context.Background(), &zero, itemlabel.Filter{}, fetch) // rank=0
	_, _ = c.get(context.Background(), nil, itemlabel.Filter{}, fetch)   // admin again — cached
	_, _ = c.get(context.Background(), &zero, itemlabel.Filter{}, fetch) // rank=0 again — cached
	if calls != 2 {
		t.Fatalf("expected 2 fetches (one per key), got %d", calls)
	}
}

func TestTrendingCache_LabelRestrictionSeparatesEntries(t *testing.T) {
	// The label restriction filters the rows in SQL like the ceiling, so an
	// unrestricted viewer's cached trending must never be served to a
	// label-restricted one (or one restriction's to another's).
	c := newTrendingCache(time.Minute)
	calls := 0
	fetch := func(context.Context) ([]gen.ListTrendingRow, error) {
		calls++
		return nil, nil
	}
	horror := itemlabel.Filter{Blocked: []string{"horror"}}
	kids := itemlabel.Filter{Allowed: []string{"kids"}}
	_, _ = c.get(context.Background(), nil, itemlabel.Filter{}, fetch)
	_, _ = c.get(context.Background(), nil, horror, fetch)
	_, _ = c.get(context.Background(), nil, kids, fetch)
	_, _ = c.get(context.Background(), nil, horror, fetch) // cached
	if calls != 3 {
		t.Fatalf("expected 3 fetches (one per restriction), got %d", calls)
	}
}

// A failed fetch is remembered for failBackoff: the misses in between get the
// failure back without re-running a query that just failed (or timed out
// after 2 minutes), and the first miss after it tries again.
func TestTrendingCache_FailedFetchBacksOff(t *testing.T) {
	c := newTrendingCache(time.Minute)
	if c.failBackoff != trendingFailureBackoff {
		t.Fatalf("failBackoff = %v, want %v", c.failBackoff, trendingFailureBackoff)
	}
	c.failBackoff = 50 * time.Millisecond
	boom := errors.New("boom")
	calls := 0
	fail := true
	fetch := func(context.Context) ([]gen.ListTrendingRow, error) {
		calls++
		if fail {
			return nil, boom
		}
		return []gen.ListTrendingRow{{Title: "A"}}, nil
	}
	_, err := c.get(context.Background(), nil, itemlabel.Filter{}, fetch)
	if !errors.Is(err, boom) || errors.Is(err, errTrendingBackoff) {
		t.Fatalf("first call err = %v, want the fetch's own error", err)
	}
	for range 3 {
		_, err = c.get(context.Background(), nil, itemlabel.Filter{}, fetch)
		if !errors.Is(err, errTrendingBackoff) || !errors.Is(err, boom) {
			t.Fatalf("call within the backoff err = %v, want errTrendingBackoff wrapping boom", err)
		}
	}
	if calls != 1 {
		t.Fatalf("fetches within the backoff = %d, want 1", calls)
	}
	// Another key is not held back by this one's failure.
	zero := int32(0)
	if _, err := c.get(context.Background(), &zero, itemlabel.Filter{}, fetch); errors.Is(err, errTrendingBackoff) {
		t.Fatal("a different key was answered from this key's failure")
	}
	if calls != 2 {
		t.Fatalf("fetches = %d, want the other key's own (2)", calls)
	}

	time.Sleep(60 * time.Millisecond)
	fail = false
	rows, err := c.get(context.Background(), nil, itemlabel.Filter{}, fetch)
	if err != nil || len(rows) != 1 {
		t.Fatalf("after the backoff: rows %+v, err %v; want a fresh fetch", rows, err)
	}
	c.mu.Lock()
	_, still := c.failed[trendingKeyFor(nil, itemlabel.Filter{})]
	c.mu.Unlock()
	if still {
		t.Fatal("a successful fetch left the failure behind")
	}
}

// A failed background refresh keeps serving the stale rows without starting
// a new refresh on every stale hit until the backoff has passed.
func TestTrendingCache_FailedRefreshBacksOff(t *testing.T) {
	c := newTrendingCache(50 * time.Millisecond)
	c.failBackoff = 150 * time.Millisecond
	var calls atomic.Int32
	fetch := func(context.Context) ([]gen.ListTrendingRow, error) {
		if calls.Add(1) == 1 {
			return []gen.ListTrendingRow{{Title: "old"}}, nil
		}
		return nil, errors.New("boom")
	}
	_, _ = c.get(context.Background(), nil, itemlabel.Filter{}, fetch)
	time.Sleep(60 * time.Millisecond)
	_, _ = c.get(context.Background(), nil, itemlabel.Filter{}, fetch) // starts the refresh
	waitFor(t, func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		_, failed := c.failed[trendingKeyFor(nil, itemlabel.Filter{})]
		return failed && !c.refreshing[trendingKeyFor(nil, itemlabel.Filter{})]
	})
	for i := range 3 {
		rows, err := c.get(context.Background(), nil, itemlabel.Filter{}, fetch)
		if err != nil || len(rows) != 1 || rows[0].Title != "old" {
			t.Fatalf("stale hit %d after a failed refresh: rows %+v, err %v; want the old rows", i, rows, err)
		}
	}
	if n := calls.Load(); n != 2 {
		t.Fatalf("fetches = %d, want 2 (no refresh within the backoff)", n)
	}
	time.Sleep(160 * time.Millisecond)
	_, _ = c.get(context.Background(), nil, itemlabel.Filter{}, fetch)
	waitFor(t, func() bool { return calls.Load() == 3 })
}

// With a zero TTL (caching off) failures aren't remembered either.
func TestTrendingCache_ZeroTTLRetriesFailedFetch(t *testing.T) {
	c := newTrendingCache(0)
	calls := 0
	fetch := func(context.Context) ([]gen.ListTrendingRow, error) {
		calls++
		return nil, errors.New("boom")
	}
	_, _ = c.get(context.Background(), nil, itemlabel.Filter{}, fetch)
	_, err := c.get(context.Background(), nil, itemlabel.Filter{}, fetch)
	if err == nil || errors.Is(err, errTrendingBackoff) {
		t.Fatalf("second call err = %v, want a fresh failure", err)
	}
	if calls != 2 {
		t.Fatalf("expected refetch after error with TTL 0, got %d calls", calls)
	}
}

// Home pages that open while trending is being fetched for the same key
// wait for that one query instead of each running its own copy.
func TestTrendingCache_ConcurrentMissesShareOneFetch(t *testing.T) {
	c := newTrendingCache(time.Minute)
	var calls atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})
	fetch := func(context.Context) ([]gen.ListTrendingRow, error) {
		if calls.Add(1) == 1 {
			close(started)
		}
		<-release
		return []gen.ListTrendingRow{{Title: "A"}}, nil
	}
	const n = 8
	errs := make(chan error, n)
	go func() {
		_, err := c.get(context.Background(), nil, itemlabel.Filter{}, fetch)
		errs <- err
	}()
	<-started
	for range n - 1 {
		go func() {
			rows, err := c.get(context.Background(), nil, itemlabel.Filter{}, fetch)
			if err == nil && (len(rows) != 1 || rows[0].Title != "A") {
				err = errors.New("wrong rows")
			}
			errs <- err
		}()
	}
	time.Sleep(20 * time.Millisecond) // let the others join the flight
	close(release)
	for range n {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("concurrent misses ran %d fetches, want 1", got)
	}
}

// A miss that arrives after invalidate must not join a fetch that started
// before it: that fetch's rows predate the edit (a re-rated item could
// leak), so it gets a fresh one.
func TestTrendingCache_MissAfterInvalidateDoesNotJoinOlderFetch(t *testing.T) {
	c := newTrendingCache(time.Minute)
	var calls atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})
	fetch := func(context.Context) ([]gen.ListTrendingRow, error) {
		if calls.Add(1) == 1 {
			close(started)
			<-release
			return []gen.ListTrendingRow{{Title: "pre-edit"}}, nil
		}
		return []gen.ListTrendingRow{{Title: "post-edit"}}, nil
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = c.get(context.Background(), nil, itemlabel.Filter{}, fetch)
	}()
	<-started
	c.invalidate()
	rows, err := c.get(context.Background(), nil, itemlabel.Filter{}, fetch)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].Title != "post-edit" {
		t.Fatalf("miss after invalidate got %+v, want a fresh post-edit fetch", rows)
	}
	close(release)
	<-done
	// The pre-edit fetch finished last but must not have overwritten it.
	rows, _ = c.get(context.Background(), nil, itemlabel.Filter{}, fetch)
	if len(rows) != 1 || rows[0].Title != "post-edit" {
		t.Fatalf("cached rows after the old fetch finished = %+v, want post-edit", rows)
	}
}

// A waiter whose request goes away returns at once; the shared fetch
// carries on for the others.
func TestTrendingCache_WaiterHonoursItsContext(t *testing.T) {
	c := newTrendingCache(time.Minute)
	started := make(chan struct{})
	release := make(chan struct{})
	var once atomic.Bool
	fetch := func(ctx context.Context) ([]gen.ListTrendingRow, error) {
		if once.CompareAndSwap(false, true) {
			close(started)
		}
		<-release
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return []gen.ListTrendingRow{{Title: "A"}}, nil
	}
	first := make(chan error, 1)
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		_, err := c.get(ctx, nil, itemlabel.Filter{}, fetch)
		first <- err
	}()
	<-started
	cancel()
	if err := <-first; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled waiter err = %v, want context.Canceled", err)
	}
	close(release)
	waitFor(t, func() bool {
		rows, err := c.get(context.Background(), nil, itemlabel.Filter{}, fetch)
		return err == nil && len(rows) == 1
	})
}
