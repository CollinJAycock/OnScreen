-- name: ListOwnedEpisodeCountsByShowTMDB :many
-- Season-level TV requests (migration 00028): how many distinct episodes of
-- each season the library holds for the shows with these TMDB ids, counting
-- only episodes with a file on disk. A show present in several libraries (or
-- an episode with several versions) counts each season/episode number once.
-- Episodes hang off a season row (show → season → episode); flat-layout
-- episodes with no season row name no season and are not counted. A
-- multi-episode file (index..index_end, migration 00044) holds every episode
-- in its range.
--
-- Scoped like ListMediaItemsByTMDBIDs: library_ids / max_rating_rank are the
-- caller's grants and rating ceiling (checked on the show), NULL = admin /
-- unrestricted (the fulfilment reconciler passes NULL for both). A linked
-- server's episodes count only for a caller whose grants include them: they
-- don't fulfil a request.
SELECT sh.tmdb_id::int AS tmdb_id,
       se.index::int AS season_number,
       COUNT(DISTINCT n.episode_number)::int AS episode_count
FROM media_items sh
JOIN media_items se
  ON se.parent_id = sh.id AND se.type = 'season' AND se.deleted_at IS NULL
JOIN media_items e
  ON e.parent_id = se.id AND e.type = 'episode' AND e.deleted_at IS NULL
CROSS JOIN LATERAL generate_series(e.index, GREATEST(e.index, COALESCE(e.index_end, e.index))) AS n(episode_number)
WHERE sh.type = 'show'
  AND sh.parent_id IS NULL
  AND sh.deleted_at IS NULL
  AND sh.tmdb_id = ANY(sqlc.arg('tmdb_ids')::int[])
  AND se.index IS NOT NULL
  AND e.index IS NOT NULL
  AND EXISTS (
      SELECT 1 FROM media_files f
      WHERE f.media_item_id = e.id AND f.status = 'active'
  )
  AND CASE WHEN sqlc.narg('library_ids')::uuid[] IS NULL
           THEN sh.library_id NOT IN (SELECT ll.id FROM libraries ll WHERE ll.link_id IS NOT NULL)
           ELSE sh.library_id = ANY(sqlc.narg('library_ids')::uuid[]) END
  AND (sqlc.narg('max_rating_rank')::int IS NULL
       OR content_rating_rank(sh.content_rating) <= sqlc.narg('max_rating_rank')::int)
  AND media_item_labels_permitted(sh.labels, sh.parent_id, sqlc.narg('blocked_labels')::text[], sqlc.narg('allowed_labels')::text[])
GROUP BY sh.tmdb_id, se.index
ORDER BY sh.tmdb_id, se.index;

-- name: MarkMediaRequestSeasonAvailable :execrows
-- Records one requested season as complete. Conditional on the season not
-- being recorded yet (and the request still in flight), so of any number of
-- concurrent reconciles that see the season complete exactly one gets
-- rows=1 — and only that one sends the "season now available" notice.
-- updated_at is left alone: it stays the time of the last status change.
UPDATE media_requests
SET seasons_available = (
        SELECT array_agg(s ORDER BY s)
        FROM unnest(array_append(seasons_available, @season::int)) AS s
    )
WHERE id = @id
  AND status IN ('approved', 'downloading', 'failed')
  AND NOT (@season::int = ANY(seasons_available));
