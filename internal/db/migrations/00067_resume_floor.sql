-- +goose Up
-- A film, an episode or a home video only counts as started — in progress,
-- in Continue Watching, with a resume point — once it has played past a floor:
-- 2 minutes, or 5% of anything shorter than 40 minutes. Before this any
-- position past 0 ms counted, so ten seconds of checking the audio, or a
-- mis-click, parked the title in Continue Watching (and its show in progress)
-- with a "Resume from 0:10". Below the floor the title reads as it did before
-- the play: unwatched with no resume point, or still watched for a rewatch.
-- The events themselves are untouched: history, stats and scrobbles see the
-- play as before, and a later tick past the floor makes it started.
--
-- Audiobook chapters, podcast episodes and tracks keep resuming from any
-- position (the floor is 1 ms): a listener stops anywhere.
--
-- Same columns as 00023's view, so CREATE OR REPLACE keeps every dependent
-- query; Down restores 00023's definition.

-- +goose StatementBegin
CREATE OR REPLACE VIEW public.user_watch_state AS
SELECT s.user_id,
       s.media_id,
       (CASE WHEN s.live AND s.started THEN s.position_ms ELSE 0 END)::bigint AS position_ms,
       s.duration_ms,
       (CASE
            WHEN s.mark_state = 'watched' THEN 'watched'
            WHEN s.completed_live THEN 'watched'
            WHEN NOT s.live THEN 'unwatched'
            WHEN s.duration_ms IS NULL OR s.duration_ms <= 0 THEN 'unwatched'
            WHEN s.started THEN 'in_progress'
            ELSE 'unwatched'
        END)::text AS status,
       COALESCE(s.live
            AND s.duration_ms > 0
            AND s.started
            AND s.position_ms::double precision / s.duration_ms::double precision <= 0.9,
            false)::boolean AS resumable,
       GREATEST(s.last_event_at, s.marked_at)::timestamptz AS last_activity_at,
       s.last_event_at,
       s.last_client_id,
       s.last_client_name,
       s.mark_state,
       s.marked_at
FROM (
    SELECT wp.user_id, wp.media_id, wp.position_ms, wp.duration_ms,
           wp.last_event_at, wp.last_client_id, wp.last_client_name,
           wp.mark_state, wp.marked_at,
           (wp.last_event_at IS NOT NULL
                AND (wp.marked_at IS NULL OR wp.last_event_at > wp.marked_at)) AS live,
           (wp.last_completed_at IS NOT NULL
                AND (wp.marked_at IS NULL OR wp.last_completed_at > wp.marked_at)) AS completed_live,
           -- Started: past the resume floor. For a film, an episode or a home
           -- video that's 2 minutes, or 5% of anything shorter than 40
           -- minutes; every other type (audiobook chapters, podcasts, tracks)
           -- keeps "any position counts".
           (wp.position_ms >= CASE
                WHEN mi.type IN ('movie', 'episode', 'home_video') AND wp.duration_ms > 0
                    THEN LEAST(120000, wp.duration_ms / 20)
                ELSE 1
            END) AS started
    FROM public.watch_progress wp
    LEFT JOIN public.media_items mi ON mi.id = wp.media_id
) s;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
CREATE OR REPLACE VIEW public.user_watch_state AS
SELECT s.user_id,
       s.media_id,
       (CASE WHEN s.live THEN s.position_ms ELSE 0 END)::bigint AS position_ms,
       s.duration_ms,
       (CASE
            WHEN s.mark_state = 'watched' THEN 'watched'
            WHEN s.completed_live THEN 'watched'
            WHEN NOT s.live THEN 'unwatched'
            WHEN s.duration_ms IS NULL OR s.duration_ms <= 0 THEN 'unwatched'
            WHEN s.position_ms > 0 THEN 'in_progress'
            ELSE 'unwatched'
        END)::text AS status,
       COALESCE(s.live
            AND s.duration_ms > 0
            AND s.position_ms > 0
            AND s.position_ms::double precision / s.duration_ms::double precision <= 0.9,
            false)::boolean AS resumable,
       GREATEST(s.last_event_at, s.marked_at)::timestamptz AS last_activity_at,
       s.last_event_at,
       s.last_client_id,
       s.last_client_name,
       s.mark_state,
       s.marked_at
FROM (
    SELECT wp.user_id, wp.media_id, wp.position_ms, wp.duration_ms,
           wp.last_event_at, wp.last_client_id, wp.last_client_name,
           wp.mark_state, wp.marked_at,
           (wp.last_event_at IS NOT NULL
                AND (wp.marked_at IS NULL OR wp.last_event_at > wp.marked_at)) AS live,
           (wp.last_completed_at IS NOT NULL
                AND (wp.marked_at IS NULL OR wp.last_completed_at > wp.marked_at)) AS completed_live
    FROM public.watch_progress wp
) s;
-- +goose StatementEnd
