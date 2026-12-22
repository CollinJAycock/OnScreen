//go:build integration

// Round-trips the DVR post-processing queue (migration 00052), the media
// file re-point that swaps a processed recording in, and commercial markers.
//
// Run with: go test -tags=integration ./internal/db/gen/...
package gen_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/onscreen/onscreen/internal/db/gen"
	"github.com/onscreen/onscreen/internal/testdb"
)

func seedCompletedRecording(ctx context.Context, t *testing.T, q *gen.Queries, user, chID uuid.UUID, path string) uuid.UUID {
	t.Helper()
	r, err := q.UpsertRecording(ctx, gen.UpsertRecordingParams{
		UserID: user, ChannelID: chID, Title: "News",
		StartsAt: pgtype.Timestamptz{Time: time.Now().Add(-2 * time.Hour), Valid: true},
		EndsAt:   pgtype.Timestamptz{Time: time.Now().Add(-time.Hour), Valid: true},
	})
	if err != nil {
		t.Fatalf("UpsertRecording: %v", err)
	}
	if _, err := q.SetRecordingStartedFile(ctx, gen.SetRecordingStartedFileParams{ID: r.ID, FilePath: &path}); err != nil {
		t.Fatalf("SetRecordingStartedFile: %v", err)
	}
	if err := q.SetRecordingStatus(ctx, gen.SetRecordingStatusParams{ID: r.ID, Status: "completed"}); err != nil {
		t.Fatalf("SetRecordingStatus: %v", err)
	}
	return r.ID
}

func TestDVRPostProcess_Integration_QueueLifecycle(t *testing.T) {
	pool := testdb.New(t)
	q := gen.New(pool)
	ctx := context.Background()
	user := seedUser(ctx, t, q, "dvr-pp-"+uuid.New().String()[:8])
	chID := seedTunerChannel(t, q, "dvr-pp-tuner-"+uuid.New().String()[:6])
	recA := seedCompletedRecording(ctx, t, q, user, chID, "/dvr/a.mp4")
	recB := seedCompletedRecording(ctx, t, q, user, chID, "/dvr/b.mp4")

	if _, err := q.ClaimNextDVRPostProcess(ctx, "node-a"); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("claim on empty queue: %v, want ErrNoRows", err)
	}
	for _, id := range []uuid.UUID{recA, recB} {
		n, err := q.EnqueueDVRPostProcess(ctx, gen.EnqueueDVRPostProcessParams{RecordingID: id, Kind: "full"})
		if err != nil || n != 1 {
			t.Fatalf("enqueue %s: n=%d err=%v", id, n, err)
		}
	}
	// Already queued: refused.
	if n, err := q.EnqueueDVRPostProcess(ctx, gen.EnqueueDVRPostProcessParams{RecordingID: recA, Kind: "detect"}); err != nil || n != 0 {
		t.Fatalf("re-enqueue while queued: n=%d err=%v, want 0", n, err)
	}

	job, err := q.ClaimNextDVRPostProcess(ctx, "node-a")
	if err != nil || job.RecordingID != recA || job.Status != "processing" || job.Kind != "full" {
		t.Fatalf("claim = %+v, %v; want recA processing", job, err)
	}
	msg := "Remuxing to MKV"
	if err := q.SetDVRPostProcessMessage(ctx, gen.SetDVRPostProcessMessageParams{RecordingID: recA, Message: &msg}); err != nil {
		t.Fatal(err)
	}
	rows, err := q.ListRecordingsForUser(ctx, gen.ListRecordingsForUserParams{UserID: user, Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	seen := map[uuid.UUID]gen.ListRecordingsForUserRow{}
	for _, r := range rows {
		seen[r.ID] = r
	}
	if a := seen[recA]; a.PostprocessStatus == nil || *a.PostprocessStatus != "processing" || a.PostprocessMessage == nil || *a.PostprocessMessage != msg {
		t.Errorf("list row for A: status=%v message=%v", a.PostprocessStatus, a.PostprocessMessage)
	}

	done := "remuxed to MKV"
	if err := q.FinishDVRPostProcess(ctx, gen.FinishDVRPostProcessParams{RecordingID: recA, Status: "processed", Message: &done}); err != nil {
		t.Fatal(err)
	}
	// Finished jobs can be re-queued (e.g. Detect commercials afterwards).
	if n, _ := q.EnqueueDVRPostProcess(ctx, gen.EnqueueDVRPostProcessParams{RecordingID: recA, Kind: "detect"}); n != 1 {
		t.Fatalf("re-enqueue after finish: n=%d, want 1", n)
	}
	// B was queued first, so it is next.
	if job, err := q.ClaimNextDVRPostProcess(ctx, "node-a"); err != nil || job.RecordingID != recB {
		t.Fatalf("second claim = %+v, %v; want recB", job, err)
	}
	// A job still heartbeating (another replica is running it) is left alone.
	staleSecs := (3 * time.Minute).Seconds()
	if n, err := q.FailInterruptedDVRPostProcess(ctx, staleSecs); err != nil || n != 0 {
		t.Fatalf("fail interrupted with a fresh heartbeat: n=%d err=%v, want 0", n, err)
	}
	// Two minutes old by the database clock is still inside the window...
	if _, err := pool.Exec(ctx,
		`UPDATE dvr_postprocess_jobs SET heartbeat_at = now() - interval '2 minutes' WHERE recording_id = $1`, recB); err != nil {
		t.Fatal(err)
	}
	if n, err := q.FailInterruptedDVRPostProcess(ctx, staleSecs); err != nil || n != 0 {
		t.Fatalf("fail interrupted inside the stale window: n=%d err=%v, want 0", n, err)
	}
	// ... and once it is past it (the server died mid-run), the job is failed.
	if _, err := pool.Exec(ctx,
		`UPDATE dvr_postprocess_jobs SET heartbeat_at = now() - interval '4 minutes' WHERE recording_id = $1`, recB); err != nil {
		t.Fatal(err)
	}
	if n, err := q.FailInterruptedDVRPostProcess(ctx, staleSecs); err != nil || n != 1 {
		t.Fatalf("fail interrupted: n=%d err=%v", n, err)
	}
	b, _ := q.GetDVRPostProcessJob(ctx, recB)
	if b.Status != "failed" || b.Message == nil || *b.Message != "interrupted by server restart" {
		t.Errorf("job B = %+v", b)
	}

	// Deleting the recording drops its job.
	if err := q.DeleteRecording(ctx, recA); err != nil {
		t.Fatal(err)
	}
	if _, err := q.GetDVRPostProcessJob(ctx, recA); !errors.Is(err, pgx.ErrNoRows) {
		t.Errorf("job survived its recording: %v", err)
	}
}

func TestDVRPostProcess_Integration_RepointAndCommercials(t *testing.T) {
	pool := testdb.New(t)
	q := gen.New(pool)
	ctx := context.Background()
	lib := seedLibrary(ctx, t, q, "dvr-pp-lib-"+uuid.New().String()[:6])
	item := seedMediaItem(ctx, t, q, lib, "Evening News")
	hash := "abc123"
	mpeg2, mp4 := "mpeg2video", "mov"
	f, err := q.CreateMediaFile(ctx, gen.CreateMediaFileParams{
		MediaItemID: item, FilePath: "/dvr/news-" + uuid.NewString()[:6] + ".mp4", FileSize: 100,
		Container: &mp4, VideoCodec: &mpeg2, FileHash: &hash,
	})
	if err != nil {
		t.Fatalf("CreateMediaFile: %v", err)
	}

	for _, m := range []gen.InsertCommercialMarkerParams{
		{MediaFileID: f.ID, StartMs: 600500, EndMs: 690000, Source: "heuristic"},
		{MediaFileID: f.ID, StartMs: 1200000, EndMs: 1290000, Source: "heuristic"},
	} {
		if err := q.InsertCommercialMarker(ctx, m); err != nil {
			t.Fatalf("InsertCommercialMarker: %v", err)
		}
	}
	if err := q.InsertCommercialMarker(ctx, gen.InsertCommercialMarkerParams{
		MediaFileID: f.ID, StartMs: 5, EndMs: 5, Source: "heuristic",
	}); err == nil {
		t.Error("an empty break was accepted")
	}

	newPath := "/dvr/news-" + uuid.NewString()[:6] + ".mkv"
	mkv, h264, dur := "matroska", "h264", int64(1800000)
	n, err := q.RepointMediaFile(ctx, gen.RepointMediaFileParams{
		ID: f.ID, NewPath: newPath, FileSize: 80, Container: &mkv, VideoCodec: &h264, DurationMs: &dur,
	})
	if err != nil || n != 1 {
		t.Fatalf("RepointMediaFile: n=%d err=%v", n, err)
	}
	got, err := q.GetMediaFileByPath(ctx, newPath)
	if err != nil {
		t.Fatalf("file not found at its new path: %v", err)
	}
	if got.ID != f.ID || got.MediaItemID != item {
		t.Errorf("re-point changed identity: %+v", got)
	}
	if got.FileSize != 80 || *got.Container != "matroska" || *got.VideoCodec != "h264" || got.FileHash != nil {
		t.Errorf("re-pointed row = size %d container %v codec %v hash %v", got.FileSize, *got.Container, *got.VideoCodec, got.FileHash)
	}

	// The breaks followed the file across the re-point.
	ms, err := q.ListCommercialMarkersByItem(ctx, item)
	if err != nil || len(ms) != 2 || ms[0].StartMs != 600500 || ms[0].MediaFileID != f.ID {
		t.Fatalf("markers = %+v, %v", ms, err)
	}
	if err := q.DeleteCommercialMarkersByFile(ctx, f.ID); err != nil {
		t.Fatal(err)
	}
	if ms, _ := q.ListCommercialMarkersByItem(ctx, item); len(ms) != 0 {
		t.Errorf("markers after delete = %+v", ms)
	}

	// Deleting the file cascades to its markers.
	if err := q.InsertCommercialMarker(ctx, gen.InsertCommercialMarkerParams{
		MediaFileID: f.ID, StartMs: 1, EndMs: 2000, Source: "comskip",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := q.HardDeleteMediaFile(ctx, f.ID); err != nil {
		t.Fatal(err)
	}
	var left int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM commercial_markers WHERE media_file_id = $1`, f.ID).Scan(&left); err != nil || left != 0 {
		t.Errorf("markers outlived their file: %d (%v)", left, err)
	}
}

// TestDVROwnership_Integration covers migration 00069's capture ownership:
// the claim records the capturing node and starts its heartbeat, only a
// recording whose heartbeat went stale is failed as interrupted (a replica's
// own captures are excluded), a capture that can't start hands its claim
// back, and post-processing is routed to the capturing node.
func TestDVROwnership_Integration(t *testing.T) {
	pool := testdb.New(t)
	q := gen.New(pool)
	ctx := context.Background()
	user := seedUser(ctx, t, q, "dvr-own-"+uuid.New().String()[:8])
	chID := seedTunerChannel(t, q, "dvr-own-tuner-"+uuid.New().String()[:6])

	airing := func(title string) uuid.UUID {
		t.Helper()
		r, err := q.UpsertRecording(ctx, gen.UpsertRecordingParams{
			UserID: user, ChannelID: chID, Title: title,
			StartsAt: pgtype.Timestamptz{Time: time.Now().Add(-time.Minute), Valid: true},
			EndsAt:   pgtype.Timestamptz{Time: time.Now().Add(time.Hour), Valid: true},
		})
		if err != nil {
			t.Fatalf("UpsertRecording: %v", err)
		}
		return r.ID
	}
	claim := func(id uuid.UUID, node string) {
		t.Helper()
		path := "/cache/dvr/" + id.String() + ".mp4"
		n, err := q.SetRecordingStartedFile(ctx, gen.SetRecordingStartedFileParams{ID: id, FilePath: &path, CaptureNode: &node})
		if err != nil || n != 1 {
			t.Fatalf("claim %s: n=%d err=%v", id, n, err)
		}
	}
	backdate := func(id uuid.UUID) {
		t.Helper()
		if _, err := pool.Exec(ctx,
			`UPDATE recordings SET capture_heartbeat_at = now() - interval '10 minutes' WHERE id = $1`, id); err != nil {
			t.Fatalf("backdate: %v", err)
		}
	}
	// The stale window is applied to the database's NOW() (the clock that
	// stamps heartbeats), not to a cutoff from the caller's clock.
	staleSecs := (3 * time.Minute).Seconds()
	failStale := func(exclude ...uuid.UUID) []uuid.UUID {
		t.Helper()
		if exclude == nil {
			exclude = []uuid.UUID{}
		}
		rows, err := q.FailStaleRecordings(ctx, gen.FailStaleRecordingsParams{StaleAfterSecs: staleSecs, Exclude: exclude})
		if err != nil {
			t.Fatalf("FailStaleRecordings: %v", err)
		}
		var ids []uuid.UUID
		for _, r := range rows {
			ids = append(ids, r.ID)
		}
		return ids
	}

	// The claim stamps the node and the heartbeat; a second claim loses.
	rec := airing("Game")
	claim(rec, "node-a")
	got, err := q.GetRecording(ctx, rec)
	if err != nil || got.Status != "recording" || got.CaptureNode == nil || *got.CaptureNode != "node-a" || !got.CaptureHeartbeatAt.Valid {
		t.Fatalf("after claim: %+v, %v", got, err)
	}
	other := "node-b"
	path := "/elsewhere.mp4"
	if n, _ := q.SetRecordingStartedFile(ctx, gen.SetRecordingStartedFileParams{ID: rec, FilePath: &path, CaptureNode: &other}); n != 0 {
		t.Fatalf("a second replica's claim succeeded (n=%d)", n)
	}

	// A live capture (fresh heartbeat) is never failed by another replica.
	if ids := failStale(); len(ids) != 0 {
		t.Fatalf("FailStaleRecordings failed a live capture: %v", ids)
	}
	// A heartbeat keeps a long capture alive.
	backdate(rec)
	if err := q.HeartbeatRecordings(ctx, []uuid.UUID{rec}); err != nil {
		t.Fatalf("HeartbeatRecordings: %v", err)
	}
	if ids := failStale(); len(ids) != 0 {
		t.Fatalf("a heartbeated capture was failed: %v", ids)
	}
	// Two minutes old by the database clock is inside the three-minute window.
	if _, err := pool.Exec(ctx,
		`UPDATE recordings SET capture_heartbeat_at = now() - interval '2 minutes' WHERE id = $1`, rec); err != nil {
		t.Fatal(err)
	}
	if ids := failStale(); len(ids) != 0 {
		t.Fatalf("a capture inside the stale window was failed: %v", ids)
	}
	// Stale, but the caller's own capture: excluded.
	backdate(rec)
	if ids := failStale(rec); len(ids) != 0 {
		t.Fatalf("the caller's own capture was failed: %v", ids)
	}
	// Stale and not ours: its server stopped, so it is failed.
	if ids := failStale(); len(ids) != 1 || ids[0] != rec {
		t.Fatalf("stale capture not failed: %v", ids)
	}
	got, _ = q.GetRecording(ctx, rec)
	if got.Status != "failed" || got.Error == nil || *got.Error != "interrupted by server restart" {
		t.Errorf("stale capture = status %q error %v", got.Status, got.Error)
	}
	// A row from before migration 00069 (no heartbeat) counts as stale.
	legacy := airing("Legacy")
	if _, err := pool.Exec(ctx, `UPDATE recordings SET status = 'recording' WHERE id = $1`, legacy); err != nil {
		t.Fatal(err)
	}
	if ids := failStale(); len(ids) != 1 || ids[0] != legacy {
		t.Errorf("legacy 'recording' row without heartbeat not swept: %v", ids)
	}

	// A capture that could not tune hands the row back to 'scheduled'.
	retry := airing("Tuner busy")
	claim(retry, "node-a")
	if err := q.ReleaseRecordingClaim(ctx, retry); err != nil {
		t.Fatalf("ReleaseRecordingClaim: %v", err)
	}
	got, _ = q.GetRecording(ctx, retry)
	if got.Status != "scheduled" || got.FilePath != nil || got.CaptureNode != nil || got.CaptureHeartbeatAt.Valid {
		t.Errorf("released row = %+v", got)
	}
	// ... but never un-cancels a recording the user cancelled meanwhile.
	claim(retry, "node-a")
	if err := q.SetRecordingStatus(ctx, gen.SetRecordingStatusParams{ID: retry, Status: "cancelled"}); err != nil {
		t.Fatal(err)
	}
	if err := q.ReleaseRecordingClaim(ctx, retry); err != nil {
		t.Fatal(err)
	}
	if got, _ := q.GetRecording(ctx, retry); got.Status != "cancelled" {
		t.Errorf("release overwrote a cancellation: %q", got.Status)
	}

	// A graceful shutdown fails its killed captures, but a capture the user
	// cancelled just before the stop stays cancelled.
	killed, cancelled := airing("Killed by shutdown"), airing("Cancelled before shutdown")
	claim(killed, "node-a")
	claim(cancelled, "node-a")
	if err := q.SetRecordingStatus(ctx, gen.SetRecordingStatusParams{ID: cancelled, Status: "cancelled"}); err != nil {
		t.Fatal(err)
	}
	if err := q.FailInterruptedRecordings(ctx, []uuid.UUID{killed, cancelled}); err != nil {
		t.Fatalf("FailInterruptedRecordings: %v", err)
	}
	if got, _ := q.GetRecording(ctx, killed); got.Status != "failed" || got.Error == nil || *got.Error != "interrupted by server restart" {
		t.Errorf("killed capture = status %q error %v, want failed as interrupted", got.Status, got.Error)
	}
	if got, _ := q.GetRecording(ctx, cancelled); got.Status != "cancelled" {
		t.Errorf("shutdown relabelled a cancelled capture %q", got.Status)
	}

	// Post-processing goes to the node holding the capture.
	done := airing("Finished")
	claim(done, "node-a")
	if err := q.SetRecordingStatus(ctx, gen.SetRecordingStatusParams{ID: done, Status: "completed"}); err != nil {
		t.Fatal(err)
	}
	if n, err := q.EnqueueDVRPostProcess(ctx, gen.EnqueueDVRPostProcessParams{RecordingID: done, Kind: "full"}); err != nil || n != 1 {
		t.Fatalf("enqueue: n=%d err=%v", n, err)
	}
	job, err := q.GetDVRPostProcessJob(ctx, done)
	if err != nil || job.OwnerNode == nil || *job.OwnerNode != "node-a" {
		t.Fatalf("job owner = %+v, %v; want node-a", job.OwnerNode, err)
	}
	if _, err := q.ClaimNextDVRPostProcess(ctx, "node-b"); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("node-b claimed node-a's job: %v", err)
	}
	claimed, err := q.ClaimNextDVRPostProcess(ctx, "node-a")
	if err != nil || claimed.RecordingID != done || !claimed.HeartbeatAt.Valid {
		t.Fatalf("node-a claim = %+v, %v", claimed, err)
	}
	if _, err := pool.Exec(ctx,
		`UPDATE dvr_postprocess_jobs SET heartbeat_at = now() - interval '10 minutes' WHERE recording_id = $1`, done); err != nil {
		t.Fatal(err)
	}
	if err := q.HeartbeatDVRPostProcess(ctx, done); err != nil {
		t.Fatalf("HeartbeatDVRPostProcess: %v", err)
	}
	if n, err := q.FailInterruptedDVRPostProcess(ctx, staleSecs); err != nil || n != 0 {
		t.Errorf("a heartbeated job was failed as interrupted: n=%d err=%v", n, err)
	}
}

// TestDVRPostProcessTakeover_Integration covers the jobs of a server that is
// gone (migration 00069's dvr_node_heartbeats): NODE_ID defaults to the
// container host name, which changes when a container is recreated, so a job
// queued for the old name is taken over by a server that can see the capture,
// or failed with a reason once it has waited long enough.
func TestDVRPostProcessTakeover_Integration(t *testing.T) {
	pool := testdb.New(t)
	q := gen.New(pool)
	ctx := context.Background()
	user := seedUser(ctx, t, q, "dvr-adopt-"+uuid.New().String()[:8])
	chID := seedTunerChannel(t, q, "dvr-adopt-tuner-"+uuid.New().String()[:6])
	const goneSecs, orphanSecs = 180.0, 900.0

	captured := func(title, node string) uuid.UUID {
		t.Helper()
		r, err := q.UpsertRecording(ctx, gen.UpsertRecordingParams{
			UserID: user, ChannelID: chID, Title: title,
			StartsAt: pgtype.Timestamptz{Time: time.Now().Add(-2 * time.Hour), Valid: true},
			EndsAt:   pgtype.Timestamptz{Time: time.Now().Add(-time.Hour), Valid: true},
		})
		if err != nil {
			t.Fatalf("UpsertRecording: %v", err)
		}
		path := "/cache/dvr/" + r.ID.String() + ".mp4"
		if n, err := q.SetRecordingStartedFile(ctx, gen.SetRecordingStartedFileParams{ID: r.ID, FilePath: &path, CaptureNode: &node}); err != nil || n != 1 {
			t.Fatalf("claim: n=%d err=%v", n, err)
		}
		if err := q.SetRecordingStatus(ctx, gen.SetRecordingStatusParams{ID: r.ID, Status: "completed"}); err != nil {
			t.Fatal(err)
		}
		if n, err := q.EnqueueDVRPostProcess(ctx, gen.EnqueueDVRPostProcessParams{RecordingID: r.ID, Kind: "detect"}); err != nil || n != 1 {
			t.Fatalf("enqueue: n=%d err=%v", n, err)
		}
		return r.ID
	}
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	adoptable := func(node string) []gen.ListAdoptableDVRPostProcessRow {
		t.Helper()
		rows, err := q.ListAdoptableDVRPostProcess(ctx, gen.ListAdoptableDVRPostProcessParams{Node: node, OwnerGoneSecs: goneSecs})
		if err != nil {
			t.Fatalf("ListAdoptableDVRPostProcess: %v", err)
		}
		return rows
	}
	adopt := func(id uuid.UUID, node string) (gen.DvrPostprocessJob, error) {
		return q.AdoptDVRPostProcess(ctx, gen.AdoptDVRPostProcessParams{Node: node, RecordingID: id, OwnerGoneSecs: goneSecs})
	}

	// While its owner stamps its liveness, nobody else may take the job.
	rec := captured("Old capture", "old-host")
	if err := q.HeartbeatDVRNode(ctx, "old-host"); err != nil {
		t.Fatalf("HeartbeatDVRNode: %v", err)
	}
	if err := q.HeartbeatDVRNode(ctx, "old-host"); err != nil { // upsert
		t.Fatalf("HeartbeatDVRNode (again): %v", err)
	}
	if rows := adoptable("new-host"); len(rows) != 0 {
		t.Fatalf("a live server's job is adoptable: %+v", rows)
	}
	if _, err := adopt(rec, "new-host"); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("adopted a live server's job: %v", err)
	}

	// Once the owner is gone, another server sees the job and its capture.
	exec(`UPDATE dvr_node_heartbeats SET heartbeat_at = now() - interval '10 minutes' WHERE node_id = 'old-host'`)
	rows := adoptable("new-host")
	if len(rows) != 1 || rows[0].RecordingID != rec || rows[0].OwnerNode == nil || *rows[0].OwnerNode != "old-host" ||
		rows[0].FilePath == nil || *rows[0].FilePath != "/cache/dvr/"+rec.String()+".mp4" {
		t.Fatalf("adoptable = %+v, want the old host's job with its capture path", rows)
	}
	if rows := adoptable("old-host"); len(rows) != 0 {
		t.Errorf("a server is offered its own jobs as adoptable: %+v", rows)
	}
	job, err := adopt(rec, "new-host")
	if err != nil || job.Status != "processing" || job.OwnerNode == nil || *job.OwnerNode != "new-host" || !job.HeartbeatAt.Valid {
		t.Fatalf("adopt = %+v, %v", job, err)
	}
	if _, err := adopt(rec, "third-host"); !errors.Is(err, pgx.ErrNoRows) {
		t.Errorf("a second server took over the same job: %v", err)
	}

	// A job no server could take over is failed once it has waited, but not
	// while a job is processing (that server may be able to take it).
	orphan := captured("Nobody has the file", "gone-host") // never stamped
	exec(`UPDATE dvr_postprocess_jobs SET queued_at = now() - interval '20 minutes' WHERE recording_id = $1`, orphan)
	live := captured("Owner alive", "live-host")
	if err := q.HeartbeatDVRNode(ctx, "live-host"); err != nil {
		t.Fatal(err)
	}
	exec(`UPDATE dvr_postprocess_jobs SET queued_at = now() - interval '20 minutes' WHERE recording_id = $1`, live)
	if n, err := q.FailOrphanedDVRPostProcess(ctx, orphanSecs); err != nil || n != 0 {
		t.Fatalf("orphan sweep with a job processing: n=%d err=%v, want 0", n, err)
	}
	msg := "done"
	if err := q.FinishDVRPostProcess(ctx, gen.FinishDVRPostProcessParams{RecordingID: rec, Status: "processed", Message: &msg}); err != nil {
		t.Fatal(err)
	}
	if n, err := q.FailOrphanedDVRPostProcess(ctx, orphanSecs); err != nil || n != 1 {
		t.Fatalf("orphan sweep: n=%d err=%v, want 1", n, err)
	}
	got, _ := q.GetDVRPostProcessJob(ctx, orphan)
	if got.Status != "failed" || got.Message == nil || *got.Message == "" {
		t.Errorf("orphaned job = %+v, want failed with a reason", got)
	}
	if got, _ := q.GetDVRPostProcessJob(ctx, live); got.Status != "queued" {
		t.Errorf("job of a live server = %q, want queued", got.Status)
	}
	// Failed, the recording can be queued again.
	if n, err := q.EnqueueDVRPostProcess(ctx, gen.EnqueueDVRPostProcessParams{RecordingID: orphan, Kind: "detect"}); err != nil || n != 1 {
		t.Errorf("re-queue after the orphan sweep: n=%d err=%v", n, err)
	}
	// A recently queued job of a gone server waits for a taker first.
	captured("Just queued", "gone-host")
	if n, err := q.FailOrphanedDVRPostProcess(ctx, orphanSecs); err != nil || n != 0 {
		t.Errorf("orphan sweep failed a job queued moments ago: n=%d err=%v", n, err)
	}

	// Servers not seen for a week are forgotten.
	exec(`INSERT INTO dvr_node_heartbeats (node_id, heartbeat_at) VALUES ('ancient-host', now() - interval '8 days')`)
	if err := q.PruneDVRNodeHeartbeats(ctx); err != nil {
		t.Fatalf("PruneDVRNodeHeartbeats: %v", err)
	}
	var left int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM dvr_node_heartbeats WHERE node_id = 'ancient-host'`).Scan(&left); err != nil || left != 0 {
		t.Errorf("week-old node heartbeat not pruned (left=%d err=%v)", left, err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM dvr_node_heartbeats WHERE node_id = 'live-host'`).Scan(&left); err != nil || left != 1 {
		t.Errorf("fresh node heartbeat pruned (left=%d err=%v)", left, err)
	}
}
