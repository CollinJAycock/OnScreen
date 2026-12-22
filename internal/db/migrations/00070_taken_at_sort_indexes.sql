-- +goose NO TRANSACTION
-- +goose Up
-- The "Date taken" sort of the photo and home-video grids: the web client's
-- default for those libraries, Kodi's photo listing, and every
-- /items/position lookup made when a photo opens from Memories, a hub row or
-- search. ListMediaItemsByTakenAt orders by
--   originally_available_at DESC NULLS LAST, created_at DESC, id
-- and ListMediaItemsByTakenAtAsc by
--   originally_available_at ASC NULLS LAST, created_at ASC, id
-- and 00064 indexed neither (idx_media_items_photo_timeline is the /photos
-- timeline's COALESCE(photo_taken_at, created_at) key, a different order:
-- an edited date lives only in originally_available_at, and home videos have
-- no photo_metadata). So every page of a 100k-photo grid sorted the whole
-- library to return 50 rows.
--
-- One index per direction, each matching its ORDER BY key for key: the
-- trailing id ascends in both, so neither index read backwards gives the
-- other order. Partial on the two item types the sort is offered for keeps
-- them off the movie, TV and music rows; a taken_at sort asked of another
-- type still works, it just sorts.
--
-- CONCURRENTLY, outside a transaction (NO TRANSACTION above), so a large
-- photo library keeps taking writes (scans, edits) while they build. The DROP
-- first makes a re-run after an interrupted build start clean: a failed
-- concurrent build leaves an INVALID index behind under the same name.

-- +goose StatementBegin
DROP INDEX CONCURRENTLY IF EXISTS public.idx_media_items_lib_type_taken_desc;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE INDEX CONCURRENTLY idx_media_items_lib_type_taken_desc ON public.media_items
    USING btree (library_id, type, originally_available_at DESC NULLS LAST, created_at DESC, id)
    WHERE deleted_at IS NULL AND type IN ('photo', 'home_video');
-- +goose StatementEnd

-- +goose StatementBegin
DROP INDEX CONCURRENTLY IF EXISTS public.idx_media_items_lib_type_taken_asc;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE INDEX CONCURRENTLY idx_media_items_lib_type_taken_asc ON public.media_items
    USING btree (library_id, type, originally_available_at ASC NULLS LAST, created_at ASC, id)
    WHERE deleted_at IS NULL AND type IN ('photo', 'home_video');
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP INDEX CONCURRENTLY IF EXISTS public.idx_media_items_lib_type_taken_asc;
-- +goose StatementEnd

-- +goose StatementBegin
DROP INDEX CONCURRENTLY IF EXISTS public.idx_media_items_lib_type_taken_desc;
-- +goose StatementEnd
