-- +goose NO TRANSACTION
-- +goose Up
-- Directory-scan dedupe (ListDuplicateTopLevelItemsIn) looks for the
-- top-level items of one library and type whose normalize_dedupe_title()
-- matches a title the scan touched. With nothing indexed on that key, every
-- directory scan (a watcher event, an *arr import) ran the function's
-- regexp/unaccent ladder over every top-level title of the type in the
-- library to find a handful of rows. This index lets the scope's titles
-- drive the read.
--
-- An expression index rather than a stored generated column: adding a
-- stored column rewrites the whole media_items table (tracks and episodes
-- included) under an exclusive lock, while this builds CONCURRENTLY over the
-- top-level rows only. normalize_dedupe_title() is IMMUTABLE (00001).
--
-- CONCURRENTLY, outside a transaction (NO TRANSACTION above), so scans and
-- edits keep writing while it builds. The DROP first makes a re-run after an
-- interrupted build start clean: a failed concurrent build leaves an INVALID
-- index behind under the same name.

-- +goose StatementBegin
DROP INDEX CONCURRENTLY IF EXISTS public.idx_media_items_dedupe_norm;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE INDEX CONCURRENTLY idx_media_items_dedupe_norm ON public.media_items
    USING btree (library_id, type, public.normalize_dedupe_title(title))
    WHERE parent_id IS NULL AND deleted_at IS NULL;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP INDEX CONCURRENTLY IF EXISTS public.idx_media_items_dedupe_norm;
-- +goose StatementEnd
