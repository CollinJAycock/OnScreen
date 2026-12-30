-- name: ListIntroMarkersByMedia :many
-- Returns all markers (intro + credits) for a given media item. The player
-- calls this on item load so it can show Skip Intro / Skip Credits at the
-- right times.
SELECT id, media_item_id, kind, start_ms, end_ms, source, created_at, updated_at
FROM intro_markers
WHERE media_item_id = $1
ORDER BY start_ms;

-- name: ListIntroMarkersBySeason :many
-- Bulk lookup used by the detector so it can skip episodes that already
-- have a manual marker (manual > auto, never overwrite).
SELECT im.id, im.media_item_id, im.kind, im.start_ms, im.end_ms,
       im.source, im.created_at, im.updated_at
FROM intro_markers im
JOIN media_items ep ON ep.id = im.media_item_id
WHERE ep.parent_id = $1;

-- name: UpsertIntroMarker :one
-- Replaces any prior marker of the same (media_item_id, kind). Callers
-- must enforce the manual-wins-over-auto rule above this query.
INSERT INTO intro_markers (media_item_id, kind, start_ms, end_ms, source)
VALUES ($1, $2, $3, $4, $5)
ON CONFLICT (media_item_id, kind) DO UPDATE
SET start_ms = EXCLUDED.start_ms,
    end_ms = EXCLUDED.end_ms,
    source = EXCLUDED.source,
    updated_at = NOW()
RETURNING id, media_item_id, kind, start_ms, end_ms, source, created_at, updated_at;

-- name: DeleteIntroMarker :exec
DELETE FROM intro_markers
WHERE media_item_id = $1 AND kind = $2;

-- name: DeleteIntroMarkersByMedia :exec
DELETE FROM intro_markers WHERE media_item_id = $1;

-- name: DeleteAutoIntroMarker :exec
-- Drops an auto-detected marker that detection found stale (the episode's
-- file was replaced and the new one showed no such region). Manual and
-- chapter markers are never touched, even one set since the detector read
-- the season.
DELETE FROM intro_markers
WHERE media_item_id = $1 AND kind = $2 AND source = 'auto';

-- name: GetIntroMarkerSource :one
-- Used by the auto-detector to check "is there already a manual marker
-- here?" before overwriting.
SELECT source FROM intro_markers
WHERE media_item_id = $1 AND kind = $2;

-- name: ListSeasonsNeedingIntroDetection :many
-- Seasons with at least one file-bearing, non-deleted episode that still
-- lacks an intro marker (any source), or whose file was replaced since
-- detection last examined it while it still carries auto-detected markers
-- (found in the old file, so stale), with their current episode file set
-- (intro_season_file_set, migration 00074). DetectLibrary scopes its pass to
-- these so a full-library scan doesn't re-fingerprint the tens of thousands
-- of episodes already marked.
--
-- Unless force is set, a season whose last attempt saw the same file set is
-- left out: a season where detection legitimately found no intro (or
-- Season 0, specials) is not re-decoded on every pass, only once its files
-- change. The admin re-run sets force.
WITH candidates AS (
    SELECT DISTINCT s.id
    FROM media_items s
    JOIN media_items ep ON ep.parent_id = s.id AND ep.deleted_at IS NULL
    JOIN media_files mf ON mf.media_item_id = ep.id AND mf.status = 'active'
    WHERE s.library_id = @library_id
      AND s.type = 'season'
      AND s.deleted_at IS NULL
      AND s.library_id NOT IN (SELECT ll.id FROM libraries ll WHERE ll.link_id IS NOT NULL)
      AND (
        NOT EXISTS (
          SELECT 1 FROM intro_markers im
          WHERE im.media_item_id = ep.id AND im.kind = 'intro'
        )
        OR (
          EXISTS (
            SELECT 1 FROM intro_detection_episode_attempts a
            WHERE a.episode_id = ep.id
              AND (a.file_id, a.file_size, a.file_hash)
                  IS DISTINCT FROM (mf.id, mf.file_size, COALESCE(mf.file_hash, ''))
          )
          AND EXISTS (
            SELECT 1 FROM intro_markers im
            WHERE im.media_item_id = ep.id AND im.source = 'auto'
          )
        )
      )
),
current_sets AS (
    SELECT c.id, intro_season_file_set(c.id)::text AS file_set
    FROM candidates c
)
SELECT cs.id, cs.file_set
FROM current_sets cs
LEFT JOIN intro_detection_season_attempts a ON a.season_id = cs.id
WHERE @force::boolean
   OR a.file_set IS DISTINCT FROM cs.file_set
ORDER BY cs.id;

-- name: GetIntroSeasonFileSet :one
-- The season's current episode file set (see intro_season_file_set).
SELECT intro_season_file_set(@season_id::uuid)::text AS file_set;

-- name: UpsertIntroSeasonAttempt :exec
-- Records that intro detection ran for the season with this file set.
INSERT INTO intro_detection_season_attempts (season_id, file_set, attempted_at)
VALUES (@season_id, @file_set, NOW())
ON CONFLICT (season_id) DO UPDATE
SET file_set = EXCLUDED.file_set,
    attempted_at = EXCLUDED.attempted_at;

-- name: ListIntroEpisodeAttemptsBySeason :many
-- The file each episode of the season was last examined with.
SELECT a.episode_id, a.file_id, a.file_size, a.file_hash
FROM intro_detection_episode_attempts a
JOIN media_items ep ON ep.id = a.episode_id
WHERE ep.parent_id = @season_id;

-- name: UpsertIntroEpisodeAttempt :exec
-- Records that intro/credits detection examined the episode with this file.
INSERT INTO intro_detection_episode_attempts (episode_id, file_id, file_size, file_hash, attempted_at)
VALUES (@episode_id, @file_id, @file_size, @file_hash, NOW())
ON CONFLICT (episode_id) DO UPDATE
SET file_id = EXCLUDED.file_id,
    file_size = EXCLUDED.file_size,
    file_hash = EXCLUDED.file_hash,
    attempted_at = EXCLUDED.attempted_at;
