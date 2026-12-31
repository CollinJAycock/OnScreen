-- What outposts keep on their disks (docs/outposts-design.md, section 5). Used by
-- internal/linkshare.

-- ── On the main server ───────────────────────────────────────────────────────

-- name: ListOutpostTerms :many
-- What the admin set for each outpost, and what it last said about itself.
SELECT k.id AS link_id, COALESCE(o.lock_days, 60)::int AS lock_days, COALESCE(o.report, '{}')::jsonb AS report, o.reported_at,
       COALESCE((SELECT array_agg(w.library_id ORDER BY w.library_id) FROM outpost_withheld w WHERE w.link_id = k.id), '{}')::uuid[] AS withheld
FROM links k LEFT JOIN outposts o ON o.link_id = k.id
WHERE k.kind = 'outpost' AND k.status <> 'ended' AND (sqlc.narg(link_id)::uuid IS NULL OR k.id = sqlc.narg(link_id)::uuid);

-- name: SetOutpostLock :exec
INSERT INTO outposts (link_id, lock_days) VALUES (sqlc.arg(link_id), sqlc.arg(lock_days))
ON CONFLICT (link_id) DO UPDATE SET lock_days = EXCLUDED.lock_days;

-- name: SaveOutpostReport :exec
INSERT INTO outposts (link_id, report, reported_at) VALUES (sqlc.arg(link_id), sqlc.arg(report)::jsonb, now())
ON CONFLICT (link_id) DO UPDATE SET report = EXCLUDED.report, reported_at = EXCLUDED.reported_at;

-- name: SetOutpostWithheld :exec
WITH gone AS (
    DELETE FROM outpost_withheld w WHERE w.link_id = sqlc.arg(link_id) AND NOT (w.library_id = ANY (sqlc.arg(libraries)::uuid[]))
)
INSERT INTO outpost_withheld (link_id, library_id)
SELECT sqlc.arg(link_id)::uuid, l.id FROM libraries l WHERE l.id = ANY (sqlc.arg(libraries)::uuid[]) AND l.link_id IS NULL
ON CONFLICT DO NOTHING;

-- name: ListOutpostsOf :many
-- The outposts that somebody, or the account their profile belongs to, is on.
SELECT k.id, COALESCE(NULLIF(k.label, ''), k.peer_name)::text AS name
FROM links k JOIN link_accounts a ON a.link_id = k.id JOIN users u ON u.id = a.user_id OR u.parent_user_id = a.user_id
WHERE u.id = sqlc.arg(user_id) AND k.kind = 'outpost' AND k.status = 'active'
ORDER BY 2, k.id;

-- name: ListOutpostPins :many
-- The newest first: that is what somebody wants to have there now.
SELECT p.* FROM outpost_pins p
WHERE p.link_id = sqlc.arg(link_id) AND (sqlc.narg(user_id)::uuid IS NULL OR p.user_id = sqlc.narg(user_id)::uuid)
ORDER BY p.created_at DESC, p.item_id, p.collection_id;

-- name: CountOutpostPins :one
SELECT count(*) FROM outpost_pins WHERE link_id = sqlc.arg(link_id) AND user_id = sqlc.arg(user_id);

-- name: PinOnOutpost :exec
-- The caller has checked that they may see it, and live there.
INSERT INTO outpost_pins (link_id, user_id, item_id, collection_id)
VALUES (sqlc.arg(link_id), sqlc.arg(user_id), sqlc.narg(item_id), sqlc.narg(collection_id))
ON CONFLICT DO NOTHING;

-- name: UnpinOnOutpost :exec
DELETE FROM outpost_pins
WHERE link_id = sqlc.arg(link_id) AND user_id = sqlc.arg(user_id)
  AND item_id IS NOT DISTINCT FROM sqlc.narg(item_id)::uuid AND collection_id IS NOT DISTINCT FROM sqlc.narg(collection_id)::uuid;

-- name: ListOutpostNews :many
SELECT n.user_id, n.library_id FROM outpost_news n
WHERE n.link_id = sqlc.arg(link_id) AND (sqlc.narg(user_id)::uuid IS NULL OR n.user_id = sqlc.narg(user_id)::uuid)
ORDER BY n.user_id, n.library_id;

-- name: AddOutpostNews :exec
INSERT INTO outpost_news (link_id, user_id, library_id)
SELECT sqlc.arg(link_id), sqlc.arg(user_id), l.id FROM libraries l WHERE l.id = sqlc.arg(library_id) AND l.deleted_at IS NULL AND l.link_id IS NULL
ON CONFLICT DO NOTHING;

-- name: DropOutpostNews :exec
DELETE FROM outpost_news WHERE link_id = sqlc.arg(link_id) AND user_id = sqlc.arg(user_id) AND library_id = sqlc.arg(library_id);

-- name: ListPlayableUnder :many
-- What plays among these titles and under them, in the order of the ids and then the
-- order it is watched in. Specials come after the seasons.
WITH asked AS (
    SELECT t.id, t.ord FROM unnest(sqlc.arg(ids)::uuid[]) WITH ORDINALITY AS t (id, ord)
), tree AS (
    SELECT a.ord, mi.id, mi.type, 0 AS outer_place, 0 AS inner_place, 0 AS disc
    FROM asked a JOIN media_items mi ON mi.id = a.id AND mi.deleted_at IS NULL
    UNION ALL
    SELECT a.ord, c.id, c.type, 0, COALESCE(c.index, 999999), COALESCE(c.disc_number, 1)
    FROM asked a JOIN media_items p ON p.id = a.id AND p.deleted_at IS NULL
    JOIN media_items c ON c.parent_id = p.id AND c.deleted_at IS NULL
    UNION ALL
    SELECT a.ord, g.id, g.type, COALESCE(NULLIF(c.index, 0), 999999), COALESCE(g.index, 999999), COALESCE(g.disc_number, 1)
    FROM asked a JOIN media_items p ON p.id = a.id AND p.deleted_at IS NULL
    JOIN media_items c ON c.parent_id = p.id AND c.deleted_at IS NULL
    JOIN media_items g ON g.parent_id = c.id AND g.deleted_at IS NULL
)
SELECT tree.ord::int AS place, tree.id
FROM tree
WHERE tree.type IN ('movie', 'episode', 'track', 'music_video')
  AND EXISTS (SELECT 1 FROM media_files f WHERE f.media_item_id = tree.id AND f.status = 'active')
ORDER BY tree.ord, tree.outer_place, tree.disc, tree.inner_place, tree.id
LIMIT sqlc.arg(most)::int;

-- name: ListPlaylistTitles :many
-- The titles of a playlist, for its owner or, when it has none, for everybody.
SELECT ci.media_item_id FROM collection_items ci JOIN collections c ON c.id = ci.collection_id
WHERE c.id = sqlc.arg(id) AND c.type = 'playlist' AND (c.user_id IS NULL OR c.user_id = sqlc.arg(user_id)::uuid)
ORDER BY ci.position, ci.id LIMIT sqlc.arg(most)::int;

-- name: ListEpisodesAhead :many
-- For each of these, an episode or a show, the next episodes that somebody hasn't
-- watched: after that episode, or from the beginning of the show. The order is the one
-- of ListNextUp: season, then number, and specials only when there is nothing else.
WITH asked AS (
    SELECT t.id, t.ord FROM unnest(sqlc.arg(ids)::uuid[]) WITH ORDINALITY AS t (id, ord)
), start AS (
    SELECT a.ord, se.parent_id AS show_id, COALESCE(se.index, 999999) AS season_key, COALESCE(GREATEST(e.index, e.index_end), 999999) AS episode_key
    FROM asked a JOIN media_items e ON e.id = a.id AND e.type = 'episode' JOIN media_items se ON se.id = e.parent_id AND se.type = 'season'
    UNION ALL
    SELECT a.ord, sh.id, -1, -1 FROM asked a JOIN media_items sh ON sh.id = a.id AND sh.type = 'show'
)
SELECT start.ord::int AS place, nx.id
FROM start
CROSS JOIN LATERAL (
    SELECT e.id, se.index AS season, e.index AS episode
    FROM media_items se
    JOIN media_items e ON e.parent_id = se.id AND e.type = 'episode' AND e.deleted_at IS NULL
    LEFT JOIN user_watch_state ws ON ws.user_id = sqlc.arg(user_id)::uuid AND ws.media_id = e.id
    WHERE se.parent_id = start.show_id AND se.type = 'season' AND se.deleted_at IS NULL
      AND (COALESCE(se.index, 999999), COALESCE(e.index, 999999)) > (start.season_key, start.episode_key)
      AND COALESCE(ws.status, 'unwatched') <> 'watched'
      AND (COALESCE(se.index, -1) <> 0
           OR NOT EXISTS (SELECT 1 FROM media_items rs WHERE rs.parent_id = start.show_id AND rs.type = 'season'
                             AND rs.deleted_at IS NULL AND COALESCE(rs.index, -1) <> 0))
      AND EXISTS (SELECT 1 FROM media_files f WHERE f.media_item_id = e.id AND f.status = 'active')
    ORDER BY COALESCE(se.index, 999999), COALESCE(e.index, 999999), e.sort_title, e.id
    LIMIT sqlc.arg(each)::int
) nx
ORDER BY start.ord, COALESCE(nx.season, 999999), COALESCE(nx.episode, 999999), nx.id;

-- name: ListNewInLibraries :many
-- The newest films and episodes of each of these libraries that somebody hasn't
-- watched.
SELECT nx.id FROM unnest(sqlc.arg(libraries)::uuid[]) WITH ORDINALITY AS l (id, ord)
CROSS JOIN LATERAL (
    SELECT mi.id, mi.created_at FROM media_items mi
    WHERE mi.library_id = l.id AND mi.type IN ('movie', 'episode') AND mi.deleted_at IS NULL
      AND NOT EXISTS (SELECT 1 FROM user_watch_state ws WHERE ws.user_id = sqlc.arg(user_id)::uuid AND ws.media_id = mi.id AND ws.status = 'watched')
      AND EXISTS (SELECT 1 FROM media_files f WHERE f.media_item_id = mi.id AND f.status = 'active')
    ORDER BY mi.created_at DESC, mi.id LIMIT sqlc.arg(each)::int
) nx
ORDER BY nx.created_at DESC, nx.id;

-- name: ListToKeep :many
-- Which of these titles an outpost may keep, and a number that is another one when a
-- file, a subtitle or the seek pictures change. Only for ids that came out of
-- ListSharedItems. watched: one of these people has, and none is in the middle of it.
SELECT mi.id, mi.type,
       hashtextextended(concat_ws('|', sqlc.arg(salt)::text, mi.id,
           (SELECT string_agg(ROW(f.id, f.file_size, f.file_hash, f.container)::text, '|' ORDER BY f.id)
              FROM media_files f WHERE f.media_item_id = mi.id AND f.status = 'active'),
           (SELECT string_agg(ROW(s.id, s.language, s.title, s.forced, s.sdh, s.source, s.storage_path, s.offset_ms)::text, '|' ORDER BY s.id)
              FROM media_files f JOIN external_subtitles s ON s.file_id = f.id WHERE f.media_item_id = mi.id AND f.status = 'active'),
           (SELECT string_agg(ROW(o.file_id, o.stream_index, o.offset_ms)::text, '|' ORDER BY o.file_id, o.stream_index)
              FROM media_files f JOIN subtitle_stream_offsets o ON o.file_id = f.id WHERE f.media_item_id = mi.id AND f.status = 'active'),
           (SELECT ROW(t.file_id, t.sprite_count, t.chapter_thumb_count, t.generated_at)::text
              FROM trickplay_status t WHERE t.item_id = mi.id AND t.status = 'done')
       ), 0)::bigint AS hash,
       (EXISTS (SELECT 1 FROM user_watch_state w WHERE w.media_id = mi.id AND w.user_id = ANY (sqlc.arg(people)::uuid[]) AND w.status = 'watched')
        AND NOT EXISTS (SELECT 1 FROM user_watch_state w WHERE w.media_id = mi.id AND w.user_id = ANY (sqlc.arg(people)::uuid[]) AND w.resumable))::bool AS watched
FROM media_items mi
WHERE mi.id = ANY (sqlc.arg(ids)::uuid[])
  AND NOT EXISTS (SELECT 1 FROM outpost_withheld h WHERE h.link_id = sqlc.arg(link_id) AND h.library_id = mi.library_id);

-- name: ListAwayTitles :many
-- Which of these titles are only gone for now: their files are missing, and may be back
-- with their drive. An outpost keeps its copies until this server gives them up.
SELECT mi.id FROM media_items mi
JOIN libraries l ON l.id = mi.library_id AND l.deleted_at IS NULL AND l.link_id IS NULL
WHERE mi.id = ANY (sqlc.arg(ids)::uuid[])
  AND EXISTS (SELECT 1 FROM link_viewers v WHERE v.link_id = sqlc.arg(link_id) AND v.library_id = l.id)
  AND NOT EXISTS (SELECT 1 FROM outpost_withheld h WHERE h.link_id = sqlc.arg(link_id) AND h.library_id = l.id)
  AND EXISTS (SELECT 1 FROM media_files f WHERE f.media_item_id = mi.id AND f.status = 'missing')
  AND NOT EXISTS (SELECT 1 FROM media_files f WHERE f.media_item_id = mi.id AND f.status = 'active');

-- name: GetFilesToKeep :many
-- Where the files of a title are, for sending them. Paths never leave this server.
-- probed: the scan found media in it.
SELECT id, media_item_id, file_path, file_size, file_hash,
       (video_codec IS NOT NULL OR audio_codec IS NOT NULL OR resolution_w IS NOT NULL)::bool AS probed
FROM media_files WHERE media_item_id = sqlc.arg(item_id) AND status = 'active' ORDER BY id;

-- name: GetFileToKeep :one
SELECT id, media_item_id, file_path, file_size, file_hash,
       (video_codec IS NOT NULL OR audio_codec IS NOT NULL OR resolution_w IS NOT NULL)::bool AS probed
FROM media_files WHERE id = $1 AND status = 'active';

-- ── On the outpost ───────────────────────────────────────────────────────────

-- name: GetOutpostBox :one
SELECT * FROM outpost_box;

-- name: SetOutpostRules :exec
-- What the caretaker may set.
UPDATE outpost_box SET limit_bytes = sqlc.narg(limit_bytes), from_minute = sqlc.narg(from_minute), until_minute = sqlc.narg(until_minute), kbps = sqlc.narg(kbps);

-- name: SetOutpostDisk :exec
UPDATE outpost_box SET disk_id = sqlc.arg(disk_id);

-- name: SetOutpostSpeed :exec
UPDATE outpost_box SET speed = sqlc.arg(speed)::jsonb;

-- name: SaveOutpostContact :exec
UPDATE outpost_box SET contact_at = sqlc.arg(contact_at), away_seconds = sqlc.arg(away_seconds);

-- name: SetOutpostLockDays :exec
UPDATE outpost_box SET lock_days = sqlc.arg(lock_days)::int WHERE lock_days <> sqlc.arg(lock_days)::int;

-- name: ResetOutpostBox :exec
-- It has no main server any more: the next one starts afresh.
UPDATE outpost_box SET lock_days = 60, contact_at = NULL, away_seconds = 0, limit_bytes = NULL, from_minute = NULL, until_minute = NULL, kbps = NULL,
    history_sent = 0, history_heard = 0, history_repeat = 0;

-- name: ClearOutpostWanted :exec
DELETE FROM outpost_wanted WHERE user_id = $1;

-- name: AddOutpostWanted :exec
INSERT INTO outpost_wanted (user_id, place, item_id, why)
SELECT sqlc.arg(user_id)::uuid, (t.ord - 1)::int, t.id, w.why
FROM unnest(sqlc.arg(items)::uuid[]) WITH ORDINALITY AS t (id, ord)
JOIN unnest(sqlc.arg(why)::text[]) WITH ORDINALITY AS w (why, ord) ON w.ord = t.ord
WHERE EXISTS (SELECT 1 FROM outpost_people p WHERE p.user_id = sqlc.arg(user_id)::uuid);

-- name: ListOutpostWanted :many
-- Only titles that are here, and that this person may (still) see.
SELECT w.user_id, w.item_id, w.why, mi.library_id
FROM outpost_wanted w
JOIN users u ON u.id = w.user_id
JOIN media_items mi ON mi.id = w.item_id AND mi.deleted_at IS NULL
WHERE mi.labels @> ARRAY['for:' || w.user_id::text]
ORDER BY u.parent_user_id NULLS FIRST, u.username, w.place;

-- name: ListFilesOfTitles :many
SELECT id, media_item_id, file_path, file_size, container, video_codec, audio_codec, resolution_w, resolution_h, bitrate, hdr_type, frame_rate,
       audio_streams, subtitle_streams, duration_ms, video_bit_depth, dv_profile, edition, part_index, video_profile, video_level
FROM media_files WHERE media_item_id = ANY (sqlc.arg(titles)::uuid[]) AND status = 'active'
ORDER BY media_item_id, (resolution_w * resolution_h * COALESCE(bitrate, 0)) DESC, id;

-- name: ListOutpostTitles :many
-- here: it plays from the disk. gone: it isn't in the catalog (right now).
SELECT t.*, mi.library_id,
       COALESCE((SELECT sum(f.size) FROM outpost_files f WHERE f.item_id = t.item_id), 0)::bigint AS size,
       COALESCE((SELECT sum(f.done) FROM outpost_files f WHERE f.item_id = t.item_id), 0)::bigint AS done,
       EXISTS (SELECT 1 FROM outpost_here h WHERE h.item_id = t.item_id) AS here,
       (l.id IS NULL)::bool AS gone
FROM outpost_titles t
LEFT JOIN media_items mi ON mi.id = t.item_id AND mi.deleted_at IS NULL
LEFT JOIN libraries l ON l.id = mi.library_id AND l.deleted_at IS NULL
ORDER BY t.kept_at NULLS LAST, t.item_id;

-- name: ListOutpostFiles :many
SELECT * FROM outpost_files WHERE item_id = $1 ORDER BY file_id;

-- name: BeginOutpostTitle :exec
INSERT INTO outpost_titles (item_id, remote_id) VALUES (sqlc.arg(item_id), sqlc.arg(remote_id)) ON CONFLICT DO NOTHING;

-- name: SetLatestOutpostTag :exec
UPDATE outpost_titles SET latest_tag = sqlc.arg(tag), watched = sqlc.arg(watched)
WHERE item_id = sqlc.arg(item_id) AND (latest_tag, watched) IS DISTINCT FROM (sqlc.arg(tag), sqlc.arg(watched));

-- name: PutOutpostFile :exec
-- done starts again when it is another file than before. A file that was only touched on
-- the main server has another tag, and the same hash.
INSERT INTO outpost_files (file_id, item_id, remote_id, path, size, tag, hash)
VALUES (sqlc.arg(file_id), sqlc.arg(item_id), sqlc.arg(remote_id), sqlc.arg(path), sqlc.arg(size), sqlc.arg(tag), sqlc.arg(hash))
ON CONFLICT (file_id) DO UPDATE SET item_id = EXCLUDED.item_id, remote_id = EXCLUDED.remote_id, path = EXCLUDED.path, size = EXCLUDED.size, tag = EXCLUDED.tag, hash = EXCLUDED.hash,
    done = CASE WHEN outpost_files.size = EXCLUDED.size AND outpost_files.path = EXCLUDED.path
                 AND (outpost_files.tag = EXCLUDED.tag OR outpost_files.done = outpost_files.size AND outpost_files.hash = EXCLUDED.hash)
                THEN outpost_files.done ELSE 0 END;

-- name: SetOutpostFileDone :exec
UPDATE outpost_files SET done = sqlc.arg(done) WHERE file_id = sqlc.arg(file_id);

-- name: DropOutpostFiles :many
-- All but these, and the ones that play right now if they are to stay.
DELETE FROM outpost_files WHERE item_id = sqlc.arg(item_id) AND NOT (file_id = ANY (sqlc.arg(keep)::uuid[])) AND (NOT used OR NOT sqlc.arg(keep_used)::bool)
RETURNING path;

-- name: UseOutpostFiles :execrows
-- From here on the title plays from the disk, with these files.
WITH now_used AS (
    UPDATE outpost_files f SET used = true WHERE f.item_id = sqlc.arg(item_id) AND f.file_id = ANY (sqlc.arg(files)::uuid[]) AND f.done = f.size
    RETURNING f.file_id, f.item_id, f.path, f.size
)
UPDATE media_files m SET file_path = n.path, integrity_status = 'unchecked', integrity_checked_at = NULL, integrity_detail = NULL
FROM now_used n WHERE n.file_id = m.id AND m.media_item_id = n.item_id AND m.file_size = n.size;

-- name: LeaveOutpostFiles :exec
-- And from here on it doesn't.
WITH left_alone AS (
    UPDATE outpost_files f SET used = false WHERE f.item_id = sqlc.arg(item_id) AND f.used RETURNING f.file_id, f.remote_id
)
UPDATE media_files m SET file_path = 'link://' || l.link_id || '/' || f.remote_id, file_hash = NULL
FROM left_alone f, libraries l, media_items mi
WHERE f.file_id = m.id AND mi.id = m.media_item_id AND l.id = mi.library_id AND l.link_id IS NOT NULL;

-- name: MarkOutpostTitleKept :exec
UPDATE outpost_titles SET kept = true, tag = sqlc.arg(tag), latest_tag = sqlc.arg(tag), problem = '', tries = 0, retry_at = NULL, kept_at = COALESCE(kept_at, now()) WHERE item_id = sqlc.arg(item_id);

-- name: UnmarkOutpostTitle :exec
UPDATE outpost_titles SET kept = false WHERE item_id = $1;

-- name: FailOutpostTitle :exec
-- It is tried again: after a minute, and then less and less often.
UPDATE outpost_titles SET problem = sqlc.arg(problem), tries = tries + 1,
    retry_at = now() + LEAST(interval '1 minute' * power(2, LEAST(tries, 10)), interval '6 hours')
WHERE item_id = sqlc.arg(item_id);

-- name: RetryOutpostTitles :exec
UPDATE outpost_titles SET retry_at = NULL, tries = 0 WHERE retry_at IS NOT NULL;

-- name: DropAllOutpostTitles :exec
-- The disk is another one: nothing that was kept is there.
WITH back AS (
    UPDATE media_files m SET file_path = 'link://' || l.link_id || '/' || f.remote_id, file_hash = NULL
    FROM outpost_files f, libraries l, media_items mi
    WHERE f.file_id = m.id AND mi.id = m.media_item_id AND l.id = mi.library_id AND l.link_id IS NOT NULL
)
DELETE FROM outpost_titles;

-- name: ListOutpostPaths :many
SELECT file_id, item_id, path, size, done, used FROM outpost_files ORDER BY item_id, file_id;

-- name: DropOutpostTitle :exec
DELETE FROM outpost_titles WHERE item_id = $1;

-- name: DropKeptSubtitles :exec
WITH offsets AS (DELETE FROM subtitle_stream_offsets o USING media_files m WHERE m.id = o.file_id AND m.media_item_id = sqlc.arg(item_id))
DELETE FROM external_subtitles s USING media_files m WHERE m.id = s.file_id AND m.media_item_id = sqlc.arg(item_id);

-- name: AddKeptSubtitle :exec
INSERT INTO external_subtitles (id, file_id, language, title, forced, sdh, source, source_id, storage_path, offset_ms)
VALUES (sqlc.arg(id), sqlc.arg(file_id), sqlc.arg(language), sqlc.narg(title), sqlc.arg(forced), sqlc.arg(sdh), sqlc.arg(source), sqlc.narg(source_id), sqlc.arg(storage_path), sqlc.arg(offset_ms));

-- name: PutKeptThumbs :exec
INSERT INTO trickplay_status (item_id, file_id, status, sprite_count, interval_sec, thumb_width, thumb_height, grid_cols, grid_rows, chapter_thumb_count, last_attempted_at, generated_at)
VALUES (sqlc.arg(item_id), sqlc.arg(file_id), 'done', sqlc.arg(sprite_count), sqlc.arg(interval_sec), sqlc.arg(thumb_width), sqlc.arg(thumb_height),
        sqlc.arg(grid_cols), sqlc.arg(grid_rows), sqlc.arg(chapter_thumb_count)::int, now(), now())
ON CONFLICT (item_id) DO UPDATE SET file_id = EXCLUDED.file_id, status = 'done', sprite_count = EXCLUDED.sprite_count, interval_sec = EXCLUDED.interval_sec,
    thumb_width = EXCLUDED.thumb_width, thumb_height = EXCLUDED.thumb_height, grid_cols = EXCLUDED.grid_cols, grid_rows = EXCLUDED.grid_rows,
    chapter_thumb_count = EXCLUDED.chapter_thumb_count, generated_at = now(), last_error = NULL;

-- name: LabelAway :execrows
-- Every title that isn't kept has the label 'away', which hides it while the main
-- server can't be reached. A show, season, artist or album has it when nothing in it
-- is kept: a label also hides what is under it.
WITH here AS (
    SELECT h.item_id AS id FROM outpost_here h
), up AS (
    SELECT id FROM here
    UNION SELECT p.parent_id FROM here JOIN media_items p ON p.id = here.id
    UNION SELECT g.parent_id FROM here JOIN media_items p ON p.id = here.id JOIN media_items g ON g.id = p.parent_id
)
UPDATE media_items mi
SET labels = CASE WHEN mi.labels @> ARRAY['away'] THEN array_remove(mi.labels, 'away') ELSE array_append(mi.labels, 'away') END
FROM libraries l
WHERE l.id = mi.library_id AND l.link_id IS NOT NULL
  AND (mi.labels @> ARRAY['away']) = (mi.id IN (SELECT up.id FROM up WHERE up.id IS NOT NULL));

-- name: IsKept :one
-- Whether a title, or a file, plays from this outpost's disk.
SELECT EXISTS (
    SELECT 1 FROM outpost_here h WHERE h.item_id = sqlc.arg(id)
    UNION ALL
    SELECT 1 FROM outpost_files f JOIN outpost_here h ON h.item_id = f.item_id WHERE f.file_id = sqlc.arg(id) AND f.used)::bool;

-- name: ListArtOfTitles :many
-- The pictures that these titles are shown with: their own, and those of what they
-- are in.
WITH t AS (
    SELECT mi.id, mi.parent_id FROM media_items mi WHERE mi.id = ANY (sqlc.arg(titles)::uuid[])
), up AS (
    SELECT id FROM t UNION SELECT parent_id FROM t UNION SELECT p.parent_id FROM t JOIN media_items p ON p.id = t.parent_id
)
SELECT mi.id, mi.poster_path, mi.fanart_path, mi.thumb_path, mi.logo_path, mi.banner_path, mi.disc_art_path
FROM up JOIN media_items mi ON mi.id = up.id;

-- name: SawOutpostDevice :exec
-- Anybody who is signed in can call themselves something new, so there is an end to it.
INSERT INTO outpost_devices (platform, name, address, caps)
SELECT sqlc.arg(platform)::text, sqlc.arg(name)::text, sqlc.arg(address)::text, sqlc.arg(caps)::text
WHERE (SELECT count(*) FROM outpost_devices) < 200
   OR EXISTS (SELECT 1 FROM outpost_devices d WHERE d.platform = sqlc.arg(platform)::text AND d.name = sqlc.arg(name)::text AND d.address = sqlc.arg(address)::text)
ON CONFLICT (platform, name, address) DO UPDATE SET caps = EXCLUDED.caps, seen_at = now();

-- name: ListOutpostDevices :many
SELECT * FROM outpost_devices WHERE seen_at > now() - interval '60 days' ORDER BY COALESCE(NULLIF(label, ''), name), address, id LIMIT 50;

-- name: LabelOutpostDevice :execrows
UPDATE outpost_devices SET label = sqlc.arg(label) WHERE id = sqlc.arg(id);

-- name: ForgetOutpostDevice :execrows
DELETE FROM outpost_devices WHERE id = $1;

-- name: DropOldOutpostDevices :exec
DELETE FROM outpost_devices WHERE seen_at < now() - interval '60 days';

-- name: DropOutpostWatchLimit :exec
-- A profile without viewing hours of its own goes by those of its account, and shares its
-- time (watchlimit.Store). An empty row would be hours of its own, without any limit.
DELETE FROM user_watch_limit WHERE user_id = $1;

-- name: SetOutpostWatchLimit :exec
-- A child's viewing hours, as the admin set them on the main server.
INSERT INTO user_watch_limit (user_id, daily_limit_minutes, allowed_start_minute, allowed_end_minute)
SELECT u.id, sqlc.narg(daily)::int, sqlc.narg(from_minute)::int, sqlc.narg(until_minute)::int FROM users u WHERE u.id = sqlc.arg(user_id)
ON CONFLICT (user_id) DO UPDATE SET daily_limit_minutes = EXCLUDED.daily_limit_minutes, allowed_start_minute = EXCLUDED.allowed_start_minute,
    allowed_end_minute = EXCLUDED.allowed_end_minute, updated_at = now();

-- name: ListOutpostShelf :many
-- What this outpost keeps or is about to, for its page. A title that the viewer may
-- not see is only counted, and so is one that is gone from the main server for now.
SELECT t.item_id, EXISTS (SELECT 1 FROM outpost_here h WHERE h.item_id = t.item_id) AS kept, t.problem, t.kept_at,
       COALESCE(mi.title, '')::text AS title, COALESCE(mi.type, '')::text AS type, mi.year, mi.index, p.index AS parent_index, COALESCE(g.title, p.title, '')::text AS parent_title,
       (mi.deleted_at IS NULL AND COALESCE(media_item_labels_permitted(mi.labels, mi.parent_id, sqlc.arg(blocked)::text[], sqlc.arg(allowed)::text[]), false) AND mi.id IS NOT NULL)::bool AS visible,
       COALESCE((SELECT sum(f.size) FROM outpost_files f WHERE f.item_id = t.item_id AND (f.used OR NOT t.kept)), 0)::bigint AS size,
       COALESCE((SELECT sum(f.done) FROM outpost_files f WHERE f.item_id = t.item_id), 0)::bigint AS done
FROM outpost_titles t LEFT JOIN media_items mi ON mi.id = t.item_id
LEFT JOIN media_items p ON p.id = mi.parent_id LEFT JOIN media_items g ON g.id = p.parent_id
ORDER BY COALESCE(g.sort_title, p.sort_title, mi.sort_title), p.index NULLS FIRST, mi.index NULLS FIRST, mi.sort_title, t.item_id;

-- name: ListTitlesByID :many
SELECT mi.id, mi.title, mi.type, mi.year, mi.index, p.index AS parent_index, COALESCE(g.title, p.title, '')::text AS parent_title,
       media_item_labels_permitted(mi.labels, mi.parent_id, sqlc.arg(blocked)::text[], sqlc.arg(allowed)::text[]) AS visible
FROM media_items mi LEFT JOIN media_items p ON p.id = mi.parent_id LEFT JOIN media_items g ON g.id = p.parent_id
WHERE mi.id = ANY (sqlc.arg(ids)::uuid[]);

-- name: CountKeptUnder :one
-- How many of what plays under a title, or is that title, is kept.
SELECT count(*)::int AS total, count(h.item_id)::int AS kept
FROM (
    SELECT mi.id FROM media_items mi WHERE mi.id = sqlc.arg(id)
    UNION SELECT c.id FROM media_items c WHERE c.parent_id = sqlc.arg(id)
    UNION SELECT g.id FROM media_items c JOIN media_items g ON g.parent_id = c.id WHERE c.parent_id = sqlc.arg(id)
) x
JOIN media_items mi ON mi.id = x.id AND mi.deleted_at IS NULL AND mi.type IN ('movie', 'episode', 'track', 'music_video')
LEFT JOIN outpost_here h ON h.item_id = mi.id
WHERE media_item_labels_permitted(mi.labels, mi.parent_id, sqlc.arg(blocked)::text[], sqlc.arg(allowed)::text[]);

-- name: GetRemoteID :one
-- What a title is called on the main server.
SELECT i.remote_id, mi.type FROM link_items i JOIN media_items mi ON mi.id = i.item_id WHERE i.item_id = $1;
