-- name: GetMediaItem :one
SELECT id, library_id, type, title, sort_title, original_title, year,
       summary, tagline, rating, audience_rating, content_rating, duration_ms,
       genres, tags, tmdb_id, tvdb_id, imdb_id,
       musicbrainz_id, musicbrainz_release_id, musicbrainz_release_group_id,
       musicbrainz_artist_id, musicbrainz_album_artist_id,
       disc_total, track_total, original_year, compilation, release_type,
       anilist_id, mal_id, kind, reading_direction, franchise_id,
       parent_id, index, index_end, episode_order, disc_number, poster_path, fanart_path, thumb_path,
       originally_available_at, created_at, updated_at, deleted_at,
       locked_fields, logo_path, banner_path, disc_art_path
FROM media_items
WHERE id = $1 AND deleted_at IS NULL;

-- name: GetMediaItemByTMDBID :one
SELECT id, library_id, type, title, sort_title, original_title, year,
       summary, tagline, rating, audience_rating, content_rating, duration_ms,
       genres, tags, tmdb_id, tvdb_id, imdb_id, musicbrainz_id,
       parent_id, index, poster_path, fanart_path, thumb_path,
       originally_available_at, created_at, updated_at, deleted_at
FROM media_items
WHERE library_id = $1 AND tmdb_id = $2 AND deleted_at IS NULL
LIMIT 1;

-- name: FindTopLevelItemByTitleYear :one
-- Direct equality lookup matching the unique partial index
-- idx_media_items_library_type_title_year. Used by the scanner's hierarchy
-- find-or-create path so fuzzy full-text search can't miss a show whose
-- title is also present in episode filenames (which would otherwise crowd
-- the LIMITed SearchMediaItems result set).
SELECT id, library_id, type, title, sort_title, original_title, year,
       summary, tagline, rating, audience_rating, content_rating, duration_ms,
       genres, tags, tmdb_id, tvdb_id, imdb_id, musicbrainz_id,
       parent_id, index, poster_path, fanart_path, thumb_path,
       originally_available_at, created_at, updated_at, deleted_at
FROM media_items
WHERE library_id = $1
  AND type = $2
  AND title = $3
  AND COALESCE(year, 0) = COALESCE(sqlc.narg('year')::int, 0)
  AND parent_id IS NULL
  AND deleted_at IS NULL
LIMIT 1;

-- name: FindTopLevelItemsByTitleFlexible :many
-- Scanner fallback for FindTopLevelItemByTitleYear: matches on title OR
-- original_title (case-insensitive) and ignores year. Used when the scanner
-- has no year (raw filename) but enrichment may have set a year on the
-- existing row, or when enrichment renamed the row to a canonical TMDB
-- title. Caller filters by year as a tiebreaker.
SELECT id, library_id, type, title, sort_title, original_title, year,
       summary, tagline, rating, audience_rating, content_rating, duration_ms,
       genres, tags, tmdb_id, tvdb_id, imdb_id, musicbrainz_id,
       parent_id, index, poster_path, fanart_path, thumb_path,
       originally_available_at, created_at, updated_at, deleted_at
FROM media_items
WHERE library_id = $1
  AND type = $2
  AND parent_id IS NULL
  AND deleted_at IS NULL
  AND (lower(title) = lower($3) OR lower(coalesce(original_title, '')) = lower($3))
ORDER BY (tmdb_id IS NOT NULL OR tvdb_id IS NOT NULL) DESC,
         (poster_path IS NOT NULL) DESC,
         created_at ASC
LIMIT 5;

-- name: ListDuplicateTopLevelItems :many
-- Lists groups of top-level media items (movies, shows) in the same library
-- that share a normalized title. Normalization handles the common duplicate
-- causes observed in real libraries: trailing year ("Family Guy 1999"),
-- apostrophes ("Bob's" vs "Bobs"), colons/hyphens ("Dune: Prophecy" vs
-- "Dune Prophecy"), & vs "and" ("Law & Order" vs "Law and Order"), and
-- HTML-escaped ampersands ("Love &amp; Death" vs "Love & Death").
-- Returns one row per loser with the survivor_id. Survivor is the most
-- enriched row (has external IDs > has poster > has year > oldest). An author
-- of audiobooks that an admin has given the title of another one goes first:
-- it says that the files of both belong there (scanner.goesBy). Rows
-- whose year conflicts with the survivor's year are NOT merged, so
-- two distinct shows that happen to share a title (e.g. "Heroes" 2006 and
-- "Heroes" 2024) stay separate.
-- normalize_dedupe_title() is the canonical SQL function in 00001_init.sql
-- that owns the regexp_replace ladder (article strip, year strip, season-
-- marker strip, &/and unify, alphanumeric squeeze). Always use `title`,
-- not `coalesce(original_title, title)`: TMDB-enriched rows often have an
-- original_title in the production language (e.g. Japanese for an anime,
-- German for a foreign film); after the alphanumeric squeeze that becomes
-- the empty string, excluding the row from dedup. title is NOT NULL and
-- is the user-facing English label across both rows so dedup keys
-- converge correctly.
WITH normalized AS (
    SELECT id, library_id, type, year, tmdb_id, tvdb_id, poster_path, created_at,
           (type = 'book_author' AND 'title' = ANY(locked_fields)) AS retitled,
           normalize_dedupe_title(title) AS norm
    FROM media_items
    WHERE type = $1
      AND parent_id IS NULL
      AND deleted_at IS NULL
      AND (sqlc.narg('library_id')::uuid IS NULL OR library_id = sqlc.narg('library_id'))
),
ranked AS (
    SELECT id, library_id, norm, year,
           FIRST_VALUE(id)   OVER w AS survivor_id,
           FIRST_VALUE(year) OVER w AS survivor_year,
           ROW_NUMBER()      OVER w AS rn
    FROM normalized
    WHERE norm <> ''
    WINDOW w AS (
        PARTITION BY library_id, norm
        ORDER BY retitled DESC,
                 (tmdb_id IS NOT NULL OR tvdb_id IS NOT NULL) DESC,
                 (poster_path IS NOT NULL) DESC,
                 (year IS NOT NULL) DESC,
                 created_at ASC,
                 id ASC
    )
)
SELECT id AS loser_id, survivor_id::uuid AS survivor_id
FROM ranked
WHERE rn > 1
  -- Year tolerance: ±5 years keeps consecutive cours of the same
  -- anime franchise together (One Punch Man 2015 / OPM S2 2019,
  -- Sword Art Online 2012 / SAO II 2014) while still keeping
  -- distinct shows that share a title apart (Sailor Moon 1992 vs
  -- Sailor Moon Crystal 2014, Hunter x Hunter 1999 vs the 2011
  -- remake, Heroes 2006 vs Heroes 2024). Bare equality was too
  -- strict for franchise dedup; nullable on either side stays
  -- merge-eligible because pre-enrichment rows often lack a year.
  AND (year IS NULL OR survivor_year IS NULL OR abs(year - survivor_year) <= 5);

-- name: ListDuplicateTopLevelItemsIn :many
-- ListDuplicateTopLevelItems for one library, limited to the duplicate
-- groups that hold a top-level item of the scope: the given items (what a
-- directory scan touched) and their ancestors. Same normalization, survivor
-- ranking and year tolerance, so a group is merged exactly as the
-- library-wide pass would merge it; groups outside the scope are left for
-- the next full scan. The group members are read through
-- idx_media_items_dedupe_norm (00075): the filter on
-- normalize_dedupe_title(m.title) must stay in `normalized`, spelled like
-- the index expression, so only the scope's groups are normalized.
WITH RECURSIVE scope AS (
    SELECT mi.id, mi.parent_id FROM media_items mi WHERE mi.id = ANY(@item_ids::uuid[])
    UNION
    SELECT mi.id, mi.parent_id FROM media_items mi JOIN scope s ON mi.id = s.parent_id
),
scope_norms AS (
    SELECT DISTINCT normalize_dedupe_title(mi.title) AS norm
    FROM media_items mi
    WHERE mi.id IN (SELECT scope.id FROM scope)
      AND mi.type = @item_type
      AND mi.parent_id IS NULL
      AND mi.deleted_at IS NULL
      AND mi.library_id = @library_id
),
normalized AS (
    SELECT m.id, m.library_id, m.type, m.year, m.tmdb_id, m.tvdb_id, m.poster_path, m.created_at,
           (m.type = 'book_author' AND 'title' = ANY(m.locked_fields)) AS retitled,
           normalize_dedupe_title(m.title) AS norm
    FROM media_items m
    WHERE m.type = @item_type
      AND m.parent_id IS NULL
      AND m.deleted_at IS NULL
      AND m.library_id = @library_id
      AND normalize_dedupe_title(m.title) IN (SELECT scope_norms.norm FROM scope_norms)
),
ranked AS (
    SELECT id, library_id, norm, year,
           FIRST_VALUE(id)   OVER w AS survivor_id,
           FIRST_VALUE(year) OVER w AS survivor_year,
           ROW_NUMBER()      OVER w AS rn
    FROM normalized
    WHERE norm <> ''
    WINDOW w AS (
        PARTITION BY library_id, norm
        ORDER BY retitled DESC,
                 (tmdb_id IS NOT NULL OR tvdb_id IS NOT NULL) DESC,
                 (poster_path IS NOT NULL) DESC,
                 (year IS NOT NULL) DESC,
                 created_at ASC,
                 id ASC
    )
)
SELECT id AS loser_id, survivor_id::uuid AS survivor_id
FROM ranked
WHERE rn > 1
  AND (year IS NULL OR survivor_year IS NULL OR abs(year - survivor_year) <= 5);

-- name: ListScopeAncestors :many
-- The live items of one type in one library among the given items and their
-- ancestors: the artists (or authors) a directory scan touched, read after
-- that scan's merges so an album that moved to a surviving artist is found
-- under it.
WITH RECURSIVE scope AS (
    SELECT mi.id, mi.parent_id FROM media_items mi WHERE mi.id = ANY(@item_ids::uuid[])
    UNION
    SELECT mi.id, mi.parent_id FROM media_items mi JOIN scope s ON mi.id = s.parent_id
)
SELECT mi.id
FROM media_items mi
WHERE mi.id IN (SELECT scope.id FROM scope)
  AND mi.library_id = @library_id
  AND mi.type = @item_type
  AND mi.deleted_at IS NULL
ORDER BY mi.id;

-- name: ListDuplicateChildItems :many
-- Lists duplicate parented media items (e.g. albums under an artist) that
-- share a normalized title within the same parent. Used by music dedupe to
-- collapse variant album rows caused by inconsistent tag spellings across
-- tracks (e.g. "Abbey Road" vs "Abbey Road (Remastered)"). Normalization
-- matches ListDuplicateTopLevelItems: strips articles, trailing years,
-- ampersand/and, and non-alphanumeric characters. Survivor is the most
-- enriched row (external ids > poster > year > oldest). Year mismatches
-- block the merge so a re-release with a different year stays distinct.
-- Except albums: their songs say whether they are one (media.sameAlbums),
-- and those of one album can have several years. Of these the oldest one
-- with a poster survives, with its plays: another has a year or an id only
-- because its tags are newer.
-- Child rows can rely on original_title (album-tag spellings vary), so
-- coalesce to original_title first. The bracket-strip and season-marker
-- regexes inside normalize_dedupe_title() are no-ops on child titles
-- (albums don't carry "[release-group]" prefixes or "S2" suffixes), so
-- using the same function is safe and keeps one definition.
-- Except audiobooks: their original_title holds the author (the scanner
-- stashes it there), so it would make every book by one author a
-- "duplicate" of the others. They compare by title alone. One that an admin
-- has given the title of another one goes first, and so does a series.
WITH normalized AS (
    SELECT id, parent_id, type, year, tmdb_id, tvdb_id, musicbrainz_id,
           poster_path, created_at,
           (type IN ('audiobook', 'book_series') AND 'title' = ANY(locked_fields)) AS retitled,
           normalize_dedupe_title(CASE WHEN type = 'audiobook' THEN title
                                       ELSE coalesce(NULLIF(original_title, ''), title) END) AS norm
    FROM media_items
    WHERE type = $1
      AND parent_id IS NOT NULL
      AND deleted_at IS NULL
      AND (sqlc.narg('parent_id')::uuid IS NULL OR parent_id = sqlc.narg('parent_id'))
),
ranked AS (
    SELECT id, parent_id, type, norm, year,
           FIRST_VALUE(id)   OVER w AS survivor_id,
           FIRST_VALUE(year) OVER w AS survivor_year,
           ROW_NUMBER()      OVER w AS rn
    FROM normalized
    WHERE norm <> ''
    WINDOW w AS (
        PARTITION BY parent_id, norm
        ORDER BY retitled DESC,
                 (type <> 'album' AND (tmdb_id IS NOT NULL OR tvdb_id IS NOT NULL OR musicbrainz_id IS NOT NULL)) DESC,
                 (poster_path IS NOT NULL) DESC,
                 (type <> 'album' AND year IS NOT NULL) DESC,
                 created_at ASC,
                 id ASC
    )
)
SELECT id AS loser_id, survivor_id::uuid AS survivor_id
FROM ranked
WHERE rn > 1
  AND (type = 'album' OR year IS NULL OR survivor_year IS NULL OR year = survivor_year)
ORDER BY parent_id, norm, rn;

-- name: ListAudiobooksOfOneTitle :many
-- The live audiobooks of a library that share their title with another one, and have files. Whether two
-- of them are one book is up to who they are by, and from what series (scanner.mergeAudiobooks).
--
-- The books of one title follow each other, and the one that others are merged into comes first: one
-- that an admin has edited, or its author or series, then one with a cover, and else the oldest.
WITH books AS (
    SELECT mi.id, mi.parent_id, mi.year, mi.original_title, mi.created_at,
           mi.poster_path IS NOT NULL        AS has_poster,
           mi.tmdb_id IS NOT NULL            AS has_id,
           cardinality(mi.locked_fields) > 0 AS edited,
           normalize_dedupe_title(mi.title)  AS title_key
    FROM media_items mi
    WHERE mi.library_id = $1
      AND mi.type = 'audiobook'
      AND mi.deleted_at IS NULL
)
SELECT books.id, books.title_key::text AS title_key, books.year, COALESCE(books.original_title, '')::text AS first_author,
       author.id AS author_id, COALESCE(author.title, '')::text AS author,
       series.id AS series_id, COALESCE(series.title, '')::text AS series
FROM books
LEFT JOIN media_items series ON series.id = books.parent_id AND series.type = 'book_series'
LEFT JOIN media_items author ON author.id = COALESCE(series.parent_id, books.parent_id)
WHERE books.title_key <> ''
  AND books.title_key IN (SELECT b.title_key FROM books b GROUP BY b.title_key HAVING count(*) > 1)
  AND (EXISTS (SELECT 1 FROM media_files mf WHERE mf.media_item_id = books.id AND mf.status = 'active')
       OR EXISTS (
           SELECT 1 FROM media_items chapter
           JOIN media_files mf ON mf.media_item_id = chapter.id AND mf.status = 'active'
           WHERE chapter.parent_id = books.id AND chapter.deleted_at IS NULL
       ))
ORDER BY books.title_key,
         (books.edited OR COALESCE(cardinality(author.locked_fields), 0) > 0 OR COALESCE(cardinality(series.locked_fields), 0) > 0) DESC,
         books.has_poster DESC, books.has_id DESC, books.created_at, books.id;

-- name: ListAudiobooksOfOneFolder :many
-- The live audiobooks of a library whose chapters all lie in one folder, together with those of another
-- one: they are the same book. Up to v2.4, the tags of each file said who it was by, and a new file got
-- another entry than the others if an admin had given the book, its author or its series another title.
-- Which one stays is as in ListAudiobooksOfOneTitle.
WITH books AS (
    SELECT chapter.parent_id AS id, min(regexp_replace(mf.file_path, '[^/\\]+$', '')) AS folder
    FROM media_items chapter
    JOIN media_files mf ON mf.media_item_id = chapter.id AND mf.status = 'active'
    WHERE chapter.library_id = $1
      AND chapter.type = 'audiobook_chapter'
      AND chapter.deleted_at IS NULL
    GROUP BY chapter.parent_id
    HAVING count(DISTINCT regexp_replace(mf.file_path, '[^/\\]+$', '')) = 1
),
ranked AS (
    SELECT mi.id,
           FIRST_VALUE(mi.id) OVER w AS survivor_id,
           ROW_NUMBER()       OVER w AS rn
    FROM books
    JOIN media_items mi ON mi.id = books.id AND mi.type = 'audiobook' AND mi.deleted_at IS NULL
    LEFT JOIN media_items series ON series.id = mi.parent_id AND series.type = 'book_series'
    LEFT JOIN media_items author ON author.id = COALESCE(series.parent_id, mi.parent_id)
    WHERE books.folder IN (SELECT b.folder FROM books b GROUP BY b.folder HAVING count(*) > 1)
    WINDOW w AS (
        PARTITION BY books.folder
        ORDER BY (cardinality(mi.locked_fields) > 0 OR COALESCE(cardinality(author.locked_fields), 0) > 0 OR COALESCE(cardinality(series.locked_fields), 0) > 0) DESC,
                 (mi.poster_path IS NOT NULL) DESC, (mi.tmdb_id IS NOT NULL) DESC, mi.created_at, mi.id
    )
)
SELECT ranked.id AS loser_id, ranked.survivor_id::uuid AS survivor_id
FROM ranked
WHERE ranked.rn > 1;

-- name: ListSpreadAudiobooks :many
-- The files of the live audiobooks of a library that lie in more than one folder, or that are several
-- without chapters, book by book, the oldest file first. item_id is the chapter, or the book itself.
-- An older scanner has made one of all books with one title (scanner.takeBooksApart).
WITH files AS (
    SELECT book.id AS book_id, book.created_at AS book_since, leaf.id AS item_id, leaf.index,
           mf.id AS file_id, mf.file_path, mf.created_at
    FROM media_items leaf
    JOIN media_files mf   ON mf.media_item_id = leaf.id AND mf.status = 'active'
    JOIN media_items book ON book.id = CASE WHEN leaf.type = 'audiobook' THEN leaf.id ELSE leaf.parent_id END
                         AND book.type = 'audiobook' AND book.deleted_at IS NULL
    WHERE leaf.library_id = $1
      AND leaf.type IN ('audiobook', 'audiobook_chapter')
      AND leaf.deleted_at IS NULL
),
spread AS (
    SELECT files.book_id
    FROM files
    GROUP BY files.book_id
    HAVING count(DISTINCT regexp_replace(files.file_path, '[^/\\]+$', '')) > 1
        OR count(*) FILTER (WHERE files.item_id = files.book_id) > 1
)
SELECT files.book_id, files.item_id, files.index, files.file_id, files.file_path, files.created_at
FROM files
JOIN spread ON spread.book_id = files.book_id
ORDER BY files.book_since, files.book_id, files.created_at, files.file_path;

-- name: ListAudiobookNamesakes :many
-- The audiobooks of a library that have one of these titles, with their authors and series, the oldest
-- first. The hidden ones, too: up to v3.2.1, a scan hid all of them but one (scanner.takeBooksApart).
-- hidden_chapters has the numbers of those that it hid then: the one that stayed had a chapter with that.
SELECT mi.id, COALESCE(mi.original_title, '')::text AS first_author, mi.deleted_at,
       COALESCE(author.title, '')::text AS author, COALESCE(series.title, '')::text AS series,
       ('title' = ANY(COALESCE(series.locked_fields, '{}')))::boolean AS series_retitled,
       ARRAY(
           SELECT c.index FROM media_items c
           WHERE c.parent_id = mi.id AND c.type = 'audiobook_chapter' AND c.deleted_at IS NOT NULL AND c.index IS NOT NULL
           ORDER BY c.index
       )::int[] AS hidden_chapters
FROM media_items mi
LEFT JOIN media_items series ON series.id = mi.parent_id AND series.type = 'book_series'
LEFT JOIN media_items author ON author.id = COALESCE(series.parent_id, mi.parent_id)
WHERE mi.library_id = @library_id
  AND mi.type = 'audiobook'
  AND normalize_dedupe_title(mi.title) <> ''
  AND normalize_dedupe_title(mi.title) IN (SELECT normalize_dedupe_title(t) FROM unnest(@titles::text[]) AS t)
ORDER BY mi.created_at, mi.id;

-- name: RestoreAudiobookChapters :exec
-- Brings back the chapters of an audiobook that a merge has hidden with it, one of each number. Not
-- those that are still there: they were moved to the other book then, and come back themselves (@going).
UPDATE media_items mi
SET deleted_at = NULL, updated_at = NOW()
WHERE mi.id IN (
    SELECT DISTINCT ON (c.index, CASE WHEN c.index IS NULL THEN c.title END) c.id
    FROM media_items c
    WHERE c.parent_id = @book_id::uuid
      AND c.type = 'audiobook_chapter'
      AND c.deleted_at IS NOT NULL
      AND NOT EXISTS (
          SELECT 1 FROM media_items other
          WHERE (other.id = ANY(@going::uuid[]) OR other.parent_id = @book_id::uuid AND other.deleted_at IS NULL)
            AND (other.index = c.index OR lower(other.title) = lower(c.title))
      )
    ORDER BY c.index, CASE WHEN c.index IS NULL THEN c.title END, c.created_at, c.id
);

-- name: ListPhantomAudiobooks :many
-- Audiobook rows in a library that have neither active files of their
-- own nor any audiobook_chapter children with active files. These can
-- exist after a misaligned scan (e.g. parent row created from one
-- pass, files attached to a different parent on another pass) and
-- show up as broken tiles in the UI. Soft-deleting them removes the
-- ghost row without touching on-disk content.
SELECT id
FROM media_items mi
WHERE mi.type = 'audiobook'
  AND mi.library_id = $1
  AND mi.deleted_at IS NULL
  AND NOT EXISTS (
      SELECT 1 FROM media_files mf
      WHERE mf.media_item_id = mi.id
        AND mf.status = 'active'
  )
  AND NOT EXISTS (
      SELECT 1 FROM media_items child
      WHERE child.parent_id = mi.id
        AND child.deleted_at IS NULL
  );

-- name: ListEmptyBookAuthors :many
-- The authors and the series in a library of audiobooks that no book is left of: the last one was
-- moved, or merged into another one. The scan hides them (PruneEmptyBookAuthors).
WITH empty_series AS (
    SELECT mi.id
    FROM media_items mi
    WHERE mi.type = 'book_series'
      AND mi.library_id = $1
      AND mi.deleted_at IS NULL
      AND NOT EXISTS (
          SELECT 1 FROM media_items child
          WHERE child.parent_id = mi.id
            AND child.deleted_at IS NULL
      )
)
SELECT id FROM empty_series
UNION ALL
SELECT mi.id
FROM media_items mi
WHERE mi.type = 'book_author'
  AND mi.library_id = $1
  AND mi.deleted_at IS NULL
  AND NOT EXISTS (
      SELECT 1 FROM media_items child
      WHERE child.parent_id = mi.id
        AND child.deleted_at IS NULL
        AND child.id NOT IN (SELECT empty_series.id FROM empty_series)
  );

-- name: ListCollabArtistMerges :many
-- Finds artists whose title matches a collaboration pattern and whose
-- primary OR secondary name already exists as a separate standalone
-- artist in the same library. Returns (loser_id, survivor_id) pairs so
-- the caller can reparent children and soft-delete losers via the
-- existing merge plumbing. Conservative: only merges when at least one
-- side is an actual row — so "Simon & Garfunkel" (no "Simon" row, no
-- "Garfunkel" row) is left alone.
--
-- Two-sided matching: tries the LEFT name (everything before the first
-- separator) first, then falls back to the RIGHT name (everything after
-- the LAST separator). The right-side fallback catches "X & Famous"
-- rows where the famous guest is the canonical the library knows about
-- and X is a one-off feature; without it, "Glen Campbell & Elton John"
-- stays orphaned forever because no Glen Campbell row exists.
--
-- Separator set: comma, slash, "&", "and", "feat", "ft", "featuring",
-- "with", and " - " (whitespace-bounded hyphen, for the "Bo Diddley -
-- Muddy Waters - Little Walter" multi-artist tag style). Naked
-- in-name hyphens like Wu-Tang Clan or Jay-Z are unaffected because
-- the separator requires whitespace on both sides.
--
-- DISTINCT ON dedupes per-loser when both halves match an existing
-- canonical; the ORDER BY makes the left match win, matching the
-- existing precedence convention.
--
-- Each candidate name is matched against the stored title_fold
-- (lower(unaccent(title)), migration 00062) by plain equality, one join per
-- side, so the planner can hash-join collabs against the library's
-- artists. The former "unaccent(p.title) = left OR = right" condition forced
-- a nested loop that unaccented every artist once per collab row, on every
-- music scan.
WITH collabs AS (
    SELECT c.id AS collab_id,
           c.library_id,
           unaccent(regexp_replace(
               c.title,
               '(\s*,\s*|\s*/\s*|\s+(&|and|feat\.?|ft\.?|featuring|with)\s+|\s+-\s+).+$',
               '',
               'i'
           )) AS left_primary,
           unaccent(regexp_replace(
               c.title,
               '^.+(\s*,\s*|\s*/\s*|\s+(&|and|feat\.?|ft\.?|featuring|with)\s+|\s+-\s+)',
               '',
               'i'
           )) AS right_primary
    FROM media_items c
    WHERE c.type = 'artist'
      AND c.parent_id IS NULL
      AND c.deleted_at IS NULL
      AND c.title ~* '(\s*,\s*|\s*/\s*|\s+(&|and|feat\.?|ft\.?|featuring|with)\s+|\s+-\s+)'
      AND (sqlc.narg('library_id')::uuid IS NULL OR c.library_id = sqlc.narg('library_id'))
),
matches AS (
    SELECT c.collab_id, p.id AS survivor_id, 0 AS side
    FROM collabs c
    JOIN media_items p
      ON p.title_fold = lower(c.left_primary)
     AND p.type = 'artist'
     AND p.parent_id IS NULL
     AND p.deleted_at IS NULL
     AND p.library_id = c.library_id
     AND p.id <> c.collab_id
    UNION ALL
    SELECT c.collab_id, p.id AS survivor_id, 1 AS side
    FROM collabs c
    JOIN media_items p
      ON p.title_fold = lower(c.right_primary)
     AND p.type = 'artist'
     AND p.parent_id IS NULL
     AND p.deleted_at IS NULL
     AND p.library_id = c.library_id
     AND p.id <> c.collab_id
)
SELECT DISTINCT ON (matches.collab_id)
       matches.collab_id AS loser_id,
       matches.survivor_id::uuid AS survivor_id
FROM matches
ORDER BY matches.collab_id,
         -- left-match first.
         matches.side ASC;

-- name: ReparentMediaItem :exec
UPDATE media_items
SET parent_id  = $2,
    updated_at = NOW()
WHERE id = $1;

-- name: MoveEpisode :exec
-- An older scanner has filed an episode under another show (scanner.findMisfiled).
-- It moves to a season of its own one, with its watch progress and what an admin
-- has edited (locked_fields). What it had from the other show's metadata goes, and
-- the enricher looks it up anew.
UPDATE media_items
SET parent_id                = @season_id,
    title                    = CASE WHEN 'title' = ANY(locked_fields) THEN title ELSE @title::text END,
    sort_title               = CASE WHEN locked_fields && ARRAY['title', 'sort_title'] THEN sort_title ELSE @title::text END,
    summary                  = CASE WHEN 'summary' = ANY(locked_fields) THEN summary END,
    rating                   = CASE WHEN 'rating' = ANY(locked_fields) THEN rating END,
    originally_available_at  = CASE WHEN 'originally_available_at' = ANY(locked_fields) THEN originally_available_at END,
    thumb_path               = NULL,
    last_enrich_attempted_at = NULL,
    updated_at               = NOW()
WHERE id = @id AND type = 'episode' AND deleted_at IS NULL;

-- name: RefileMusicItem :exec
-- Somebody has corrected the tags of a song, or those of all songs of an album. The item
-- gets the title, the place and the MusicBrainz IDs that they have now. It keeps the rest,
-- and what an admin has edited (locked_fields). SetYearAndGenres is for the year.
UPDATE media_items
SET parent_id                    = sqlc.narg(parent_id)::uuid,
    title                        = CASE WHEN 'title' = ANY(locked_fields) THEN title ELSE @title::text END,
    sort_title                   = CASE WHEN locked_fields && ARRAY['title', 'sort_title'] THEN sort_title ELSE @sort_title::text END,
    index                        = sqlc.narg(index)::int,
    disc_number                  = sqlc.narg(disc_number)::int,
    musicbrainz_id               = sqlc.narg(musicbrainz_id)::uuid,
    musicbrainz_release_id       = sqlc.narg(musicbrainz_release_id)::uuid,
    musicbrainz_release_group_id = sqlc.narg(musicbrainz_release_group_id)::uuid,
    musicbrainz_artist_id        = sqlc.narg(musicbrainz_artist_id)::uuid,
    musicbrainz_album_artist_id  = sqlc.narg(musicbrainz_album_artist_id)::uuid,
    updated_at                   = NOW()
WHERE id = @id AND type IN ('album', 'track') AND deleted_at IS NULL;

-- name: RefileBookItem :exec
-- The folder of an audiobook has another name now, or that of its author or series, or a book lies
-- below another one of these. The item gets the title and the place that go with it, a book its
-- author, and a chapter its number in another book. It keeps the rest, and what an admin has edited
-- (locked_fields).
UPDATE media_items
SET parent_id      = sqlc.narg(parent_id)::uuid,
    title          = CASE WHEN 'title' = ANY(locked_fields) THEN title ELSE @title::text END,
    sort_title     = CASE WHEN locked_fields && ARRAY['title', 'sort_title'] THEN sort_title ELSE @sort_title::text END,
    original_title = CASE WHEN 'original_title' = ANY(locked_fields) THEN original_title ELSE COALESCE(sqlc.narg(original_title)::text, original_title) END,
    index          = CASE WHEN parent_id IS NOT DISTINCT FROM sqlc.narg(parent_id)::uuid THEN index ELSE sqlc.narg(number)::int END,
    updated_at     = NOW()
WHERE id = @id AND type IN ('book_author', 'book_series', 'audiobook', 'audiobook_chapter') AND deleted_at IS NULL;

-- name: RenameArtist :execrows
-- Somebody has corrected the name of an artist in the tags of all songs. What was looked up
-- under the old name goes: it can be another artist's. Nothing happens if an admin has named
-- the artist, or if songs of others name the artist too: their tags have the old name.
UPDATE media_items a
SET title                    = @title::text,
    sort_title               = CASE WHEN 'sort_title' = ANY(a.locked_fields) THEN a.sort_title ELSE @sort_title::text END,
    summary                  = CASE WHEN 'summary' = ANY(a.locked_fields) THEN a.summary END,
    poster_path              = NULL,
    fanart_path              = NULL,
    logo_path                = NULL,
    banner_path              = NULL,
    musicbrainz_id           = sqlc.narg(musicbrainz_id)::uuid,
    musicbrainz_artist_id    = sqlc.narg(musicbrainz_artist_id)::uuid,
    last_enrich_attempted_at = NULL,
    updated_at               = NOW()
WHERE a.id = @id AND a.type = 'artist' AND a.deleted_at IS NULL
  AND NOT ('title' = ANY(a.locked_fields))
  AND NOT EXISTS (
      SELECT 1
      FROM track_artists ta
      JOIN media_items t ON t.id = ta.track_id AND t.deleted_at IS NULL
      JOIN media_items al ON al.id = t.parent_id
      WHERE ta.artist_id = a.id AND al.parent_id IS DISTINCT FROM a.id);

-- name: IsArtistRenamed :one
-- Whether an artist can take the place of a newer one, who has the name that the tags of
-- their songs have now. In a watched library the albums get it one after the other, and the
-- first one has made the new artist: all songs there are older than that, as they were on the
-- old one. One that an admin has edited stays, and so does a guest on songs of others.
SELECT (older.created_at < newer.created_at
        AND cardinality(newer.locked_fields) = 0
        AND NOT EXISTS (
            SELECT 1
            FROM media_items al
            LEFT JOIN media_items t ON t.parent_id = al.id AND t.type = 'track' AND t.deleted_at IS NULL
            WHERE al.parent_id = newer.id
              AND al.deleted_at IS NULL
              AND (al.type <> 'album' OR t.created_at >= newer.created_at))
        AND NOT EXISTS (
            SELECT 1
            FROM track_artists ta
            JOIN media_items t ON t.id = ta.track_id AND t.deleted_at IS NULL
            JOIN media_items al ON al.id = t.parent_id
            WHERE ta.artist_id IN (older.id, newer.id)
              AND al.parent_id NOT IN (older.id, newer.id)))::boolean AS renamed
FROM media_items older
JOIN media_items newer ON newer.id = @newer_id
WHERE older.id = @older_id;

-- name: IsBookRenamed :one
-- IsArtistRenamed for an audiobook, a chapter of it, its author or its series: whether an item can take
-- the place of a newer one, which has the name that its folder has now (media.TakePlace). If the files
-- get there one after the other, an earlier scan has made that for the first ones. The library knew all
-- files there before then.
WITH RECURSIVE below AS (
    SELECT mi.id FROM media_items mi WHERE mi.id = @newer_id
    UNION ALL
    SELECT mi.id
    FROM below
    JOIN media_items mi ON mi.parent_id = below.id AND mi.deleted_at IS NULL
),
files AS (
    SELECT mf.created_at
    FROM below
    JOIN media_files mf ON mf.media_item_id = below.id
)
SELECT (older.created_at < newer.created_at
        AND cardinality(newer.locked_fields) = 0
        AND EXISTS (SELECT 1 FROM files)
        AND NOT EXISTS (SELECT 1 FROM files WHERE files.created_at >= newer.created_at))::boolean AS renamed
FROM media_items older
JOIN media_items newer ON newer.id = @newer_id
WHERE older.id = @older_id;

-- name: ListRetitledArtists :many
-- The artists of a library that an admin has given another name, with a file of each album:
-- it says what the artist is called in the tags (scanner.artistNamed).
SELECT DISTINCT ON (a.created_at, a.id, al.id) a.id, mf.file_path
FROM media_items a
JOIN media_items al ON al.parent_id = a.id AND al.type = 'album' AND al.deleted_at IS NULL
JOIN media_items t ON t.parent_id = al.id AND t.type = 'track' AND t.deleted_at IS NULL
JOIN media_files mf ON mf.media_item_id = t.id AND mf.status = 'active'
WHERE a.library_id = $1
  AND a.type = 'artist'
  AND a.deleted_at IS NULL
  AND 'title' = ANY(a.locked_fields)
ORDER BY a.created_at, a.id, al.id, mf.created_at, mf.file_path;

-- name: ListRetitledBooks :many
-- The authors, the series and the audiobooks of a library that an admin has given another title, each with
-- the books below it, and of these the oldest file in each folder: it says what the folders are called
-- (scanner.loadRetitledBooks). first_author is who a book was by when it was filed.
--
-- Mostly there are few of them, but the planner takes them for many, and would read the whole library
-- for that. OFFSET 0 has it look up what is below each.
WITH RECURSIVE below AS (
    SELECT mi.id AS retitled_id, mi.type AS retitled_type, mi.id, mi.type,
           CASE WHEN mi.type = 'audiobook' THEN mi.id END AS book_id,
           CASE WHEN mi.type = 'audiobook' THEN mi.original_title END AS first_author
    FROM media_items mi
    WHERE mi.library_id = $1
      AND mi.type IN ('book_author', 'book_series', 'audiobook')
      AND mi.deleted_at IS NULL
      AND 'title' = ANY(mi.locked_fields)
    UNION ALL
    SELECT below.retitled_id, below.retitled_type, child.id, child.type,
           CASE WHEN child.type = 'audiobook' THEN child.id ELSE below.book_id END,
           CASE WHEN child.type = 'audiobook' THEN child.original_title ELSE below.first_author END
    FROM below
    CROSS JOIN LATERAL (
        SELECT c.id, c.type, c.original_title
        FROM media_items c
        WHERE c.parent_id = below.id AND c.deleted_at IS NULL
        OFFSET 0
    ) child
),
files AS (
    SELECT below.retitled_id, below.retitled_type, below.book_id, below.first_author,
           mf.id AS file_id, mf.file_path, mf.created_at,
           regexp_replace(mf.file_path, '[^/\\]+$', '') AS folder
    FROM below
    CROSS JOIN LATERAL (
        SELECT f.id, f.file_path, f.created_at
        FROM media_files f
        WHERE f.media_item_id = below.id AND f.status = 'active'
        OFFSET 0
    ) mf
    WHERE below.book_id IS NOT NULL
)
SELECT DISTINCT ON (files.retitled_id, files.book_id, files.folder)
       files.retitled_id, files.retitled_type, files.book_id::uuid AS book_id, COALESCE(files.first_author, '')::text AS first_author,
       files.file_id, files.file_path, files.created_at
FROM files
ORDER BY files.retitled_id, files.book_id, files.folder, files.created_at, files.file_path;

-- name: ReparentMediaFilesByItem :exec
-- Reassigns every media_file of one title to another, when the first is merged into the
-- second. What was picked for outposts goes with it.
WITH moved AS (
    UPDATE outpost_pins p SET item_id = sqlc.arg(to_item)::uuid
    WHERE p.item_id = sqlc.arg(from_item)::uuid
      AND NOT EXISTS (SELECT 1 FROM outpost_pins o WHERE o.link_id = p.link_id AND o.item_id = sqlc.arg(to_item)::uuid)
), twice AS (
    DELETE FROM outpost_pins p
    WHERE p.item_id = sqlc.arg(from_item)::uuid
      AND EXISTS (SELECT 1 FROM outpost_pins o WHERE o.link_id = p.link_id AND o.item_id = sqlc.arg(to_item)::uuid)
)
UPDATE media_files
SET media_item_id = sqlc.arg(to_item)::uuid,
    scanned_at    = NOW()
WHERE media_item_id = sqlc.arg(from_item)::uuid;

-- name: ListMediaItems :many
SELECT id, library_id, type, title, sort_title, original_title, year,
       summary, tagline, rating, audience_rating, content_rating, duration_ms,
       genres, tags, tmdb_id, tvdb_id, imdb_id, musicbrainz_id,
       parent_id, index, poster_path, fanart_path, thumb_path,
       originally_available_at, created_at, updated_at, deleted_at
FROM media_items
WHERE library_id = $1
  AND type = $2
  AND deleted_at IS NULL
ORDER BY sort_title, id
LIMIT $3 OFFSET $4;

-- name: ListMediaItemsByTMDBIDs :many
-- Returns the (id, library_id, tmdb_id) for every top-level media item that
-- matches one of the supplied TMDB IDs for the given type. Used by Discover
-- to mark search results as already-in-library in a single round-trip rather
-- than per-result.
--
-- Scoped to what the CALLER can see. It used to be deliberately
-- library-agnostic — "available somewhere" — but "somewhere" included
-- libraries the caller has no grant on and titles above their rating ceiling,
-- so the in_library flag was a one-bit existence oracle per TMDB title that no
-- other endpoint would answer. Every sibling listing injects both predicates;
-- this one now does too. NULL on either arg = admin / unrestricted.
-- linked: the title is a linked server's.
SELECT mi.id, mi.library_id, mi.tmdb_id,
       (mi.library_id IN (SELECT ll.id FROM libraries ll WHERE ll.link_id IS NOT NULL))::bool AS linked
FROM media_items mi
WHERE mi.type = $1
  AND mi.tmdb_id = ANY(sqlc.arg('tmdb_ids')::int[])
  AND mi.parent_id IS NULL
  AND mi.deleted_at IS NULL
  AND (sqlc.narg('library_ids')::uuid[] IS NULL
       OR mi.library_id = ANY(sqlc.narg('library_ids')::uuid[]))
  AND (sqlc.narg('max_rating_rank')::int IS NULL
       OR content_rating_rank(mi.content_rating) <= sqlc.narg('max_rating_rank')::int)
  AND media_item_labels_permitted(mi.labels, mi.parent_id, sqlc.narg('blocked_labels')::text[], sqlc.narg('allowed_labels')::text[]);

-- name: ListMediaItemsMissingArt :many
-- Returns top-level items (movies + shows) that have no poster so the
-- maintenance backfill can re-run metadata enrichment on them. Seasons and
-- episodes are excluded — enriching a show cascades down to them.
SELECT id, library_id, type, title, sort_title, original_title, year,
       summary, tagline, rating, audience_rating, content_rating, duration_ms,
       genres, tags, tmdb_id, tvdb_id, imdb_id, musicbrainz_id,
       parent_id, index, poster_path, fanart_path, thumb_path,
       originally_available_at, created_at, updated_at, deleted_at
FROM media_items
WHERE type IN ('movie', 'show')
  AND poster_path IS NULL
  AND deleted_at IS NULL
  AND library_id NOT IN (SELECT ll.id FROM libraries ll WHERE ll.link_id IS NOT NULL)
ORDER BY created_at DESC
LIMIT $1;

-- name: ListMediaItemsMissingArtDue :many
-- The scheduled refresh_missing_art backfill's pool: poster-less top-level
-- items whose last enrichment attempt is older than the retry interval (or
-- was never made), least recently attempted first. The backfill stamps
-- last_enrich_attempted_at on every attempt, so the same newest titles are
-- no longer re-run every 2 h while older ones never get a turn.
SELECT id, title
FROM media_items
WHERE type IN ('movie', 'show')
  AND poster_path IS NULL
  AND deleted_at IS NULL
  AND library_id NOT IN (SELECT ll.id FROM libraries ll WHERE ll.link_id IS NOT NULL)
  AND (last_enrich_attempted_at IS NULL
       OR last_enrich_attempted_at < NOW() - make_interval(hours => sqlc.arg(retry_after_hours)::int))
ORDER BY last_enrich_attempted_at ASC NULLS FIRST, created_at DESC
LIMIT sqlc.arg(batch_limit);

-- name: ListMusicToLookUp :many
-- The albums without a cover or description, and the artists without a picture,
-- that weren't looked up within the retry interval. The ones without a picture
-- come first, then the ones that were never looked up, then the newest. An artist
-- that is only named on others' tracks has no folder for a picture, and isn't in
-- the list. due is how many there are in all, also over the limit.
SELECT mi.id, count(*) OVER () AS due
FROM media_items mi
WHERE mi.type IN ('album', 'artist')
  AND mi.deleted_at IS NULL
  AND mi.library_id NOT IN (SELECT ll.id FROM libraries ll WHERE ll.link_id IS NOT NULL)
  AND (mi.poster_path IS NULL OR (mi.type = 'album' AND mi.summary IS NULL))
  AND (mi.last_enrich_attempted_at IS NULL
       OR mi.last_enrich_attempted_at < NOW() - make_interval(hours => sqlc.arg(retry_after_hours)::int))
  AND EXISTS (SELECT 1 FROM media_items child
              WHERE child.parent_id = mi.id AND child.deleted_at IS NULL)
ORDER BY mi.poster_path IS NOT NULL, mi.last_enrich_attempted_at NULLS FIRST, mi.created_at DESC, mi.id
LIMIT sqlc.arg(batch_limit);

-- name: CountMediaItemsMissingArt :one
-- Snapshot count for the /api/v1/jobs status surface. Same predicate as
-- ListMediaItemsMissingArt above so the count and the list always agree.
SELECT count(*)::int AS missing_art_count
FROM media_items
WHERE type IN ('movie', 'show')
  AND poster_path IS NULL
  AND deleted_at IS NULL
  AND library_id NOT IN (SELECT ll.id FROM libraries ll WHERE ll.link_id IS NOT NULL);

-- name: ListTopLevelItemsWithArt :many
-- Keyset-paged walk over top-level items (movies + shows) that CLAIM artwork,
-- for the dangling-artwork verification sweep: a poster_path can outlive its
-- file (a release upgrade replaces the movie folder's contents, the operator
-- deletes poster.jpg, a sync tool drops it) and nothing else ever re-checks —
-- the missing-art queries above only see poster_path IS NULL. Narrow
-- projection on purpose: the sweep only stats paths, it doesn't render items.
-- library_id lets it resolve each path against that library's roots only.
SELECT id, library_id, type, poster_path, fanart_path
FROM media_items
WHERE type IN ('movie', 'show')
  AND deleted_at IS NULL
  AND library_id NOT IN (SELECT ll.id FROM libraries ll WHERE ll.link_id IS NOT NULL)
  AND (poster_path IS NOT NULL OR fanart_path IS NOT NULL)
  AND media_items.id > sqlc.arg(after_id)
ORDER BY id
LIMIT sqlc.arg(batch_limit);

-- name: ListSharedArt :many
-- The live films, shows, seasons and books whose picture is also that of another one
-- of their library, a row for each such picture, those of one picture together. Up to
-- v3.2.1, films in one folder all got the first one's poster.jpg, and the seasons of a
-- new show that of the season whose file was looked up first.
SELECT shared.id, shared.library_id, shared.kind::text AS kind, shared.path::text AS path, shared.last_enrich_attempted_at
FROM (
    SELECT art.id, art.library_id, art.type, art.index, art.created_at, art.last_enrich_attempted_at, art.kind, art.path,
           COUNT(*) OVER (PARTITION BY art.library_id, art.kind, art.path) AS titles
    FROM (
        SELECT mi.id, mi.library_id, mi.type, mi.index, mi.created_at, mi.last_enrich_attempted_at, kinds.kind,
               CASE kinds.kind WHEN 'poster' THEN mi.poster_path WHEN 'fanart' THEN mi.fanart_path WHEN 'logo' THEN mi.logo_path
                               WHEN 'banner' THEN mi.banner_path ELSE mi.disc_art_path END AS path
        FROM media_items mi
        CROSS JOIN unnest(ARRAY['poster', 'fanart', 'logo', 'banner', 'disc']) AS kinds(kind)
        WHERE mi.type IN ('movie', 'show', 'season', 'book')
          AND mi.deleted_at IS NULL
          AND mi.library_id NOT IN (SELECT ll.id FROM libraries ll WHERE ll.link_id IS NOT NULL)
    ) art
    WHERE art.path <> ''
) shared
WHERE shared.titles > 1
ORDER BY shared.library_id, shared.path, shared.kind, shared.type, shared.index, shared.created_at, shared.id;

-- name: ClearMediaItemArtPaths :exec
-- Selectively NULLs artwork paths whose files were verified missing on disk,
-- so clients fall back to a titled placeholder instead of a 404 tile and the
-- missing-art backfill can re-enrich the item. A dedicated statement because
-- UpdateMediaItemMetadata deliberately COALESCEs art paths (nil = keep) and
-- so can never clear one.
UPDATE media_items
SET poster_path = CASE WHEN sqlc.arg(clear_poster)::boolean THEN NULL ELSE poster_path END,
    fanart_path = CASE WHEN sqlc.arg(clear_fanart)::boolean THEN NULL ELSE fanart_path END,
    updated_at  = NOW()
WHERE id = sqlc.arg(id);

-- name: MoveMediaItemArt :exec
-- The folder with an item's pictures has another name now, and they are in there
-- (scanner.replaceLostArt). NULL keeps the stored path.
UPDATE media_items
SET poster_path   = COALESCE(sqlc.narg(poster_path)::text, poster_path),
    fanart_path   = COALESCE(sqlc.narg(fanart_path)::text, fanart_path),
    thumb_path    = COALESCE(sqlc.narg(thumb_path)::text, thumb_path),
    logo_path     = COALESCE(sqlc.narg(logo_path)::text, logo_path),
    banner_path   = COALESCE(sqlc.narg(banner_path)::text, banner_path),
    disc_art_path = COALESCE(sqlc.narg(disc_art_path)::text, disc_art_path),
    updated_at    = NOW()
WHERE id = sqlc.arg(id);

-- name: CountUnmatchedTopLevelItems :one
-- Snapshot count of top-level rows with no provider IDs at all. Drives the
-- "N shows need manual matching" surface; same predicate as
-- ListUnmatchedTopLevelItems so counts and list agree.
SELECT count(*)::int AS unmatched_count
FROM media_items
WHERE parent_id IS NULL
  AND deleted_at IS NULL
  AND library_id NOT IN (SELECT ll.id FROM libraries ll WHERE ll.link_id IS NOT NULL)
  AND type IN ('movie', 'show')
  AND tmdb_id IS NULL
  AND tvdb_id IS NULL
  AND imdb_id IS NULL;

-- name: ListMediaItemChildren :many
-- Ordered by (disc, track): a track with no disc number sorts as disc 1, and
-- every non-track child has none, so seasons and episodes order by index
-- alone exactly as before. Children without a number (or sharing one) fall
-- back to title order rather than whatever order the rows sit in.
SELECT id, library_id, type, title, sort_title, original_title, year,
       summary, tagline, rating, audience_rating, content_rating, duration_ms,
       genres, tags, tmdb_id, tvdb_id, imdb_id, musicbrainz_id,
       anilist_id, mal_id, kind,
       parent_id, index, index_end, disc_number, poster_path, fanart_path, thumb_path,
       originally_available_at, created_at, updated_at, deleted_at, locked_fields
FROM media_items
WHERE parent_id = $1 AND deleted_at IS NULL
ORDER BY COALESCE(disc_number, 1), index, sort_title, id
LIMIT 1000;

-- name: CreateMediaItem :one
INSERT INTO media_items (
    library_id, type, title, sort_title, original_title, year,
    summary, tagline, rating, audience_rating, content_rating, duration_ms,
    genres, tags, tmdb_id, tvdb_id, imdb_id,
    musicbrainz_id, musicbrainz_release_id, musicbrainz_release_group_id,
    musicbrainz_artist_id, musicbrainz_album_artist_id,
    disc_total, track_total, original_year, compilation, release_type,
    parent_id, index,
    poster_path, fanart_path, thumb_path,
    originally_available_at, anilist_id, disc_number
) VALUES (
    $1, $2, $3, $4, $5, $6,
    $7, $8, $9, $10, $11, $12,
    $13, $14, $15, $16, $17,
    $18, $19, $20,
    $21, $22,
    $23, $24, $25, $26, $27,
    $28, $29,
    $30, $31, $32,
    $33, $34, $35
)
RETURNING id, library_id, type, title, sort_title, original_title, year,
          summary, tagline, rating, audience_rating, content_rating, duration_ms,
          genres, tags, tmdb_id, tvdb_id, imdb_id,
          musicbrainz_id, musicbrainz_release_id, musicbrainz_release_group_id,
          musicbrainz_artist_id, musicbrainz_album_artist_id,
          disc_total, track_total, original_year, compilation, release_type,
          parent_id, index, disc_number, poster_path, fanart_path, thumb_path,
          originally_available_at, created_at, updated_at, deleted_at;

-- name: ListUnmatchedTopLevelItems :many
-- Top-level (parent_id IS NULL) movies + shows that have NO external IDs
-- (tmdb_id / tvdb_id / imdb_id all NULL). Used by the admin "re-enrich
-- unmatched" tool to recover items the scanner couldn't match — typically
-- shows whose stored title still has a `[release-group]` prefix that
-- poisoned the TMDB search query before the cleanTitle bracket-strip
-- landed. Caller cleans the title via Go-side cleanTitle() and re-queues
-- enrichment per item.
SELECT id, library_id, type, title, sort_title, original_title, year,
       summary, tagline, rating, audience_rating, content_rating, duration_ms,
       genres, tags, tmdb_id, tvdb_id, imdb_id, musicbrainz_id,
       parent_id, index, poster_path, fanart_path, thumb_path,
       originally_available_at, created_at, updated_at, deleted_at
FROM media_items
WHERE parent_id IS NULL
  AND deleted_at IS NULL
  AND library_id NOT IN (SELECT ll.id FROM libraries ll WHERE ll.link_id IS NOT NULL)
  AND type IN ('movie', 'show')
  AND tmdb_id IS NULL
  AND tvdb_id IS NULL
  AND imdb_id IS NULL
  AND (sqlc.narg('library_id')::uuid IS NULL OR library_id = sqlc.narg('library_id'))
ORDER BY created_at ASC
LIMIT sqlc.arg('result_limit')::int;

-- name: UpdateMediaItemDuration :exec
-- Sets only an item's duration: the scanner's write when a probe finds a
-- track's length changed. UpdateMediaItemMetadata writes every metadata
-- column from its params, and the scanner's partial call with just a title
-- and a duration blanked the rest (year, genres, tags, the track artist in
-- original_title).
UPDATE media_items
SET duration_ms = sqlc.arg(duration_ms),
    updated_at  = NOW()
WHERE id = sqlc.arg(id);

-- name: UpdateMediaItemPosterPath :exec
-- Sets only an item's poster path: the scanner's write of a photo's own file
-- or a book's cover as its poster. Same reason as UpdateMediaItemDuration.
UPDATE media_items
SET poster_path = sqlc.arg(poster_path),
    updated_at  = NOW()
WHERE id = sqlc.arg(id);

-- name: SetMediaItemExtraArt :exec
-- Sets an item's clear logo, banner and disc art paths (migration 00049).
-- A NULL argument keeps the stored path, the same COALESCE rule
-- UpdateMediaItemMetadata applies to poster and fanart, so a provider that
-- has no logo this time doesn't wipe the one a previous pass (or the
-- operator's own clearlogo.png) supplied. An empty one clears it: that is for a
-- picture that belongs to another title. Artwork isn't lockable.
UPDATE media_items
SET logo_path     = NULLIF(COALESCE(sqlc.narg(logo_path)::text, logo_path), ''),
    banner_path   = NULLIF(COALESCE(sqlc.narg(banner_path)::text, banner_path), ''),
    disc_art_path = NULLIF(COALESCE(sqlc.narg(disc_art_path)::text, disc_art_path), ''),
    updated_at    = NOW()
WHERE id = sqlc.arg(id) AND deleted_at IS NULL;

-- name: TouchItemsWithArt :execrows
-- Somebody has put other pictures in the place of these. Clients load a picture again when the
-- item that shows it has changed (?v= in its address), so the items do. Whoever writes a picture
-- for an item stores something in it after that, too: only an item that was last changed before
-- its picture was written is touched. One picture can be that of several items.
WITH art AS (
    SELECT lower(p.path) AS path, (@written::timestamptz[])[p.i] AS written
    FROM unnest(@paths::text[]) WITH ORDINALITY AS p(path, i)
),
shown AS (
    SELECT mi.id, mi.updated_at, art.written
    FROM art JOIN media_items mi ON lower(mi.poster_path) = art.path AND mi.library_id = @library_id AND mi.deleted_at IS NULL
    UNION ALL
    SELECT mi.id, mi.updated_at, art.written
    FROM art JOIN media_items mi ON lower(mi.fanart_path) = art.path AND mi.library_id = @library_id AND mi.deleted_at IS NULL
    UNION ALL
    SELECT mi.id, mi.updated_at, art.written
    FROM art JOIN media_items mi ON lower(mi.thumb_path) = art.path AND mi.library_id = @library_id AND mi.deleted_at IS NULL
    UNION ALL
    SELECT mi.id, mi.updated_at, art.written
    FROM art JOIN media_items mi ON lower(mi.logo_path) = art.path AND mi.library_id = @library_id AND mi.deleted_at IS NULL
    UNION ALL
    SELECT mi.id, mi.updated_at, art.written
    FROM art JOIN media_items mi ON lower(mi.banner_path) = art.path AND mi.library_id = @library_id AND mi.deleted_at IS NULL
    UNION ALL
    SELECT mi.id, mi.updated_at, art.written
    FROM art JOIN media_items mi ON lower(mi.disc_art_path) = art.path AND mi.library_id = @library_id AND mi.deleted_at IS NULL
)
UPDATE media_items
SET updated_at = NOW()
WHERE id IN (SELECT shown.id FROM shown WHERE shown.updated_at < shown.written);

-- name: UpdateMediaItemTakenAt :exec
-- Sets only an item's originally_available_at: a photo's EXIF capture date.
-- Same reason as UpdateMediaItemDuration.
-- An admin's edit locks the date (locked_fields), and a locked date stays.
UPDATE media_items
SET originally_available_at = CASE WHEN 'originally_available_at' = ANY(locked_fields)
                                   THEN originally_available_at
                                   ELSE sqlc.arg(taken_at) END,
    updated_at              = NOW()
WHERE id = sqlc.arg(id);

-- name: GetTrackDiscNumber :one
-- A track's stored disc, read on the primary: the scanner checks it right
-- after a concurrent fill, which a replica may not show yet.
SELECT disc_number FROM media_items WHERE id = $1;

-- name: UpdateMediaItemTitle :exec
-- Narrow update: rewrites only the title + sort_title without touching the
-- metadata fields that UpdateMediaItemMetadata would overwrite. The music
-- scanner's write of a track's tag title. A field an admin locked
-- (locked_fields) keeps its value, the same rule UpdateMediaItemMetadata
-- applies; a locked title keeps the sort title too.
UPDATE media_items
SET title      = CASE WHEN 'title' = ANY(locked_fields) THEN title ELSE $2 END,
    sort_title = CASE WHEN locked_fields && ARRAY['title', 'sort_title'] THEN sort_title ELSE $3 END,
    updated_at = NOW()
WHERE id = $1 AND deleted_at IS NULL;

-- name: UpdateMediaItemMetadata :one
-- The automatic metadata write: enrichment (TMDB / TVDB / AniList /
-- MusicBrainz / NFO), refresh, re-enrich, Fix Match and the scanner all
-- come through here. Fields an admin locked by editing them
-- (locked_fields, see EditMediaItemMetadata) keep their stored value; the
-- CASE guards are here, not in the callers, so no write path can forget
-- them. A locked title also keeps the sort title, which every automatic
-- writer derives from the title. Provider IDs and art aren't lockable, so
-- Fix Match still re-points the item while the admin's text stays.
UPDATE media_items
SET title                   = CASE WHEN 'title' = ANY(locked_fields) THEN title ELSE $2 END,
    sort_title              = CASE WHEN locked_fields && ARRAY['title', 'sort_title'] THEN sort_title ELSE $3 END,
    original_title          = CASE WHEN 'original_title' = ANY(locked_fields) THEN original_title ELSE $4 END,
    year                    = CASE WHEN 'year' = ANY(locked_fields) THEN year ELSE $5 END,
    summary                 = CASE WHEN 'summary' = ANY(locked_fields) THEN summary ELSE $6 END,
    tagline                 = CASE WHEN 'tagline' = ANY(locked_fields) THEN tagline ELSE $7 END,
    rating                  = CASE WHEN 'rating' = ANY(locked_fields) THEN rating ELSE $8 END,
    audience_rating         = $9,
    content_rating          = CASE WHEN 'content_rating' = ANY(locked_fields) THEN content_rating ELSE $10 END,
    duration_ms             = $11,
    genres                  = CASE WHEN 'genres' = ANY(locked_fields) THEN genres ELSE $12 END,
    tags                    = $13,
    -- COALESCE on the art paths: the enricher only sets these when
    -- it has a new URL to download. Without this guard, a nil from
    -- the agent (e.g. TheAudioDB miss + CAA unreachable for an
    -- obscure 2026 collector's edition) wiped whatever the scanner
    -- had already extracted from the disk-side cover.jpg /
    -- folder.jpg. Mirrors the existing tmdb_id / tvdb_id behaviour.
    poster_path             = COALESCE($14, poster_path),
    fanart_path             = COALESCE($15, fanart_path),
    thumb_path              = COALESCE($16, thumb_path),
    originally_available_at = CASE WHEN 'originally_available_at' = ANY(locked_fields)
                                   THEN originally_available_at ELSE $17 END,
    tmdb_id                 = COALESCE($18, tmdb_id),
    tvdb_id                 = COALESCE($19, tvdb_id),
    -- COALESCE on the anime IDs matches the tmdb_id / tvdb_id shape:
    -- anilist_id and mal_id are only written when the AniList agent
    -- actually returned them. A non-anime refresh path passes nil and
    -- existing values are preserved. Read-side surfacing happens in a
    -- follow-up — this iteration just persists the IDs so future
    -- refresh-by-id paths can find their way back to the right
    -- AniList Media row.
    anilist_id              = COALESCE($20, anilist_id),
    mal_id                  = COALESCE($21, mal_id),
    -- Reading direction is manga-only metadata. COALESCE so a
    -- non-manga refresh (where the param is null) preserves any
    -- prior operator override.
    reading_direction       = COALESCE($22, reading_direction),
    -- franchise_id groups anime cours via AniList's relations graph.
    -- Same COALESCE pattern as the anime IDs above so a non-anime
    -- refresh path that passes nil leaves any previously-walked
    -- value intact.
    franchise_id            = COALESCE($23, franchise_id),
    updated_at              = NOW()
WHERE id = $1 AND deleted_at IS NULL
RETURNING id, library_id, type, title, sort_title, original_title, year,
          summary, tagline, rating, audience_rating, content_rating, duration_ms,
          genres, tags, tmdb_id, tvdb_id, imdb_id, musicbrainz_id,
          parent_id, index, poster_path, fanart_path, thumb_path,
          originally_available_at, created_at, updated_at, deleted_at;

-- name: EditMediaItemMetadata :one
-- An admin's manual metadata edit (PATCH /api/v1/items/{id}). set_fields
-- names the columns the edit sets; only those are written. lock_fields
-- (normally the same names) join the item's locked_fields so later
-- automatic writes (UpdateMediaItemMetadata, UpdateMediaItemTitle,
-- UpdateMediaItemTakenAt) leave them alone. unlock_fields drops names from
-- the lock set; the stored value stays until the next refresh rewrites it. This is the only
-- metadata write that ignores the locks. Column-level CASEs rather than a
-- read-merge-write in Go, so an enrichment landing between the editor's
-- read and this write isn't rolled back for the fields the edit didn't set.
UPDATE media_items
SET title          = CASE WHEN 'title' = ANY(@set_fields::text[]) THEN @title::text ELSE title END,
    sort_title     = CASE WHEN 'sort_title' = ANY(@set_fields::text[]) THEN @sort_title::text ELSE sort_title END,
    original_title = CASE WHEN 'original_title' = ANY(@set_fields::text[]) THEN sqlc.narg(original_title)::text ELSE original_title END,
    year           = CASE WHEN 'year' = ANY(@set_fields::text[]) THEN sqlc.narg(year)::int ELSE year END,
    originally_available_at = CASE WHEN 'originally_available_at' = ANY(@set_fields::text[])
                                   THEN sqlc.narg(originally_available_at)::date
                                   ELSE originally_available_at END,
    summary        = CASE WHEN 'summary' = ANY(@set_fields::text[]) THEN sqlc.narg(summary)::text ELSE summary END,
    tagline        = CASE WHEN 'tagline' = ANY(@set_fields::text[]) THEN sqlc.narg(tagline)::text ELSE tagline END,
    rating         = CASE WHEN 'rating' = ANY(@set_fields::text[]) THEN sqlc.narg(rating)::numeric ELSE rating END,
    content_rating = CASE WHEN 'content_rating' = ANY(@set_fields::text[]) THEN sqlc.narg(content_rating)::text ELSE content_rating END,
    genres         = CASE WHEN 'genres' = ANY(@set_fields::text[]) THEN @genres::text[] ELSE genres END,
    locked_fields  = ARRAY(
        SELECT DISTINCT f
        FROM unnest(locked_fields || @lock_fields::text[]) AS f
        WHERE f <> ALL(@unlock_fields::text[])
        ORDER BY f),
    -- An album or artist that nothing was found for may be known by its new title.
    last_enrich_attempted_at = CASE WHEN type IN ('album', 'artist')
                                         AND 'title' = ANY(@set_fields::text[]) AND title <> @title::text
                                    THEN NULL ELSE last_enrich_attempted_at END,
    updated_at     = NOW()
WHERE id = @id AND deleted_at IS NULL
RETURNING id, library_id, type, title, sort_title, original_title, year,
          summary, tagline, rating, audience_rating, content_rating, duration_ms,
          genres, tags, tmdb_id, tvdb_id, imdb_id,
          parent_id, index, poster_path, fanart_path, thumb_path,
          originally_available_at, created_at, updated_at, deleted_at,
          locked_fields;

-- name: LockMediaItemsForBulkEdit :many
-- The rows a bulk metadata edit (PATCH /api/v1/items/bulk) works on, read
-- inside its transaction and row-locked so an enrichment can't land between
-- this read and the per-item EditMediaItemMetadata writes (the add / remove
-- genre lists are merged in Go from what this returns). Deleted items are
-- left out; the caller reports them. Ordered by id so two overlapping bulk
-- edits take their row locks in the same order.
SELECT mi.id, mi.library_id, mi.type, mi.title, mi.content_rating, mi.genres, mi.locked_fields,
       (mi.library_id IN (SELECT ll.id FROM libraries ll WHERE ll.link_id IS NOT NULL))::bool AS linked
FROM media_items mi
WHERE mi.id = ANY(sqlc.arg('ids')::uuid[]) AND mi.deleted_at IS NULL
ORDER BY mi.id
FOR UPDATE;

-- name: SetMediaItemKind :exec
-- Sets the subtype on a media item. The scanner calls this on episode
-- rows after detecting OVA / ONA / special keywords in the filename
-- or season 0 folder placement. Pass an empty string to clear (null
-- the column out — used when re-scanning a previously-tagged file
-- whose name no longer matches a kind pattern).
UPDATE media_items
SET kind = NULLIF(@kind::text, ''),
    updated_at = NOW()
WHERE id = $1 AND deleted_at IS NULL;

-- name: SetEpisodeIndexEnd :execrows
-- Records the last episode a multi-episode file covers (index_end; NULL for
-- a single episode). The scanner calls this when it files or re-reads an
-- episode. Unchanged rows are left alone (0 rows), so a rescan of a library
-- that is already right writes nothing.
UPDATE media_items
SET index_end = sqlc.narg('index_end')::int,
    updated_at = NOW()
WHERE id = sqlc.arg('id')::uuid
  AND type = 'episode'
  AND deleted_at IS NULL
  AND index_end IS DISTINCT FROM sqlc.narg('index_end')::int;

-- name: SetShowEpisodeOrder :execrows
-- Sets (or, with NULL, clears) a show's own episode order. 0 rows means the
-- item is not a live show.
UPDATE media_items
SET episode_order = sqlc.narg('episode_order')::text,
    updated_at = NOW()
WHERE id = sqlc.arg('id')::uuid
  AND type = 'show'
  AND deleted_at IS NULL;

-- name: ListShowsFollowingLibraryEpisodeOrder :many
-- The live shows of a library that follow its default episode order (no
-- order of their own): the shows to re-enrich when that default changes.
SELECT id
FROM media_items
WHERE library_id = $1
  AND type = 'show'
  AND parent_id IS NULL
  AND deleted_at IS NULL
  AND episode_order IS NULL
ORDER BY id;

-- name: SoftDeleteMediaItem :exec
UPDATE media_items SET deleted_at = NOW(), updated_at = NOW()
WHERE id = $1;

-- name: SoftDeleteMediaItemsByLibrary :exec
UPDATE media_items SET deleted_at = NOW(), updated_at = NOW()
WHERE library_id = $1 AND deleted_at IS NULL;

-- name: HardDeleteMediaFilesByLibrary :execrows
-- Companion to SoftDeleteMediaItemsByLibrary used when a library is
-- deleted. Hard-removes every media_files row in the library so the
-- file_path slot is freed for a fresh library at the same scan_paths
-- without going through the soft-delete tombstone dance. Cascade
-- FKs (mostly SET NULL — watch_events, intro_markers, trickplay,
-- trickplay_status — plus CASCADE on external_subtitles) clean up.
-- Returns rows-affected so the caller can log progress.
--
-- Design note: per the "delete = hard delete" rule, we no longer
-- carry status='deleted' tombstones for files. The orphan-recreate
-- problem the partial UNIQUE in 00080 worked around vanishes once
-- there are no soft-deleted file rows lingering. media_items still
-- ride the async cascade purge (much bigger fan-out via parent_id
-- recursion + 10 child tables), so this stays sync to release the
-- path locks before the async media_items DELETE finishes.
DELETE FROM media_files
WHERE media_item_id IN (
    SELECT id FROM media_items WHERE library_id = $1
);

-- name: ClearActiveFileHashesForReprobe :execrows
-- Maintenance backfill: NULL file_hash on active files so the scanner's
-- mtime fast-skip AND its content-hash fast-path both miss on the next
-- scan, forcing a full re-probe that re-persists technical metadata
-- (frame_rate, replaygain_*, etc.) through the current write path. The
-- hash is recomputed during that re-probe, so the only lasting effect is
-- the one forced re-probe. Optional library_id scopes the reset; NULL
-- clears every active file. Returns rows-affected.
UPDATE media_files f
SET file_hash = NULL
FROM media_items mi
WHERE mi.id = f.media_item_id
  AND f.status = 'active'
  AND mi.library_id NOT IN (SELECT ll.id FROM libraries ll WHERE ll.link_id IS NOT NULL)
  AND (sqlc.narg('library_id')::uuid IS NULL OR mi.library_id = sqlc.narg('library_id'));

-- name: PurgeDeletedLibraryBatch :execrows
-- Hard-deletes UP TO sqlc.arg('batch_limit') media_items rows for
-- [library_id]; FK cascades (added in 00007 + 00081) take care of
-- media_files, watch_state, watch_events, favorites, collection
-- memberships, intro_markers, trickplay rows, external_subtitles,
-- notifications, recordings, etc. Returns the number of media_items
-- rows hard-deleted in THIS batch so the caller's loop can decide
-- whether more work remains (n == 0 → done).
--
-- Batched on purpose. A single big DELETE on 6,000+ items took >30
-- minutes in production because each parent row triggers a cascade
-- across ~10 child tables and the per-statement lock is held for
-- the whole duration. Splitting into 200-row batches drops per-
-- statement lock duration to seconds and lets autovacuum keep up
-- between batches.
--
-- The EXISTS subquery enforces the soft-delete gate inside the SQL
-- itself: hard-deleting a LIVE library's content would be a
-- catastrophic typo, so the row only gets touched when the parent
-- library has deleted_at IS NOT NULL. Gate is also enforced in the
-- handler / service layer; both layers refuse independently.
WITH batch AS (
    SELECT mi.id
    FROM media_items mi
    WHERE mi.library_id = sqlc.arg('library_id')::uuid
      AND EXISTS (
          SELECT 1 FROM libraries l
          WHERE l.id = sqlc.arg('library_id')::uuid
            AND l.deleted_at IS NOT NULL
      )
    LIMIT sqlc.arg('batch_limit')::int
)
DELETE FROM media_items mi USING batch
WHERE mi.id = batch.id;

-- name: SoftDeleteMediaItemIfAllFilesDeleted :exec
-- Hides an item when none of its files is there. A missing one brings it back
-- when it is found again (RestoreMediaItemAncestry). An audiobook can have chapters
-- instead of a file.
UPDATE media_items
SET deleted_at = NOW(), updated_at = NOW()
WHERE media_items.id = $1
  AND media_items.deleted_at IS NULL
  AND NOT EXISTS (
      SELECT 1 FROM media_files
      WHERE media_files.media_item_id = $1 AND media_files.status = 'active'
  )
  AND NOT EXISTS (
      SELECT 1 FROM media_items below
      WHERE below.parent_id = $1 AND below.deleted_at IS NULL
  );

-- name: PurgeExpiredMissingFiles :one
-- Atomic form of PromoteExpiredMissing's two writes: hard-delete the expired
-- missing files AND, in the SAME statement, soft-delete any of their parent
-- items left with no surviving files. One statement is one implicit transaction,
-- so a crash can't hard-delete the files yet leave behind orphaned zero-file
-- items (which would linger in the library until the next scan-time sweep).
--
-- Snapshot note: every data-modifying CTE here runs against the SAME
-- pre-statement snapshot, so `cascaded` cannot observe `deleted`'s effect on
-- media_files. The parent test is therefore "has no media_files EXCEPT the ones
-- being deleted" (mf.id <> ALL(@file_ids)), NOT a bare NOT EXISTS — otherwise
-- the about-to-be-deleted files would still look present and nothing would
-- cascade. @item_ids is the DISTINCT parent set the caller derived from @file_ids.
-- Returns the number of files actually deleted.
WITH deleted AS (
    DELETE FROM media_files
    WHERE id = ANY(@file_ids::uuid[])
    RETURNING id
), cascaded AS (
    UPDATE media_items mi
    SET deleted_at = NOW(), updated_at = NOW()
    WHERE mi.id = ANY(@item_ids::uuid[])
      AND mi.deleted_at IS NULL
      AND NOT EXISTS (
          SELECT 1 FROM media_files mf
          WHERE mf.media_item_id = mi.id
            AND mf.id <> ALL(@file_ids::uuid[])
      )
    RETURNING mi.id
)
SELECT count(*) FROM deleted;

-- name: RestoreMediaItemAncestry :exec
-- Clears deleted_at on $1 and every ancestor reachable via parent_id,
-- resurrecting a previously soft-deleted item and the containers above it.
-- Called by the scanner when a file for this item transitions from
-- missing/deleted back to active, so a transient missing window (e.g. a
-- disconnected NAS) doesn't permanently hide a show that still has files
-- on disk. A no-op when the chain is already alive.
WITH RECURSIVE ancestry AS (
    SELECT mi.id AS ancestor_id, mi.parent_id
    FROM media_items mi
    WHERE mi.id = $1
    UNION ALL
    SELECT mi.id AS ancestor_id, mi.parent_id
    FROM media_items mi
    JOIN ancestry a ON mi.id = a.parent_id
)
UPDATE media_items
SET deleted_at = NULL, updated_at = NOW()
WHERE media_items.id IN (SELECT ancestor_id FROM ancestry)
  AND media_items.deleted_at IS NOT NULL;

-- name: CountMediaItems :one
SELECT COUNT(*) FROM media_items
WHERE library_id = $1 AND type = $2 AND deleted_at IS NULL;

-- name: SearchMediaItems :many
-- A title matches the query when any of these does:
--  - full-text search (websearch_to_tsquery: "quoted phrases", -negation,
--    OR) over title, original title and summary;
--  - the same with every word as a prefix (prefix_query, built by the
--    handler from the query's words: "avat:* & wat:*"), so a word still
--    being typed counts;
--  - the title contains the query, ignoring case and accents (title_fold,
--    a stored search_fold(title); search_like escapes LIKE's wildcards);
--  - the query resembles words of the title (word_similarity, <%), which
--    forgives typos in part of a long title;
--  - the title or original title resembles the whole query (similarity, %),
--    for typos in short titles and foreign titles the stemmer misses.
-- Ranking puts the title itself first (exact, starts with, contains), then
-- the best of the scores, so an exact title still beats a fuzzy one.
WITH hits AS (
    -- One arm per kind of match, UNIONed rather than ORed: as one OR the
    -- planner priced the trigram operators so cheaply it scanned the whole
    -- table instead (600 ms on 120k items, every keystroke); apart, each
    -- arm is an index lookup.
    SELECT id AS hit_id FROM media_items
    WHERE deleted_at IS NULL
      AND search_vector @@ websearch_to_tsquery('english', sqlc.arg('query'))
    UNION
    SELECT id FROM media_items
    WHERE deleted_at IS NULL AND sqlc.narg('prefix_query')::text IS NOT NULL
      AND search_vector @@ to_tsquery('english', sqlc.narg('prefix_query'))
    UNION
    -- Contains / word-resembles need 3 characters, the least a trigram
    -- index serves; shorter queries have the two full-text matches.
    SELECT id FROM media_items
    WHERE deleted_at IS NULL AND char_length(sqlc.arg('query')) >= 3
      AND title_fold LIKE '%' || search_like(sqlc.arg('query')) || '%'
    UNION
    SELECT id FROM media_items
    WHERE deleted_at IS NULL AND char_length(sqlc.arg('query')) >= 3
      AND public.search_fold(sqlc.arg('query')) <% title_fold
    UNION
    SELECT id FROM media_items
    WHERE deleted_at IS NULL AND title % sqlc.arg('query')
    UNION
    SELECT id FROM media_items
    WHERE deleted_at IS NULL AND original_title IS NOT NULL
      AND original_title % sqlc.arg('query')
)
SELECT id, library_id, type, title, sort_title, original_title, year,
       summary, tagline, rating, audience_rating, content_rating, duration_ms,
       genres, tags, tmdb_id, tvdb_id, imdb_id, musicbrainz_id,
       parent_id, index, poster_path, fanart_path, thumb_path,
       originally_available_at, created_at, updated_at, deleted_at
FROM hits JOIN media_items ON media_items.id = hits.hit_id
WHERE media_items.library_id = sqlc.arg('library_id')
  AND (sqlc.narg('max_rating_rank')::int IS NULL OR content_rating_rank(content_rating) <= sqlc.narg('max_rating_rank'))
  AND media_item_labels_permitted(labels, parent_id, sqlc.narg('blocked_labels')::text[], sqlc.narg('allowed_labels')::text[])
ORDER BY
    -- The title itself first: exact, then starting with the query, then
    -- containing it; within each, the best-scoring.
    CASE
        WHEN title_fold = public.search_fold(sqlc.arg('query')) THEN 0
        WHEN title_fold LIKE search_like(sqlc.arg('query')) || '%' THEN 1
        WHEN title_fold LIKE '%' || search_like(sqlc.arg('query')) || '%' THEN 2
        ELSE 3
    END,
    GREATEST(
        ts_rank(search_vector, websearch_to_tsquery('english', sqlc.arg('query'))),
        word_similarity(public.search_fold(sqlc.arg('query')), title_fold),
        similarity(title, sqlc.arg('query')),
        COALESCE(similarity(original_title, sqlc.arg('query')), 0)
    ) DESC,
    sort_title
LIMIT sqlc.arg('max_results');

-- name: SearchMediaItemsGlobal :many
-- See SearchMediaItems for the matching and ranking. Global variant
-- searches every library the caller may see: library_ids is their grant set
-- (NULL = admin, every library). It has to be applied here, before the
-- LIMIT — filtering afterwards in the handler let the top rows across the
-- whole server crowd a restricted user's own matches out, so a common word
-- found nothing.
WITH hits AS (
    -- One arm per kind of match, UNIONed rather than ORed: as one OR the
    -- planner priced the trigram operators so cheaply it scanned the whole
    -- table instead (600 ms on 120k items, every keystroke); apart, each
    -- arm is an index lookup.
    SELECT id AS hit_id FROM media_items
    WHERE deleted_at IS NULL
      AND search_vector @@ websearch_to_tsquery('english', sqlc.arg('query'))
    UNION
    SELECT id FROM media_items
    WHERE deleted_at IS NULL AND sqlc.narg('prefix_query')::text IS NOT NULL
      AND search_vector @@ to_tsquery('english', sqlc.narg('prefix_query'))
    UNION
    -- Contains / word-resembles need 3 characters, the least a trigram
    -- index serves; shorter queries have the two full-text matches.
    SELECT id FROM media_items
    WHERE deleted_at IS NULL AND char_length(sqlc.arg('query')) >= 3
      AND title_fold LIKE '%' || search_like(sqlc.arg('query')) || '%'
    UNION
    SELECT id FROM media_items
    WHERE deleted_at IS NULL AND char_length(sqlc.arg('query')) >= 3
      AND public.search_fold(sqlc.arg('query')) <% title_fold
    UNION
    SELECT id FROM media_items
    WHERE deleted_at IS NULL AND title % sqlc.arg('query')
    UNION
    SELECT id FROM media_items
    WHERE deleted_at IS NULL AND original_title IS NOT NULL
      AND original_title % sqlc.arg('query')
)
SELECT id, library_id, type, title, sort_title, original_title, year,
       summary, tagline, rating, audience_rating, content_rating, duration_ms,
       genres, tags, tmdb_id, tvdb_id, imdb_id, musicbrainz_id,
       parent_id, index, poster_path, fanart_path, thumb_path,
       originally_available_at, created_at, updated_at, deleted_at
FROM hits JOIN media_items ON media_items.id = hits.hit_id
WHERE (sqlc.narg('library_ids')::uuid[] IS NULL
       OR media_items.library_id = ANY(sqlc.narg('library_ids')::uuid[]))
  AND (sqlc.narg('max_rating_rank')::int IS NULL OR content_rating_rank(content_rating) <= sqlc.narg('max_rating_rank'))
  AND media_item_labels_permitted(labels, parent_id, sqlc.narg('blocked_labels')::text[], sqlc.narg('allowed_labels')::text[])
ORDER BY
    -- The title itself first: exact, then starting with the query, then
    -- containing it; within each, the best-scoring.
    CASE
        WHEN title_fold = public.search_fold(sqlc.arg('query')) THEN 0
        WHEN title_fold LIKE search_like(sqlc.arg('query')) || '%' THEN 1
        WHEN title_fold LIKE '%' || search_like(sqlc.arg('query')) || '%' THEN 2
        ELSE 3
    END,
    GREATEST(
        ts_rank(search_vector, websearch_to_tsquery('english', sqlc.arg('query'))),
        word_similarity(public.search_fold(sqlc.arg('query')), title_fold),
        similarity(title, sqlc.arg('query')),
        COALESCE(similarity(original_title, sqlc.arg('query')), 0)
    ) DESC,
    sort_title
LIMIT sqlc.arg('max_results');

-- name: ListMediaItemsByTitle :many
SELECT id, library_id, type, title, sort_title, original_title, year,
       summary, tagline, rating, audience_rating, content_rating, duration_ms,
       genres, tags, tmdb_id, tvdb_id, imdb_id, musicbrainz_id,
       parent_id, index, poster_path, fanart_path, thumb_path,
       originally_available_at, created_at, updated_at, deleted_at
FROM media_items
WHERE library_id = $1
  AND type = $2
  AND deleted_at IS NULL
  AND (sqlc.narg('genre')::text IS NULL OR sqlc.narg('genre') = ANY(genres))
  AND (sqlc.narg('year_min')::int IS NULL OR year >= sqlc.narg('year_min'))
  AND (sqlc.narg('year_max')::int IS NULL OR year <= sqlc.narg('year_max'))
  AND (sqlc.narg('rating_min')::numeric IS NULL OR rating >= sqlc.narg('rating_min'))
  AND (sqlc.narg('max_rating_rank')::int IS NULL OR content_rating_rank(content_rating) <= sqlc.narg('max_rating_rank'))
  AND media_item_labels_permitted(labels, parent_id, sqlc.narg('blocked_labels')::text[], sqlc.narg('allowed_labels')::text[])
  AND (sqlc.narg('watch')::text IS NULL OR CASE WHEN sqlc.narg('watch')::text = 'unwatched'
       THEN id NOT IN (SELECT w.item_id FROM media_watch_started(sqlc.arg('watch_user_id')::uuid, $2, sqlc.narg('max_rating_rank')::int) w)
       ELSE id IN (SELECT w.item_id FROM media_watch_started(sqlc.arg('watch_user_id')::uuid, $2, sqlc.narg('max_rating_rank')::int) w
                      WHERE w.bucket = sqlc.narg('watch')::text) END)
ORDER BY sort_title ASC, id
LIMIT $3 OFFSET $4;

-- name: ListMediaItemsByTitleDesc :many
SELECT id, library_id, type, title, sort_title, original_title, year,
       summary, tagline, rating, audience_rating, content_rating, duration_ms,
       genres, tags, tmdb_id, tvdb_id, imdb_id, musicbrainz_id,
       parent_id, index, poster_path, fanart_path, thumb_path,
       originally_available_at, created_at, updated_at, deleted_at
FROM media_items
WHERE library_id = $1
  AND type = $2
  AND deleted_at IS NULL
  AND (sqlc.narg('genre')::text IS NULL OR sqlc.narg('genre') = ANY(genres))
  AND (sqlc.narg('year_min')::int IS NULL OR year >= sqlc.narg('year_min'))
  AND (sqlc.narg('year_max')::int IS NULL OR year <= sqlc.narg('year_max'))
  AND (sqlc.narg('rating_min')::numeric IS NULL OR rating >= sqlc.narg('rating_min'))
  AND (sqlc.narg('max_rating_rank')::int IS NULL OR content_rating_rank(content_rating) <= sqlc.narg('max_rating_rank'))
  AND media_item_labels_permitted(labels, parent_id, sqlc.narg('blocked_labels')::text[], sqlc.narg('allowed_labels')::text[])
  AND (sqlc.narg('watch')::text IS NULL OR CASE WHEN sqlc.narg('watch')::text = 'unwatched'
       THEN id NOT IN (SELECT w.item_id FROM media_watch_started(sqlc.arg('watch_user_id')::uuid, $2, sqlc.narg('max_rating_rank')::int) w)
       ELSE id IN (SELECT w.item_id FROM media_watch_started(sqlc.arg('watch_user_id')::uuid, $2, sqlc.narg('max_rating_rank')::int) w
                      WHERE w.bucket = sqlc.narg('watch')::text) END)
ORDER BY sort_title DESC, id
LIMIT $3 OFFSET $4;

-- name: ListMediaItemsByYear :many
SELECT id, library_id, type, title, sort_title, original_title, year,
       summary, tagline, rating, audience_rating, content_rating, duration_ms,
       genres, tags, tmdb_id, tvdb_id, imdb_id, musicbrainz_id,
       parent_id, index, poster_path, fanart_path, thumb_path,
       originally_available_at, created_at, updated_at, deleted_at
FROM media_items
WHERE library_id = $1
  AND type = $2
  AND deleted_at IS NULL
  AND (sqlc.narg('genre')::text IS NULL OR sqlc.narg('genre') = ANY(genres))
  AND (sqlc.narg('year_min')::int IS NULL OR year >= sqlc.narg('year_min'))
  AND (sqlc.narg('year_max')::int IS NULL OR year <= sqlc.narg('year_max'))
  AND (sqlc.narg('rating_min')::numeric IS NULL OR rating >= sqlc.narg('rating_min'))
  AND (sqlc.narg('max_rating_rank')::int IS NULL OR content_rating_rank(content_rating) <= sqlc.narg('max_rating_rank'))
  AND media_item_labels_permitted(labels, parent_id, sqlc.narg('blocked_labels')::text[], sqlc.narg('allowed_labels')::text[])
  AND (sqlc.narg('watch')::text IS NULL OR CASE WHEN sqlc.narg('watch')::text = 'unwatched'
       THEN id NOT IN (SELECT w.item_id FROM media_watch_started(sqlc.arg('watch_user_id')::uuid, $2, sqlc.narg('max_rating_rank')::int) w)
       ELSE id IN (SELECT w.item_id FROM media_watch_started(sqlc.arg('watch_user_id')::uuid, $2, sqlc.narg('max_rating_rank')::int) w
                      WHERE w.bucket = sqlc.narg('watch')::text) END)
ORDER BY year ASC NULLS LAST, sort_title ASC, id
LIMIT $3 OFFSET $4;

-- name: ListMediaItemsByYearDesc :many
SELECT id, library_id, type, title, sort_title, original_title, year,
       summary, tagline, rating, audience_rating, content_rating, duration_ms,
       genres, tags, tmdb_id, tvdb_id, imdb_id, musicbrainz_id,
       parent_id, index, poster_path, fanart_path, thumb_path,
       originally_available_at, created_at, updated_at, deleted_at
FROM media_items
WHERE library_id = $1
  AND type = $2
  AND deleted_at IS NULL
  AND (sqlc.narg('genre')::text IS NULL OR sqlc.narg('genre') = ANY(genres))
  AND (sqlc.narg('year_min')::int IS NULL OR year >= sqlc.narg('year_min'))
  AND (sqlc.narg('year_max')::int IS NULL OR year <= sqlc.narg('year_max'))
  AND (sqlc.narg('rating_min')::numeric IS NULL OR rating >= sqlc.narg('rating_min'))
  AND (sqlc.narg('max_rating_rank')::int IS NULL OR content_rating_rank(content_rating) <= sqlc.narg('max_rating_rank'))
  AND media_item_labels_permitted(labels, parent_id, sqlc.narg('blocked_labels')::text[], sqlc.narg('allowed_labels')::text[])
  AND (sqlc.narg('watch')::text IS NULL OR CASE WHEN sqlc.narg('watch')::text = 'unwatched'
       THEN id NOT IN (SELECT w.item_id FROM media_watch_started(sqlc.arg('watch_user_id')::uuid, $2, sqlc.narg('max_rating_rank')::int) w)
       ELSE id IN (SELECT w.item_id FROM media_watch_started(sqlc.arg('watch_user_id')::uuid, $2, sqlc.narg('max_rating_rank')::int) w
                      WHERE w.bucket = sqlc.narg('watch')::text) END)
ORDER BY year DESC NULLS LAST, sort_title ASC, id
LIMIT $3 OFFSET $4;

-- name: ListMediaItemsByRating :many
SELECT id, library_id, type, title, sort_title, original_title, year,
       summary, tagline, rating, audience_rating, content_rating, duration_ms,
       genres, tags, tmdb_id, tvdb_id, imdb_id, musicbrainz_id,
       parent_id, index, poster_path, fanart_path, thumb_path,
       originally_available_at, created_at, updated_at, deleted_at
FROM media_items
WHERE library_id = $1
  AND type = $2
  AND deleted_at IS NULL
  AND (sqlc.narg('genre')::text IS NULL OR sqlc.narg('genre') = ANY(genres))
  AND (sqlc.narg('year_min')::int IS NULL OR year >= sqlc.narg('year_min'))
  AND (sqlc.narg('year_max')::int IS NULL OR year <= sqlc.narg('year_max'))
  AND (sqlc.narg('rating_min')::numeric IS NULL OR rating >= sqlc.narg('rating_min'))
  AND (sqlc.narg('max_rating_rank')::int IS NULL OR content_rating_rank(content_rating) <= sqlc.narg('max_rating_rank'))
  AND media_item_labels_permitted(labels, parent_id, sqlc.narg('blocked_labels')::text[], sqlc.narg('allowed_labels')::text[])
  AND (sqlc.narg('watch')::text IS NULL OR CASE WHEN sqlc.narg('watch')::text = 'unwatched'
       THEN id NOT IN (SELECT w.item_id FROM media_watch_started(sqlc.arg('watch_user_id')::uuid, $2, sqlc.narg('max_rating_rank')::int) w)
       ELSE id IN (SELECT w.item_id FROM media_watch_started(sqlc.arg('watch_user_id')::uuid, $2, sqlc.narg('max_rating_rank')::int) w
                      WHERE w.bucket = sqlc.narg('watch')::text) END)
ORDER BY rating DESC NULLS LAST, sort_title ASC, id
LIMIT $3 OFFSET $4;

-- name: ListMediaItemsByRatingAsc :many
SELECT id, library_id, type, title, sort_title, original_title, year,
       summary, tagline, rating, audience_rating, content_rating, duration_ms,
       genres, tags, tmdb_id, tvdb_id, imdb_id, musicbrainz_id,
       parent_id, index, poster_path, fanart_path, thumb_path,
       originally_available_at, created_at, updated_at, deleted_at
FROM media_items
WHERE library_id = $1
  AND type = $2
  AND deleted_at IS NULL
  AND (sqlc.narg('genre')::text IS NULL OR sqlc.narg('genre') = ANY(genres))
  AND (sqlc.narg('year_min')::int IS NULL OR year >= sqlc.narg('year_min'))
  AND (sqlc.narg('year_max')::int IS NULL OR year <= sqlc.narg('year_max'))
  AND (sqlc.narg('rating_min')::numeric IS NULL OR rating >= sqlc.narg('rating_min'))
  AND (sqlc.narg('max_rating_rank')::int IS NULL OR content_rating_rank(content_rating) <= sqlc.narg('max_rating_rank'))
  AND media_item_labels_permitted(labels, parent_id, sqlc.narg('blocked_labels')::text[], sqlc.narg('allowed_labels')::text[])
  AND (sqlc.narg('watch')::text IS NULL OR CASE WHEN sqlc.narg('watch')::text = 'unwatched'
       THEN id NOT IN (SELECT w.item_id FROM media_watch_started(sqlc.arg('watch_user_id')::uuid, $2, sqlc.narg('max_rating_rank')::int) w)
       ELSE id IN (SELECT w.item_id FROM media_watch_started(sqlc.arg('watch_user_id')::uuid, $2, sqlc.narg('max_rating_rank')::int) w
                      WHERE w.bucket = sqlc.narg('watch')::text) END)
ORDER BY rating ASC NULLS LAST, sort_title ASC, id
LIMIT $3 OFFSET $4;

-- name: ListMediaItemsByDateAdded :many
SELECT id, library_id, type, title, sort_title, original_title, year,
       summary, tagline, rating, audience_rating, content_rating, duration_ms,
       genres, tags, tmdb_id, tvdb_id, imdb_id, musicbrainz_id,
       parent_id, index, poster_path, fanart_path, thumb_path,
       originally_available_at, created_at, updated_at, deleted_at
FROM media_items
WHERE library_id = $1
  AND type = $2
  AND deleted_at IS NULL
  AND (sqlc.narg('genre')::text IS NULL OR sqlc.narg('genre') = ANY(genres))
  AND (sqlc.narg('year_min')::int IS NULL OR year >= sqlc.narg('year_min'))
  AND (sqlc.narg('year_max')::int IS NULL OR year <= sqlc.narg('year_max'))
  AND (sqlc.narg('rating_min')::numeric IS NULL OR rating >= sqlc.narg('rating_min'))
  AND (sqlc.narg('max_rating_rank')::int IS NULL OR content_rating_rank(content_rating) <= sqlc.narg('max_rating_rank'))
  AND media_item_labels_permitted(labels, parent_id, sqlc.narg('blocked_labels')::text[], sqlc.narg('allowed_labels')::text[])
  AND (sqlc.narg('watch')::text IS NULL OR CASE WHEN sqlc.narg('watch')::text = 'unwatched'
       THEN id NOT IN (SELECT w.item_id FROM media_watch_started(sqlc.arg('watch_user_id')::uuid, $2, sqlc.narg('max_rating_rank')::int) w)
       ELSE id IN (SELECT w.item_id FROM media_watch_started(sqlc.arg('watch_user_id')::uuid, $2, sqlc.narg('max_rating_rank')::int) w
                      WHERE w.bucket = sqlc.narg('watch')::text) END)
ORDER BY created_at DESC, id
LIMIT $3 OFFSET $4;

-- name: ListMediaItemsByDateAddedAsc :many
SELECT id, library_id, type, title, sort_title, original_title, year,
       summary, tagline, rating, audience_rating, content_rating, duration_ms,
       genres, tags, tmdb_id, tvdb_id, imdb_id, musicbrainz_id,
       parent_id, index, poster_path, fanart_path, thumb_path,
       originally_available_at, created_at, updated_at, deleted_at
FROM media_items
WHERE library_id = $1
  AND type = $2
  AND deleted_at IS NULL
  AND (sqlc.narg('genre')::text IS NULL OR sqlc.narg('genre') = ANY(genres))
  AND (sqlc.narg('year_min')::int IS NULL OR year >= sqlc.narg('year_min'))
  AND (sqlc.narg('year_max')::int IS NULL OR year <= sqlc.narg('year_max'))
  AND (sqlc.narg('rating_min')::numeric IS NULL OR rating >= sqlc.narg('rating_min'))
  AND (sqlc.narg('max_rating_rank')::int IS NULL OR content_rating_rank(content_rating) <= sqlc.narg('max_rating_rank'))
  AND media_item_labels_permitted(labels, parent_id, sqlc.narg('blocked_labels')::text[], sqlc.narg('allowed_labels')::text[])
  AND (sqlc.narg('watch')::text IS NULL OR CASE WHEN sqlc.narg('watch')::text = 'unwatched'
       THEN id NOT IN (SELECT w.item_id FROM media_watch_started(sqlc.arg('watch_user_id')::uuid, $2, sqlc.narg('max_rating_rank')::int) w)
       ELSE id IN (SELECT w.item_id FROM media_watch_started(sqlc.arg('watch_user_id')::uuid, $2, sqlc.narg('max_rating_rank')::int) w
                      WHERE w.bucket = sqlc.narg('watch')::text) END)
ORDER BY created_at ASC, id
LIMIT $3 OFFSET $4;

-- name: ListMediaItemsByTakenAt :many
-- Sort by originally_available_at DESC. Photos mirror EXIF DateTimeOriginal
-- onto this column at scan time, so this is the natural "Date taken" sort.
-- idx_media_items_lib_type_taken_desc (00070) matches this ORDER BY for
-- photos and home videos; ListMediaItemsByTakenAtAsc has its own _asc index.
SELECT id, library_id, type, title, sort_title, original_title, year,
       summary, tagline, rating, audience_rating, content_rating, duration_ms,
       genres, tags, tmdb_id, tvdb_id, imdb_id, musicbrainz_id,
       parent_id, index, poster_path, fanart_path, thumb_path,
       originally_available_at, created_at, updated_at, deleted_at
FROM media_items
WHERE library_id = $1
  AND type = $2
  AND deleted_at IS NULL
  AND (sqlc.narg('genre')::text IS NULL OR sqlc.narg('genre') = ANY(genres))
  AND (sqlc.narg('year_min')::int IS NULL OR year >= sqlc.narg('year_min'))
  AND (sqlc.narg('year_max')::int IS NULL OR year <= sqlc.narg('year_max'))
  AND (sqlc.narg('rating_min')::numeric IS NULL OR rating >= sqlc.narg('rating_min'))
  AND (sqlc.narg('max_rating_rank')::int IS NULL OR content_rating_rank(content_rating) <= sqlc.narg('max_rating_rank'))
  AND media_item_labels_permitted(labels, parent_id, sqlc.narg('blocked_labels')::text[], sqlc.narg('allowed_labels')::text[])
  AND (sqlc.narg('watch')::text IS NULL OR CASE WHEN sqlc.narg('watch')::text = 'unwatched'
       THEN id NOT IN (SELECT w.item_id FROM media_watch_started(sqlc.arg('watch_user_id')::uuid, $2, sqlc.narg('max_rating_rank')::int) w)
       ELSE id IN (SELECT w.item_id FROM media_watch_started(sqlc.arg('watch_user_id')::uuid, $2, sqlc.narg('max_rating_rank')::int) w
                      WHERE w.bucket = sqlc.narg('watch')::text) END)
ORDER BY originally_available_at DESC NULLS LAST, created_at DESC, id
LIMIT $3 OFFSET $4;

-- name: ListMediaItemsByTakenAtAsc :many
SELECT id, library_id, type, title, sort_title, original_title, year,
       summary, tagline, rating, audience_rating, content_rating, duration_ms,
       genres, tags, tmdb_id, tvdb_id, imdb_id, musicbrainz_id,
       parent_id, index, poster_path, fanart_path, thumb_path,
       originally_available_at, created_at, updated_at, deleted_at
FROM media_items
WHERE library_id = $1
  AND type = $2
  AND deleted_at IS NULL
  AND (sqlc.narg('genre')::text IS NULL OR sqlc.narg('genre') = ANY(genres))
  AND (sqlc.narg('year_min')::int IS NULL OR year >= sqlc.narg('year_min'))
  AND (sqlc.narg('year_max')::int IS NULL OR year <= sqlc.narg('year_max'))
  AND (sqlc.narg('rating_min')::numeric IS NULL OR rating >= sqlc.narg('rating_min'))
  AND (sqlc.narg('max_rating_rank')::int IS NULL OR content_rating_rank(content_rating) <= sqlc.narg('max_rating_rank'))
  AND media_item_labels_permitted(labels, parent_id, sqlc.narg('blocked_labels')::text[], sqlc.narg('allowed_labels')::text[])
  AND (sqlc.narg('watch')::text IS NULL OR CASE WHEN sqlc.narg('watch')::text = 'unwatched'
       THEN id NOT IN (SELECT w.item_id FROM media_watch_started(sqlc.arg('watch_user_id')::uuid, $2, sqlc.narg('max_rating_rank')::int) w)
       ELSE id IN (SELECT w.item_id FROM media_watch_started(sqlc.arg('watch_user_id')::uuid, $2, sqlc.narg('max_rating_rank')::int) w
                      WHERE w.bucket = sqlc.narg('watch')::text) END)
ORDER BY originally_available_at ASC NULLS LAST, created_at ASC, id
LIMIT $3 OFFSET $4;

-- name: ListMediaItemsByParentTitle :many
-- sort=artist: orders by the parent's sort title — the artist, for albums
-- and music videos — then oldest-first within each parent, so an artist's
-- discography reads in release order. p.id keeps two same-named artists
-- from interleaving. Same filters as ListMediaItemsByTitle; every column is
-- qualified because of the self-join.
SELECT m.id, m.library_id, m.type, m.title, m.sort_title, m.original_title, m.year,
       m.summary, m.tagline, m.rating, m.audience_rating, m.content_rating, m.duration_ms,
       m.genres, m.tags, m.tmdb_id, m.tvdb_id, m.imdb_id, m.musicbrainz_id,
       m.parent_id, m.index, m.poster_path, m.fanart_path, m.thumb_path,
       m.originally_available_at, m.created_at, m.updated_at, m.deleted_at
FROM media_items m
LEFT JOIN media_items p ON p.id = m.parent_id
WHERE m.library_id = $1
  AND m.type = $2
  AND m.deleted_at IS NULL
  AND (sqlc.narg('genre')::text IS NULL OR sqlc.narg('genre') = ANY(m.genres))
  AND (sqlc.narg('year_min')::int IS NULL OR m.year >= sqlc.narg('year_min'))
  AND (sqlc.narg('year_max')::int IS NULL OR m.year <= sqlc.narg('year_max'))
  AND (sqlc.narg('rating_min')::numeric IS NULL OR m.rating >= sqlc.narg('rating_min'))
  AND (sqlc.narg('max_rating_rank')::int IS NULL OR content_rating_rank(m.content_rating) <= sqlc.narg('max_rating_rank'))
  AND media_item_labels_permitted(m.labels, m.parent_id, sqlc.narg('blocked_labels')::text[], sqlc.narg('allowed_labels')::text[])
  AND (sqlc.narg('watch')::text IS NULL OR CASE WHEN sqlc.narg('watch')::text = 'unwatched'
       THEN m.id NOT IN (SELECT w.item_id FROM media_watch_started(sqlc.arg('watch_user_id')::uuid, $2, sqlc.narg('max_rating_rank')::int) w)
       ELSE m.id IN (SELECT w.item_id FROM media_watch_started(sqlc.arg('watch_user_id')::uuid, $2, sqlc.narg('max_rating_rank')::int) w
                      WHERE w.bucket = sqlc.narg('watch')::text) END)
ORDER BY p.sort_title ASC NULLS LAST, p.id, m.year ASC NULLS LAST, m.sort_title ASC, m.id
LIMIT $3 OFFSET $4;

-- name: ListMediaItemsByParentTitleDesc :many
-- Parents Z→A; within a parent the order stays oldest-first, as above.
SELECT m.id, m.library_id, m.type, m.title, m.sort_title, m.original_title, m.year,
       m.summary, m.tagline, m.rating, m.audience_rating, m.content_rating, m.duration_ms,
       m.genres, m.tags, m.tmdb_id, m.tvdb_id, m.imdb_id, m.musicbrainz_id,
       m.parent_id, m.index, m.poster_path, m.fanart_path, m.thumb_path,
       m.originally_available_at, m.created_at, m.updated_at, m.deleted_at
FROM media_items m
LEFT JOIN media_items p ON p.id = m.parent_id
WHERE m.library_id = $1
  AND m.type = $2
  AND m.deleted_at IS NULL
  AND (sqlc.narg('genre')::text IS NULL OR sqlc.narg('genre') = ANY(m.genres))
  AND (sqlc.narg('year_min')::int IS NULL OR m.year >= sqlc.narg('year_min'))
  AND (sqlc.narg('year_max')::int IS NULL OR m.year <= sqlc.narg('year_max'))
  AND (sqlc.narg('rating_min')::numeric IS NULL OR m.rating >= sqlc.narg('rating_min'))
  AND (sqlc.narg('max_rating_rank')::int IS NULL OR content_rating_rank(m.content_rating) <= sqlc.narg('max_rating_rank'))
  AND media_item_labels_permitted(m.labels, m.parent_id, sqlc.narg('blocked_labels')::text[], sqlc.narg('allowed_labels')::text[])
  AND (sqlc.narg('watch')::text IS NULL OR CASE WHEN sqlc.narg('watch')::text = 'unwatched'
       THEN m.id NOT IN (SELECT w.item_id FROM media_watch_started(sqlc.arg('watch_user_id')::uuid, $2, sqlc.narg('max_rating_rank')::int) w)
       ELSE m.id IN (SELECT w.item_id FROM media_watch_started(sqlc.arg('watch_user_id')::uuid, $2, sqlc.narg('max_rating_rank')::int) w
                      WHERE w.bucket = sqlc.narg('watch')::text) END)
ORDER BY p.sort_title DESC NULLS LAST, p.id, m.year ASC NULLS LAST, m.sort_title ASC, m.id
LIMIT $3 OFFSET $4;

-- name: ListMediaItemTitles :many
-- Titles for a batch of item ids, in one round trip. The library listing
-- uses it to label child rows with their parent — an album with its artist.
-- The caller's rating ceiling applies to the parents too: a parent above it
-- (a show over a season the profile may list) stays unnamed.
SELECT id, title
FROM media_items
WHERE id = ANY(@ids::uuid[])
  AND deleted_at IS NULL
  AND (sqlc.narg('max_rating_rank')::int IS NULL OR content_rating_rank(content_rating) <= sqlc.narg('max_rating_rank'))
  AND media_item_labels_permitted(labels, parent_id, sqlc.narg('blocked_labels')::text[], sqlc.narg('allowed_labels')::text[]);

-- name: CountMediaItemsFiltered :one
-- The total of a filtered listing: ListMediaItemsBy*'s filters, copied.
-- The watch filter here and in every listing is a membership test against
-- media_watch_started (00072), the set of items the user has started with
-- their bucket, built once per query as a hashed subplan: an uncorrelated
-- IN / NOT IN, so the listed type is passed as $2, never the row's own.
SELECT COUNT(*) FROM media_items
WHERE library_id = $1 AND type = $2 AND deleted_at IS NULL
  AND (sqlc.narg('genre')::text IS NULL OR sqlc.narg('genre') = ANY(genres))
  AND (sqlc.narg('year_min')::int IS NULL OR year >= sqlc.narg('year_min'))
  AND (sqlc.narg('year_max')::int IS NULL OR year <= sqlc.narg('year_max'))
  AND (sqlc.narg('rating_min')::numeric IS NULL OR rating >= sqlc.narg('rating_min'))
  AND (sqlc.narg('max_rating_rank')::int IS NULL OR content_rating_rank(content_rating) <= sqlc.narg('max_rating_rank'))
  AND media_item_labels_permitted(labels, parent_id, sqlc.narg('blocked_labels')::text[], sqlc.narg('allowed_labels')::text[])
  AND (sqlc.narg('watch')::text IS NULL OR CASE WHEN sqlc.narg('watch')::text = 'unwatched'
       THEN id NOT IN (SELECT w.item_id FROM media_watch_started(sqlc.arg('watch_user_id')::uuid, $2, sqlc.narg('max_rating_rank')::int) w)
       ELSE id IN (SELECT w.item_id FROM media_watch_started(sqlc.arg('watch_user_id')::uuid, $2, sqlc.narg('max_rating_rank')::int) w
                      WHERE w.bucket = sqlc.narg('watch')::text) END);

-- name: ListMediaItemLetters :many
-- The A-Z jump index for a library's title-sorted listing: for each first
-- letter (accents removed, upper case; anything but A-Z is "#") the
-- number of items and the rows where it starts and ends in the listing.
-- Takes the same filters as CountMediaItemsFiltered so the rows line up
-- with ListMediaItemsByTitle's pages (same ORDER BY sort_title, id). The
-- rows are numbered rather than counted per letter so the positions stay
-- right under any collation, even one that interleaves the letters.
SELECT letter::text AS letter,
       (MIN(rn) - 1)::bigint AS first_row,
       (MAX(rn) - 1)::bigint AS last_row,
       COUNT(*)::bigint AS count
FROM (
    SELECT CASE WHEN f ~ '^[A-Z]$' THEN f ELSE '#' END AS letter,
           row_number() OVER (ORDER BY sort_title, id) AS rn
    FROM (
        SELECT sort_title, id,
               upper(left(public.search_fold(left(sort_title, 1)), 1)) AS f
        FROM media_items
        WHERE library_id = $1 AND type = $2 AND deleted_at IS NULL
          AND (sqlc.narg('genre')::text IS NULL OR sqlc.narg('genre') = ANY(genres))
          AND (sqlc.narg('year_min')::int IS NULL OR year >= sqlc.narg('year_min'))
          AND (sqlc.narg('year_max')::int IS NULL OR year <= sqlc.narg('year_max'))
          AND (sqlc.narg('rating_min')::numeric IS NULL OR rating >= sqlc.narg('rating_min'))
          AND (sqlc.narg('max_rating_rank')::int IS NULL OR content_rating_rank(content_rating) <= sqlc.narg('max_rating_rank'))
          AND media_item_labels_permitted(labels, parent_id, sqlc.narg('blocked_labels')::text[], sqlc.narg('allowed_labels')::text[])
          AND (sqlc.narg('watch')::text IS NULL OR CASE WHEN sqlc.narg('watch')::text = 'unwatched'
               THEN id NOT IN (SELECT w.item_id FROM media_watch_started(sqlc.arg('watch_user_id')::uuid, $2, sqlc.narg('max_rating_rank')::int) w)
               ELSE id IN (SELECT w.item_id FROM media_watch_started(sqlc.arg('watch_user_id')::uuid, $2, sqlc.narg('max_rating_rank')::int) w
                              WHERE w.bucket = sqlc.narg('watch')::text) END)
    ) items
) numbered
GROUP BY letter
ORDER BY MIN(rn);

-- name: ListDistinctGenres :many
SELECT DISTINCT g::text AS genre
FROM media_items, unnest(genres) AS g
WHERE library_id = $1 AND deleted_at IS NULL
ORDER BY genre;

-- name: ListGenresWithCounts :many
-- Returns each distinct genre and the number of root-type items that carry it.
-- Filtering by type avoids inflating counts when episodes inherit show genres.
-- The rating predicate lives INSIDE the query, like every other listing:
-- facet counts that ignore the caller's ceiling disclose the existence (and
-- the number) of over-ceiling titles to a restricted profile, which is exactly
-- what the ceiling is for.
SELECT g::text AS genre, COUNT(*)::bigint AS count
FROM media_items, unnest(genres) AS g
WHERE library_id = $1 AND type = $2 AND deleted_at IS NULL
  AND (sqlc.narg('max_rating_rank')::int IS NULL OR content_rating_rank(content_rating) <= sqlc.narg('max_rating_rank'))
  AND media_item_labels_permitted(labels, parent_id, sqlc.narg('blocked_labels')::text[], sqlc.narg('allowed_labels')::text[])
GROUP BY g
ORDER BY g;

-- name: ListYearsWithCounts :many
-- Returns distinct release years and item counts for the given library/type.
-- NULL years are excluded so the browse UI doesn't show an empty bucket.
-- Rating-filtered for the same reason as ListGenresWithCounts above.
SELECT year::int AS year, COUNT(*)::bigint AS count
FROM media_items
WHERE library_id = $1 AND type = $2 AND deleted_at IS NULL AND year IS NOT NULL
  AND (sqlc.narg('max_rating_rank')::int IS NULL OR content_rating_rank(content_rating) <= sqlc.narg('max_rating_rank'))
  AND media_item_labels_permitted(labels, parent_id, sqlc.narg('blocked_labels')::text[], sqlc.narg('allowed_labels')::text[])
GROUP BY year
ORDER BY year DESC;

-- name: ListRecentlyAdded :many
-- "Recently Added" hub row, one row per logical content event:
--   - For TV libraries: the most-recently-added episode per show, deduped
--     via window function on the show id (grandparent → season → episode).
--     fallback_poster comes from the show via the parent chain because
--     episode poster_path is almost always NULL.
--   - For movies / albums / photos: one row per item ordered by created_at.
--
-- Performance: filters are pushed to the candidate-fetch step BEFORE the
-- window function evaluates. v2.1's first-cut shape applied library_id
-- + poster filters post-UNION, and a six-library hub fetch took 6-8s on
-- QA because every per-library call still scanned every episode in the
-- DB before narrowing. This rewrite pre-filters episodes to a small
-- recent slice scoped to the library + already-enriched parent show,
-- then runs the window function over that slice.
--
-- The 500-row over-fetch on the recent_episodes CTE is the dedup
-- budget: enough to cover ~500 distinct shows' worth of "newest
-- episode" candidates, far more than the LIMIT (typically 12-40)
-- actually consumes after re-sort. If a library has more than 500
-- shows with very recent activity, dedup may miss the long tail —
-- acceptable trade for sub-second hub loads. Tighten the LIMIT here
-- only if it becomes user-visible.
--
-- library_ids scopes the cross-library call (the home page's mixed strip) to
-- the caller's grant set; NULL = admin, every library. Like library_id it is
-- pushed into the candidate fetch: applied after the 500-row slice or the
-- LIMIT, other libraries' newer items crowded a restricted user's out and
-- the strip came back empty.
WITH recent_episodes AS (
    SELECT e.id, e.library_id, e.parent_id, e.created_at,
           e.title, e.sort_title, e.original_title, e.year, e.summary, e.tagline,
           e.rating, e.audience_rating, e.content_rating, e.duration_ms,
           e.genres, e.tags, e.tmdb_id, e.tvdb_id, e.imdb_id, e.musicbrainz_id,
           e.index, e.poster_path, e.fanart_path, e.thumb_path,
           e.originally_available_at, e.updated_at, e.deleted_at, e.type,
           e.labels
    FROM media_items e
    WHERE e.type = 'episode' AND e.deleted_at IS NULL
      AND (sqlc.narg('library_id')::uuid IS NULL OR e.library_id = sqlc.narg('library_id'))
      AND (sqlc.narg('library_ids')::uuid[] IS NULL
           OR e.library_id = ANY(sqlc.narg('library_ids')::uuid[]))
    ORDER BY e.created_at DESC
    LIMIT 500
), episodes AS (
    SELECT e.id, e.library_id, e.type, e.title, e.sort_title, e.original_title,
           e.year, e.summary, e.tagline, e.rating, e.audience_rating,
           COALESCE(e.content_rating, grandparent.content_rating) AS content_rating,
           e.duration_ms, e.genres, e.tags,
           COALESCE(e.tmdb_id, grandparent.tmdb_id) AS tmdb_id,
           COALESCE(e.tvdb_id, grandparent.tvdb_id) AS tvdb_id,
           COALESCE(e.imdb_id, grandparent.imdb_id) AS imdb_id,
           e.musicbrainz_id, e.parent_id, e.index,
           e.poster_path, e.fanart_path, e.thumb_path,
           e.originally_available_at, e.created_at,
           -- The version of the pictures that the tile shows, the show's too.
           GREATEST(e.updated_at, parent.updated_at, grandparent.updated_at)::timestamptz AS updated_at,
           e.deleted_at,
           COALESCE(grandparent.poster_path, parent.poster_path, e.poster_path,
                    grandparent.thumb_path, parent.thumb_path, e.thumb_path) AS fallback_poster,
           grandparent.title AS show_title,
           ROW_NUMBER() OVER (PARTITION BY grandparent.id ORDER BY e.created_at DESC) AS rn
    FROM recent_episodes e
    JOIN media_items parent ON parent.id = e.parent_id AND parent.deleted_at IS NULL
    JOIN media_items grandparent ON grandparent.id = parent.parent_id
        AND grandparent.deleted_at IS NULL
        AND grandparent.type = 'show'
        AND grandparent.poster_path IS NOT NULL
    WHERE (sqlc.narg('max_rating_rank')::int IS NULL OR content_rating_rank(COALESCE(e.content_rating, grandparent.content_rating)) <= sqlc.narg('max_rating_rank'))
      AND media_item_labels_permitted(e.labels, e.parent_id, sqlc.narg('blocked_labels')::text[], sqlc.narg('allowed_labels')::text[])
)
SELECT id, library_id, type, title, sort_title, original_title, year,
       summary, tagline, rating, audience_rating, content_rating, duration_ms,
       genres, tags, tmdb_id, tvdb_id, imdb_id, musicbrainz_id,
       parent_id, index, poster_path, fanart_path, thumb_path,
       originally_available_at, created_at, updated_at, deleted_at,
       fallback_poster, show_title
FROM (
    SELECT id, library_id, type, title, sort_title, original_title, year,
           summary, tagline, rating, audience_rating, content_rating, duration_ms,
           genres, tags, tmdb_id, tvdb_id, imdb_id, musicbrainz_id,
           parent_id, index, poster_path, fanart_path, thumb_path,
           originally_available_at, created_at, updated_at, deleted_at,
           fallback_poster, show_title
    FROM episodes
    WHERE rn = 1

    UNION ALL

    SELECT id, library_id, type, title, sort_title, original_title, year,
           summary, tagline, rating, audience_rating, content_rating, duration_ms,
           genres, tags, tmdb_id, tvdb_id, imdb_id, musicbrainz_id,
           parent_id, index, poster_path, fanart_path, thumb_path,
           originally_available_at, created_at, updated_at, deleted_at,
           poster_path AS fallback_poster, ''::text AS show_title
    FROM media_items
    WHERE deleted_at IS NULL
      -- Top-level "thing was added" event types per library:
      --   movie       — movie + DVR captures (one-off recordings)
      --   episode     — handled separately by the show_recency / episodes
      --                 CTE branch for proper grandparent dedup; not here
      --   album       — music libraries, one tile per album added
      --   photo       — photo libraries, one tile per photo
      --   audiobook   — one tile per book added
      --   podcast     — podcast libraries surface the show (one tile per
      --                 new podcast); per-episode dedup-by-podcast is a
      --                 v2.2 follow-up that needs the same shape as TV
      --                 (see ListRecentlyAdded comment block above)
      --   home_video  — flat clips, one tile per file
      --   book        — CBZ books, one tile per file
      AND type IN ('movie', 'album', 'photo', 'audiobook',
                   'podcast', 'home_video', 'book')
      AND poster_path IS NOT NULL
      AND (sqlc.narg('library_id')::uuid IS NULL OR library_id = sqlc.narg('library_id'))
      AND (sqlc.narg('library_ids')::uuid[] IS NULL
           OR library_id = ANY(sqlc.narg('library_ids')::uuid[]))
      AND (sqlc.narg('max_rating_rank')::int IS NULL OR content_rating_rank(content_rating) <= sqlc.narg('max_rating_rank'))
      AND media_item_labels_permitted(labels, parent_id, sqlc.narg('blocked_labels')::text[], sqlc.narg('allowed_labels')::text[])
) combined
ORDER BY created_at DESC
LIMIT sqlc.arg('limit');

-- name: ListContinueWatching :many
-- For movies, every resumable row passes through. For episodes,
-- only the most-recently-watched episode per show is kept — the
-- user wanted Continue Watching TV Shows to surface one tile per
-- show, not a wall of three episodes from the same series. The
-- "show key" is grandparent.id when present (the standard
-- show → season → episode chain) and falls back to parent.id for
-- the rare flat-layout episode that hangs directly off a show
-- without a season row.
--
-- "Resumable" comes from user_watch_state (migration 00023): the latest
-- watch event since the user's last manual mark sits between 0 and 90%.
-- A played/unplayed mark therefore drops the row, and any play tick (not
-- only a terminal stop) puts it back.
--
-- Rows the user dismissed (continue_watching_dismissals, keyed by the same
-- show key — a show for TV, the movie itself otherwise) stay hidden until
-- the surviving row has activity newer than the dismissal.
--
-- Episode rows additionally surface show_id / show_title /
-- show_year / show_poster_path / show_fanart_path / show_thumb_path
-- as separate columns. The hub handler swaps these into the
-- displayed item's identity so the tile renders the show (matching
-- Plex's Continue Watching TV) and the click target lands on the
-- show detail page instead of a specific episode. Sourced via a
-- LEFT JOIN to media_items so the columns are naturally nullable —
-- sqlc generates them as pointer / pgtype types, and a NULL show_id
-- in Go means "no rollup, render the row's own identity".
WITH rows AS (
    SELECT m.id, m.library_id, m.type, m.title, m.sort_title,
           m.original_title, m.year, m.summary, m.tagline, m.rating, m.audience_rating,
           m.content_rating, m.duration_ms, m.genres, m.tags, m.tmdb_id, m.tvdb_id, m.imdb_id,
           m.musicbrainz_id, m.parent_id, m.index, m.poster_path, m.fanart_path, m.thumb_path,
           m.originally_available_at, m.created_at,
           -- The version of the pictures that the tile shows, the show's too.
           GREATEST(m.updated_at, parent.updated_at, grandparent.updated_at)::timestamptz AS updated_at,
           m.deleted_at,
           ws.position_ms AS view_offset,
           ws.duration_ms AS view_duration,
           ws.last_activity_at AS last_watched_at,
           COALESCE(grandparent.poster_path, parent.poster_path, m.poster_path,
                    grandparent.thumb_path, parent.thumb_path, m.thumb_path) AS fallback_poster,
           CASE
               WHEN m.type = 'episode'
                   THEN COALESCE(grandparent.id, parent.id, m.id)
               ELSE m.id
           END AS show_key,
           -- Anchor for the outer LEFT JOIN. NULL for movies (no
           -- rollup) — outer JOIN then misses, leaving show_* NULL.
           CASE WHEN m.type = 'episode' THEN COALESCE(grandparent.id, parent.id) END AS show_anchor_id
    FROM user_watch_state ws
    JOIN media_items m ON m.id = ws.media_id
    LEFT JOIN media_items parent ON parent.id = m.parent_id
    LEFT JOIN media_items grandparent ON grandparent.id = parent.parent_id
    WHERE ws.user_id = $1
      AND ws.resumable
      AND m.deleted_at IS NULL
      AND m.type IN ('movie', 'episode')
      AND (sqlc.narg('max_rating_rank')::int IS NULL OR content_rating_rank(m.content_rating) <= sqlc.narg('max_rating_rank'))
      AND media_item_labels_permitted(m.labels, m.parent_id, sqlc.narg('blocked_labels')::text[], sqlc.narg('allowed_labels')::text[])
),
deduped AS (
    SELECT id, library_id, type, title, sort_title, original_title, year, summary, tagline,
           rating, audience_rating, content_rating, duration_ms, genres, tags,
           tmdb_id, tvdb_id, imdb_id, musicbrainz_id, parent_id, index, poster_path,
           fanart_path, thumb_path, originally_available_at, created_at, updated_at, deleted_at,
           view_offset, view_duration, last_watched_at, fallback_poster, show_key, show_anchor_id
    FROM (
        SELECT *,
               ROW_NUMBER() OVER (PARTITION BY show_key ORDER BY last_watched_at DESC) AS rn
        FROM rows
    ) t
    WHERE t.rn = 1
)
SELECT d.id, d.library_id, d.type, d.title, d.sort_title, d.original_title, d.year,
       d.summary, d.tagline, d.rating, d.audience_rating, d.content_rating, d.duration_ms,
       d.genres, d.tags, d.tmdb_id, d.tvdb_id, d.imdb_id, d.musicbrainz_id, d.parent_id,
       d.index, d.poster_path, d.fanart_path, d.thumb_path, d.originally_available_at,
       d.created_at, d.updated_at, d.deleted_at, d.view_offset, d.view_duration,
       d.fallback_poster,
       show.id          AS show_id,
       show.title       AS show_title,
       show.year        AS show_year,
       show.poster_path AS show_poster_path,
       show.fanart_path AS show_fanart_path,
       show.thumb_path  AS show_thumb_path
FROM deduped d
LEFT JOIN media_items show ON show.id = d.show_anchor_id AND show.deleted_at IS NULL
WHERE NOT EXISTS (
    SELECT 1 FROM continue_watching_dismissals cwd
    WHERE cwd.user_id = $1
      AND cwd.media_id = d.show_key
      AND cwd.dismissed_at >= d.last_watched_at
)
ORDER BY d.last_watched_at DESC
LIMIT $2;

-- name: ListMediaItemsForSmartPlaylist :many
-- Cross-library filter for smart playlists (collections.type =
-- 'smart_playlist'). Same filter shape as ListMediaItemsFiltered but
-- without the library scope and with the type as an array (so a single
-- smart playlist can mix movies + episodes — an obvious "watch
-- everything from director X" use case otherwise impossible).
--
-- The handler enforces library ACL above this query (passes the
-- user's accessible library_ids as the array). Sort is fixed to
-- title for v2.1 Stage 1 — multi-sort variants land alongside the
-- visual rule builder in v2.2 once the grammar's stable.
SELECT id, library_id, type, title, sort_title, original_title, year,
       summary, tagline, rating, audience_rating, content_rating, duration_ms,
       genres, tags, tmdb_id, tvdb_id, imdb_id, musicbrainz_id,
       parent_id, index, poster_path, fanart_path, thumb_path,
       originally_available_at, created_at, updated_at, deleted_at
FROM media_items
WHERE library_id = ANY(sqlc.arg('library_ids')::uuid[])
  AND type = ANY(sqlc.arg('types')::text[])
  AND deleted_at IS NULL
  AND (sqlc.narg('genre')::text IS NULL OR sqlc.narg('genre') = ANY(genres))
  AND (sqlc.narg('year_min')::int IS NULL OR year >= sqlc.narg('year_min'))
  AND (sqlc.narg('year_max')::int IS NULL OR year <= sqlc.narg('year_max'))
  AND (sqlc.narg('rating_min')::numeric IS NULL OR rating >= sqlc.narg('rating_min'))
  AND (sqlc.narg('max_rating_rank')::int IS NULL OR content_rating_rank(content_rating) <= sqlc.narg('max_rating_rank'))
  AND media_item_labels_permitted(labels, parent_id, sqlc.narg('blocked_labels')::text[], sqlc.narg('allowed_labels')::text[])
ORDER BY sort_title
LIMIT sqlc.arg('result_limit')::int;

-- name: ListTrending :many
-- Top-N items watched across all users within a rolling window. Counts
-- distinct users per item so one binge-watcher can't dominate the row;
-- ties broken by total event count.
--
-- Episodes are rolled up to their show before the count, so three
-- viewers each watching one episode of the same series count as a
-- single show with three viewers (matches Plex / Jellyfin trending
-- behaviour) and the surfaced row is the show — its poster, its
-- title, type='show'. Clicks on the trending tile go to the show
-- detail page instead of dropping the user into a specific episode
-- they may not have started yet.
--
-- Filters mirror ContinueWatching: only playable types (movie /
-- episode) feed the rollup, only items still present (deleted_at IS
-- NULL), parental rating ceiling enforced. The rating ceiling is
-- applied at the episode/movie level — a show whose episodes are
-- all over the ceiling drops out entirely; if any episode is within
-- reach, the show surfaces.
--
-- The trending row is global (not per-user). Library access is
-- filtered out in the handler since the query doesn't know the
-- caller's grant set.
--
-- Window is passed as an integer day count (typed via int4) so
-- callers can swap 7 / 30 / 365 without a query rewrite. make_interval
-- gives postgres the typed interval the comparison needs.
WITH watched AS (
    SELECT
        CASE
            WHEN m.type = 'episode'
                THEN COALESCE(grandparent.id, parent.id, m.id)
            ELSE m.id
        END AS bucket_id,
        we.user_id, we.event_type, we.occurred_at
    FROM media_items m
    JOIN watch_events we ON we.media_id = m.id
    LEFT JOIN media_items parent ON parent.id = m.parent_id
    LEFT JOIN media_items grandparent ON grandparent.id = parent.parent_id
    WHERE m.deleted_at IS NULL
      AND m.type IN ('movie', 'episode')
      AND we.event_type IN ('play', 'scrobble', 'stop')
      AND we.occurred_at >= NOW() - make_interval(days => sqlc.arg('window_days')::int)
      AND (sqlc.narg('max_rating_rank')::int IS NULL OR content_rating_rank(m.content_rating) <= sqlc.narg('max_rating_rank'))
      AND media_item_labels_permitted(m.labels, m.parent_id, sqlc.narg('blocked_labels')::text[], sqlc.narg('allowed_labels')::text[])
),
agg AS (
    SELECT bucket_id,
           COUNT(DISTINCT user_id) AS unique_viewers,
           COUNT(*)                AS total_events
    FROM watched
    GROUP BY bucket_id
)
SELECT t.id, t.library_id, t.type, t.title,
       t.year, t.poster_path, t.fanart_path, t.thumb_path,
       t.duration_ms, t.updated_at,
       agg.unique_viewers, agg.total_events
FROM agg
JOIN media_items t ON t.id = agg.bucket_id
WHERE t.deleted_at IS NULL
ORDER BY agg.unique_viewers DESC, agg.total_events DESC, t.updated_at DESC
LIMIT sqlc.arg('result_limit')::int;

-- ── Media Files ───────────────────────────────────────────────────────────────

-- name: GetMediaFile :one
SELECT id, media_item_id, file_path, file_size, container, video_codec,
       audio_codec, resolution_w, resolution_h, bitrate, hdr_type, frame_rate,
       audio_streams, subtitle_streams, chapters, file_hash,
       status, missing_since, scanned_at, created_at, duration_ms,
       bit_depth, sample_rate, channel_layout, lossless,
       replaygain_track_gain, replaygain_track_peak,
       replaygain_album_gain, replaygain_album_peak, video_bit_depth,
       integrity_status, integrity_checked_at, integrity_detail, dv_profile,
       edition, part_index, replaygain_source, video_profile, video_level
FROM media_files
WHERE id = $1;

-- name: GetMediaFileByPath :one
SELECT id, media_item_id, file_path, file_size, container, video_codec,
       audio_codec, resolution_w, resolution_h, bitrate, hdr_type, frame_rate,
       audio_streams, subtitle_streams, chapters, file_hash,
       status, missing_since, scanned_at, created_at, duration_ms,
       bit_depth, sample_rate, channel_layout, lossless,
       replaygain_track_gain, replaygain_track_peak,
       replaygain_album_gain, replaygain_album_peak, video_bit_depth,
       integrity_status, integrity_checked_at, integrity_detail, dv_profile,
       edition, part_index, replaygain_source, video_profile, video_level
FROM media_files
WHERE file_path = $1;

-- name: ListMediaFilesForItem :many
SELECT id, media_item_id, file_path, file_size, container, video_codec,
       audio_codec, resolution_w, resolution_h, bitrate, hdr_type, frame_rate,
       audio_streams, subtitle_streams, chapters, file_hash,
       status, missing_since, scanned_at, created_at, duration_ms,
       bit_depth, sample_rate, channel_layout, lossless,
       replaygain_track_gain, replaygain_track_peak,
       replaygain_album_gain, replaygain_album_peak, video_bit_depth,
       integrity_status, integrity_checked_at, integrity_detail, dv_profile,
       edition, part_index, replaygain_source, video_profile, video_level
FROM media_files
WHERE media_item_id = $1 AND status = 'active'
ORDER BY (resolution_w * resolution_h * COALESCE(bitrate, 0)) DESC;  -- best quality first (ADR-031)

-- name: CreateMediaFile :one
INSERT INTO media_files (
    media_item_id, file_path, file_size, container, video_codec,
    audio_codec, resolution_w, resolution_h, bitrate, hdr_type, frame_rate,
    audio_streams, subtitle_streams, chapters, file_hash, duration_ms,
    bit_depth, sample_rate, channel_layout, lossless,
    replaygain_track_gain, replaygain_track_peak,
    replaygain_album_gain, replaygain_album_peak,
    video_bit_depth, dv_profile,
    edition, part_index, replaygain_source,
    video_profile, video_level
) VALUES (
    $1, $2, $3, $4, $5,
    $6, $7, $8, $9, $10, $11,
    $12, $13, $14, $15, $16,
    $17, $18, $19, $20,
    $21, $22,
    $23, $24,
    $25, $26,
    $27, $28, $29,
    $30, $31
)
RETURNING id, media_item_id, file_path, file_size, container, video_codec,
          audio_codec, resolution_w, resolution_h, bitrate, hdr_type, frame_rate,
          audio_streams, subtitle_streams, chapters, file_hash,
          status, missing_since, scanned_at, created_at, duration_ms,
          bit_depth, sample_rate, channel_layout, lossless,
          replaygain_track_gain, replaygain_track_peak,
          replaygain_album_gain, replaygain_album_peak, video_bit_depth,
          integrity_status, integrity_checked_at, integrity_detail, dv_profile,
          edition, part_index, replaygain_source, video_profile, video_level;

-- name: UpdateMediaFilePath :exec
UPDATE media_files
SET file_path     = $2,
    status        = 'active',
    missing_since = NULL,
    scanned_at    = NOW()
WHERE id = $1;

-- name: ListFilesWithHash :many
-- What a file that is new to a scan may have been before: the library's files with
-- this content. For those that aren't missing the scan looks whether they are still
-- there (media.MoveMissingFile). Only within a library: in another one the file is new.
-- And only a few, as many files can have the same content: first those whose path ends
-- like that of the new one (path_end), and of these the missing ones.
SELECT mf.id, mf.media_item_id, mf.file_path, mf.status
FROM media_files mf
JOIN media_items mi ON mi.id = mf.media_item_id
WHERE mi.library_id = @library_id
  AND mf.file_hash = @file_hash
ORDER BY (right(mf.file_path, length(@path_end::text)) = @path_end::text) DESC,
         (mf.status = 'missing') DESC, mf.missing_since DESC, mf.created_at DESC
LIMIT 10;

-- name: ListFilePathsBelow :many
-- The active files of an item and of all items below it.
WITH RECURSIVE below AS (
    SELECT mi.id FROM media_items mi WHERE mi.id = $1
    UNION ALL
    SELECT mi.id
    FROM below
    JOIN media_items mi ON mi.parent_id = below.id AND mi.deleted_at IS NULL
)
SELECT mf.file_path
FROM below
JOIN media_files mf ON mf.media_item_id = below.id AND mf.status = 'active'
ORDER BY mf.file_path;

-- name: MoveListening :exec
-- The file of an audiobook is on another item now: a book of one file has got a folder, and so a
-- chapter, or it is the other way round. What the users have heard of it goes along, with their
-- bookmarks. What somebody has heard of the new item stays.
WITH events AS (
    UPDATE watch_events SET media_id = @to_id WHERE media_id = @from_id
),
progress AS (
    UPDATE watch_progress p SET media_id = @to_id
    WHERE p.media_id = @from_id
      AND NOT EXISTS (SELECT 1 FROM watch_progress other WHERE other.media_id = @to_id AND other.user_id = p.user_id)
)
UPDATE audiobook_bookmarks SET item_id = @to_id WHERE item_id = @from_id;

-- name: MoveMissingFile :one
-- Moves the row of a file to where the file is now, with all that hangs on it. The
-- row is missing until the file has been stored. No row if another file of the
-- same content has got it first.
UPDATE media_files
SET file_path     = sqlc.arg('new_path'),
    status        = 'missing',
    missing_since = COALESCE(missing_since, NOW())
WHERE id = sqlc.arg('id')
  AND file_path = sqlc.arg('old_path')
RETURNING id, media_item_id, file_path, file_size, container, video_codec,
       audio_codec, resolution_w, resolution_h, bitrate, hdr_type, frame_rate,
       audio_streams, subtitle_streams, chapters, file_hash,
       status, missing_since, scanned_at, created_at, duration_ms,
       bit_depth, sample_rate, channel_layout, lossless,
       replaygain_track_gain, replaygain_track_peak,
       replaygain_album_gain, replaygain_album_peak, video_bit_depth,
       integrity_status, integrity_checked_at, integrity_detail, dv_profile,
       edition, part_index, replaygain_source, video_profile, video_level;

-- name: ListKnownFiles :many
-- Which of these files a library knows, and whether the item of one had another file before
-- that is missing now.
SELECT mf.file_path, EXISTS (
    SELECT 1 FROM media_files former
    WHERE former.media_item_id = mf.media_item_id AND former.status = 'missing' AND former.id <> mf.id
)::boolean AS renamed
FROM media_files mf
WHERE mf.file_path = ANY(sqlc.arg('paths')::text[]);

-- name: ListRememberedItems :many
-- The items of a library that are hidden because their files are missing, with
-- the paths of these files: their own, and those of the hidden items below them.
-- When a scan finds another copy of such a film or episode, its item is back
-- (media.FindOrCreateItem). One that was deleted in the app isn't among them: its
-- files went with it (HardDeleteMediaFilesForSubtree).
--
-- None in a DVR library: another "News" is another recording.
--
-- Read from the missing files upwards. They are few and have an index; the
-- hidden items have none, by parent or title. Matched items come first.
WITH RECURSIVE away AS (
    SELECT mi.id, mi.parent_id, mf.file_path
    FROM media_files mf
    JOIN media_items mi ON mi.id = mf.media_item_id
    JOIN libraries l ON l.id = mi.library_id
    WHERE mf.status = 'missing'
      AND mi.library_id = $1
      AND mi.deleted_at IS NOT NULL
      AND l.type <> 'dvr'
    UNION ALL
    SELECT mi.id, mi.parent_id, away.file_path
    FROM away
    JOIN media_items mi ON mi.id = away.parent_id
    WHERE mi.deleted_at IS NOT NULL
),
items AS (
    SELECT away.id, array_agg(away.file_path ORDER BY away.file_path)::text[] AS file_paths
    FROM away
    GROUP BY away.id
)
SELECT mi.id, mi.type, mi.parent_id, mi.title, mi.original_title, mi.year,
       mi.index, mi.disc_number, mi.tmdb_id, mi.musicbrainz_release_group_id,
       mi.duration_ms, ('title' = ANY(mi.locked_fields))::boolean AS title_edited, items.file_paths
FROM items
JOIN media_items mi ON mi.id = items.id
ORDER BY (mi.tmdb_id IS NOT NULL) DESC, mi.created_at, mi.id;

-- name: ListItemFilePaths :many
-- The live items of one type at the top of a library, with the paths of their
-- active files or of those of the items below them. A new file that is named like
-- one of these, which isn't there any more, has replaced it (media.takeOver).
--
-- None in a DVR library, as in ListRememberedItems.
WITH RECURSIVE below AS (
    SELECT mi.id AS item_id, mi.id
    FROM media_items mi
    JOIN libraries l ON l.id = mi.library_id
    WHERE mi.library_id = $1
      AND mi.type = $2
      AND mi.parent_id IS NULL
      AND mi.deleted_at IS NULL
      AND l.type <> 'dvr'
    UNION ALL
    SELECT below.item_id, mi.id
    FROM below
    JOIN media_items mi ON mi.parent_id = below.id AND mi.deleted_at IS NULL
),
items AS (
    SELECT below.item_id, array_agg(mf.file_path ORDER BY mf.file_path)::text[] AS file_paths
    FROM below
    JOIN media_files mf ON mf.media_item_id = below.id AND mf.status = 'active'
    GROUP BY below.item_id
)
SELECT mi.id, mi.type, mi.tmdb_id, items.file_paths
FROM items
JOIN media_items mi ON mi.id = items.item_id
ORDER BY (mi.tmdb_id IS NOT NULL) DESC, mi.created_at, mi.id;

-- name: MarkMediaFileMissing :exec
UPDATE media_files
SET status        = 'missing',
    missing_since = NOW()
WHERE id = $1 AND status = 'active';

-- name: MarkMediaFileActive :exec
UPDATE media_files
SET status        = 'active',
    missing_since = NULL,
    scanned_at    = NOW()
WHERE id = $1;

-- name: ClearMediaFileScannedAt :exec
-- Has the next scan read the file again: its mtime + size skip is only for a
-- file whose date lies before scanned_at.
UPDATE media_files
SET scanned_at = 'epoch'
WHERE id = $1;

-- name: HardDeleteMediaFile :execrows
-- Hard-removes one media_files row. FK CASCADE/SET NULL on the five
-- referencing tables (watch_events, intro_markers, trickplay,
-- trickplay_status — all SET NULL — plus external_subtitles CASCADE)
-- clean up. The "delete = hard delete" rule means we never leave a
-- status='deleted' tombstone; there is no admin-facing "undelete"
-- path. Returns rows-affected so callers can detect a stale id.
DELETE FROM media_files WHERE id = $1;

-- name: UpdateMediaFileItemID :exec
-- Only the item. scanned_at stays: moving a file to another item doesn't read
-- it, and a scan may have cleared it to have the file read again.
UPDATE media_files
SET media_item_id = $2
WHERE id = $1;

-- name: UpdateMediaFileTechnicalMetadata :exec
-- Everything a scan read from the file: its size, content hash and streams.
-- They are written together because the next scan takes a row whose size or
-- hash matches the file to be up to date in all of them.
--
-- Also resets the integrity verdict: this update only runs when the scanner
-- decided the file needs re-probing (content changed on disk, or an admin
-- forced a metadata refresh) — unchanged files take the stat/hash fast paths
-- and never reach here. A stale 'ok'/'damaged' verdict for replaced bytes is
-- worse than re-checking, so the file goes back to 'unchecked' and the next
-- integrity pass (if enabled) picks it up again.
UPDATE media_files
SET container            = $2,
    video_codec          = $3,
    audio_codec          = $4,
    resolution_w         = $5,
    resolution_h         = $6,
    bitrate              = $7,
    hdr_type             = $8,
    frame_rate           = $9,
    audio_streams        = $10,
    subtitle_streams     = $11,
    chapters             = $12,
    duration_ms          = $13,
    video_bit_depth      = $14,
    dv_profile           = $15,
    edition              = $16,
    part_index           = $17,
    video_profile        = $18,
    video_level          = $19,
    file_size            = $20,
    file_hash            = $21,
    integrity_status     = 'unchecked',
    integrity_checked_at = NULL,
    integrity_detail     = NULL,
    scanned_at           = NOW()
WHERE id = $1;

-- name: UpdateMediaFileSize :exec
-- Corrects the stored size of a file whose content hash, which covers the
-- size, still matches: releases up to 3.2.1 never updated the size of a file
-- they already knew. The bytes are the ones the row describes, so like
-- UpdateMediaFileDynamicRange this keeps the integrity verdict and
-- scanned_at. Intro detection's record of the file is corrected with it, or
-- it would take the episode for a replaced one and decode it again. The
-- loudness measurement is left to be taken again: the same wrong size made
-- every scan drop the values it had produced.
WITH file AS (
    UPDATE media_files
    SET file_size = $2
    WHERE id = $1
    RETURNING id, media_item_id, file_hash
)
UPDATE intro_detection_episode_attempts a
SET file_size = $2
FROM file
WHERE a.episode_id = file.media_item_id
  AND a.file_id = file.id
  AND a.file_hash = file.file_hash;

-- name: UpdateMediaFileDynamicRange :exec
-- Re-classifies a file's dynamic range without touching anything else: the
-- scanner's one-time re-read of files an older scan tagged 'dolby_vision'
-- (see migration 00036). The file's bytes are unchanged, so unlike
-- UpdateMediaFileTechnicalMetadata this keeps the integrity verdict and
-- scanned_at.
UPDATE media_files
SET hdr_type   = $2,
    dv_profile = $3
WHERE id = $1;

-- name: UpdateMediaFileNaming :exec
-- Sets what a file's NAME says about it — its edition label and its part
-- number in a stacked rip (migration 00045) — and nothing else. Used for an
-- unchanged file whose stored naming predates the columns or disagrees with
-- its name, and for a file moved to a new name: the bytes are the same, so
-- the integrity verdict and scanned_at stay.
UPDATE media_files
SET edition    = $2,
    part_index = $3
WHERE id = $1;

-- name: UpdateMediaFileReplayGain :exec
-- Writes a file's ReplayGain values and where they came from ('tags',
-- 'analyzed', or NULL with every value NULL). The scanner calls it for a
-- changed file (its tags may have gained, lost or changed ReplayGain); the
-- loudness_analysis task writes its measurements through
-- SetAnalyzedReplayGain instead, which refuses a file whose values came from
-- tags.
UPDATE media_files
SET replaygain_track_gain = $2,
    replaygain_track_peak = $3,
    replaygain_album_gain = $4,
    replaygain_album_peak = $5,
    replaygain_source     = $6
WHERE id = $1;

-- name: UpdateMediaFileIntegrity :exec
-- Records the integrity-probe verdict. detail is NULL for 'ok' and carries
-- the human-readable failure summary for 'damaged'.
UPDATE media_files
SET integrity_status     = $2,
    integrity_detail     = $3,
    integrity_checked_at = NOW()
WHERE id = $1;

-- name: ListFilesForIntegrityCheck :many
-- Work queue for the opt-in integrity probe: active video files whose
-- verdict is still 'unchecked', newest first (fresh downloads are the most
-- likely to be fakes, so they get checked before back-catalog). Restricted
-- to video library types — music/audiobook/photo files never carry a real
-- video stream worth spot-decoding (embedded cover art is skipped at probe
-- time and never sets video_codec, but belt-and-braces here too). The
-- library_id narg scopes an admin-triggered per-library pass; NULL sweeps
-- everything.
SELECT mf.id, mf.media_item_id, mf.file_path, mf.file_size, mf.container, mf.video_codec,
       mf.audio_codec, mf.resolution_w, mf.resolution_h, mf.bitrate, mf.hdr_type, mf.frame_rate,
       mf.audio_streams, mf.subtitle_streams, mf.chapters, mf.file_hash,
       mf.status, mf.missing_since, mf.scanned_at, mf.created_at, mf.duration_ms,
       mf.bit_depth, mf.sample_rate, mf.channel_layout, mf.lossless,
       mf.replaygain_track_gain, mf.replaygain_track_peak,
       mf.replaygain_album_gain, mf.replaygain_album_peak, mf.video_bit_depth,
       mf.integrity_status, mf.integrity_checked_at, mf.integrity_detail, mf.dv_profile,
       mf.edition, mf.part_index, mf.replaygain_source, mf.video_profile, mf.video_level
FROM media_files mf
JOIN media_items mi ON mi.id = mf.media_item_id
JOIN libraries l ON l.id = mi.library_id
WHERE mf.status = 'active'
  AND l.link_id IS NULL
  AND mf.integrity_status = 'unchecked'
  AND mf.video_codec IS NOT NULL
  AND l.type IN ('movie', 'show', 'dvr', 'home_video', 'anime', 'cartoons')
  AND (sqlc.narg('library_id')::uuid IS NULL OR mi.library_id = sqlc.narg('library_id')::uuid)
ORDER BY mf.created_at DESC
LIMIT sqlc.arg('lim')::int;

-- name: CountFilesForIntegrityCheck :one
-- Same filter as ListFilesForIntegrityCheck; backs job progress reporting.
SELECT COUNT(*)
FROM media_files mf
JOIN media_items mi ON mi.id = mf.media_item_id
JOIN libraries l ON l.id = mi.library_id
WHERE mf.status = 'active'
  AND l.link_id IS NULL
  AND mf.integrity_status = 'unchecked'
  AND mf.video_codec IS NOT NULL
  AND l.type IN ('movie', 'show', 'dvr', 'home_video', 'anime', 'cartoons')
  AND (sqlc.narg('library_id')::uuid IS NULL OR mi.library_id = sqlc.narg('library_id')::uuid);

-- name: ListActiveFilesForLibrary :many
SELECT mf.id, mf.media_item_id, mf.file_path, mf.file_size, mf.container, mf.video_codec,
       mf.audio_codec, mf.resolution_w, mf.resolution_h, mf.bitrate, mf.hdr_type, mf.frame_rate,
       mf.audio_streams, mf.subtitle_streams, mf.chapters, mf.file_hash,
       mf.status, mf.missing_since, mf.scanned_at, mf.created_at, mf.duration_ms,
       mf.bit_depth, mf.sample_rate, mf.channel_layout, mf.lossless,
       mf.replaygain_track_gain, mf.replaygain_track_peak,
       mf.replaygain_album_gain, mf.replaygain_album_peak, mf.video_bit_depth,
       mf.integrity_status, mf.integrity_checked_at, mf.integrity_detail, mf.dv_profile,
       mf.edition, mf.part_index, mf.replaygain_source, mf.video_profile, mf.video_level
FROM media_files mf
JOIN media_items mi ON mi.id = mf.media_item_id
WHERE mi.library_id = $1 AND mf.status = 'active'
  AND mi.library_id NOT IN (SELECT ll.id FROM libraries ll WHERE ll.link_id IS NOT NULL);

-- name: ListFileScanSnapshotsForLibrary :many
-- The scanner's per-scan view of a library's file rows, read once when a
-- full scan starts so an unchanged file is decided without a per-file
-- GetMediaFileByPath. Only the columns the unchanged-file gates read: the
-- mtime + size skip (file_size, file_hash, scanned_at, status), the hash
-- fast path (file_hash, duration_ms) and the heal checks (hdr_type /
-- dv_profile, edition / part_index, whether the track's credits were read).
-- No JSONB stream columns, which made the full row heavy enough that
-- holding a 200k-track library's rows was the scan's largest allocation.
-- Every status, like GetMediaFileByPath: a missing row that is back on disk
-- is healed by the fast paths. The credits flag is a LEFT JOIN on
-- track_credit_scans' primary key rather than EXISTS: the planner costed
-- the EXISTS form high enough to JIT-compile it, which on a 200k-row library
-- took longer than the query itself. probed: the scan's probe recorded a
-- stream or a picture size, so a linked file whose probe failed (minimal
-- metadata) is not fast-skipped but probed again.
SELECT mf.id, mf.media_item_id, mf.file_path, mf.file_size, mf.file_hash,
       mf.status, mf.scanned_at, mf.duration_ms, mf.hdr_type, mf.dv_profile,
       mf.edition, mf.part_index,
       (tcs.file_id IS NOT NULL)::boolean AS credits_scanned,
       (mf.video_codec IS NOT NULL OR mf.audio_codec IS NOT NULL
        OR mf.resolution_w IS NOT NULL)::boolean AS probed
FROM media_files mf
JOIN media_items mi ON mi.id = mf.media_item_id
LEFT JOIN track_credit_scans tcs ON tcs.file_id = mf.id
WHERE mi.library_id = $1;

-- name: ListActiveFileRefsForLibrary :many
-- The library's active files, narrowly: what orphan detection compares the
-- walk against (its size gate counts them, the sweep deletes the unseen
-- ones and soft-deletes their items if left empty). Same rows as
-- ListActiveFilesForLibrary without the 36 columns it never read.
SELECT mf.id, mf.media_item_id, mf.file_path
FROM media_files mf
JOIN media_items mi ON mi.id = mf.media_item_id
WHERE mi.library_id = $1 AND mf.status = 'active';

-- name: ListVersionsOfItems :many
-- The active files of those of the given items that have several. A directory scan
-- looks whether they are all still there: a version that another one has replaced
-- would be offered until the next full scan.
SELECT mf.id, mf.media_item_id, mf.file_path
FROM media_files mf
WHERE mf.status = 'active'
  AND mf.media_item_id = ANY(@item_ids::uuid[])
  AND EXISTS (
      SELECT 1 FROM media_files other
      WHERE other.media_item_id = mf.media_item_id
        AND other.status = 'active'
        AND other.id <> mf.id
  );

-- name: GetMediaItemEnrichAttemptedAt :one
-- Returns the timestamp of the last metadata-enrichment attempt (TMDB/TVDB
-- lookup + artwork fetch), or NULL if never attempted. Used by the scanner
-- to suppress retries for items whose lookup failed recently.
SELECT last_enrich_attempted_at
FROM media_items
WHERE id = $1;

-- name: TouchMediaItemEnrichAttempt :exec
-- Marks the item as having been through an enrichment pass, whether or not
-- anything was found. Call this after every Enrich() attempt so the negative
-- cache ticks forward and we don't hammer TMDB for titles it doesn't have.
UPDATE media_items
SET last_enrich_attempted_at = NOW()
WHERE id = $1;

-- name: ClearMediaItemEnrichAttempt :exec
-- Has an item looked up again as if it never had been.
UPDATE media_items
SET last_enrich_attempted_at = NULL
WHERE id = $1;

-- name: SoftDeleteItemsWithNoActiveFiles :exec
-- Soft-delete leaf items (those that own files directly) with no active files.
-- Container types (show, season, artist, album, podcast) never own files —
-- they're handled by SoftDeleteEmptyContainerItems instead.
UPDATE media_items
SET deleted_at = NOW(), updated_at = NOW()
WHERE library_id = $1
  AND deleted_at IS NULL
  AND type IN ('movie', 'episode', 'track', 'photo', 'audiobook_chapter', 'podcast_episode',
               'home_video', 'music_video', 'book')
  AND NOT EXISTS (
      SELECT 1 FROM media_files
      WHERE media_files.media_item_id = media_items.id AND media_files.status = 'active'
  );

-- name: SoftDeleteItemsWithNoActiveFilesIn :exec
-- SoftDeleteItemsWithNoActiveFiles limited to the given items: the items a
-- directory scan touched (each file's owner before and after the scan), so
-- a watcher or arr scan of one folder doesn't anti-join every file of the
-- library.
UPDATE media_items
SET deleted_at = NOW(), updated_at = NOW()
WHERE library_id = @library_id
  AND id = ANY(@item_ids::uuid[])
  AND deleted_at IS NULL
  AND type IN ('movie', 'episode', 'track', 'photo', 'audiobook_chapter', 'podcast_episode',
               'home_video', 'music_video', 'book')
  AND NOT EXISTS (
      SELECT 1 FROM media_files
      WHERE media_files.media_item_id = media_items.id AND media_files.status = 'active'
  );

-- name: RestoreMergedAudiobooks :many
-- Undoes the old dedupe's author-name merges in one library (see migration
-- 00033): restores the audiobooks it soft-deleted as "duplicates" of another
-- book by the same author, with their soft-deleted chapters, and returns the
-- restored books' authors. A book qualifies when it
--   - was soft-deleted before the repair cutoff (so the repair runs once, and
--     a book deleted since, by a user or the phantom prune, is left alone),
--   - has no file left on it or any chapter under it (the merge moved them
--     all; a book a user deleted keeps its files), and
--   - shares its author with a live audiobook in the library, and no live
--     audiobook by that author has its title: a book merged into one of the
--     same title was a real duplicate and stays merged; one whose title no
--     longer exists anywhere was folded into a different book.
-- The books' files are then re-imported (ForceReimportAudiobookFiles) so the
-- scan files each under its own book again.
WITH cutoff AS (
    SELECT updated_at AS at FROM server_settings WHERE key = 'audiobook_merge_repair_cutoff'
),
victims AS (
    SELECT b.id
    FROM media_items b, cutoff
    WHERE b.library_id = @library_id
      AND b.type = 'audiobook'
      AND b.deleted_at IS NOT NULL
      AND b.deleted_at < cutoff.at
      AND COALESCE(b.original_title, '') <> ''
      AND NOT EXISTS (SELECT 1 FROM media_files f WHERE f.media_item_id = b.id)
      AND NOT EXISTS (
          SELECT 1 FROM media_items c
          JOIN media_files f ON f.media_item_id = c.id
          WHERE c.parent_id = b.id)
      AND EXISTS (
          SELECT 1 FROM media_items s
          WHERE s.library_id = b.library_id
            AND s.type = 'audiobook'
            AND s.deleted_at IS NULL
            AND s.original_title = b.original_title)
      AND NOT EXISTS (
          SELECT 1 FROM media_items s
          WHERE s.library_id = b.library_id
            AND s.type = 'audiobook'
            AND s.deleted_at IS NULL
            AND s.original_title = b.original_title
            AND normalize_dedupe_title(s.title) = normalize_dedupe_title(b.title))
),
restored_chapters AS (
    UPDATE media_items c
    SET deleted_at = NULL, updated_at = NOW()
    FROM victims v
    WHERE c.parent_id = v.id AND c.type = 'audiobook_chapter' AND c.deleted_at IS NOT NULL
    RETURNING c.id
)
UPDATE media_items b
SET deleted_at = NULL, updated_at = NOW()
FROM victims v
WHERE b.id = v.id
RETURNING b.id, COALESCE(b.original_title, '')::text AS author;

-- name: ForceReimportAudiobookFiles :execrows
-- Makes the next scan re-import, not fast-skip, every file of the live
-- audiobooks by these authors in one library, and of their chapters: the
-- books the old dedupe merged into, whose files may belong to a book
-- RestoreMergedAudiobooks just brought back. Clearing scanned_at defeats the
-- mtime fast skip; audiobook libraries never take the hash fast path.
UPDATE media_files f
SET scanned_at = 'epoch'
FROM media_items i
LEFT JOIN media_items p ON p.id = i.parent_id
WHERE f.media_item_id = i.id
  AND i.library_id = @library_id
  AND i.deleted_at IS NULL
  AND ((i.type = 'audiobook' AND i.original_title = ANY(@authors::text[]))
    OR (i.type = 'audiobook_chapter' AND p.type = 'audiobook'
        AND p.original_title = ANY(@authors::text[])));

-- name: SoftDeleteEmptyContainerItems :exec
-- Soft-delete container items (show, season, artist, album, podcast) whose
-- every child has been soft-deleted. Call twice in sequence to cascade up:
-- the first pass clears empty seasons/albums, the second clears
-- shows/artists whose seasons/albums just died. An artist credited on a live
-- track (track_artists, migration 00048) stays even with no albums of its
-- own: it is a featured artist, and its page lists what it appears on.
UPDATE media_items AS parent
SET deleted_at = NOW(), updated_at = NOW()
WHERE parent.library_id = $1
  AND parent.deleted_at IS NULL
  AND parent.type IN ('show', 'season', 'artist', 'album', 'podcast')
  AND NOT EXISTS (
      SELECT 1 FROM media_items child
      WHERE child.parent_id = parent.id AND child.deleted_at IS NULL
  )
  AND NOT (parent.type = 'artist' AND EXISTS (
      SELECT 1 FROM track_artists ta
      JOIN media_items t ON t.id = ta.track_id AND t.deleted_at IS NULL
      WHERE ta.artist_id = parent.id
  ));

-- name: SoftDeleteEmptyContainerItemsIn :exec
-- SoftDeleteEmptyContainerItems limited to the ancestors of the given items
-- (what a directory scan touched). Same rules; call twice to cascade.
WITH RECURSIVE scope AS (
    SELECT mi.id, mi.parent_id FROM media_items mi WHERE mi.id = ANY(@item_ids::uuid[])
    UNION
    SELECT mi.id, mi.parent_id FROM media_items mi JOIN scope s ON mi.id = s.parent_id
)
UPDATE media_items AS parent
SET deleted_at = NOW(), updated_at = NOW()
WHERE parent.library_id = @library_id
  AND parent.id IN (SELECT scope.id FROM scope)
  AND parent.deleted_at IS NULL
  AND parent.type IN ('show', 'season', 'artist', 'album', 'podcast')
  AND NOT EXISTS (
      SELECT 1 FROM media_items child
      WHERE child.parent_id = parent.id AND child.deleted_at IS NULL
  )
  AND NOT (parent.type = 'artist' AND EXISTS (
      SELECT 1 FROM track_artists ta
      JOIN media_items t ON t.id = ta.track_id AND t.deleted_at IS NULL
      WHERE ta.artist_id = parent.id
  ));

-- name: ListMissingFilesOlderThan :many
-- The files of a library that have been missing since before a given time.
SELECT id, media_item_id, file_path, file_size, container, video_codec,
       audio_codec, resolution_w, resolution_h, bitrate, hdr_type, frame_rate,
       audio_streams, subtitle_streams, chapters, file_hash,
       status, missing_since, scanned_at, created_at, duration_ms,
       bit_depth, sample_rate, channel_layout, lossless,
       replaygain_track_gain, replaygain_track_peak,
       replaygain_album_gain, replaygain_album_peak, video_bit_depth,
       integrity_status, integrity_checked_at, integrity_detail, dv_profile,
       edition, part_index, replaygain_source, video_profile, video_level
FROM media_files
WHERE status = 'missing' AND missing_since < $2
  AND media_item_id IN (SELECT id FROM media_items WHERE library_id = $1)
LIMIT 5000;

-- name: GetMediaItemLyrics :one
-- Returns the stored lyrics for a track. Empty strings mean "not
-- fetched yet" — callers fall back to LRCLIB and persist via
-- UpdateMediaItemLyrics.
SELECT lyrics_plain, lyrics_synced
FROM media_items
WHERE id = $1;

-- name: UpdateMediaItemLyrics :exec
-- Writes lyrics for a track. Called by the scanner (from ID3 tags) and
-- the lyrics service (from LRCLIB fallback). Either value may be an
-- empty string — callers coalesce sources explicitly before writing.
UPDATE media_items
SET lyrics_plain = $2,
    lyrics_synced = $3,
    updated_at = NOW()
WHERE id = $1;

-- name: FillTrackPosition :execrows
-- Fills a track's missing track number and/or disc number, or a multi-file
-- audiobook chapter's missing number (chapters have no disc). Fill-only: a
-- value already stored is never overwritten, so this heals rows the
-- scanner once imported without a number without second-guessing numbers
-- it already has. Touches nothing (updated_at included) when there is
-- nothing to fill; returns the number of rows changed (0 or 1).
UPDATE media_items
SET index       = COALESCE(index, sqlc.narg('track_index')::int),
    disc_number = COALESCE(disc_number, sqlc.narg('disc_number')::int),
    updated_at  = NOW()
WHERE id = sqlc.arg('id')
  AND type IN ('track', 'audiobook_chapter')
  AND deleted_at IS NULL
  AND ((index IS NULL AND sqlc.narg('track_index')::int IS NOT NULL)
       OR (disc_number IS NULL AND sqlc.narg('disc_number')::int IS NOT NULL));

-- name: SetTrackNumber :exec
-- Gives a song, or the chapter of an audiobook, another number, or none for the moment
-- (media.RenumberTracks).
UPDATE media_items
SET index       = sqlc.narg('track_index')::int,
    disc_number = sqlc.narg('disc_number')::int,
    updated_at  = NOW()
WHERE id = sqlc.arg('id')
  AND type IN ('track', 'audiobook_chapter')
  AND deleted_at IS NULL;

-- name: SetYearAndGenres :exec
-- Gives a song the year and the genres that are in its tags now, or an album those of its
-- songs (media.CorrectSong). NULL is for what stays. What an admin has edited stays too.
UPDATE media_items
SET year       = CASE WHEN 'year' = ANY(locked_fields) THEN year ELSE COALESCE(sqlc.narg(year)::int, year) END,
    genres     = CASE WHEN 'genres' = ANY(locked_fields) THEN genres ELSE COALESCE(sqlc.narg(genres)::text[], genres) END,
    updated_at = NOW()
WHERE id = @id
  AND type IN ('album', 'track')
  AND deleted_at IS NULL;

-- name: SetTagValues :exec
-- Gives a song or an album what it has from the tags of its files and from nowhere else
-- (media.TagValues). NULL is for what stays, and so is false.
UPDATE media_items
SET musicbrainz_id               = COALESCE(sqlc.narg(musicbrainz_id)::uuid, musicbrainz_id),
    musicbrainz_release_id       = COALESCE(sqlc.narg(musicbrainz_release_id)::uuid, musicbrainz_release_id),
    musicbrainz_release_group_id = COALESCE(sqlc.narg(musicbrainz_release_group_id)::uuid, musicbrainz_release_group_id),
    musicbrainz_artist_id        = COALESCE(sqlc.narg(musicbrainz_artist_id)::uuid, musicbrainz_artist_id),
    musicbrainz_album_artist_id  = COALESCE(sqlc.narg(musicbrainz_album_artist_id)::uuid, musicbrainz_album_artist_id),
    original_year                = COALESCE(sqlc.narg(original_year)::int, original_year),
    release_type                 = COALESCE(sqlc.narg(release_type)::text, release_type),
    compilation                  = compilation OR @compilation::boolean,
    disc_total                   = COALESCE(sqlc.narg(disc_total)::int, disc_total),
    track_total                  = COALESCE(sqlc.narg(track_total)::int, track_total),
    updated_at                   = NOW()
WHERE id = @id
  AND type IN ('album', 'track')
  AND deleted_at IS NULL;

-- name: SetArtistMusicBrainzID :execrows
-- Gives an artist the MusicBrainz ID that all of their files have. It has to be one that no other
-- artist of the library has: FindArtistByMusicBrainzID looks for one.
UPDATE media_items a
SET musicbrainz_id        = @mbid::uuid,
    musicbrainz_artist_id = @mbid::uuid,
    updated_at            = NOW()
WHERE a.id = @id
  AND a.type = 'artist'
  AND a.deleted_at IS NULL
  AND NOT EXISTS (
      SELECT 1 FROM media_items other
      WHERE other.library_id = a.library_id
        AND other.type = 'artist'
        AND other.deleted_at IS NULL
        AND other.id <> a.id
        AND (other.musicbrainz_artist_id = @mbid::uuid OR other.musicbrainz_id = @mbid::uuid)
  );

-- name: ListFoldedTrackItemIDs :many
-- Tracks in a library that hold two or more active files. A track is one
-- recording, so this is either a genuine second copy (the same song as FLAC
-- and as MP3 in one album) or a fold: before tracks carried a disc number,
-- the scanner matched disc 2's track 1 to disc 1's by number and hung both
-- files on one row. The music scan loads this at its start and re-reads
-- these tracks' unchanged files, whose tags can split a fold.
SELECT mf.media_item_id
FROM media_files mf
JOIN media_items mi ON mi.id = mf.media_item_id
WHERE mi.library_id = $1
  AND mi.type = 'track'
  AND mi.deleted_at IS NULL
  AND mf.status = 'active'
GROUP BY mf.media_item_id
HAVING count(*) > 1;

-- name: ListAlbumSongs :many
-- The active files of these albums, the oldest first, with what they say about the
-- album that they are from (media.sameAlbum).
SELECT t.parent_id::uuid AS album_id, t.id AS track_id, t.title, t.index, t.disc_number,
       t.year, t.musicbrainz_release_group_id, mf.file_path, mf.duration_ms
FROM media_items t
JOIN media_files mf ON mf.media_item_id = t.id AND mf.status = 'active'
WHERE t.parent_id = ANY(sqlc.arg('album_ids')::uuid[])
  AND t.type = 'track'
  AND t.deleted_at IS NULL
ORDER BY mf.created_at, mf.file_path;

-- name: ListAlbumsWithSongs :many
-- The albums of a library that have songs with these titles, and those of an artist, the
-- ones with the most of the songs first. New files can be from one of them, if a tagging
-- program has given them other tags and other names in one go (media.FormerSongs).
WITH found AS (
    SELECT t.parent_id AS album_id, count(DISTINCT lower(t.title)) AS songs, false AS own
    FROM unnest(sqlc.arg('titles')::text[]) AS wanted(title)
    JOIN media_items t ON lower(t.title) = lower(wanted.title)
    WHERE t.library_id = sqlc.arg('library_id')
      AND t.type = 'track'
      AND t.deleted_at IS NULL
    GROUP BY t.parent_id
    UNION ALL
    SELECT al.id, 0, true
    FROM media_items ar
    JOIN media_items al ON al.parent_id = ar.id
    WHERE ar.library_id = sqlc.arg('library_id')
      AND ar.type = 'artist'
      AND ar.parent_id IS NULL
      AND ar.deleted_at IS NULL
      AND normalize_dedupe_title(ar.title) = normalize_dedupe_title(sqlc.arg('artist')::text)
      -- Nothing is left of a name in another script.
      AND (normalize_dedupe_title(ar.title) <> '' OR ar.title = sqlc.arg('artist')::text)
),
albums AS (
    SELECT found.album_id, max(found.songs) AS songs, bool_or(found.own) AS own
    FROM found
    GROUP BY found.album_id
)
SELECT al.id, al.title, ar.id AS artist_id, ar.title AS artist
FROM albums
JOIN media_items al ON al.id = albums.album_id AND al.type = 'album' AND al.deleted_at IS NULL
JOIN media_items ar ON ar.id = al.parent_id AND ar.deleted_at IS NULL
ORDER BY albums.songs DESC, (albums.own OR lower(al.title) = lower(sqlc.arg('title')::text)) DESC, al.created_at, al.id
LIMIT 200;

-- name: ListUnevenAlbums :many
-- The albums of a library where a song has several files, or the songs have several
-- years or release groups. Up to v3.2.1, two albums with one title came out as one;
-- a full scan looks for them among these (scanner.takeAlbumsApart).
SELECT t.parent_id::uuid AS album_id
FROM media_items t
JOIN media_files mf ON mf.media_item_id = t.id AND mf.status = 'active'
WHERE t.library_id = $1
  AND t.type = 'track'
  AND t.parent_id IS NOT NULL
  AND t.deleted_at IS NULL
GROUP BY t.parent_id
HAVING count(*) > count(DISTINCT t.id)
    OR count(DISTINCT t.year) > 1
    OR count(DISTINCT t.musicbrainz_release_group_id) > 1
ORDER BY t.parent_id;

-- name: ListAlbumsDatedLikeAnother :many
-- The albums of a library that have the year of another one with their title and artist,
-- and none of their own songs has it. TheAudioDB mostly knows one album of a title, and
-- up to v3.2.1 all of them got what it says about that one (scanner.giveOwnMetadata).
SELECT DISTINCT ON (a.id) a.id, other.id AS other_id
FROM media_items a
JOIN media_items other ON other.parent_id = a.parent_id
                      AND other.title_fold = a.title_fold
                      AND other.type = 'album'
                      AND other.deleted_at IS NULL
                      AND other.id <> a.id
JOIN media_items theirs ON theirs.parent_id = other.id
                       AND theirs.type = 'track'
                       AND theirs.deleted_at IS NULL
                       AND theirs.year = a.year
WHERE a.library_id = $1
  AND a.type = 'album'
  AND a.deleted_at IS NULL
  AND NOT ('year' = ANY(a.locked_fields))
  AND EXISTS (
      SELECT 1 FROM media_items own
      WHERE own.parent_id = a.id AND own.type = 'track' AND own.deleted_at IS NULL AND own.year IS NOT NULL
  )
  AND NOT EXISTS (
      SELECT 1 FROM media_items own
      WHERE own.parent_id = a.id AND own.type = 'track' AND own.deleted_at IS NULL AND own.year = a.year
  )
ORDER BY a.id, other.created_at, other.id;

-- name: GetShowPostersForEpisodes :many
-- Resolves the show ancestor poster for a batch of episode IDs.
-- Episodes have parent_id → season; season has parent_id → show.
-- Used to substitute episode thumbnails with the show poster on
-- browse surfaces (hub / history / search) when the user has the
-- episode_use_show_poster preference enabled. Returns one row per
-- episode whose two-hop ancestor lookup yielded a poster — episodes
-- whose chain breaks (orphan season, missing show, NULL show poster)
-- are simply absent and the caller leaves their existing poster
-- alone.
SELECT
    ep.id          AS episode_id,
    show.poster_path AS show_poster_path,
    show.updated_at AS show_updated_at
FROM media_items ep
JOIN media_items season ON season.id = ep.parent_id AND season.deleted_at IS NULL
JOIN media_items show   ON show.id   = season.parent_id AND show.deleted_at IS NULL
WHERE ep.id = ANY($1::uuid[])
  AND ep.type = 'episode'
  AND ep.deleted_at IS NULL
  AND show.poster_path IS NOT NULL
  AND show.poster_path <> '';

-- name: SoftDeleteMediaItemSubtree :exec
-- Soft-deletes the item plus every descendant reachable via parent_id.
-- Used by the admin "Remove from library" action when a user wants to
-- retire a duplicate / mismatched container row (e.g. a show that the
-- scanner created from misnamed files and that no longer reflects the
-- real on-disk content). Works for any container type: show → seasons
-- → episodes, artist → albums → tracks, season → episodes alone, etc.
WITH RECURSIVE subtree AS (
    SELECT mi.id FROM media_items mi WHERE mi.id = $1
    UNION
    SELECT m.id
    FROM media_items m
    JOIN subtree s ON m.parent_id = s.id
    WHERE m.deleted_at IS NULL
)
UPDATE media_items
SET deleted_at = NOW(),
    updated_at = NOW()
WHERE media_items.id IN (SELECT subtree.id FROM subtree)
  AND media_items.deleted_at IS NULL;

-- name: HardDeleteMediaFilesForSubtree :execrows
-- Companion to SoftDeleteMediaItemSubtree — hard-removes every file
-- attached to any item in the subtree so the next scan doesn't try
-- to "restore" the soft-deleted item via RestoreMediaItemAncestry
-- when it sees the file still on disk. Without this, a soft-deleted
-- "A Happy Place" comes right back the next time the scanner runs,
-- defeating the admin's removal. Returns rows-affected for logs.
WITH RECURSIVE subtree AS (
    SELECT mi.id FROM media_items mi WHERE mi.id = $1
    UNION
    SELECT m.id
    FROM media_items m
    JOIN subtree s ON m.parent_id = s.id
)
DELETE FROM media_files
WHERE media_files.media_item_id IN (SELECT subtree.id FROM subtree);

-- name: ListShowsInFolder :many
-- The shows that have active files under a folder (file -> episode -> season ->
-- show), with these files, the oldest first. This survives Fix Match renames: the
-- folder "The Floor US" still leads to the row that TMDB renamed to "The Floor",
-- because that row's episode files lie in the folder. Without it, every new episode
-- imported after a rename re-created an unmatched duplicate show from the folder
-- title. A folder can hold several shows; media.findShowByFolder picks the one.
-- folder_prefix must be LIKE-escaped by the caller and end with the path
-- separator.
SELECT show.id, show.title, show.original_title,
       array_agg(mf.file_path ORDER BY mf.created_at, mf.file_path)::text[] AS file_paths
FROM media_files mf
JOIN media_items ep     ON ep.id = mf.media_item_id AND ep.deleted_at IS NULL
JOIN media_items season ON season.id = ep.parent_id AND season.deleted_at IS NULL
JOIN media_items show   ON show.id = season.parent_id AND show.deleted_at IS NULL
WHERE mf.status = 'active'
  AND mf.file_path LIKE sqlc.arg(folder_prefix)::TEXT || '%' ESCAPE '\'
  AND show.library_id = sqlc.arg(library_id)
  AND show.type = 'show'
GROUP BY show.id
ORDER BY min(mf.created_at), show.id;

-- name: ListTitlesInFolder :many
-- The live films, shows and books of a library with an active file below a folder, each
-- with one of them, the oldest. A title that has a folder to itself keeps its pictures
-- there as poster.jpg and fanart.jpg. In a folder with others, these would be all of
-- theirs (scanner.artPlace). Whose folder it is takes no more than 50 of them.
-- folder_prefix must be LIKE-escaped by the caller and end with the path separator.
SELECT DISTINCT ON (top.id) top.id, top.title, top.original_title, top.year, mf.file_path
FROM media_files mf
JOIN media_items mi          ON mi.id = mf.media_item_id AND mi.deleted_at IS NULL
LEFT JOIN media_items season ON season.id = mi.parent_id
JOIN media_items top         ON top.id = COALESCE(season.parent_id, mi.id) AND top.deleted_at IS NULL
WHERE mf.status = 'active'
  AND mf.file_path LIKE sqlc.arg(folder_prefix)::TEXT || '%' ESCAPE '\'
  AND top.library_id = sqlc.arg(library_id)
  AND top.type IN ('movie', 'show', 'book')
ORDER BY top.id, mf.created_at, mf.file_path
LIMIT 50;

-- name: ListShowFiles :many
-- The live shows of a library with their active files, the oldest first, and the
-- episode that each is on. A full scan looks there for the files of another show
-- (scanner.misfiledEpisodes).
SELECT show.id, show.title, show.original_title,
       array_agg(mf.file_path ORDER BY mf.created_at, mf.file_path)::text[] AS file_paths,
       array_agg(ep.id ORDER BY mf.created_at, mf.file_path)::uuid[] AS episode_ids
FROM media_items show
JOIN media_items season ON season.parent_id = show.id AND season.deleted_at IS NULL
JOIN media_items ep     ON ep.parent_id = season.id AND ep.deleted_at IS NULL
JOIN media_files mf     ON mf.media_item_id = ep.id AND mf.status = 'active'
WHERE show.library_id = $1
  AND show.type = 'show'
  AND show.deleted_at IS NULL
GROUP BY show.id
ORDER BY show.created_at, show.id;

-- name: ListItemsWithSeveralFiles :many
-- The live items of a library that have more than one active file, with these
-- files, the oldest first. They are versions of one film, or an older scanner has
-- mixed what only had a title in common (scanner.findMisfiled).
SELECT mi.id, mi.type, mi.index,
       array_agg(mf.file_path ORDER BY mf.created_at, mf.file_path)::text[] AS file_paths,
       array_agg(COALESCE(mf.file_hash, '') ORDER BY mf.created_at, mf.file_path)::text[] AS file_hashes
FROM media_items mi
JOIN media_files mf ON mf.media_item_id = mi.id AND mf.status = 'active'
WHERE mi.library_id = $1
  AND mi.deleted_at IS NULL
GROUP BY mi.id
HAVING count(*) > 1
ORDER BY mi.created_at, mi.id;

-- name: GetArtworkContentRating :one
-- Resolves the content_rating of the item that owns a given artwork file,
-- matched by its library-relative poster/fanart/thumb (or logo/banner/disc
-- art) path (slash-separated,
-- the form stored at scan time). Used by the /artwork/* server to enforce the
-- per-user content-rating ceiling so a restricted profile with library access
-- can't pull an over-ceiling item's poster by direct URL. Scoped to the owning
-- library so a path that collides across libraries can't cross-match.
--
-- Returns a row (with a NULL/'' rating) whenever the path belongs to a known
-- item, so the caller can distinguish "unrated item" from "no owning item".
-- `AND content_rating IS NOT NULL` used to be here and made those two cases
-- indistinguishable, which the route then treated as permission to serve —
-- the opposite of every other surface, where content_rating_rank(NULL) is 4,
-- the MOST restrictive. An unrated title's poster was therefore served to a
-- profile that could not see the title anywhere else.
--
-- Comparison is case-insensitive on the path: the filesystem check upstream
-- runs on the real volume, and on NTFS/APFS/SMB (the common self-hosted
-- shapes) `POSTER.JPG` opens the file that is stored as `poster.jpg`. An
-- exact `=` therefore missed, returned no row, and failed open — even for a
-- correctly rated item.
SELECT COALESCE(content_rating, '')::text AS content_rating
FROM media_items
WHERE library_id = sqlc.arg(library_id)
  AND deleted_at IS NULL
  AND (lower(poster_path) = lower(sqlc.arg(art_path))
       OR lower(fanart_path) = lower(sqlc.arg(art_path))
       OR lower(thumb_path) = lower(sqlc.arg(art_path))
       OR lower(logo_path) = lower(sqlc.arg(art_path))
       OR lower(banner_path) = lower(sqlc.arg(art_path))
       OR lower(disc_art_path) = lower(sqlc.arg(art_path)))
LIMIT 1;
