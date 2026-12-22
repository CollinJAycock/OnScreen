package transcode

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/testvalkey"
	"github.com/onscreen/onscreen/internal/valkey"
)

// ── worker deregistration ───────────────────────────────────────────────────

// A stopping worker must take itself out of the dispatcher's view at once.
// Before, the registration lived out its 15 s TTL and every job dispatched
// meanwhile went onto the departed worker's queue; an HA replica comes back
// under a new hostname (a new address), so nothing ever popped it and those
// playbacks hung until the client gave up.
func TestWorkerDeregister_StopsDispatchToIt(t *testing.T) {
	ctx := context.Background()
	store := NewSessionStore(testvalkey.New(t))
	w := &Worker{id: "w-old", addr: "old-host:7073", store: store, logger: nopLogger()}
	w.maxSessions.Store(4)
	if err := w.register(ctx); err != nil {
		t.Fatalf("register: %v", err)
	}

	job := TranscodeJob{SessionID: "s1", Decision: "transcode", Width: 1280, Height: 720}
	addr, err := store.DispatchJob(ctx, job)
	if err != nil || addr != w.addr {
		t.Fatalf("DispatchJob while registered = %q, %v; want %q", addr, err, w.addr)
	}

	w.deregister()

	workers, err := store.ListWorkers(ctx)
	if err != nil {
		t.Fatalf("ListWorkers: %v", err)
	}
	if len(workers) != 0 {
		t.Fatalf("workers after deregister = %+v, want none", workers)
	}
	if n, _ := store.v.Raw().SCard(ctx, workerIndexKey).Result(); n != 0 {
		t.Errorf("worker index still holds %d entries", n)
	}
	addr, err = store.DispatchJob(ctx, job)
	if err != nil {
		t.Fatalf("DispatchJob after deregister: %v", err)
	}
	if addr != "" {
		t.Errorf("DispatchJob after deregister routed to %q; want the global queue", addr)
	}
}

// ── stale queued jobs ───────────────────────────────────────────────────────

func TestQueuedJobVerdict(t *testing.T) {
	cases := []struct {
		name   string
		sess   *Session
		err    error
		jobInc int
		want   watchdogDecision
	}{
		{"session gone", nil, valkey.ErrNotFound, 0, watchdogGone},
		{"store error keeps the job", nil, errors.New("connection refused"), 0, watchdogStoreError},
		{"restarted session", &Session{Incarnation: 2}, nil, 1, watchdogSuperseded},
		{"current", &Session{Incarnation: 1}, nil, 1, watchdogKeep},
		// Idleness is the watchdog's call once the job runs, not a reason to
		// drop a queued job: a long-paused session can be restarted.
		{"old activity is not stale", &Session{LastActivityAt: time.Now().Add(-time.Hour)}, nil, 0, watchdogKeep},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := queuedJobVerdict(c.sess, c.err, c.jobInc); got != c.want {
				t.Errorf("queuedJobVerdict = %q, want %q", got, c.want)
			}
		})
	}
}

func TestAdmitQueuedJob(t *testing.T) {
	ctx := context.Background()
	store := NewSessionStore(testvalkey.New(t))
	w := &Worker{id: "w", addr: "w:7073", store: store, logger: nopLogger()}

	if err := store.Create(ctx, Session{
		ID: "live", UserID: uuid.New(), MediaItemID: uuid.New(), FileID: uuid.New(),
		Incarnation: 3, CreatedAt: time.Now(),
	}); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if !w.admitQueuedJob(ctx, TranscodeJob{SessionID: "live", Incarnation: 3}) {
		t.Error("job for a live session at its current incarnation was dropped")
	}
	if w.admitQueuedJob(ctx, TranscodeJob{SessionID: "live", Incarnation: 2}) {
		t.Error("job for a superseded incarnation was admitted")
	}
	if w.admitQueuedJob(ctx, TranscodeJob{SessionID: "stopped", EnqueuedAt: time.Now().Add(-time.Minute)}) {
		t.Error("job whose session no longer exists was admitted")
	}
}

// The job loop drops a stale job before reserving a slot, probing the source
// or creating its session directory, and still releases the dispatcher's
// in-flight counter for it.
func TestJobLoop_DropsJobsForEndedSessions(t *testing.T) {
	base := withSegmentDir(t)
	store := NewSessionStore(testvalkey.New(t))
	w := &Worker{id: "w", addr: "w:7073", store: store, logger: nopLogger()}
	w.maxSessions.Store(2)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := w.register(ctx); err != nil {
		t.Fatalf("register: %v", err)
	}
	job := TranscodeJob{
		SessionID: "gone-session", Decision: "transcode", FilePath: "/nonexistent/src.mkv",
		Width: 1280, Height: 720, EnqueuedAt: time.Now().Add(-2 * time.Minute),
	}
	if addr, err := store.DispatchJob(ctx, job); err != nil || addr != w.addr {
		t.Fatalf("DispatchJob = %q, %v", addr, err)
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = w.jobLoop(ctx)
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		n, err := store.v.Raw().LLen(ctx, workerQueueKey(w.addr)).Result()
		if err == nil && n == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("job was never popped")
		}
		time.Sleep(10 * time.Millisecond)
	}
	// Give a (wrongly) started run time to create its directory.
	time.Sleep(300 * time.Millisecond)
	cancel()
	<-done

	if _, err := os.Stat(SessionDirFor(job.SessionID, job.Incarnation)); err == nil {
		t.Errorf("a job for an ended session was run (session dir created under %s)", base)
	}
	if n, err := store.v.Raw().Exists(context.Background(), dispatchCounterKey(w.addr)).Result(); err != nil || n != 0 {
		t.Errorf("dispatch counter not released for the dropped job (exists=%d, err=%v)", n, err)
	}
}

// ── stopping worker: deregister at once, hand its queue on ─────────────────

func queuedJobs(t *testing.T, store *SessionStore, key string) []TranscodeJob {
	t.Helper()
	raws, err := store.v.Raw().LRange(context.Background(), key, 0, -1).Result()
	if err != nil {
		t.Fatalf("LRange %s: %v", key, err)
	}
	jobs := make([]TranscodeJob, 0, len(raws))
	for _, r := range raws {
		var j TranscodeJob
		if err := json.Unmarshal([]byte(r), &j); err != nil {
			t.Fatalf("unmarshal queued job: %v", err)
		}
		jobs = append(jobs, j)
	}
	return jobs
}

func registeredWorkers(t *testing.T, store *SessionStore, workers ...*Worker) {
	t.Helper()
	for _, w := range workers {
		w.maxSessions.Store(4)
		if err := w.register(context.Background()); err != nil {
			t.Fatalf("register %s: %v", w.id, err)
		}
	}
}

// Deregistration ran in Start's defer, after jobLoop returned, which first
// waits out its in-flight 5 s BLPOP, and DispatchJob kept routing new jobs
// to the stopping worker meanwhile. The heartbeat goroutine now deregisters
// as soon as ctx is cancelled, and moves the jobs still waiting on the
// worker's own queue to a worker that is still running.
func TestWorkerStop_DeregistersAtOnceAndHandsOnItsQueue(t *testing.T) {
	ctx := context.Background()
	store := NewSessionStore(testvalkey.New(t))
	old := &Worker{id: "w-old", addr: "old-host:7073", store: store, logger: nopLogger()}
	next := &Worker{id: "w-next", addr: "next-host:7073", store: store, logger: nopLogger()}
	registeredWorkers(t, store, old, next)
	// Two jobs already dispatched to the old worker, not yet popped.
	for _, sid := range []string{"s1", "s2"} {
		b, _ := json.Marshal(TranscodeJob{SessionID: sid, Decision: "transcode", Width: 1280, Height: 720, CostCenti: 100})
		if err := store.v.Raw().RPush(ctx, workerQueueKey(old.addr), string(b)).Err(); err != nil {
			t.Fatal(err)
		}
		store.v.Raw().Incr(ctx, dispatchCounterKey(old.addr))
		store.v.Raw().IncrBy(ctx, dispatchCostKey(old.addr), 100)
	}

	wctx, cancel := context.WithCancel(ctx)
	hbDone := make(chan struct{})
	go func() {
		defer close(hbDone)
		old.heartbeatLoop(wctx)
	}()
	cancel()
	select {
	case <-hbDone:
	case <-time.After(3 * time.Second):
		t.Fatal("heartbeat loop did not return after cancel")
	}

	workers, err := store.ListWorkers(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(workers) != 1 || workers[0].ID != next.id {
		t.Fatalf("workers after the stop = %+v, want only %s", workers, next.id)
	}
	if left := queuedJobs(t, store, workerQueueKey(old.addr)); len(left) != 0 {
		t.Errorf("%d job(s) left on the departed worker's queue", len(left))
	}
	moved := queuedJobs(t, store, workerQueueKey(next.addr))
	if len(moved) != 2 || moved[0].SessionID != "s1" || moved[1].SessionID != "s2" {
		t.Errorf("jobs on the running worker's queue = %+v, want s1 then s2", moved)
	}
	for _, k := range []string{dispatchCounterKey(old.addr), dispatchCostKey(old.addr)} {
		if n, _ := store.v.Raw().Exists(ctx, k).Result(); n != 0 {
			t.Errorf("the departed worker's %s was left behind", k)
		}
	}
	// New dispatches go to the running worker.
	if addr, err := store.DispatchJob(ctx, TranscodeJob{SessionID: "s3", Decision: "transcode", Width: 1280, Height: 720}); err != nil || addr != next.addr {
		t.Errorf("DispatchJob after the stop = %q, %v; want %q", addr, err, next.addr)
	}
}

// With no other worker running, the departed worker's jobs go to the global
// queue, which the next worker to start pops.
func TestWorkerStop_HandsQueueToGlobalWhenAlone(t *testing.T) {
	ctx := context.Background()
	store := NewSessionStore(testvalkey.New(t))
	old := &Worker{id: "w-old", addr: "old-host:7073", store: store, logger: nopLogger()}
	registeredWorkers(t, store, old)
	b, _ := json.Marshal(TranscodeJob{SessionID: "s1", Decision: "transcode", Width: 1280, Height: 720})
	if err := store.v.Raw().RPush(ctx, workerQueueKey(old.addr), string(b)).Err(); err != nil {
		t.Fatal(err)
	}

	old.leave()

	if left := queuedJobs(t, store, workerQueueKey(old.addr)); len(left) != 0 {
		t.Errorf("%d job(s) left on the departed worker's queue", len(left))
	}
	if global := queuedJobs(t, store, "transcode:queue"); len(global) != 1 || global[0].SessionID != "s1" {
		t.Errorf("global queue = %+v, want the departed worker's job", global)
	}
}

// A job the in-flight BLPOP returns after the worker began stopping is handed
// to a running worker instead of being started (and lost) here.
func TestJobLoop_HandsBackJobPoppedWhileStopping(t *testing.T) {
	base := withSegmentDir(t)
	ctx := context.Background()
	store := NewSessionStore(testvalkey.New(t))
	old := &Worker{id: "w-old", addr: "old-host:7073", store: store, logger: nopLogger()}
	next := &Worker{id: "w-next", addr: "next-host:7073", store: store, logger: nopLogger()}
	registeredWorkers(t, store, old, next)
	if err := store.Create(ctx, Session{
		ID: "live", UserID: uuid.New(), MediaItemID: uuid.New(), FileID: uuid.New(), CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}

	wctx, cancel := context.WithCancel(ctx)
	loopDone := make(chan struct{})
	go func() {
		defer close(loopDone)
		_ = old.jobLoop(wctx)
	}()
	time.Sleep(300 * time.Millisecond) // jobLoop is now blocked in BLPOP
	cancel()
	// A dispatcher that listed workers just before the stop pushes a job.
	job := TranscodeJob{SessionID: "live", Decision: "transcode", FilePath: "/nonexistent/src.mkv", Width: 1280, Height: 720}
	b, _ := json.Marshal(job)
	if err := store.v.Raw().RPush(ctx, workerQueueKey(old.addr), string(b)).Err(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-loopDone:
	case <-time.After(10 * time.Second):
		t.Fatal("jobLoop did not return after cancel")
	}

	if _, err := os.Stat(SessionDirFor(job.SessionID, job.Incarnation)); err == nil {
		t.Errorf("the stopping worker started the job (session dir under %s)", base)
	}
	if moved := queuedJobs(t, store, workerQueueKey(next.addr)); len(moved) != 1 || moved[0].SessionID != "live" {
		t.Errorf("running worker's queue = %+v, want the handed-back job", moved)
	}
}
