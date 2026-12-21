package livetv

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
)

// ── DVR across replicas (B10) ────────────────────────────────────────────────
//
// Every API replica runs the DVR worker and the post-processor. A replica
// that restarted used to fail every 'recording' row and every 'processing'
// job, killing the captures and jobs the healthy replicas were running.

// A restarting replica's reconcile must fail only recordings whose capturing
// server has stopped heartbeating, never a live capture on another replica,
// and never this worker's own captures.
func TestDVR_ReconcileSparesLiveCapturesOnOtherReplicas(t *testing.T) {
	q := newDVRFakeQuerier()
	w := newTestDVRWorker(t, q, &dvrFakeSource{}, nil, nil)
	w.cfg.NodeID = "node-a"

	live := Recording{ID: uuid.New(), Title: "Game on node B", EndsAt: time.Now().Add(3 * time.Hour)}
	dead := Recording{ID: uuid.New(), Title: "Show on crashed node C", EndsAt: time.Now().Add(time.Hour)}
	own := Recording{ID: uuid.New(), Title: "Ours, heartbeat writes failing", EndsAt: time.Now().Add(time.Hour)}
	q.capturing(live, "node-b", time.Now().Add(-20*time.Second))
	q.capturing(dead, "node-c", time.Now().Add(-10*time.Minute))
	q.capturing(own, "node-a", time.Now().Add(-10*time.Minute))
	w.active[own.ID] = &captureSession{recID: own.ID}

	w.reconcileInterrupted(context.Background())

	if got := q.status(live.ID); got != RecordingStatusRecording {
		t.Errorf("another replica's live capture was marked %q; it must keep recording", got)
	}
	if got := q.status(dead.ID); got != RecordingStatusFailed {
		t.Errorf("capture whose server stopped heartbeating = %q, want failed", got)
	}
	if got := q.status(own.ID); got != RecordingStatusRecording {
		t.Errorf("this worker's own capture was marked %q", got)
	}
	// The worker passes the stale window, not a cutoff from its own clock:
	// the database applies it to its own NOW(), the clock that stamped the
	// heartbeats, so a replica with a skewed clock can't fail live captures.
	q.mu.Lock()
	window := q.staleCalls[len(q.staleCalls)-1]
	q.mu.Unlock()
	if window != dvrCaptureStaleAfter {
		t.Errorf("stale window = %s, want %s", window, dvrCaptureStaleAfter)
	}
}

// The reconcile repeats from tick (a peer can die at any time), rate-limited
// to reconcileEvery.
func TestDVR_TickReconcilesPeriodically(t *testing.T) {
	q := newDVRFakeQuerier()
	w := newTestDVRWorker(t, q, &dvrFakeSource{}, nil, nil)
	w.reconcileEvery = time.Hour

	w.reconcileInterrupted(context.Background())
	w.tick(context.Background())
	q.mu.Lock()
	n := len(q.staleCalls)
	q.mu.Unlock()
	if n != 1 {
		t.Fatalf("reconcile ran %d times within reconcileEvery, want 1", n)
	}

	w.lastReconcile = time.Now().Add(-2 * time.Hour)
	w.tick(context.Background())
	q.mu.Lock()
	n = len(q.staleCalls)
	q.mu.Unlock()
	if n != 2 {
		t.Errorf("reconcile did not repeat after reconcileEvery (calls = %d)", n)
	}
}

// The capturing worker stamps its captures so peers don't reconcile them.
func TestDVR_HeartbeatStampsOwnCaptures(t *testing.T) {
	q := newDVRFakeQuerier()
	w := newTestDVRWorker(t, q, &dvrFakeSource{}, nil, nil)
	rec := Recording{ID: uuid.New(), Title: "Long game", EndsAt: time.Now().Add(3 * time.Hour)}
	q.capturing(rec, "node-a", time.Now().Add(-time.Hour))
	w.active[rec.ID] = &captureSession{recID: rec.ID}

	w.heartbeat(context.Background())
	q.mu.Lock()
	calls, beat := len(q.beatCalls), q.beats[rec.ID]
	q.mu.Unlock()
	if calls != 1 || time.Since(beat) > time.Minute {
		t.Fatalf("heartbeat calls = %d, last beat %s ago; want the capture stamped", calls, time.Since(beat).Round(time.Second))
	}
}

// hangingSource is a tuner whose OpenChannelStream hangs (an unreachable
// HDHomeRun can take 30 s per attempt) until released.
type hangingSource struct {
	once    sync.Once
	entered chan struct{}
	release chan struct{}
}

func (h *hangingSource) OpenChannelStream(context.Context, uuid.UUID) (Stream, error) {
	h.once.Do(func() { close(h.entered) })
	<-h.release
	return nil, errors.New("tuner unreachable")
}

// The tick goroutine starts captures serially, and each tune can hang. The
// capture heartbeat must not wait behind it: several hanging tunes pushed the
// heartbeat gap past the stale window and a peer failed this worker's live
// captures.
func TestDVR_HeartbeatNotBlockedByHangingTune(t *testing.T) {
	q := newDVRFakeQuerier()
	src := &hangingSource{entered: make(chan struct{}), release: make(chan struct{})}
	w := newTestDVRWorker(t, q, src, nil, nil)
	w.heartbeatEvery = 20 * time.Millisecond

	own := Recording{ID: uuid.New(), Title: "Live game", EndsAt: time.Now().Add(time.Hour)}
	q.capturing(own, "node-a", time.Now().Add(-time.Hour))
	w.active[own.ID] = &captureSession{
		recID: own.ID, cancel: func() {}, endTimer: time.NewTimer(time.Hour),
		upstream: &onceCloser{Stream: newDVRFakeStream()},
	}
	q.add(Recording{
		ID: uuid.New(), ChannelID: uuid.New(), Title: "Tuner hangs",
		Status:   RecordingStatusScheduled,
		StartsAt: time.Now().Add(-time.Second), EndsAt: time.Now().Add(time.Hour),
	})

	ctx, cancel := context.WithCancel(context.Background())
	runDone := make(chan struct{})
	go func() {
		defer close(runDone)
		_ = w.Run(ctx, 10*time.Millisecond)
	}()
	defer func() {
		cancel()
		<-runDone
	}()
	select {
	case <-src.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the due recording was never tuned")
	}
	defer close(src.release)

	// The tick goroutine is now stuck in OpenChannelStream.
	q.mu.Lock()
	before := len(q.beatCalls)
	q.mu.Unlock()
	dvrWaitFor(t, 3*time.Second, func() bool {
		q.mu.Lock()
		defer q.mu.Unlock()
		return len(q.beatCalls) >= before+2 && time.Since(q.beats[own.ID]) < time.Second
	}, "no capture heartbeat while the tick was blocked tuning another channel")
}

// Only the replica that wins the claim opens a tuner: a recording another
// server already claimed is skipped without tuning.
func TestDVR_ClaimedElsewhereOpensNoTuner(t *testing.T) {
	q := newDVRFakeQuerier()
	src := &dvrFakeSource{}
	w := newTestDVRWorker(t, q, src, nil, nil)

	rec := Recording{
		ID: uuid.New(), ChannelID: uuid.New(), Title: "Claimed by node B",
		StartsAt: time.Now().Add(-time.Second), EndsAt: time.Now().Add(time.Hour),
	}
	q.capturing(rec, "node-b", time.Now())
	if err := w.beginCapture(context.Background(), rec); err != nil {
		t.Fatalf("beginCapture: %v", err)
	}
	src.mu.Lock()
	opened := len(src.streams)
	src.mu.Unlock()
	if opened != 0 {
		t.Errorf("opened %d tuner stream(s) for a recording another server is capturing", opened)
	}
	if got := q.status(rec.ID); got != RecordingStatusRecording {
		t.Errorf("status = %q, want the other server's capture left alone", got)
	}
}

// The capture caps count every replica's captures, not just this one's.
func TestDVR_CapsCountOtherReplicasCaptures(t *testing.T) {
	q := newDVRFakeQuerier()
	src := &dvrFakeSource{}
	w := newTestDVRWorker(t, q, src, nil, nil)

	user := uuid.New()
	for range maxCapturesPerUser {
		q.capturing(Recording{ID: uuid.New(), UserID: user, EndsAt: time.Now().Add(time.Hour)}, "node-b", time.Now())
	}
	due := Recording{
		ID: uuid.New(), UserID: user, ChannelID: uuid.New(), Title: "Fourth for this user",
		Status:   RecordingStatusScheduled,
		StartsAt: time.Now().Add(-time.Second), EndsAt: time.Now().Add(time.Hour),
	}
	q.add(due)

	w.startDueRecordings(context.Background())
	if got := q.status(due.ID); got != RecordingStatusScheduled {
		t.Errorf("status = %q; the per-user cap must count captures on other replicas", got)
	}
	src.mu.Lock()
	opened := len(src.streams)
	src.mu.Unlock()
	if opened != 0 {
		t.Errorf("opened %d tuner stream(s) over the cap", opened)
	}
}

// The caps are enforced in the claim, not only by the pre-check: another
// replica can claim between this worker's count and its claim. With each
// replica reading the count and then claiming on its own, the deployment ran
// up to (replicas - 1) captures over a cap.
func TestDVR_ClaimEnforcesCapsAfterPrecheck(t *testing.T) {
	q := newDVRFakeQuerier()
	src := &dvrFakeSource{}
	w := newTestDVRWorker(t, q, src, nil, nil)

	user := uuid.New()
	for range maxCapturesPerUser - 1 {
		q.capturing(Recording{ID: uuid.New(), UserID: user, EndsAt: time.Now().Add(time.Hour)}, "node-b", time.Now())
	}
	due := Recording{
		ID: uuid.New(), UserID: user, ChannelID: uuid.New(), Title: "Raced",
		Status:   RecordingStatusScheduled,
		StartsAt: time.Now().Add(-time.Second), EndsAt: time.Now().Add(time.Hour),
	}
	q.add(due)
	// Node C claims this user's last slot after our pre-check counted.
	var once sync.Once
	q.beforeClaim = func() {
		once.Do(func() {
			q.capturing(Recording{ID: uuid.New(), UserID: user, EndsAt: time.Now().Add(time.Hour)}, "node-c", time.Now())
		})
	}

	w.startDueRecordings(context.Background())
	if got := q.status(due.ID); got != RecordingStatusScheduled {
		t.Errorf("status = %q; the claim must refuse a recording over the per-user cap", got)
	}
	src.mu.Lock()
	opened := len(src.streams)
	src.mu.Unlock()
	if opened != 0 {
		t.Errorf("opened %d tuner stream(s) over the cap", opened)
	}
	w.mu.Lock()
	n := len(w.active)
	w.mu.Unlock()
	if n != 0 {
		t.Errorf("%d capture(s) registered over the cap", n)
	}
}

// A graceful stop fails this worker's own killed captures at once instead of
// leaving them 'recording' until the heartbeat goes stale.
func TestDVR_ShutdownFailsOwnCaptures(t *testing.T) {
	q := newDVRFakeQuerier()
	src := &dvrFakeSource{}
	w := newTestDVRWorker(t, q, src, nil, nil)
	rec := Recording{
		ID: uuid.New(), ChannelID: uuid.New(), Title: "Interrupted",
		Status:   RecordingStatusScheduled,
		StartsAt: time.Now().Add(-time.Second), EndsAt: time.Now().Add(time.Hour),
	}
	q.add(rec)
	w.startDueRecordings(context.Background())
	if got := q.status(rec.ID); got != RecordingStatusRecording {
		t.Fatalf("capture did not start: %q", got)
	}
	w.shutdownActive()
	if got := q.status(rec.ID); got != RecordingStatusFailed {
		t.Errorf("status after shutdown = %q, want failed", got)
	}
}

// A capture the user cancelled just before a shutdown is still in w.active
// (it stays there until ffmpeg finalizes). The shutdown must leave it
// cancelled, not relabel it "failed: interrupted by server restart".
func TestDVR_ShutdownKeepsCancelledCaptureCancelled(t *testing.T) {
	q := newDVRFakeQuerier()
	src := &dvrFakeSource{}
	w := newTestDVRWorker(t, q, src, nil, nil)
	rec := Recording{
		ID: uuid.New(), ChannelID: uuid.New(), Title: "Cancelled",
		Status:   RecordingStatusScheduled,
		StartsAt: time.Now().Add(-time.Second), EndsAt: time.Now().Add(time.Hour),
	}
	q.add(rec)
	w.startDueRecordings(context.Background())
	if got := q.status(rec.ID); got != RecordingStatusRecording {
		t.Fatalf("capture did not start: %q", got)
	}
	if err := q.SetRecordingStatus(context.Background(), rec.ID, RecordingStatusCancelled); err != nil {
		t.Fatal(err)
	}
	w.shutdownActive()
	if got := q.status(rec.ID); got != RecordingStatusCancelled {
		t.Errorf("status after shutdown = %q, want the user's cancellation kept", got)
	}
}

// ── post-processing ──────────────────────────────────────────────────────────

func newHAPostProcessor(store PostProcessStore, node string) *PostProcessor {
	// No real ffmpeg/ffprobe: these tests are about which server runs a job,
	// and a job that runs fails fast at its first probe.
	return NewPostProcessor(PostProcessConfig{
		NodeID: node, FFmpegBin: "onscreen-test-no-ffmpeg", FFprobeBin: "onscreen-test-no-ffprobe",
	}, store, slog.New(slog.NewTextHandler(io.Discard, nil)))
}

// ppCapture gives recording id a completed capture file on disk and queues
// a job for it owned by owner.
func ppCapture(t *testing.T, store *ppFakeStore, owner string) (uuid.UUID, string) {
	t.Helper()
	id := uuid.New()
	path := filepath.Join(t.TempDir(), "Show ["+id.String()[:8]+"].mp4")
	if err := os.WriteFile(path, []byte("capture"), 0o644); err != nil {
		t.Fatal(err)
	}
	store.recs[id] = Recording{ID: id, Status: RecordingStatusCompleted, FilePath: &path}
	if _, err := store.EnqueuePostProcess(context.Background(), id, PostProcessDetect); err != nil {
		t.Fatal(err)
	}
	store.owners[id] = owner
	return id, path
}

// A job runs on the server that captured the recording: the capture sits in
// that server's own record directory. While that server is alive, another
// one never takes the job, even one that can see the file.
func TestPostProcess_ClaimsOnlyOwnNodesJobs(t *testing.T) {
	store := newPPFakeStore()
	id, _ := ppCapture(t, store, "node-b")
	if err := store.HeartbeatNode(context.Background(), "node-b"); err != nil {
		t.Fatal(err)
	}

	if newHAPostProcessor(store, "node-a").runOne(context.Background()) {
		t.Fatal("node-a ran a job for a recording captured on node-b")
	}
	if got := store.jobs[id].Status; got != PostProcessQueued {
		t.Fatalf("job status = %q after another node's runner, want queued", got)
	}
	if !newHAPostProcessor(store, "node-b").runOne(context.Background()) {
		t.Fatal("the capturing node did not claim its own job")
	}
}

// NODE_ID defaults to the container host name, which changes when the
// container is recreated (an upgrade). A job queued for the old name, or a
// "Detect commercials" on an older recording (queued for the server that
// captured it), must be taken over by a server that can see the capture
// instead of staying queued for ever.
func TestPostProcess_TakesOverJobOfGoneServer(t *testing.T) {
	store := newPPFakeStore()
	id, _ := ppCapture(t, store, "old-container") // never stamped: gone

	if !newHAPostProcessor(store, "new-container").runOne(context.Background()) {
		t.Fatal("a job queued for a server that is gone was never claimed")
	}
	if got := store.owners[id]; got != "new-container" {
		t.Errorf("job owner = %q, want the server that took it over", got)
	}
	if got := store.jobs[id].Status; got == PostProcessQueued {
		t.Errorf("job still %q after being taken over", got)
	}
}

// A server that can't see the capture (the gone server's own cache
// directory) leaves the job alone.
func TestPostProcess_TakeOverNeedsTheCaptureFile(t *testing.T) {
	store := newPPFakeStore()
	id, path := ppCapture(t, store, "old-container")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}

	if newHAPostProcessor(store, "new-container").runOne(context.Background()) {
		t.Fatal("ran a job whose capture this server can't see")
	}
	if got := store.jobs[id].Status; got != PostProcessQueued {
		t.Errorf("job status = %q, want left queued for a server that can see the file", got)
	}
}

// A queued job whose server is gone and that no server could take over is
// failed with a reason once it has waited OrphanAfter, unless a job is
// processing somewhere (that server may be the one able to take it).
func TestPostProcess_FailsOrphanedJobs(t *testing.T) {
	ctx := context.Background()
	store := newPPFakeStore()
	orphan, path := ppCapture(t, store, "old-container")
	_ = os.Remove(path)
	alive, _ := ppCapture(t, store, "node-b")
	if err := store.HeartbeatNode(ctx, "node-b"); err != nil {
		t.Fatal(err)
	}
	for _, id := range []uuid.UUID{orphan, alive} {
		store.queuedAt[id] = time.Now().Add(-time.Hour)
	}
	busy := uuid.New()
	store.jobs[busy] = &PostProcessJob{RecordingID: busy, Status: PostProcessProcessing}
	store.beats[busy] = time.Now()
	p := newHAPostProcessor(store, "node-a")

	p.failInterrupted(ctx)
	if got := store.jobs[orphan].Status; got != PostProcessQueued {
		t.Fatalf("orphan failed while a job was processing (status %q)", got)
	}

	store.jobs[busy].Status = PostProcessProcessed
	p.failInterrupted(ctx)
	if got := store.jobs[orphan].Status; got != PostProcessFailed {
		t.Fatalf("orphaned job = %q, want failed", got)
	}
	if msg := store.msgs[orphan]; !strings.Contains(msg, "no longer running") {
		t.Errorf("orphaned job message = %q, want the reason", msg)
	}
	if got := store.jobs[alive].Status; got != PostProcessQueued {
		t.Errorf("job of a live server = %q, want queued", got)
	}
	// Failed, the recording can be queued again.
	if ok, _ := store.EnqueuePostProcess(ctx, orphan, PostProcessDetect); !ok {
		t.Error("an orphaned job, once failed, still refuses a re-queue")
	}
}

// Run stamps this server's liveness so the others know its jobs are owned.
func TestPostProcess_RunStampsNodeLiveness(t *testing.T) {
	store := newPPFakeStore()
	p := NewPostProcessor(PostProcessConfig{NodeID: "node-a", HeartbeatInterval: 10 * time.Millisecond},
		store, slog.New(slog.NewTextHandler(io.Discard, nil)))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = p.Run(ctx)
	}()
	defer func() {
		cancel()
		<-done
	}()
	var first time.Time
	dvrWaitFor(t, 3*time.Second, func() bool {
		store.mu.Lock()
		defer store.mu.Unlock()
		first = store.nodeBeats["node-a"]
		return !first.IsZero()
	}, "Run never stamped the node's liveness")
	dvrWaitFor(t, 3*time.Second, func() bool {
		store.mu.Lock()
		defer store.mu.Unlock()
		return store.nodeBeats["node-a"].After(first)
	}, "the node's liveness was stamped only once")
}

// The interrupted-job reconcile fails only jobs whose server stopped
// heartbeating; a job another replica is still running is left alone.
func TestPostProcess_ReconcileSparesRunningJobsElsewhere(t *testing.T) {
	store := newPPFakeStore()
	running, dead := uuid.New(), uuid.New()
	for _, id := range []uuid.UUID{running, dead} {
		store.jobs[id] = &PostProcessJob{RecordingID: id, Kind: PostProcessFull, Status: PostProcessProcessing}
	}
	store.beats[running] = time.Now().Add(-30 * time.Second)
	store.beats[dead] = time.Now().Add(-time.Hour)

	newHAPostProcessor(store, "node-a").failInterrupted(context.Background())

	if got := store.jobs[running].Status; got != PostProcessProcessing {
		t.Errorf("job running on another replica = %q, want processing", got)
	}
	if got := store.jobs[dead].Status; got != PostProcessFailed {
		t.Errorf("job whose server stopped = %q, want failed", got)
	}
}

// A running job's heartbeat is stamped until it finishes.
func TestPostProcess_KeepAliveStampsHeartbeat(t *testing.T) {
	store := newPPFakeStore()
	id := uuid.New()
	store.jobs[id] = &PostProcessJob{RecordingID: id, Status: PostProcessProcessing}
	old := time.Now().Add(-time.Hour)
	store.beats[id] = old

	p := NewPostProcessor(PostProcessConfig{HeartbeatInterval: 10 * time.Millisecond}, store,
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	stop := p.keepAlive(context.Background(), id)
	dvrWaitFor(t, 3*time.Second, func() bool {
		store.mu.Lock()
		defer store.mu.Unlock()
		return store.beats[id].After(old)
	}, "running job's heartbeat was never stamped")
	stop()
}
