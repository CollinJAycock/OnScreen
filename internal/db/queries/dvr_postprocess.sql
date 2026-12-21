-- ── DVR post-processing queue ────────────────────────────────────────────────

-- name: EnqueueDVRPostProcess :execrows
-- Queues (or re-queues) post-processing for a recording. A job that is
-- already queued or running is left alone, so a double click or a finalize
-- retry can't run the pipeline twice; zero rows affected tells the caller.
-- original_file_path survives a re-queue: it still names the kept capture.
--
-- owner_node is the recording's capture_node: the capture sits in that
-- server's own record directory, so the job goes to it. A recording with no
-- capture_node (captured before migration 00069) can be processed by any
-- server, and so can one whose capturing server is gone, by a server that
-- can see the file (AdoptDVRPostProcess).
INSERT INTO dvr_postprocess_jobs (recording_id, kind, status, queued_at, updated_at, owner_node)
VALUES ($1, $2, 'queued', NOW(), NOW(),
        (SELECT r.capture_node FROM recordings r WHERE r.id = $1))
ON CONFLICT (recording_id) DO UPDATE
SET kind = EXCLUDED.kind,
    status = 'queued',
    message = NULL,
    queued_at = NOW(),
    updated_at = NOW(),
    owner_node = EXCLUDED.owner_node,
    heartbeat_at = NULL
WHERE dvr_postprocess_jobs.status NOT IN ('queued', 'processing');

-- name: ClaimNextDVRPostProcess :one
-- Takes the oldest queued job this server may run and marks it processing.
-- SKIP LOCKED keeps two servers sharing a database from claiming the same
-- row; the owner_node filter keeps a job on the server that holds the
-- capture (see EnqueueDVRPostProcess).
UPDATE dvr_postprocess_jobs
SET status = 'processing', updated_at = NOW(), heartbeat_at = NOW(),
    owner_node = COALESCE(owner_node, @node::text)
WHERE recording_id = (
    SELECT q.recording_id FROM dvr_postprocess_jobs q
    WHERE q.status = 'queued'
      AND (q.owner_node IS NULL OR q.owner_node = @node::text)
    ORDER BY q.queued_at
    LIMIT 1
    FOR UPDATE SKIP LOCKED
)
RETURNING recording_id, kind, status, message, original_file_path, queued_at, updated_at,
          owner_node, heartbeat_at;

-- name: HeartbeatDVRNode :exec
-- A server's post-processor stamps its NODE_ID while it runs, so the other
-- servers can tell when the owner of a queued job is gone.
INSERT INTO dvr_node_heartbeats (node_id, heartbeat_at)
VALUES (@node::text, NOW())
ON CONFLICT (node_id) DO UPDATE SET heartbeat_at = NOW();

-- name: PruneDVRNodeHeartbeats :exec
-- Forgets servers not seen for a week (a recreated container leaves its old
-- host name behind). A job still owned by one stays "owner gone" either way.
DELETE FROM dvr_node_heartbeats
WHERE heartbeat_at < NOW() - interval '7 days';

-- name: ListAdoptableDVRPostProcess :many
-- Queued jobs owned by a server that is gone: owner_node has not stamped
-- dvr_node_heartbeats in @owner_gone_secs (NODE_ID defaults to the container
-- host name, which changes on every recreate, so after an upgrade the old
-- name never comes back). Another server may run such a job if it can see
-- the capture file, which the caller checks. Oldest first.
SELECT j.recording_id, j.owner_node, r.file_path
FROM dvr_postprocess_jobs j
JOIN recordings r ON r.id = j.recording_id
WHERE j.status = 'queued'
  AND j.owner_node IS NOT NULL
  AND j.owner_node <> @node::text
  AND NOT EXISTS (
      SELECT 1 FROM dvr_node_heartbeats n
      WHERE n.node_id = j.owner_node
        AND n.heartbeat_at >= NOW() - make_interval(secs => @owner_gone_secs::double precision))
ORDER BY j.queued_at
LIMIT 200;

-- name: AdoptDVRPostProcess :one
-- Takes over a queued job whose owner is gone (see ListAdoptableDVRPostProcess)
-- for @node, which has checked that it can see the capture. Both conditions
-- are re-checked under the row lock, so a job another server took over first,
-- or whose owner came back, is left alone (no row).
UPDATE dvr_postprocess_jobs j
SET status = 'processing', updated_at = NOW(), heartbeat_at = NOW(),
    owner_node = @node::text
WHERE j.recording_id = @recording_id
  AND j.status = 'queued'
  AND j.owner_node IS NOT NULL
  AND NOT EXISTS (
      SELECT 1 FROM dvr_node_heartbeats n
      WHERE n.node_id = j.owner_node
        AND n.heartbeat_at >= NOW() - make_interval(secs => @owner_gone_secs::double precision))
RETURNING j.recording_id, j.kind, j.status, j.message, j.original_file_path, j.queued_at, j.updated_at,
          j.owner_node, j.heartbeat_at;

-- name: FailOrphanedDVRPostProcess :execrows
-- Queued jobs no server can run: queued more than @orphan_after_secs ago,
-- owned by a server gone for as long, and not taken over by any other
-- server (none can see the capture file). Failed with the reason so they
-- don't sit 'queued' for ever, which also refused every later re-queue.
-- Deferred while any job is processing: the server running it may be the one
-- that can see this capture, and it adopts only between jobs.
UPDATE dvr_postprocess_jobs j
SET status = 'failed',
    message = 'the server that captured this recording is no longer running, and no other server can see the recording file',
    updated_at = NOW()
WHERE j.status = 'queued'
  AND j.owner_node IS NOT NULL
  AND j.queued_at < NOW() - make_interval(secs => @orphan_after_secs::double precision)
  AND NOT EXISTS (
      SELECT 1 FROM dvr_node_heartbeats n
      WHERE n.node_id = j.owner_node
        AND n.heartbeat_at >= NOW() - make_interval(secs => @orphan_after_secs::double precision))
  AND NOT EXISTS (SELECT 1 FROM dvr_postprocess_jobs p WHERE p.status = 'processing');

-- name: GetDVRPostProcessJob :one
SELECT recording_id, kind, status, message, original_file_path, queued_at, updated_at,
       owner_node, heartbeat_at
FROM dvr_postprocess_jobs
WHERE recording_id = $1;

-- name: SetDVRPostProcessMessage :exec
-- Progress note while a job runs ("Remuxing", "Detecting commercials").
UPDATE dvr_postprocess_jobs
SET message = $2, updated_at = NOW()
WHERE recording_id = $1;

-- name: FinishDVRPostProcess :exec
UPDATE dvr_postprocess_jobs
SET status = $2, message = $3, updated_at = NOW()
WHERE recording_id = $1;

-- name: FailInterruptedDVRPostProcess :execrows
-- A job left 'processing' by a process that died mid-run: its heartbeat is
-- more than @stale_after_secs old (or was never written, a job from before
-- migration 00069). A job another server is still running keeps a fresh
-- heartbeat and is left alone. Its temporary output is abandoned and the
-- capture was never touched (the swap is the last step), so failing it is
-- safe. The cutoff uses the database clock, which stamped the heartbeats,
-- so a replica with a skewed clock can't fail a running job.
UPDATE dvr_postprocess_jobs
SET status = 'failed', message = 'interrupted by server restart', updated_at = NOW()
WHERE status = 'processing'
  AND (heartbeat_at IS NULL
       OR heartbeat_at < NOW() - make_interval(secs => @stale_after_secs::double precision));

-- name: HeartbeatDVRPostProcess :exec
-- The server running a job stamps it while it works.
UPDATE dvr_postprocess_jobs
SET heartbeat_at = NOW()
WHERE recording_id = $1 AND status = 'processing';

-- name: SetDVRPostProcessOriginal :exec
UPDATE dvr_postprocess_jobs
SET original_file_path = $2, updated_at = NOW()
WHERE recording_id = $1;

-- name: SetRecordingFilePath :exec
UPDATE recordings
SET file_path = $2, updated_at = NOW()
WHERE id = $1;

-- name: RepointMediaFile :execrows
-- Points an existing media_files row at a post-processed copy of its file.
-- The row id is kept, so watch state, markers and the item link stay
-- attached. Codecs and duration come from the processor's own ffprobe so
-- playback decisions are right before the next scan; file_hash is cleared so
-- that scan re-probes the rest.
UPDATE media_files
SET file_path     = sqlc.arg('new_path'),
    file_size     = sqlc.arg('file_size'),
    container     = sqlc.narg('container'),
    video_codec   = COALESCE(sqlc.narg('video_codec'), video_codec),
    audio_codec   = COALESCE(sqlc.narg('audio_codec'), audio_codec),
    duration_ms   = COALESCE(sqlc.narg('duration_ms'), duration_ms),
    file_hash     = NULL,
    status        = 'active',
    missing_since = NULL,
    scanned_at    = NOW()
WHERE id = sqlc.arg('id');

-- ── Commercial markers ──────────────────────────────────────────────────────

-- name: DeleteCommercialMarkersByFile :exec
DELETE FROM commercial_markers WHERE media_file_id = $1;

-- name: InsertCommercialMarker :exec
INSERT INTO commercial_markers (media_file_id, start_ms, end_ms, source)
VALUES ($1, $2, $3, $4);

-- name: ListCommercialMarkersByItem :many
-- Every break on every file of an item; the item detail groups them per file.
SELECT cm.id, cm.media_file_id, cm.start_ms, cm.end_ms, cm.source, cm.created_at
FROM commercial_markers cm
JOIN media_files mf ON mf.id = cm.media_file_id
WHERE mf.media_item_id = $1
ORDER BY cm.media_file_id, cm.start_ms;
