package transcode

import (
	"context"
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
