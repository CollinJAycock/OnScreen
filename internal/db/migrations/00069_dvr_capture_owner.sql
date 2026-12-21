-- +goose Up
-- +goose StatementBegin
-- Which server is capturing a recording, and which one post-processes it.
--
-- Every API replica runs the DVR worker and the post-processor. Before this,
-- a replica that started up failed every recording still 'recording' and every
-- post-process job still 'processing' as "interrupted by server restart",
-- including the ones another, healthy replica was running; that replica then
-- saw the status change and stopped the capture. Now:
--
--   recordings.capture_node          NODE_ID of the server capturing it (set
--                                    when the capture claims the row).
--   recordings.capture_heartbeat_at  stamped by that server while it captures
--                                    and finalizes; only a row whose heartbeat
--                                    has gone stale (or was never written) is
--                                    failed as interrupted.
--   dvr_postprocess_jobs.owner_node  the server that must run the job: the
--                                    capturing node, since the capture sits in
--                                    that server's own record directory.
--   dvr_postprocess_jobs.heartbeat_at stamped while a job is processing; only
--                                    a stale 'processing' job is failed.
--
-- Rows from before this migration have no heartbeat and are swept as stale,
-- which is what the old startup reconcile did to them anyway.
ALTER TABLE recordings
    ADD COLUMN capture_node text,
    ADD COLUMN capture_heartbeat_at timestamp with time zone;

ALTER TABLE dvr_postprocess_jobs
    ADD COLUMN owner_node text,
    ADD COLUMN heartbeat_at timestamp with time zone;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
ALTER TABLE dvr_postprocess_jobs
    DROP COLUMN IF EXISTS heartbeat_at,
    DROP COLUMN IF EXISTS owner_node;

ALTER TABLE recordings
    DROP COLUMN IF EXISTS capture_heartbeat_at,
    DROP COLUMN IF EXISTS capture_node;
-- +goose StatementEnd
