-- Linked servers: what this server shares (link_shares), and the copies of
-- what others share with it (libraries.link_id, link_items). Used by
-- internal/linkshare.

-- ── Sharing side ─────────────────────────────────────────────────────────────

-- name: ListLinkShares :many
SELECT * FROM link_shares WHERE link_id = $1 ORDER BY created_at, library_id;

-- name: RenameLinkedLibrary :exec
UPDATE libraries SET name = sqlc.arg(name), updated_at = now() WHERE id = sqlc.arg(id) AND link_id IS NOT NULL;

-- name: LockActiveLink :one
-- Before the shares of a link are replaced: no rows when it has ended. It can't
-- end until they are saved, so nothing is left behind for the next time the two
-- are linked. (Ending one locks the link and then its shares, in that order too.)
SELECT id, kind FROM links WHERE id = $1 AND status = 'active' FOR SHARE;

-- name: DeleteLinkShares :exec
DELETE FROM link_shares WHERE link_id = $1;

-- name: InsertLinkShare :execrows
-- Only ordinary libraries of a type links support. A linked library can't be
-- shared again.
INSERT INTO link_shares (link_id, library_id, max_rating, blocked_labels, direct_only, downloads)
SELECT sqlc.arg(link_id), l.id, sqlc.narg(max_rating)::text, sqlc.arg(blocked_labels)::text[], sqlc.arg(direct_only), sqlc.arg(downloads)
FROM libraries l
WHERE l.id = sqlc.arg(library_id) AND l.deleted_at IS NULL AND l.link_id IS NULL
  AND l.type IN ('movie', 'show', 'anime', 'cartoons', 'music');

-- name: ListShareableLibraries :many
-- This server's own libraries, and what of them one link sees.
SELECT l.id, l.name, l.type, (s.link_id IS NOT NULL)::bool AS shared, s.max_rating, s.blocked_labels,
       COALESCE(s.direct_only, false)::bool AS direct_only, COALESCE(s.downloads, false)::bool AS downloads
FROM libraries l
LEFT JOIN link_shares s ON s.library_id = l.id AND s.link_id = $1
WHERE l.deleted_at IS NULL AND l.link_id IS NULL AND l.type IN ('movie', 'show', 'anime', 'cartoons', 'music')
ORDER BY l.name, l.id;

-- name: ListSharedLibraries :many
-- What a linked server is offered. viewers: for an outpost, who of the household
-- can open the library; empty for another admin's server.
SELECT l.id, l.name, l.type,
       COALESCE(array_agg(v.user_id ORDER BY v.user_id) FILTER (WHERE v.user_id IS NOT NULL), '{}')::uuid[] AS viewers,
       EXISTS (SELECT 1 FROM outpost_withheld w WHERE w.link_id = $1 AND w.library_id = l.id) AS withheld,
       EXISTS (SELECT 1 FROM link_shares s WHERE s.link_id = $1 AND s.library_id = l.id AND s.downloads) AS downloads
FROM link_viewers v
JOIN links k ON k.id = v.link_id AND k.status = 'active'
JOIN libraries l ON l.id = v.library_id AND l.deleted_at IS NULL AND l.link_id IS NULL
WHERE v.link_id = $1
GROUP BY l.id, l.name, l.type
ORDER BY l.name, l.id;

-- name: ListSharedItems :many
-- THE rule for what a linked server may see: every request for a title goes
-- through this query. ids NULL lists a library; otherwise only those titles.
--
--  * the library is shared with this link, and the link is active;
--  * somebody at the other end may see it, by the limits of link_viewers: another
--    admin's server as a whole, or at least one person of an outpost's household;
--  * the title and everything above it exist;
--  * a title that is itself a file has one that is there;
--  * the strictest rating of the title and what it belongs to is within the
--    share's ceiling. What is at the top must have a rating (none counts as
--    the strictest); seasons, episodes and the like go by it when they have
--    none. So nothing is shared from a show that is held back;
--  * neither it nor what it belongs to has a label the share excludes.
--
-- viewers says who of the household may see the title. An outpost gets that and not
-- the rules, so nothing has to be worked out again there. It is empty for another
-- admin's server.
--
-- hash covers everything that is sent, so any change shows up in it. salt is
-- this server's secret: hashes can't be used to check a guess at a path.
WITH seen AS (
    SELECT mi.id, array_agg(v.user_id ORDER BY v.user_id) FILTER (WHERE v.user_id IS NOT NULL) AS viewers
    FROM link_viewers v
    JOIN links k ON k.id = v.link_id AND k.status = 'active'
    JOIN libraries l ON l.id = v.library_id AND l.deleted_at IS NULL AND l.link_id IS NULL
    JOIN media_items mi ON mi.library_id = l.id
    LEFT JOIN media_items p ON p.id = mi.parent_id
    LEFT JOIN media_items g ON g.id = p.parent_id
    WHERE v.link_id = sqlc.arg(link_id)
      AND (sqlc.narg(library_id)::uuid IS NULL OR v.library_id = sqlc.narg(library_id)::uuid)
      AND (sqlc.narg(ids)::uuid[] IS NULL OR mi.id = ANY (sqlc.narg(ids)::uuid[]))
      AND mi.type IN ('movie', 'show', 'season', 'episode', 'artist', 'album', 'track', 'music_video')
      AND mi.deleted_at IS NULL AND p.deleted_at IS NULL AND g.deleted_at IS NULL
      AND (mi.type IN ('show', 'season', 'artist', 'album')
           OR EXISTS (SELECT 1 FROM media_files f WHERE f.media_item_id = mi.id AND f.status = 'active'))
      AND (v.max_rating IS NULL
           OR GREATEST(
                  CASE WHEN mi.content_rating <> '' THEN content_rating_rank(mi.content_rating) END,
                  CASE WHEN p.content_rating <> '' THEN content_rating_rank(p.content_rating) END,
                  CASE WHEN g.content_rating <> '' THEN content_rating_rank(g.content_rating) END,
                  CASE WHEN CASE WHEN g.id IS NOT NULL THEN g.content_rating
                                 WHEN p.id IS NOT NULL THEN p.content_rating
                                 ELSE mi.content_rating END <> '' THEN 0 ELSE 4 END)
              <= content_rating_rank(v.max_rating))
      AND media_item_labels_permitted(mi.labels, mi.parent_id, v.blocked_labels, v.allowed_labels)
    GROUP BY mi.id
)
SELECT mi.id, mi.type, COALESCE(seen.viewers, '{}')::uuid[] AS viewers,
       hashtextextended(concat_ws('|', sqlc.arg(salt)::text,
           ROW(mi.type, mi.title, mi.sort_title, mi.original_title, mi.year, mi.summary, mi.tagline, mi.rating,
               mi.audience_rating, mi.content_rating, mi.duration_ms, mi.genres, mi.tags, mi.tmdb_id, mi.tvdb_id,
               mi.imdb_id, mi.musicbrainz_id, mi.parent_id, mi.index, mi.index_end, mi.disc_number, mi.franchise_id,
               mi.poster_path, mi.fanart_path, mi.thumb_path, mi.logo_path, mi.banner_path, mi.disc_art_path,
               mi.originally_available_at, mi.created_at, mi.updated_at)::text,
           (SELECT string_agg(ROW(f.id, f.file_size, f.container, f.video_codec, f.audio_codec, f.resolution_w,
                   f.resolution_h, f.bitrate, f.hdr_type, f.frame_rate, f.audio_streams, f.subtitle_streams, f.chapters,
                   f.duration_ms, f.bit_depth, f.sample_rate, f.channel_layout, f.lossless, f.replaygain_track_gain,
                   f.replaygain_track_peak, f.replaygain_album_gain, f.replaygain_album_peak, f.video_bit_depth,
                   f.dv_profile, f.edition, f.part_index, f.replaygain_source, f.video_profile, f.video_level)::text, '|' ORDER BY f.id)
              FROM media_files f WHERE f.media_item_id = mi.id AND f.status = 'active'),
           (SELECT string_agg(ROW(m.kind, m.start_ms, m.end_ms)::text, '|' ORDER BY m.kind)
              FROM intro_markers m WHERE m.media_item_id = mi.id),
           (SELECT concat_ws(',', count(*), sum(hashtext(ROW(c.person_id, c.role, c.job, c.character, c.ord)::text)::bigint))
              FROM media_credits c WHERE c.media_item_id = mi.id),
           (SELECT string_agg(ROW(ms.studio_id, ms.position)::text, '|' ORDER BY ms.position, ms.studio_id)
              FROM media_item_studios ms WHERE ms.media_item_id = mi.id),
           (SELECT string_agg(ROW(ta.artist_id, ta.role, ta.position)::text, '|' ORDER BY ta.position, ta.artist_id)
              FROM track_artists ta WHERE ta.track_id = mi.id),
           (SELECT ROW(er.imdb_rating, er.imdb_votes, er.rotten_tomatoes, er.metacritic)::text
              FROM external_ratings er WHERE er.imdb_id = mi.imdb_id AND er.found),
           seen.viewers::text
       ), 0)::bigint AS hash
FROM seen
JOIN media_items mi ON mi.id = seen.id;

-- name: ListSharedContentMarks :many
-- For each link, a text that is another one when a title in one of the libraries
-- shared over it was added, removed or changed. It covers the titles that are held
-- back as well: it only says when to look, never what is there.
--
-- For an outpost it is another one as well when somebody of the household may see
-- more, or less, than before, was renamed, has another password or other viewing
-- hours, or wants something else kept. (It never leaves this server.)
WITH libs AS (
    SELECT mi.library_id, count(*) AS titles, max(mi.updated_at) AS latest
    FROM media_items mi
    WHERE mi.deleted_at IS NULL
      AND mi.library_id IN (SELECT lv.library_id FROM link_viewers lv)
    GROUP BY mi.library_id
)
SELECT k.id AS link_id,
       (COALESCE(string_agg(concat_ws(' ', v.library_id, v.user_id, v.max_rating, v.blocked_labels, v.allowed_labels, libs.titles, libs.latest), ','
                            ORDER BY v.library_id, v.user_id), '')
        || COALESCE((SELECT md5(string_agg(concat_ws(' ', u.id, u.username, a.caretaker, u.password_hash, u.totp_enabled, so.at, u.pin,
                                                     wl.user_id, wl.daily_limit_minutes, wl.allowed_start_minute, wl.allowed_end_minute), ',' ORDER BY u.id))
                     FROM link_accounts a JOIN users u ON u.id = a.user_id OR u.parent_user_id = a.user_id
                     LEFT JOIN sign_outs so ON so.user_id = u.id
                     LEFT JOIN user_watch_limit wl ON wl.user_id = u.id
                     WHERE a.link_id = k.id), '')
        || COALESCE((SELECT o.lock_days::text FROM outposts o WHERE o.link_id = k.id), '')
        || COALESCE((SELECT string_agg(w.library_id::text, ' ' ORDER BY w.library_id) FROM outpost_withheld w WHERE w.link_id = k.id), '')
        || (SELECT concat_ws(' ', count(*), max(p.created_at)) FROM outpost_pins p WHERE p.link_id = k.id)
        || COALESCE((SELECT string_agg(concat_ws(' ', n.user_id, n.library_id), ' ' ORDER BY n.user_id, n.library_id) FROM outpost_news n WHERE n.link_id = k.id), ''))::text AS mark
FROM links k
LEFT JOIN link_viewers v ON v.link_id = k.id
LEFT JOIN libs ON libs.library_id = v.library_id
WHERE k.status = 'active'
GROUP BY k.id;

-- name: ListHousehold :many
-- The people an outpost is for: its accounts and their profiles.
SELECT u.id, u.parent_user_id, u.username, (a.caretaker AND u.id = a.user_id)::boolean AS caretaker,
       u.max_content_rating, u.password_hash, u.totp_enabled, so.at AS signed_out_at, u.pin, u.preferred_audio_lang, u.preferred_subtitle_lang,
       (wl.user_id IS NOT NULL)::bool AS has_limit, wl.daily_limit_minutes, wl.allowed_start_minute, wl.allowed_end_minute
FROM link_accounts a
JOIN links k ON k.id = a.link_id AND k.kind = 'outpost' AND k.status = 'active'
JOIN users u ON u.id = a.user_id OR u.parent_user_id = a.user_id
LEFT JOIN sign_outs so ON so.user_id = u.id
LEFT JOIN user_watch_limit wl ON wl.user_id = u.id
WHERE a.link_id = $1
ORDER BY u.parent_user_id NULLS FIRST, u.username;

-- name: CountSharedTopLevel :many
-- How many films, shows or artists each shared library has, for the offer.
SELECT v.library_id, count(DISTINCT mi.id)::int AS items
FROM link_viewers v
LEFT JOIN media_items mi ON mi.library_id = v.library_id AND mi.parent_id IS NULL AND mi.deleted_at IS NULL
     AND (v.max_rating IS NULL OR COALESCE(CASE WHEN mi.content_rating <> '' THEN content_rating_rank(mi.content_rating) END, 4) <= content_rating_rank(v.max_rating))
     AND media_item_labels_permitted(mi.labels, NULL, v.blocked_labels, v.allowed_labels)
WHERE v.link_id = $1
GROUP BY v.library_id;

-- name: GetItemsToShare :many
-- Only for ids that came out of ListSharedItems.
SELECT id, library_id, type, title, sort_title, original_title, year, summary, tagline, rating, audience_rating,
       content_rating, duration_ms, genres, tags, tmdb_id, tvdb_id, imdb_id, musicbrainz_id, musicbrainz_release_id,
       musicbrainz_release_group_id, musicbrainz_artist_id, musicbrainz_album_artist_id, disc_total, track_total,
       original_year, compilation, release_type, lyrics_plain, lyrics_synced, anilist_id, mal_id, kind, franchise_id,
       mi.parent_id, COALESCE((SELECT p.type FROM media_items p WHERE p.id = mi.parent_id), '')::text AS parent_type,
       index, index_end, disc_number, poster_path, fanart_path, thumb_path, logo_path, banner_path,
       disc_art_path, originally_available_at, created_at, updated_at
FROM media_items mi WHERE mi.id = ANY (sqlc.arg(ids)::uuid[]);

-- name: GetFilesToShare :many
SELECT id, media_item_id, file_size, container, video_codec, audio_codec, resolution_w, resolution_h, bitrate, hdr_type,
       frame_rate, audio_streams, subtitle_streams, chapters, duration_ms, bit_depth, sample_rate, channel_layout,
       lossless, replaygain_track_gain, replaygain_track_peak, replaygain_album_gain, replaygain_album_peak,
       replaygain_source, video_bit_depth, dv_profile, edition, part_index, video_profile, video_level, created_at
FROM media_files WHERE media_item_id = ANY (sqlc.arg(ids)::uuid[]) AND status = 'active'
ORDER BY media_item_id, created_at, id;

-- name: GetMarkersToShare :many
SELECT media_item_id, kind, start_ms, end_ms, source FROM intro_markers WHERE media_item_id = ANY (sqlc.arg(ids)::uuid[]);

-- name: GetCreditsToShare :many
-- People known to TMDB, the only ones that can be recognised on both sides.
SELECT c.media_item_id, c.role, c.job, c.character, c.ord, p.tmdb_id, p.name, p.profile_path
FROM media_credits c JOIN people p ON p.id = c.person_id AND p.tmdb_id IS NOT NULL
WHERE c.media_item_id = ANY (sqlc.arg(ids)::uuid[])
ORDER BY c.media_item_id, c.ord;

-- name: GetStudiosToShare :many
SELECT ms.media_item_id, s.name, s.kind, s.tmdb_id
FROM media_item_studios ms JOIN studios s ON s.id = ms.studio_id
WHERE ms.media_item_id = ANY (sqlc.arg(ids)::uuid[])
ORDER BY ms.media_item_id, ms.position;

-- name: GetTrackArtistsToShare :many
SELECT track_id, artist_id, role, position FROM track_artists WHERE track_id = ANY (sqlc.arg(ids)::uuid[])
ORDER BY track_id, position;

-- name: GetExternalRatingsToShare :many
SELECT imdb_id, imdb_rating, imdb_votes, rotten_tomatoes, metacritic
FROM external_ratings WHERE imdb_id = ANY (sqlc.arg(imdb_ids)::text[]) AND found;

-- ── Receiving side ───────────────────────────────────────────────────────────

-- name: SetLinkOffers :exec
UPDATE links SET offers = sqlc.arg(offers)::jsonb WHERE id = sqlc.arg(id) AND offers IS DISTINCT FROM sqlc.arg(offers)::jsonb;

-- name: AddLinkedLibrary :one
-- Private, and nobody is given access here.
INSERT INTO libraries (name, type, scan_paths, is_private, auto_grant_new_users, trickplay_enabled, link_id, link_library_id)
SELECT sqlc.arg(name)::text, sqlc.arg(type)::text, '{}', true, false, false, k.id, sqlc.arg(link_library_id)::uuid
FROM links k WHERE k.id = sqlc.arg(link_id)::uuid AND k.status = 'active'
RETURNING id;

-- name: ListLinkedLibraries :many
-- Every linked library, with its link. The link may be gone or ended, which is
-- the sign to remove the library.
SELECT l.id, l.name, l.type, l.link_id::uuid AS link_id, l.link_library_id::uuid AS link_library_id, l.link_synced_at, l.link_state,
       (k.id IS NOT NULL AND k.status = 'active')::bool AS linked,
       COALESCE(NULLIF(k.label, ''), k.peer_name, '')::text AS server,
       (SELECT count(*) FROM link_items i JOIN media_items mi ON mi.id = i.item_id
         WHERE i.library_id = l.id AND mi.parent_id IS NULL AND mi.deleted_at IS NULL)::int AS items,
       (SELECT count(*) FROM link_items i JOIN media_items mi ON mi.id = i.item_id
         WHERE i.library_id = l.id AND mi.parent_id IS NULL AND i.duplicate)::int AS duplicates
FROM libraries l LEFT JOIN links k ON k.id = l.link_id
WHERE l.link_id IS NOT NULL AND l.deleted_at IS NULL
ORDER BY l.name, l.id;

-- name: ListRemovedLinkedLibraries :many
-- Linked libraries that were removed here and not yet marked as cleaned up.
-- titles: some are still in the database. idle: that has been so for longer
-- than a removal takes, so it was interrupted.
SELECT l.id, EXISTS (SELECT 1 FROM media_items mi WHERE mi.library_id = l.id)::bool AS titles,
       (l.deleted_at < now() - interval '10 minutes')::bool AS idle,
       (l.deleted_at < now() - interval '1 hour')::bool AS settled
FROM libraries l
WHERE l.link_id IS NOT NULL AND l.deleted_at IS NOT NULL AND l.link_state <> 'removed';

-- name: DeleteUnusedPeople :execrows
-- People no title has any more. updated_at: one being added to a title right
-- now has none yet either.
DELETE FROM people p
WHERE p.updated_at < now() - interval '1 hour' AND NOT EXISTS (SELECT 1 FROM media_credits c WHERE c.person_id = p.id);

-- name: DeleteUnusedStudios :execrows
DELETE FROM studios s
WHERE s.created_at < now() - interval '1 hour' AND NOT EXISTS (SELECT 1 FROM media_item_studios ms WHERE ms.studio_id = s.id);

-- name: SetLinkedLibraryState :exec
UPDATE libraries SET link_state = sqlc.arg(state)::text,
    link_synced_at = CASE WHEN sqlc.arg(state)::text = '' THEN now() ELSE link_synced_at END
WHERE id = sqlc.arg(id);

-- name: GetLinkOffers :one
SELECT offers FROM links WHERE id = $1 AND status = 'active';

-- name: ListLinkItems :many
SELECT item_id, hash, bytes FROM link_items WHERE library_id = $1;

-- name: RemoveLinkedItems :exec
-- Hides titles the linked server no longer has, and drops their details.
-- DeleteLinkedLeftovers then removes those nobody here has anything on.
WITH gone AS (
    DELETE FROM link_items i WHERE i.library_id = sqlc.arg(library_id) AND i.item_id = ANY (sqlc.arg(ids)::uuid[]) RETURNING i.item_id
), files AS (
    DELETE FROM media_files f USING gone WHERE f.media_item_id = gone.item_id
), markers AS (
    DELETE FROM intro_markers m USING gone WHERE m.media_item_id = gone.item_id
), credits AS (
    DELETE FROM media_credits c USING gone WHERE c.media_item_id = gone.item_id
), studios AS (
    DELETE FROM media_item_studios ms USING gone WHERE ms.media_item_id = gone.item_id
), artists AS (
    DELETE FROM track_artists ta USING gone WHERE ta.track_id = gone.item_id
)
UPDATE media_items mi SET deleted_at = COALESCE(mi.deleted_at, now()), summary = NULL, tagline = NULL, lyrics_plain = NULL,
    lyrics_synced = NULL, genres = '{}', tags = '{}'
FROM gone WHERE mi.id = gone.item_id;

-- name: ListLinkedLeftovers :many
-- Titles of a linked library that its server no longer has, and that have
-- nothing under them.
SELECT mi.id FROM media_items mi
WHERE mi.library_id = sqlc.arg(library_id) AND mi.deleted_at IS NOT NULL
  AND NOT EXISTS (SELECT 1 FROM link_items i WHERE i.item_id = mi.id)
  AND NOT EXISTS (SELECT 1 FROM media_items c WHERE c.parent_id = mi.id);

-- name: DeleteLinkedLeftovers :execrows
-- Removes them, but not what someone here has watched, rated, listed, labelled
-- or reported: that must be there when the title comes back. A test fails when
-- a new table refers to titles and isn't considered here. Only for ids that
-- came out of ListLinkedLeftovers: it also removes what is under them.
DELETE FROM media_items mi
USING libraries l
WHERE mi.id = ANY (sqlc.arg(ids)::uuid[]) AND mi.library_id = sqlc.arg(library_id) AND mi.deleted_at IS NOT NULL
  AND l.id = mi.library_id AND l.link_id IS NOT NULL
  AND NOT EXISTS (SELECT 1 FROM link_items i WHERE i.item_id = mi.id)
  AND NOT EXISTS (SELECT 1 FROM unnest(mi.labels) l WHERE l !~ '^(away|(for|not):[0-9a-f-]{36})$') -- those are an outpost's own
  AND mi.locked_fields = '{}'
  AND NOT EXISTS (SELECT 1 FROM watch_events x WHERE x.media_id = mi.id)
  AND NOT EXISTS (SELECT 1 FROM watch_progress x WHERE x.media_id = mi.id)
  AND NOT EXISTS (SELECT 1 FROM user_watch_status x WHERE x.media_item_id = mi.id)
  AND NOT EXISTS (SELECT 1 FROM continue_watching_dismissals x WHERE x.media_id = mi.id)
  AND NOT EXISTS (SELECT 1 FROM user_favorites x WHERE x.media_id = mi.id)
  AND NOT EXISTS (SELECT 1 FROM user_ratings x WHERE x.media_item_id = mi.id)
  AND NOT EXISTS (SELECT 1 FROM collection_items x WHERE x.media_item_id = mi.id)
  AND NOT EXISTS (SELECT 1 FROM media_issues x WHERE x.item_id = mi.id);

-- name: HideLinkedItems :exec
-- Frees the unique title and episode-number slots of titles about to be
-- rewritten, so two that swapped names or numbers don't collide.
UPDATE media_items SET deleted_at = now()
WHERE library_id = sqlc.arg(library_id) AND id = ANY (sqlc.arg(ids)::uuid[]) AND deleted_at IS NULL;

-- name: DisplaceLinkedItem :exec
-- The same for a stale title outside the batch. It is fetched again.
WITH same AS (
    SELECT mi.id FROM media_items mi
    WHERE sqlc.narg(parent_id)::uuid IS NULL AND mi.library_id = sqlc.arg(library_id) AND mi.type = sqlc.arg(type)
      AND mi.title = sqlc.arg(title) AND COALESCE(mi.year, 0) = COALESCE(sqlc.narg(year)::int, 0)
      AND mi.parent_id IS NULL AND mi.deleted_at IS NULL AND mi.type <> 'photo'
    UNION ALL
    SELECT mi.id FROM media_items mi
    WHERE mi.parent_id = sqlc.narg(parent_id)::uuid AND mi.type = sqlc.arg(type) AND mi.index = sqlc.narg(index)::int
      AND mi.library_id = sqlc.arg(library_id) AND mi.deleted_at IS NULL
      AND COALESCE(mi.disc_number, 1) = COALESCE(sqlc.narg(disc_number)::int, 1)
), stale AS (
    UPDATE media_items m SET deleted_at = now() FROM same WHERE m.id = same.id AND m.id <> sqlc.arg(id) RETURNING m.id
)
UPDATE link_items SET hash = NULL WHERE item_id IN (SELECT stale.id FROM stale);

-- name: UpsertLinkedItem :exec
-- Touches only rows of the linked library, and only puts a title under a
-- parent of the same library. (Its type can't change: it is part of the id,
-- see linkshare.itemID, so parents can't be made to go in circles.) labels and locked_fields belong to this server
-- and are left alone.
INSERT INTO media_items (
    id, library_id, type, title, sort_title, original_title, year, summary, tagline, rating, audience_rating,
    content_rating, duration_ms, genres, tags, tmdb_id, tvdb_id, imdb_id, musicbrainz_id, musicbrainz_release_id,
    musicbrainz_release_group_id, musicbrainz_artist_id, musicbrainz_album_artist_id, disc_total, track_total,
    original_year, compilation, release_type, lyrics_plain, lyrics_synced, anilist_id, mal_id, kind, franchise_id,
    parent_id, index, index_end, disc_number, poster_path, fanart_path, thumb_path, logo_path, banner_path,
    disc_art_path, originally_available_at, created_at, updated_at)
SELECT sqlc.arg(id)::uuid, l.id, sqlc.arg(type)::text, sqlc.arg(title)::text, sqlc.arg(sort_title)::text,
    sqlc.narg(original_title)::text, sqlc.narg(year)::int, sqlc.narg(summary)::text, sqlc.narg(tagline)::text,
    sqlc.narg(rating)::numeric, sqlc.narg(audience_rating)::numeric, sqlc.narg(content_rating)::text,
    sqlc.narg(duration_ms)::bigint, sqlc.arg(genres)::text[], sqlc.arg(tags)::text[], sqlc.narg(tmdb_id)::int,
    sqlc.narg(tvdb_id)::int, sqlc.narg(imdb_id)::text, sqlc.narg(musicbrainz_id)::uuid,
    sqlc.narg(musicbrainz_release_id)::uuid, sqlc.narg(musicbrainz_release_group_id)::uuid,
    sqlc.narg(musicbrainz_artist_id)::uuid, sqlc.narg(musicbrainz_album_artist_id)::uuid, sqlc.narg(disc_total)::int,
    sqlc.narg(track_total)::int, sqlc.narg(original_year)::int, sqlc.arg(compilation)::bool,
    sqlc.narg(release_type)::text, sqlc.narg(lyrics_plain)::text, sqlc.narg(lyrics_synced)::text,
    sqlc.narg(anilist_id)::int, sqlc.narg(mal_id)::int, sqlc.narg(kind)::text, sqlc.narg(franchise_id)::int,
    sqlc.narg(parent_id)::uuid, sqlc.narg(index)::int, sqlc.narg(index_end)::int, sqlc.narg(disc_number)::int,
    sqlc.narg(poster_path)::text, sqlc.narg(fanart_path)::text, sqlc.narg(thumb_path)::text, sqlc.narg(logo_path)::text,
    sqlc.narg(banner_path)::text, sqlc.narg(disc_art_path)::text, sqlc.narg(originally_available_at)::date,
    sqlc.arg(created_at)::timestamptz, sqlc.arg(updated_at)::timestamptz
FROM libraries l
WHERE l.id = sqlc.arg(library_id)::uuid AND l.link_id IS NOT NULL AND l.deleted_at IS NULL
  AND (sqlc.narg(parent_id)::uuid IS NULL
       OR EXISTS (SELECT 1 FROM media_items p WHERE p.id = sqlc.narg(parent_id)::uuid AND p.library_id = l.id))
ON CONFLICT (id) DO UPDATE SET
    type = EXCLUDED.type, title = EXCLUDED.title, sort_title = EXCLUDED.sort_title,
    original_title = EXCLUDED.original_title, year = EXCLUDED.year, summary = EXCLUDED.summary,
    tagline = EXCLUDED.tagline, rating = EXCLUDED.rating, audience_rating = EXCLUDED.audience_rating,
    content_rating = EXCLUDED.content_rating, duration_ms = EXCLUDED.duration_ms, genres = EXCLUDED.genres,
    tags = EXCLUDED.tags, tmdb_id = EXCLUDED.tmdb_id, tvdb_id = EXCLUDED.tvdb_id, imdb_id = EXCLUDED.imdb_id,
    musicbrainz_id = EXCLUDED.musicbrainz_id, musicbrainz_release_id = EXCLUDED.musicbrainz_release_id,
    musicbrainz_release_group_id = EXCLUDED.musicbrainz_release_group_id,
    musicbrainz_artist_id = EXCLUDED.musicbrainz_artist_id,
    musicbrainz_album_artist_id = EXCLUDED.musicbrainz_album_artist_id, disc_total = EXCLUDED.disc_total,
    track_total = EXCLUDED.track_total, original_year = EXCLUDED.original_year, compilation = EXCLUDED.compilation,
    release_type = EXCLUDED.release_type, lyrics_plain = EXCLUDED.lyrics_plain, lyrics_synced = EXCLUDED.lyrics_synced,
    anilist_id = EXCLUDED.anilist_id, mal_id = EXCLUDED.mal_id, kind = EXCLUDED.kind,
    franchise_id = EXCLUDED.franchise_id, parent_id = EXCLUDED.parent_id, index = EXCLUDED.index,
    index_end = EXCLUDED.index_end, disc_number = EXCLUDED.disc_number, poster_path = EXCLUDED.poster_path,
    fanart_path = EXCLUDED.fanart_path, thumb_path = EXCLUDED.thumb_path, logo_path = EXCLUDED.logo_path,
    banner_path = EXCLUDED.banner_path, disc_art_path = EXCLUDED.disc_art_path,
    originally_available_at = EXCLUDED.originally_available_at, created_at = EXCLUDED.created_at,
    updated_at = EXCLUDED.updated_at,
    deleted_at = CASE WHEN EXISTS (SELECT 1 FROM link_items i WHERE i.item_id = media_items.id AND i.duplicate)
                      THEN COALESCE(media_items.deleted_at, now()) END
WHERE media_items.library_id = EXCLUDED.library_id;

-- name: UpsertLinkItem :exec
-- The hash only if the title was stored: one that moved to a parent that isn't
-- here still has the old one, and is to be fetched again.
INSERT INTO link_items (item_id, library_id, remote_id, hash, bytes, imdb_rating, imdb_votes, rotten_tomatoes, metacritic)
SELECT mi.id, mi.library_id, sqlc.arg(remote_id)::uuid,
       CASE WHEN mi.parent_id IS NOT DISTINCT FROM sqlc.narg(parent_id)::uuid THEN sqlc.arg(hash)::bigint END,
       sqlc.arg(bytes)::int, sqlc.narg(imdb_rating)::float8,
       sqlc.narg(imdb_votes)::int, sqlc.narg(rotten_tomatoes)::smallint, sqlc.narg(metacritic)::smallint
FROM media_items mi WHERE mi.id = sqlc.arg(item_id)::uuid AND mi.library_id = sqlc.arg(library_id)::uuid
ON CONFLICT (item_id) DO UPDATE SET hash = EXCLUDED.hash, bytes = EXCLUDED.bytes, imdb_rating = EXCLUDED.imdb_rating,
    imdb_votes = EXCLUDED.imdb_votes, rotten_tomatoes = EXCLUDED.rotten_tomatoes, metacritic = EXCLUDED.metacritic;

-- name: DeleteLinkedFilesExcept :exec
-- Files of these titles that the linked server no longer has.
DELETE FROM media_files f USING media_items mi
WHERE mi.id = f.media_item_id AND mi.library_id = sqlc.arg(library_id)
  AND f.media_item_id = ANY (sqlc.arg(item_ids)::uuid[]) AND f.id <> ALL (sqlc.arg(keep)::uuid[]);

-- name: UpsertLinkedFile :exec
INSERT INTO media_files (
    id, media_item_id, file_path, file_size, container, video_codec, audio_codec, resolution_w, resolution_h, bitrate,
    hdr_type, frame_rate, audio_streams, subtitle_streams, chapters, duration_ms, bit_depth, sample_rate,
    channel_layout, lossless, replaygain_track_gain, replaygain_track_peak, replaygain_album_gain,
    replaygain_album_peak, replaygain_source, video_bit_depth, dv_profile, edition, part_index, video_profile,
    video_level, created_at)
SELECT sqlc.arg(id)::uuid, mi.id, 'link://' || l.link_id || '/' || sqlc.arg(remote_id)::uuid, sqlc.arg(file_size)::bigint,
    sqlc.narg(container)::text, sqlc.narg(video_codec)::text, sqlc.narg(audio_codec)::text, sqlc.narg(resolution_w)::int,
    sqlc.narg(resolution_h)::int, sqlc.narg(bitrate)::bigint, sqlc.narg(hdr_type)::text, sqlc.narg(frame_rate)::numeric,
    sqlc.narg(audio_streams)::jsonb, sqlc.narg(subtitle_streams)::jsonb, sqlc.narg(chapters)::jsonb,
    sqlc.narg(duration_ms)::bigint, sqlc.narg(bit_depth)::int, sqlc.narg(sample_rate)::int,
    sqlc.narg(channel_layout)::text, sqlc.narg(lossless)::bool, sqlc.narg(replaygain_track_gain)::numeric,
    sqlc.narg(replaygain_track_peak)::numeric, sqlc.narg(replaygain_album_gain)::numeric,
    sqlc.narg(replaygain_album_peak)::numeric, sqlc.narg(replaygain_source)::text, sqlc.narg(video_bit_depth)::int,
    sqlc.narg(dv_profile)::smallint, sqlc.narg(edition)::text, sqlc.narg(part_index)::smallint,
    sqlc.narg(video_profile)::text, sqlc.narg(video_level)::int, sqlc.arg(created_at)::timestamptz
FROM media_items mi JOIN libraries l ON l.id = mi.library_id AND l.link_id IS NOT NULL
WHERE mi.id = sqlc.arg(media_item_id)::uuid AND mi.library_id = sqlc.arg(library_id)::uuid
ON CONFLICT (id) DO UPDATE SET
    media_item_id = EXCLUDED.media_item_id, file_size = EXCLUDED.file_size,
    -- One that an outpost keeps stays where it is, unless it is another file now.
    file_path = CASE WHEN EXISTS (SELECT 1 FROM outpost_files k WHERE k.file_id = media_files.id AND k.path = media_files.file_path
                                     AND k.size = EXCLUDED.file_size AND k.item_id = EXCLUDED.media_item_id)
                     THEN media_files.file_path ELSE EXCLUDED.file_path END,
    container = EXCLUDED.container, video_codec = EXCLUDED.video_codec, audio_codec = EXCLUDED.audio_codec,
    resolution_w = EXCLUDED.resolution_w, resolution_h = EXCLUDED.resolution_h, bitrate = EXCLUDED.bitrate,
    hdr_type = EXCLUDED.hdr_type, frame_rate = EXCLUDED.frame_rate, audio_streams = EXCLUDED.audio_streams,
    subtitle_streams = EXCLUDED.subtitle_streams, chapters = EXCLUDED.chapters, duration_ms = EXCLUDED.duration_ms,
    bit_depth = EXCLUDED.bit_depth, sample_rate = EXCLUDED.sample_rate, channel_layout = EXCLUDED.channel_layout,
    lossless = EXCLUDED.lossless, replaygain_track_gain = EXCLUDED.replaygain_track_gain,
    replaygain_track_peak = EXCLUDED.replaygain_track_peak, replaygain_album_gain = EXCLUDED.replaygain_album_gain,
    replaygain_album_peak = EXCLUDED.replaygain_album_peak, replaygain_source = EXCLUDED.replaygain_source,
    video_bit_depth = EXCLUDED.video_bit_depth, dv_profile = EXCLUDED.dv_profile, edition = EXCLUDED.edition,
    part_index = EXCLUDED.part_index, video_profile = EXCLUDED.video_profile, video_level = EXCLUDED.video_level,
    status = 'active', missing_since = NULL
WHERE media_files.file_path LIKE 'link://%' OR EXISTS (SELECT 1 FROM outpost_files k WHERE k.file_id = media_files.id);

-- name: ClearLinkedDetails :exec
-- Markers, cast and studios are replaced as a whole.
WITH m AS (DELETE FROM intro_markers WHERE media_item_id = ANY (sqlc.arg(ids)::uuid[])),
     c AS (DELETE FROM media_credits WHERE media_item_id = ANY (sqlc.arg(ids)::uuid[])),
     t AS (DELETE FROM track_artists WHERE track_id = ANY (sqlc.arg(ids)::uuid[]))
DELETE FROM media_item_studios WHERE media_item_id = ANY (sqlc.arg(ids)::uuid[]);

-- name: InsertLinkedMarker :exec
INSERT INTO intro_markers (media_item_id, kind, start_ms, end_ms, source)
SELECT id, sqlc.arg(kind)::text, sqlc.arg(start_ms)::bigint, sqlc.arg(end_ms)::bigint, sqlc.arg(source)::text
FROM media_items WHERE id = sqlc.arg(media_item_id)::uuid
ON CONFLICT DO NOTHING;

-- name: InsertLinkedPerson :exec
-- A person this server already knows keeps the details it has.
INSERT INTO people (tmdb_id, name, profile_path) VALUES (sqlc.arg(tmdb_id)::int, sqlc.arg(name)::text, sqlc.narg(profile_path)::text)
ON CONFLICT (tmdb_id) DO NOTHING;

-- name: InsertLinkedCredit :exec
INSERT INTO media_credits (media_item_id, person_id, role, job, character, ord)
SELECT mi.id, p.id, sqlc.arg(role)::text, sqlc.arg(job)::text, sqlc.narg(character)::text, sqlc.arg(ord)::int
FROM people p JOIN media_items mi ON mi.id = sqlc.arg(media_item_id)::uuid
WHERE p.tmdb_id = sqlc.arg(tmdb_id)::int
ON CONFLICT DO NOTHING;

-- name: InsertLinkedStudio :exec
-- Without the TMDB id it came with: this server's own titles use the row as well,
-- and UpsertStudio fills in the id, and takes its own spelling, when one of them
-- needs it.
INSERT INTO studios (name, kind) VALUES (sqlc.arg(name)::text, sqlc.arg(kind)::text)
ON CONFLICT (kind, lower(name)) DO NOTHING;

-- name: InsertLinkedItemStudio :exec
INSERT INTO media_item_studios (media_item_id, studio_id, position)
SELECT mi.id, s.id, sqlc.arg(position)::int
FROM studios s JOIN media_items mi ON mi.id = sqlc.arg(media_item_id)::uuid
WHERE s.kind = sqlc.arg(kind)::text AND lower(s.name) = lower(sqlc.arg(name)::text)
ON CONFLICT DO NOTHING;

-- name: InsertLinkedTrackArtist :exec
INSERT INTO track_artists (track_id, artist_id, role, position)
SELECT t.id, a.id, sqlc.arg(role)::text, sqlc.arg(position)::smallint
FROM media_items t JOIN media_items a ON a.id = sqlc.arg(artist_id)::uuid AND a.library_id = t.library_id
WHERE t.id = sqlc.arg(track_id)::uuid
ON CONFLICT DO NOTHING;

-- name: GetLinkedScores :one
-- The IMDb, Rotten Tomatoes and Metacritic scores that came with a linked
-- title. They stay with it: external_ratings is this server's own.
SELECT imdb_rating, imdb_votes, rotten_tomatoes, metacritic FROM link_items WHERE item_id = $1;

-- name: GetLinkedArtSource :one
-- Where to fetch a linked title's picture. The path must be the one the title
-- has now, so nobody can make this server fetch or store anything else.
SELECT l.link_id::uuid AS link_id, i.remote_id
FROM link_items i
JOIN media_items mi ON mi.id = i.item_id
JOIN libraries l ON l.id = i.library_id AND l.link_id IS NOT NULL AND l.deleted_at IS NULL
WHERE i.item_id = sqlc.arg(item_id) AND i.library_id = sqlc.arg(library_id)
  AND sqlc.arg(path)::text IN (mi.poster_path, mi.fanart_path, mi.thumb_path, mi.logo_path, mi.banner_path, mi.disc_art_path);

-- The next five are for hiding the linked titles this server has itself. They
-- are matched in internal/linkshare/duplicates.go: in one query, the planner
-- compares every title with every other as soon as its estimates are off, which
-- takes minutes.

-- name: ListLibrariesInsteadOfLinked :many
-- This server's own libraries that everyone who can see the linked one can see
-- too: a viewer must never lose both copies.
SELECT l.id FROM libraries l
WHERE l.deleted_at IS NULL AND l.link_id IS NULL
  AND (NOT l.is_private OR NOT EXISTS (
      SELECT 1 FROM library_access v
      WHERE v.library_id = sqlc.arg(library_id)
        AND NOT EXISTS (SELECT 1 FROM library_access o WHERE o.library_id = l.id AND o.user_id = v.user_id)));

-- name: ListOwnTops :many
-- Films with a file, shows and albums, in these libraries. strictness is the
-- rating's rank, an album's with its artist's. name is a hash: a title can be
-- long, and there can be very many.
SELECT mi.id, mi.type, mi.tmdb_id, mi.tvdb_id, mi.imdb_id, mi.anilist_id, mi.musicbrainz_release_id, mi.musicbrainz_release_group_id,
       mi.year, (mi.labels || COALESCE(a.labels, '{}'))::text[] AS labels,
       GREATEST(content_rating_rank(mi.content_rating), CASE WHEN a.content_rating <> '' THEN content_rating_rank(a.content_rating) END)::int AS strictness,
       (CASE WHEN a.id IS NULL THEN 0 ELSE hashtextextended(lower(a.title) || E'\n' || lower(mi.title), 0) END)::bigint AS name
FROM media_items mi
LEFT JOIN media_items a ON a.id = mi.parent_id AND mi.type = 'album'
WHERE mi.library_id = ANY(sqlc.arg(library_ids)::uuid[]) AND mi.type = ANY(sqlc.arg(types)::text[]) AND mi.deleted_at IS NULL
  AND (mi.type <> 'movie' OR EXISTS (SELECT 1 FROM media_files f WHERE f.media_item_id = mi.id AND f.status = 'active'));

-- name: ListLinkedTops :many
-- Films, shows, albums and artists of a linked library, also the hidden ones.
SELECT mi.id, mi.type, mi.parent_id, mi.tmdb_id, mi.tvdb_id, mi.imdb_id, mi.anilist_id, mi.musicbrainz_release_id,
       mi.musicbrainz_release_group_id, mi.year, (mi.labels || COALESCE(a.labels, '{}'))::text[] AS labels,
       GREATEST(content_rating_rank(mi.content_rating), CASE WHEN a.content_rating <> '' THEN content_rating_rank(a.content_rating) END)::int AS strictness,
       (CASE WHEN a.id IS NULL THEN 0 ELSE hashtextextended(lower(a.title) || E'\n' || lower(mi.title), 0) END)::bigint AS name
FROM link_items i
JOIN media_items mi ON mi.id = i.item_id
LEFT JOIN media_items a ON a.id = mi.parent_id AND mi.type = 'album'
WHERE i.library_id = sqlc.arg(library_id) AND i.hash IS NOT NULL AND mi.type IN ('movie', 'show', 'album', 'artist');

-- name: CountOwnTracks :many
-- How many tracks with a file each album in these libraries has.
SELECT t.parent_id::uuid AS parent_id, count(*)::int AS tracks
FROM media_items t
WHERE t.library_id = ANY(sqlc.arg(library_ids)::uuid[]) AND t.type = 'track' AND t.deleted_at IS NULL AND t.parent_id IS NOT NULL
  AND EXISTS (SELECT 1 FROM media_files f WHERE f.media_item_id = t.id AND f.status = 'active')
GROUP BY t.parent_id;

-- name: CountLinkedTracks :many
-- How many tracks and videos each album and artist of a linked library has
-- directly under it, also the hidden ones.
SELECT t.parent_id::uuid AS parent_id, count(*)::int AS tracks
FROM link_items i JOIN media_items t ON t.id = i.item_id
WHERE i.library_id = sqlc.arg(library_id) AND i.hash IS NOT NULL AND t.type IN ('track', 'music_video') AND t.parent_id IS NOT NULL
GROUP BY t.parent_id;

-- name: ListEpisodeNumbers :many
-- The episodes of these shows: those with a file, or for linked ones all that
-- the other server has. season is -1 for one that isn't in a season.
SELECT COALESCE(s.parent_id, e.parent_id)::uuid AS show_id, COALESCE(s.index, -1)::int AS season, COALESCE(e.index, -1)::int AS episode,
       COALESCE(e.index_end, e.index, -1)::int AS last,
       content_rating_rank(s.content_rating)::int AS season_strictness, content_rating_rank(e.content_rating)::int AS strictness,
       (e.labels <> '{}' OR COALESCE(s.labels <> '{}', false))::bool AS labelled
FROM (
    SELECT id FROM media_items WHERE id = ANY(sqlc.arg(show_ids)::uuid[])
    UNION ALL
    SELECT id FROM media_items WHERE parent_id = ANY(sqlc.arg(show_ids)::uuid[]) AND type = 'season'
) p
JOIN media_items e ON e.parent_id = p.id AND e.type = 'episode'
LEFT JOIN media_items s ON s.id = p.id AND s.type = 'season'
WHERE CASE WHEN sqlc.arg(linked)::bool
      THEN EXISTS (SELECT 1 FROM link_items i WHERE i.item_id = e.id AND i.hash IS NOT NULL)
      ELSE s.deleted_at IS NULL AND e.deleted_at IS NULL
           AND EXISTS (SELECT 1 FROM media_files f WHERE f.media_item_id = e.id AND f.status = 'active') END;

-- name: SetLinkedDuplicates :execrows
-- Hides these titles of a linked library with everything in them, and shows
-- the others.
WITH top AS (
    SELECT unnest(sqlc.arg(ids)::uuid[]) AS id
), child AS (
    SELECT c.id FROM top JOIN media_items c ON c.parent_id = top.id
), dup AS (
    SELECT id FROM top UNION SELECT id FROM child
    UNION SELECT g.id FROM child JOIN media_items g ON g.parent_id = child.id
), changed AS (
    UPDATE link_items i SET duplicate = NOT i.duplicate
    FROM link_items x LEFT JOIN dup ON dup.id = x.item_id
    WHERE x.library_id = sqlc.arg(library_id) AND x.hash IS NOT NULL AND x.duplicate <> (dup.id IS NOT NULL) AND i.item_id = x.item_id
    RETURNING i.item_id, i.duplicate
)
UPDATE media_items mi SET deleted_at = CASE WHEN changed.duplicate THEN now() END
FROM changed WHERE mi.id = changed.item_id;

-- name: GetLinkedLibraryOf :one
-- The library of a linked server that id is, or that the title or file id is in.
SELECT l.id FROM libraries l
WHERE l.link_id IS NOT NULL AND l.id IN (
        SELECT sqlc.arg(id)::uuid
        UNION ALL SELECT mi.library_id FROM media_items mi WHERE mi.id = sqlc.arg(id)::uuid
        UNION ALL SELECT mi.library_id FROM media_files f JOIN media_items mi ON mi.id = f.media_item_id WHERE f.id = sqlc.arg(id)::uuid)
LIMIT 1;

-- ── Playing ──────────────────────────────────────────────────────────────────

-- name: GetLinkLimits :one
SELECT max_streams, max_kbps, max_conversions FROM links WHERE id = $1;

-- name: SetLinkLimits :execrows
UPDATE links SET max_streams = sqlc.arg(max_streams), max_kbps = sqlc.arg(max_kbps), max_conversions = sqlc.arg(max_conversions), updated_at = now()
WHERE id = sqlc.arg(id) AND kind = 'server' AND status <> 'ended';

-- name: IsSharedDirectOnly :one
-- Nothing of the library that a title is in is converted for this linked server.
SELECT EXISTS (SELECT 1 FROM link_shares s JOIN media_items mi ON mi.library_id = s.library_id
               WHERE s.link_id = sqlc.arg(link_id) AND mi.id = sqlc.arg(item_id) AND s.direct_only);

-- name: GetRateOfFile :one
-- How many kilobits a second a file on a linked server takes. 0: not known.
SELECT COALESCE(bitrate / 1000, 0)::int FROM media_files WHERE file_path = sqlc.arg(path) LIMIT 1;

-- name: GetOriginalOfKept :one
-- Which file on its main server an outpost keeps this one of.
SELECT l.link_id::uuid AS link_id, f.remote_id
FROM outpost_files f JOIN media_items mi ON mi.id = f.item_id JOIN libraries l ON l.id = mi.library_id
WHERE f.file_id = sqlc.arg(id) AND f.used AND l.link_id IS NOT NULL;

-- name: MayDownloadLinked :one
-- The server that a title or a file comes from lets people take its files with them.
SELECT EXISTS (
    SELECT 1 FROM libraries l JOIN links k ON k.id = l.link_id, jsonb_array_elements(k.offers) AS o
    WHERE l.id = sqlc.arg(library_id) AND o ->> 'id' = l.link_library_id::text AND o -> 'downloads' = 'true'::jsonb);

-- name: ListStillLinked :many
-- Those of these titles that are on a linked server.
SELECT item_id FROM link_items WHERE item_id = ANY (sqlc.arg(ids)::uuid[]);
