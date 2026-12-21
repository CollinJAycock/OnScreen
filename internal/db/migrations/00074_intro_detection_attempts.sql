-- +goose Up
-- Intro detection remembers what it has already tried. The automatic pass
-- (after every full scan) listed a season while any of its episodes lacked
-- an intro marker, then fingerprinted every episode of it again — 10 minutes
-- of audio and 6 minutes of video each — so seasons with no detectable intro
-- (pilots, finales, specials, Season 0, shows without an opening) were
-- re-decoded every day, forever.
--
-- intro_detection_season_attempts records the season's episode file set at
-- its last attempt (intro_season_file_set: every active file of its live
-- episodes, by id, size and content hash). The automatic pass skips a season
-- whose file set is unchanged; a new, replaced or removed file brings it
-- back. intro_detection_episode_attempts records the file each episode was
-- last examined with, so a returning season fingerprints and blackdetects
-- only its new or changed episodes (plus a few neighbours to align against).
-- The admin re-run ignores both.

-- +goose StatementBegin
CREATE TABLE public.intro_detection_season_attempts (
    season_id uuid PRIMARY KEY REFERENCES public.media_items(id) ON DELETE CASCADE,
    file_set text NOT NULL,
    attempted_at timestamp with time zone DEFAULT now() NOT NULL
);
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TABLE public.intro_detection_episode_attempts (
    episode_id uuid PRIMARY KEY REFERENCES public.media_items(id) ON DELETE CASCADE,
    file_id uuid NOT NULL,
    file_size bigint NOT NULL,
    file_hash text NOT NULL,
    attempted_at timestamp with time zone DEFAULT now() NOT NULL
);
-- +goose StatementEnd

-- +goose StatementBegin
-- The season's episode file set, as one digest: changes when an episode file
-- is added, removed, replaced (new id) or rewritten (size or hash).
CREATE FUNCTION public.intro_season_file_set(season uuid) RETURNS text
    LANGUAGE sql STABLE
    AS $$
    SELECT md5(COALESCE(string_agg(
               ep.id::text || ':' || mf.id::text || ':' || mf.file_size::text || ':' || COALESCE(mf.file_hash, ''),
               ',' ORDER BY ep.id, mf.id), ''))
    FROM public.media_items ep
    JOIN public.media_files mf ON mf.media_item_id = ep.id AND mf.status = 'active'
    WHERE ep.parent_id = season
      AND ep.deleted_at IS NULL
$$;
-- +goose StatementEnd

-- +goose Down
DROP FUNCTION IF EXISTS public.intro_season_file_set(uuid);
DROP TABLE IF EXISTS public.intro_detection_episode_attempts;
DROP TABLE IF EXISTS public.intro_detection_season_attempts;
