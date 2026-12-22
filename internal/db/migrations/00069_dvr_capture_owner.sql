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
--   dvr_postprocess_jobs.owner_node  the server that should run the job: the
--                                    capturing node, since the capture sits in
--                                    that server's own record directory.
--   dvr_postprocess_jobs.heartbeat_at stamped while a job is processing; only
--                                    a stale 'processing' job is failed.
--   dvr_node_heartbeats              one row per server (NODE_ID), stamped by
--                                    its post-processor while it runs. A queued
--                                    job whose owner_node has no fresh row (the
--                                    server is gone: NODE_ID defaults to the
--                                    container host name, which changes when a
--                                    container is recreated) may be taken over
--                                    by any server that can see the capture,
--                                    and is failed if none can.
--
-- Rows from before this migration have no heartbeat and are swept as stale,
-- which is what the old startup reconcile did to them anyway.
ALTER TABLE recordings
    ADD COLUMN capture_node text,
    ADD COLUMN capture_heartbeat_at timestamp with time zone;

ALTER TABLE dvr_postprocess_jobs
    ADD COLUMN owner_node text,
    ADD COLUMN heartbeat_at timestamp with time zone;

CREATE TABLE dvr_node_heartbeats (
    node_id      text PRIMARY KEY,
    heartbeat_at timestamp with time zone NOT NULL DEFAULT now()
);
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP TABLE IF EXISTS dvr_node_heartbeats;

ALTER TABLE dvr_postprocess_jobs
    DROP COLUMN IF EXISTS heartbeat_at,
    DROP COLUMN IF EXISTS owner_node;

ALTER TABLE recordings
    DROP COLUMN IF EXISTS capture_heartbeat_at,
    DROP COLUMN IF EXISTS capture_node;
-- +goose StatementEnd
