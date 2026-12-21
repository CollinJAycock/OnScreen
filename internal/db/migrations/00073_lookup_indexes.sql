-- +goose Up
-- +goose StatementBegin
-- Lookup indexes for request paths that used to read a whole table per call.
-- Plain CREATE INDEX inside goose's transaction, like 00064: the builds take
-- seconds at self-hosted scale and hold off writes only for that long.
--
-- 1. M3U playlist import (POST /playlists/import). The suffix pass
--    (FindM3UFilesByBasename) matched `lower(regexp_replace(file_path,
--    '^.*[\\/]', ''))` against up to 10,000 file names and the tag pass
--    (FindM3UTracksByTitle) `lower(title)` against up to 10,000 titles.
--    Neither expression was indexed, so every import ran the regexp over
--    every active media_files row and lower() over every track, testing
--    each against the whole array. With these the lookups are one index
--    probe per name.
--
--    Each index repeats its query's expression and partial predicate
--    exactly (the regexp literal included), or the planner can't match it;
--    the integration test EXPLAINs the generated queries to keep them in
--    step. The CREATE STATISTICS objects give the planner per-expression
--    statistics, which Postgres doesn't take from a PARTIAL expression
--    index (see 00064's artwork indexes), so it estimates a name's few
--    matches instead of the default 0.5% of the table.
CREATE INDEX idx_media_files_active_basename ON public.media_files
    USING btree (lower(regexp_replace(file_path, '^.*[\\/]', '')))
    WHERE status = 'active';
CREATE STATISTICS public.media_files_basename_stats
    ON (lower(regexp_replace(file_path, '^.*[\\/]', ''))) FROM public.media_files;
CREATE INDEX idx_media_items_track_title_lower ON public.media_items
    USING btree (lower(title))
    WHERE type = 'track' AND deleted_at IS NULL;
CREATE STATISTICS public.media_items_title_lower_stats
    ON (lower(title)) FROM public.media_items;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP STATISTICS IF EXISTS public.media_items_title_lower_stats;
DROP INDEX IF EXISTS public.idx_media_items_track_title_lower;
DROP STATISTICS IF EXISTS public.media_files_basename_stats;
DROP INDEX IF EXISTS public.idx_media_files_active_basename;
-- +goose StatementEnd
