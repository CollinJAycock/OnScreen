-- +goose Up
-- 00067's resume floor made user_watch_state LEFT JOIN media_items for every
-- watch_progress row, just to read the item's type (a film, an episode or a
-- home video gets the 2-minute / 5% floor; everything else counts from the
-- first millisecond). Every read of status, position_ms or resumable paid a
-- media_items probe per row: Continue Watching's `user_id = $1 AND resumable`
-- probed media_items for each of the user's rows (one per track a music
-- listener ever played) before filtering, and Next Up, the grid summaries and
-- the watch filter paid the same.
--
-- The item's type now lives on the watch_progress row itself, so the view
-- reads one table again:
--   * a BEFORE INSERT trigger fills it on every insert path: the watch_events
--     trigger (watch_progress_apply_event), the played/unplayed marks, the
--     Plex/Jellyfin/Emby import marks and the reading-progress marks. A
--     trigger rather than a column in each INSERT, so a future write path
--     can't forget it. The ON CONFLICT DO UPDATE heartbeats don't fire it
--     (they set neither media_id nor media_type).
--   * an UPDATE that moves a row to another item, or writes media_type, has
--     it re-read from media_items, so the column can't be set to a lie.
--   * a rescan that changes an item's type (a home video re-identified as a
--     movie, say) carries the new type to that item's rows.
-- Backfilled below. ALTER TABLE holds watch_progress exclusively for the rest
-- of this transaction, so no row can be written between the backfill and the
-- triggers going live.

-- +goose StatementBegin
-- Changes nothing, but locks the view, which the last statement has to do
-- anyway. Requests lock it before the table, so that locking it only there
-- ended in a deadlock when some ran meanwhile, as they do after an older backup
-- is restored. (LOCK TABLE would lock the tables the view reads as well.)
ALTER VIEW public.user_watch_state RESET (security_barrier);
-- +goose StatementEnd

-- +goose StatementBegin
ALTER TABLE public.watch_progress ADD COLUMN media_type text;
-- +goose StatementEnd

-- +goose StatementBegin
UPDATE public.watch_progress wp
SET media_type = mi.type
FROM public.media_items mi
WHERE mi.id = wp.media_id;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION public.watch_progress_set_media_type() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    NEW.media_type := (SELECT mi.type FROM public.media_items mi WHERE mi.id = NEW.media_id);
    RETURN NEW;
END;
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER watch_progress_media_type
    BEFORE INSERT OR UPDATE OF media_id, media_type ON public.watch_progress
    FOR EACH ROW EXECUTE FUNCTION public.watch_progress_set_media_type();
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION public.media_items_sync_watch_progress_type() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    UPDATE public.watch_progress SET media_type = NEW.type WHERE media_id = NEW.id;
    RETURN NULL;
END;
$$;
-- +goose StatementEnd

-- +goose StatementBegin
-- idx_watch_progress_media (00023) serves the UPDATE's media_id lookup.
CREATE TRIGGER media_items_watch_progress_type
    AFTER UPDATE OF type ON public.media_items
    FOR EACH ROW WHEN (OLD.type IS DISTINCT FROM NEW.type)
    EXECUTE FUNCTION public.media_items_sync_watch_progress_type();
-- +goose StatementEnd

-- +goose StatementBegin
-- 00067's view, reading the type from watch_progress instead of a join. Same
-- columns, so CREATE OR REPLACE keeps every dependent query.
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
                WHEN wp.media_type IN ('movie', 'episode', 'home_video') AND wp.duration_ms > 0
                    THEN LEAST(120000, wp.duration_ms / 20)
                ELSE 1
            END) AS started
    FROM public.watch_progress wp
) s;
-- +goose StatementEnd

-- +goose Down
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
           (wp.position_ms >= CASE
                WHEN mi.type IN ('movie', 'episode', 'home_video') AND wp.duration_ms > 0
                    THEN LEAST(120000, wp.duration_ms / 20)
                ELSE 1
            END) AS started
    FROM public.watch_progress wp
    LEFT JOIN public.media_items mi ON mi.id = wp.media_id
) s;
-- +goose StatementEnd

-- +goose StatementBegin
DROP TRIGGER IF EXISTS media_items_watch_progress_type ON public.media_items;
DROP FUNCTION IF EXISTS public.media_items_sync_watch_progress_type();
DROP TRIGGER IF EXISTS watch_progress_media_type ON public.watch_progress;
DROP FUNCTION IF EXISTS public.watch_progress_set_media_type();
ALTER TABLE public.watch_progress DROP COLUMN IF EXISTS media_type;
-- +goose StatementEnd
