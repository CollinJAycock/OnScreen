package livetv

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"time"

	"github.com/google/uuid"
)

// DVRWorkerConfig configures the recording worker. RecordDir is the
// on-disk destination; should live under the DVR library's scan path so
// the scanner picks up finalized .mp4 files on its next pass.
type DVRWorkerConfig struct {
	RecordDir string
	FFmpegBin string
	// NodeID identifies this server (NODE_ID). A capture claims its
	// recording under it, and the recording's post-processing is routed
	// back to it: RecordDir is this server's own directory.
	NodeID string
}

// Capture concurrency ceilings (see startDueRecordings).
const (
	maxConcurrentCaptures = 8
	maxCapturesPerUser    = 3
)

// Capture ownership across replicas. Every API replica runs a DVRWorker. A
// replica stamps the recordings it is capturing every dvrHeartbeatInterval;
// any replica fails a 'recording' row whose heartbeat is older than
// dvrCaptureStaleAfter (its server died or was stopped), checking every
// dvrReconcileInterval. A healthy replica's captures are never touched.
const (
	dvrHeartbeatInterval = 30 * time.Second
	dvrCaptureStaleAfter = 3 * time.Minute
	dvrReconcileInterval = time.Minute
)

// DVRLibraryResolver returns the UUID of the library recordings should
// land in. Wired to settings at startup; may return uuid.Nil which the
// worker treats as "recording captured but not linked to a library
// row" — the file stays on disk but media_items isn't populated until
// a library is configured.
type DVRLibraryResolver func(ctx context.Context) (uuid.UUID, error)

// DVRMediaCreator creates the media_items row for a finalized recording.
// Interface lives here because cross-package wiring in main.go supplies
// the concrete implementation (it touches media.Service which we can't
// import from livetv without a cycle).
type DVRMediaCreator interface {
	CreateDVRMediaItem(ctx context.Context, p DVRMediaItemParams) (uuid.UUID, error)
}

// DVRMediaItemParams is what the media creator needs to build a
// media_items row for a recording.
type DVRMediaItemParams struct {
	LibraryID  uuid.UUID
	Title      string
	Subtitle   *string
	SeasonNum  *int32
	EpisodeNum *int32
	FilePath   string
	AiredAt    *time.Time
}

// DVRWorker captures scheduled recordings. Polls every few seconds for
// recordings whose starts_at is imminent, spins up ffmpeg to capture
// each, and on completion creates a media_items row so the recording
// appears in the user's library.
type DVRWorker struct {
	cfg    DVRWorkerConfig
	q      DVRQuerier
	live   dvrStreamSource
	lib    DVRLibraryResolver
	media  DVRMediaCreator
	logger structuredLogger
	// post queues post-processing when a capture completes. nil = none.
	post captureCompletionHook

	mu     sync.Mutex
	active map[uuid.UUID]*captureSession

	// Capture heartbeat period (its own goroutine, see keepCapturesAlive)
	// and the stale-capture reconcile bookkeeping (tick goroutine only).
	heartbeatEvery time.Duration
	staleAfter     time.Duration
	reconcileEvery time.Duration
	lastReconcile  time.Time
}

type captureSession struct {
	recID    uuid.UUID
	userID   uuid.UUID // owner, for the per-user concurrency cap
	cancel   context.CancelFunc
	cmd      *exec.Cmd
	upstream *onceCloser
	filePath string
	// endTimer fires at the recording's end and closes upstream so ffmpeg
	// sees EOF and FINALIZES the MP4 — see beginCapture for why this must
	// never be a process kill.
	endTimer *time.Timer
	// done is closed by the per-capture reaper goroutine once cmd.Wait()
	// returns. The reaper MUST call Wait — only then is cmd.ProcessState
	// populated (exec.CommandContext kills on ctx but never reaps), and
	// without it the exited ffmpeg zombies and finalize() never runs.
	done chan struct{}
	// itemID is stamped once CreateDVRMediaItem succeeds so a finalize retry
	// after a failed status write can't create a duplicate library item.
	itemID uuid.UUID
	// finalizeFirstErr marks when finalize first hit a transient error; the
	// session is retried each tick until dvrFinalizeRetryWindow elapses.
	finalizeFirstErr time.Time
}

// onceCloser makes a Stream safe to close from any of the paths that race to
// do it — the end-of-recording timer, cancellation, finalize, and shutdown.
type onceCloser struct {
	Stream
	once sync.Once
}

func (c *onceCloser) Close() error {
	c.once.Do(func() { _ = c.Stream.Close() })
	return nil
}

// dvrEndGrace is how far past ends_at the capture keeps reading before the
// upstream is closed — absorbs clock skew and lets the last GOP land.
const dvrEndGrace = 30 * time.Second

// dvrFinalizeKillGrace is how long after the upstream closes ffmpeg gets to
// finish writing the MP4 before the context backstop hard-kills it. The
// faststart pass rewrites the whole file at the end, and a multi-hour HD
// recording is gigabytes — give it real time.
const dvrFinalizeKillGrace = 10 * time.Minute

// dvrFinalizeRetryWindow is how long finalize retries transient DB failures
// before giving up and marking the recording failed. Single-shot finalize
// stranded recordings in 'recording' on any blip, and the startup reconcile
// then mislabelled a perfectly good capture as failed.
const dvrFinalizeRetryWindow = 10 * time.Minute

// dvrStreamSource is the one Service capability the capture path needs.
// An interface so worker tests can stub the tuner layer; *Service satisfies it.
type dvrStreamSource interface {
	OpenChannelStream(ctx context.Context, channelID uuid.UUID) (Stream, error)
}

// NewDVRWorker wires the worker. lib and media can be nil during tests
// that exercise only the scheduling path — the capture loop skips rows
// it can't finalize and emits a warning.
func NewDVRWorker(cfg DVRWorkerConfig, q DVRQuerier, live dvrStreamSource, lib DVRLibraryResolver, media DVRMediaCreator, logger structuredLogger) *DVRWorker {
	if cfg.FFmpegBin == "" {
		cfg.FFmpegBin = "ffmpeg"
	}
	return &DVRWorker{
		cfg: cfg, q: q, live: live, lib: lib, media: media, logger: logger,
		active:         make(map[uuid.UUID]*captureSession),
		heartbeatEvery: dvrHeartbeatInterval,
		staleAfter:     dvrCaptureStaleAfter,
		reconcileEvery: dvrReconcileInterval,
	}
}

// captureCompletionHook is told about every recording that reaches
// 'completed'. *PostProcessor implements it.
type captureCompletionHook interface {
	QueueAfterCapture(ctx context.Context, recordingID uuid.UUID)
}

// WithPostProcessor queues finished recordings for post-processing. The
// processor itself decides (from the DVR settings) whether there is work.
func (w *DVRWorker) WithPostProcessor(p captureCompletionHook) *DVRWorker {
	w.post = p
	return w
}

// Run loops until the context is cancelled. Every tick:
//  1. Pick up any scheduled recordings whose starts_at has passed → tune
//     them and start capturing.
//  2. Check in-flight captures for completion → finalize to media_items.
//  3. Honor cancellations — if a recording transitioned out of
//     'recording' (cancel button in UI), stop the ffmpeg process.
//
// One-tick-per-5-seconds is sufficient: ffmpeg captures exit on their
// own when their context times out at ends_at; we don't need per-second
// polling.
func (w *DVRWorker) Run(ctx context.Context, tickInterval time.Duration) error {
	if tickInterval <= 0 {
		tickInterval = 5 * time.Second
	}
	// Reconcile recordings left in 'recording' by a server that stopped (a
	// crash, or a graceful shutdown that cancelled in-flight captures without
	// finalizing). Without this they stay wedged in 'recording' forever —
	// never finalized, never retried — and UpsertRecording can't re-arm the
	// slot. ffmpeg was killed so the partial .mp4 is likely unplayable; mark
	// them failed (the file stays on disk for manual recovery) rather than
	// risk a corrupt item. Only rows whose capture heartbeat has gone stale
	// are touched: another replica's live capture keeps a fresh heartbeat,
	// and failing it made that replica stop the capture. Repeated every
	// reconcileEvery from tick, since a peer can die at any time.
	w.reconcileInterrupted(ctx)
	beatDone := w.keepCapturesAlive(ctx)
	ticker := time.NewTicker(tickInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			<-beatDone
			w.shutdownActive()
			return ctx.Err()
		case <-ticker.C:
			w.tick(ctx)
		}
	}
}

// tick handles one iteration. Errors within tick are logged but don't
// stop the worker — a transient DB blip shouldn't kill DVR.
func (w *DVRWorker) tick(ctx context.Context) {
	w.startDueRecordings(ctx)
	w.reapFinishedCaptures(ctx)
	w.honorCancellations(ctx)
	if time.Since(w.lastReconcile) >= w.reconcileEvery {
		w.reconcileInterrupted(ctx)
	}
}

// activeIDs lists the recordings this worker is capturing or finalizing.
func (w *DVRWorker) activeIDs() []uuid.UUID {
	w.mu.Lock()
	defer w.mu.Unlock()
	ids := make([]uuid.UUID, 0, len(w.active))
	for id := range w.active {
		ids = append(ids, id)
	}
	return ids
}

// keepCapturesAlive stamps this worker's captures every heartbeatEvery until
// ctx is cancelled; the returned channel closes when it has stopped. It runs
// on its own goroutine, not from tick: tick starts captures one after another
// and each tune can hang for 30 s (an unreachable tuner), so a few of them
// pushed the heartbeat gap past the stale window and a peer failed this
// worker's live captures.
func (w *DVRWorker) keepCapturesAlive(ctx context.Context) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		t := time.NewTicker(w.heartbeatEvery)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				w.heartbeat(ctx)
			}
		}
	}()
	return done
}

// heartbeat stamps this worker's captures so other replicas know they are
// alive. A failed write is retried on the next beat. The write is bounded by
// one heartbeat period so a stuck database can't stall the loop.
func (w *DVRWorker) heartbeat(ctx context.Context) {
	ids := w.activeIDs()
	if len(ids) == 0 {
		return
	}
	bctx, cancel := context.WithTimeout(ctx, w.heartbeatEvery)
	defer cancel()
	if err := w.q.HeartbeatRecordings(bctx, ids); err != nil {
		w.logger.WarnContext(ctx, "dvr: capture heartbeat", "count", len(ids), "err", err)
	}
}

func (w *DVRWorker) startDueRecordings(ctx context.Context) {
	due, err := w.q.ListDueRecordings(ctx, time.Now().UTC())
	if err != nil {
		w.logger.WarnContext(ctx, "list due recordings", "err", err)
		return
	}
	if len(due) == 0 {
		return
	}
	// The capture caps count every server's captures, not just this one's:
	// with several replicas, per-replica counts let the deployment run
	// replicas × the cap. The union with the local map keeps a capture
	// still finalizing after a cancel counted. This count is only a cheap
	// pre-check: another replica can claim between it and our claim, so the
	// claim itself (ClaimRecordingCapture) re-counts and enforces the caps
	// under a lock shared by every server.
	capturing := map[uuid.UUID]uuid.UUID{} // recording → user
	if rows, err := w.q.ListActiveRecordings(ctx); err != nil {
		w.logger.WarnContext(ctx, "dvr: list active recordings for capture caps", "err", err)
	} else {
		for _, r := range rows {
			capturing[r.ID] = r.UserID
		}
	}
	for _, r := range due {
		w.mu.Lock()
		_, alreadyActive := w.active[r.ID]
		for id, sess := range w.active {
			capturing[id] = sess.userID
		}
		w.mu.Unlock()
		if alreadyActive {
			continue
		}
		total, perUser := len(capturing), 0
		for _, uid := range capturing {
			if uid == r.UserID {
				perUser++
			}
		}
		// Concurrency caps. Any signed-in user can schedule recordings, and an
		// IPTV "tuner" has no hardware limit, so without a ceiling one account
		// could run unbounded simultaneous captures. Over the cap the row stays
		// 'scheduled' and is retried next tick while the programme airs.
		if total >= maxConcurrentCaptures || perUser >= maxCapturesPerUser {
			w.captureLimited(ctx, r, "active_total", total, "active_user", perUser)
			continue
		}
		if err := w.beginCapture(ctx, r); err != nil {
			if errors.Is(err, errCaptureLimit) {
				// Another server's claim filled a cap after the pre-check.
				w.captureLimited(ctx, r, "enforced_by", "claim")
				continue
			}
			// A start failure is only PERMANENT once the show is over. Tuner
			// busy, broadcaster not yet live, a tuner mid-reboot — all clear up
			// in seconds to minutes, and the row is still 'scheduled', so the
			// next tick retries and captures the remainder of the program.
			// Failing on the first attempt threw away entire recordings for a
			// hiccup at exactly starts_at.
			err = RedactURLError(err)
			if time.Now().Before(r.EndsAt) {
				w.logger.WarnContext(ctx, "begin capture failed; will retry while the program airs",
					"recording_id", r.ID, "ends_at", r.EndsAt, "err", err)
				continue
			}
			w.logger.ErrorContext(ctx, "begin capture",
				"recording_id", r.ID, "err", err)
			_ = w.q.SetRecordingFailed(ctx, r.ID, recordingFailureReason(err))
		}
	}
}

// captureLimited handles a due recording held back by a capture cap: it
// stays 'scheduled' and is retried next tick while the programme airs, and
// is failed once the programme is over.
func (w *DVRWorker) captureLimited(ctx context.Context, r Recording, attrs ...any) {
	if !time.Now().Before(r.EndsAt) {
		_ = w.q.SetRecordingFailed(ctx, r.ID, "capture limit reached")
		return
	}
	w.logger.WarnContext(ctx, "dvr capture deferred: concurrency limit",
		append([]any{"recording_id", r.ID, "user_id", r.UserID}, attrs...)...)
}

// errOpenChannelStream marks a capture that couldn't tune its channel.
var errOpenChannelStream = errors.New("open channel stream")

// errCaptureLimit: the claim found a capture cap full (another server
// claimed after this tick's pre-check). Nothing was claimed.
var errCaptureLimit = errors.New("capture limit reached")

// recordingFailureReason is what a capture that never started stores in
// recordings.error. The recording's owner — any user who may schedule —
// reads it back from GET /tv/recordings, so it is a fixed reason, never the
// upstream error: a tuner's transport error can carry its stream URL and,
// with it, the IPTV provider account. The full (URL-redacted) error is in
// the server log.
func recordingFailureReason(err error) string {
	switch {
	case errors.Is(err, ErrAllTunersBusy):
		return "all tuners busy"
	case errors.Is(err, ErrNotFound), errors.Is(err, ErrChannelNotFound):
		return "channel not available"
	case errors.Is(err, errOpenChannelStream):
		return "tuner unreachable"
	default:
		return "recording could not start"
	}
}

// beginCapture claims the recording, tunes the channel, starts ffmpeg
// remuxing to MP4, and registers the session so the reaper can finalize when
// ffmpeg exits. The capture context is derived from a session-scoped
// background so a tick's cancellation doesn't kill in-flight captures.
func (w *DVRWorker) beginCapture(ctx context.Context, r Recording) error {
	if err := os.MkdirAll(w.cfg.RecordDir, 0o755); err != nil {
		return fmt.Errorf("record dir: %w", err)
	}
	path := filepath.Join(w.cfg.RecordDir, captureName(r))

	// Claim the row BEFORE tuning. Every replica sees the same due
	// recording; tuning first made each of them open a tuner (an HDHomeRun
	// has two to four) only for all but the claim's winner to stand down.
	// The guarded scheduled → recording UPDATE also loses to a user who
	// cancelled in the pickup window, without overwriting the cancellation.
	// The capture caps are enforced inside the claim, serialized across
	// servers, so concurrent claims on several replicas can't overshoot them.
	claim, err := w.q.ClaimRecordingCapture(ctx, ClaimCaptureParams{
		ID: r.ID, UserID: r.UserID, FilePath: path, Node: w.cfg.NodeID,
		MaxTotal: maxConcurrentCaptures, MaxPerUser: maxCapturesPerUser,
	})
	if err != nil {
		return fmt.Errorf("mark recording started: %w", err)
	}
	switch claim {
	case CaptureClaimed:
	case CaptureOverLimit:
		return errCaptureLimit
	default: // CaptureNotScheduled
		w.logger.InfoContext(ctx, "recording no longer scheduled (cancelled or claimed by another server); not capturing",
			"recording_id", r.ID)
		return nil
	}
	// A capture that can't start gives the row back so a later tick (on
	// any server) retries while the programme airs.
	release := func() {
		if err := w.q.ReleaseRecordingClaim(context.WithoutCancel(ctx), r.ID); err != nil {
			w.logger.WarnContext(ctx, "dvr: release recording claim", "recording_id", r.ID, "err", err)
		}
	}

	// The deadline is a KILL BACKSTOP, not the end of the recording. The
	// recording ends by CLOSING THE UPSTREAM (see the endTimer below): ffmpeg
	// reads EOF, writes the moov atom, runs the +faststart rewrite, and exits
	// 0 with a playable file. exec.CommandContext's kill is a hard kill —
	// ending the recording that way truncated the MP4 before its moov was
	// written, so EVERY recording that ran to its scheduled end was an
	// unplayable file marked failed. The deadline only fires if ffmpeg wedges
	// after EOF.
	captureCtx, cancel := context.WithDeadline(context.Background(),
		r.EndsAt.Add(dvrEndGrace+dvrFinalizeKillGrace))
	rawUpstream, err := w.live.OpenChannelStream(captureCtx, r.ChannelID)
	if err != nil {
		cancel()
		release()
		return fmt.Errorf("%w: %w", errOpenChannelStream, err)
	}
	upstream := &onceCloser{Stream: rawUpstream}

	// Remux source → MP4. Stream-copy keeps CPU near zero: HDHomeRun/IPTV
	// tunes yield standard broadcast codecs and RTMP broadcasts are already
	// H.264/AAC. If codec compatibility becomes an issue we can promote to
	// transcode here too — mirrors the HLS proxy's approach.
	//
	// Input format: "flv" from the RTMP broadcast reader, else autodetection
	// limited to live-stream demuxers (tuners send TS); and the pipe protocol
	// only, so a hostile upstream can reach neither the
	// network (SSRF) nor local files (see stdinInputArgs). Must precede -i.
	// -n: never overwrite an existing output file (defence in depth alongside
	// the unique per-recording name above).
	ffArgs := []string{"-n", "-fflags", "+genpts+discardcorrupt"}
	// Read the hint off the RAW upstream — the once-closer wrapper is a
	// concrete type and would hide the interface.
	ffArgs = append(ffArgs, stdinInputArgs(rawUpstream)...)
	ffArgs = append(ffArgs,
		"-i", "pipe:0",
		"-map", "0:v:0",
		"-map", "0:a:0?",
		"-sn",
		"-c", "copy",
		"-movflags", "+faststart",
		"-f", "mp4",
		path,
	)
	cmd := exec.CommandContext(captureCtx, w.cfg.FFmpegBin, ffArgs...)
	cmd.Stdin = upstream
	// Pipe stderr to discard for now; failures surface via exit code.
	cmd.Stderr = io.Discard
	if err := cmd.Start(); err != nil {
		upstream.Close()
		cancel()
		release()
		return fmt.Errorf("ffmpeg start: %w", err)
	}

	session := &captureSession{
		recID: r.ID, userID: r.UserID, cancel: cancel, cmd: cmd,
		upstream: upstream, filePath: path,
		done: make(chan struct{}),
	}
	// Reap the child as soon as it exits (end-of-recording EOF, failure, or
	// cancel). This is what populates cmd.ProcessState so reapFinishedCaptures
	// can finalize; without it the process zombies and the recording is stuck
	// forever. Spawned right after Start so it reaps even if the steps below fail.
	go func() {
		_ = cmd.Wait()
		close(session.done)
	}()

	// End the recording GRACEFULLY at its scheduled end: closing the upstream
	// gives ffmpeg EOF, so it flushes, writes the moov atom, does the
	// faststart rewrite, and exits 0 with a playable file. This timer — not
	// the context deadline — is what actually ends a normal recording.
	session.endTimer = time.AfterFunc(time.Until(r.EndsAt.Add(dvrEndGrace)), func() {
		w.logger.InfoContext(context.Background(), "dvr capture reached scheduled end; closing upstream for finalize",
			"recording_id", r.ID)
		_ = upstream.Close()
	})

	w.mu.Lock()
	w.active[r.ID] = session
	w.mu.Unlock()
	w.logger.InfoContext(captureCtx, "dvr capture started",
		"recording_id", r.ID, "title", r.Title,
		"channel_id", r.ChannelID, "ends_at", r.EndsAt)
	return nil
}

// reapFinishedCaptures walks in-flight captures, and finalizes any
// whose ffmpeg process has exited. Finalize = create media_items row,
// link it, close upstream, drop from active map.
func (w *DVRWorker) reapFinishedCaptures(ctx context.Context) {
	w.mu.Lock()
	candidates := make([]*captureSession, 0, len(w.active))
	for _, s := range w.active {
		// done closed ⇒ cmd.Wait() returned ⇒ ProcessState is populated and the
		// process is reaped. Non-blocking: still-running captures are skipped.
		select {
		case <-s.done:
			candidates = append(candidates, s)
		default:
		}
	}
	w.mu.Unlock()

	for _, s := range candidates {
		w.finalize(ctx, s)
	}
}

// finalize runs once per tick for an exited capture until it reaches a
// TERMINAL outcome. Transient DB failures leave the session in the active map
// so the next tick retries — finalize used to be single-shot, so one blip
// stranded the recording in 'recording' until a restart, whose reconcile pass
// then mislabelled the (perfectly good) capture as failed. Retrying is bounded
// by dvrFinalizeRetryWindow.
func (w *DVRWorker) finalize(ctx context.Context, s *captureSession) {
	s.endTimer.Stop()
	s.cancel()
	s.upstream.Close()

	done := w.tryFinalize(ctx, s)
	if !done {
		if s.finalizeFirstErr.IsZero() {
			s.finalizeFirstErr = time.Now()
		}
		if time.Since(s.finalizeFirstErr) < dvrFinalizeRetryWindow {
			return // stay in active; next tick retries
		}
		w.logger.ErrorContext(ctx, "finalize retries exhausted; marking failed",
			"recording_id", s.recID)
		_ = w.q.SetRecordingFailed(ctx, s.recID, "finalize retries exhausted")
	}
	w.mu.Lock()
	delete(w.active, s.recID)
	w.mu.Unlock()
}

// tryFinalize reports whether the session reached a terminal outcome
// (completed / failed / cancelled). false = transient failure, retry.
func (w *DVRWorker) tryFinalize(ctx context.Context, s *captureSession) bool {
	// Don't resurrect a recording the user moved out of 'recording' (cancel).
	// A cancelled recording must stay cancelled: no flip to completed/failed,
	// no library item for the partial capture. Keyed on DB status, not exit
	// code.
	rec, err := w.q.GetRecording(ctx, s.recID)
	if err != nil {
		w.logger.WarnContext(ctx, "get recording for finalize (will retry)",
			"recording_id", s.recID, "err", err)
		return false
	}
	if rec.Status != RecordingStatusRecording {
		w.logger.InfoContext(ctx, "dvr capture not finalized (no longer recording)",
			"recording_id", s.recID, "status", rec.Status)
		return true
	}

	// A recording that ended at its scheduled time now exits 0: the end timer
	// closes the upstream, ffmpeg sees EOF and finalizes the MP4 cleanly. Any
	// non-zero exit means the kill backstop fired or ffmpeg genuinely died —
	// either way the file has no moov atom and is not worth a library item.
	// (The old code blessed exit 255 because the DEADLINE KILL was the normal
	// end of every recording; that path no longer exists.)
	if code := s.cmd.ProcessState.ExitCode(); code != 0 {
		w.logger.WarnContext(ctx, "ffmpeg exited non-zero",
			"recording_id", s.recID, "exit_code", code)
		_ = w.q.SetRecordingFailed(ctx, s.recID, fmt.Sprintf("ffmpeg exit %d", code))
		return true
	}

	// Sanity: did the file actually get written?
	fi, err := os.Stat(s.filePath)
	if err != nil || fi.Size() == 0 {
		w.logger.WarnContext(ctx, "dvr capture produced empty file",
			"recording_id", s.recID, "path", s.filePath)
		_ = w.q.SetRecordingFailed(ctx, s.recID, "capture produced empty file")
		return true
	}

	if w.lib == nil || w.media == nil {
		// No library/media wiring — worker is running in a test or the
		// library isn't configured yet. File is on disk; mark completed
		// without an item_id.
		return w.markCompleted(ctx, s.recID, uuid.Nil)
	}
	libID, err := w.lib(ctx)
	if err != nil {
		w.logger.WarnContext(ctx, "resolve DVR library (will retry)",
			"recording_id", s.recID, "err", err)
		return false
	}
	if libID == uuid.Nil {
		w.logger.WarnContext(ctx, "no DVR library configured",
			"recording_id", s.recID)
		return w.markCompleted(ctx, s.recID, uuid.Nil)
	}

	// Idempotent across retries: create the item once, remember it on the
	// session, and retry only the status write after that — re-running the
	// create would file a duplicate library item for the same recording.
	if s.itemID == uuid.Nil {
		itemID, err := w.media.CreateDVRMediaItem(ctx, DVRMediaItemParams{
			LibraryID:  libID,
			Title:      rec.Title,
			Subtitle:   rec.Subtitle,
			SeasonNum:  rec.SeasonNum,
			EpisodeNum: rec.EpisodeNum,
			FilePath:   s.filePath,
			AiredAt:    &rec.StartsAt,
		})
		if err != nil {
			w.logger.WarnContext(ctx, "create dvr media item (will retry)",
				"recording_id", s.recID, "err", err)
			return false
		}
		s.itemID = itemID
	}
	if !w.markCompleted(ctx, s.recID, s.itemID) {
		return false
	}
	w.logger.InfoContext(ctx, "dvr capture finalized",
		"recording_id", s.recID, "item_id", s.itemID, "path", s.filePath)
	return true
}

// markCompleted writes the completed status (with or without an item link).
// Returns false on error so the caller retries next tick.
func (w *DVRWorker) markCompleted(ctx context.Context, recID, itemID uuid.UUID) bool {
	var err error
	if itemID == uuid.Nil {
		err = w.q.SetRecordingStatus(ctx, recID, RecordingStatusCompleted)
	} else {
		err = w.q.SetRecordingCompleted(ctx, recID, itemID)
	}
	if err != nil {
		w.logger.WarnContext(ctx, "mark recording completed (will retry)",
			"recording_id", recID, "err", err)
		return false
	}
	if w.post != nil {
		w.post.QueueAfterCapture(ctx, recID)
	}
	return true
}

// reconcileInterrupted fails the recordings still in 'recording' whose
// capturing server has stopped: their capture heartbeat is older than
// staleAfter. It used to fail EVERY 'recording' row at startup, which with
// several replicas meant a restarting replica killed the captures the others
// were running (their honorCancellations saw the status change and closed the
// tuner). This worker's own captures are excluded even if its heartbeat
// writes have been failing.
func (w *DVRWorker) reconcileInterrupted(ctx context.Context) {
	w.lastReconcile = time.Now()
	// The cutoff is computed in SQL from the database clock (which stamped
	// the heartbeats), never from this host's: a fast clock here would fail
	// every live capture on the other replicas.
	failed, err := w.q.FailStaleRecordings(ctx, w.staleAfter, w.activeIDs())
	if err != nil {
		w.logger.WarnContext(ctx, "dvr: reconcile interrupted recordings", "err", err)
		return
	}
	for _, id := range failed {
		w.logger.WarnContext(ctx, "dvr: marked interrupted recording failed (its server stopped mid-capture)",
			"recording_id", id)
	}
}

// honorCancellations kills captures whose DB status has moved out of
// 'recording' (e.g. user clicked cancel in the UI).
func (w *DVRWorker) honorCancellations(ctx context.Context) {
	w.mu.Lock()
	activeIDs := make([]uuid.UUID, 0, len(w.active))
	for id := range w.active {
		activeIDs = append(activeIDs, id)
	}
	w.mu.Unlock()
	for _, id := range activeIDs {
		r, err := w.q.GetRecording(ctx, id)
		if err != nil {
			continue
		}
		if r.Status != RecordingStatusRecording {
			w.mu.Lock()
			s, ok := w.active[id]
			w.mu.Unlock()
			if ok {
				w.logger.InfoContext(ctx, "stopping capture (cancelled)",
					"recording_id", id)
				// Close the upstream rather than killing ffmpeg: EOF lets it
				// finalize the moov atom, so the partial file left on disk is
				// at least playable. finalize's status gate keeps a cancelled
				// row cancelled — no item is created for it. The context
				// deadline still backstops a wedged ffmpeg.
				s.endTimer.Stop()
				_ = s.upstream.Close()
			}
		}
	}
}

func (w *DVRWorker) shutdownActive() {
	w.mu.Lock()
	sessions := make([]*captureSession, 0, len(w.active))
	for _, s := range w.active {
		sessions = append(sessions, s)
	}
	w.mu.Unlock()
	for _, s := range sessions {
		s.endTimer.Stop()
		s.cancel()
		s.upstream.Close()
	}
	// The captures were killed, not finalized: fail them now rather than
	// leave them 'recording' until their heartbeat goes stale. Only rows
	// still 'recording' are touched: w.active also holds captures the user
	// cancelled (they stay in the map until ffmpeg finalizes), and those
	// must stay cancelled. Best effort (the database may already be going
	// away); the stale-heartbeat reconcile on any server is the backstop.
	if len(sessions) == 0 {
		return
	}
	ids := make([]uuid.UUID, len(sessions))
	for i, s := range sessions {
		ids[i] = s.recID
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := w.q.FailInterruptedRecordings(ctx, ids); err != nil {
		w.logger.WarnContext(ctx, "dvr: mark interrupted captures failed at shutdown",
			"count", len(ids), "err", err)
	}
}

// captureName is the file name of a recording's capture: title + start time,
// colons replaced with dashes for Windows compatibility. A scan reads both back
// from the name of a capture whose recording was deleted, so
// media.RecordingFromFileName has to know the format.
//
// The recording ID is part of the name: two users recording the same
// programme used to get the SAME path, so the second ffmpeg failed (or
// overwrote the first), and a capture standing down removed a file another
// capture was still writing. A per-recording name makes every capture own
// its file exclusively.
func captureName(r Recording) string {
	return fmt.Sprintf("%s - %s [%s].mp4", safeFilename(r.Title), r.StartsAt.UTC().Format("2006-01-02 1504"), r.ID.String()[:8])
}

// safeFilename replaces characters that are problematic on Windows or
// in URLs with hyphens. Preserves spaces — most library scanners
// tolerate them and they read better in the UI.
func safeFilename(s string) string {
	bad := []rune{'<', '>', ':', '"', '/', '\\', '|', '?', '*'}
	isBad := func(r rune) bool {
		for _, b := range bad {
			if r == b {
				return true
			}
		}
		return false
	}
	out := make([]rune, 0, len(s))
	for _, r := range s {
		if isBad(r) {
			out = append(out, '-')
		} else {
			out = append(out, r)
		}
	}
	if len(out) > 180 {
		out = out[:180]
	}
	return string(out)
}
