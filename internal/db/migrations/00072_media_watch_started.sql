-- +goose Up
-- +goose StatementBegin
-- The library grid's watch filter (?watch=unwatched|in_progress|watched),
-- set-based. The listing, count, A-Z letters and position queries called
-- media_watch_bucket (00023) once per row; its body has sub-selects, so the
-- planner can't inline it, and for a show or season it aggregates every
-- episode of the container against the caller's watch state. A watch-filtered
-- page of a 1,500-show TV library therefore ran 1,500 rollups over ~75k
-- episodes for the COUNT alone, on every page, and again for the letters and
-- the position.
--
-- media_watch_started returns, for one user and the listed item type, every
-- item that user has started, with its bucket: 'watched' or 'in_progress'.
-- Anything absent is 'unwatched'. The listing queries test membership with an
-- uncorrelated IN / NOT IN, which Postgres runs as one hashed subplan per
-- query: the set is built once, from the user's own watch_progress rows, and
-- each listed row is a hash probe. With no watch filter the OR short-circuits
-- and the set is never built.
--
-- Exactly media_watch_bucket's buckets (that function stays, for the
-- per-item callers):
--   leaf types: user_watch_state.status, absent row = unwatched.
--   show / season, over its live episodes within p_max_rating_rank:
--     watched     at least one episode, and every one watched
--     in_progress some watched or in progress, not all watched
--     unwatched   nothing started (or no episodes)
-- A container with a started episode has at least one episode, so it is
-- watched exactly when its watched count equals its episode count, and in
-- progress otherwise; the count runs only for those containers, and only for
-- the listed type's: episode_ancestry files an episode under its season and
-- its show, so a show listing would otherwise count every started season's
-- episodes too (about double the work) for rows no listing row can match.
--
-- p_type is the listed type (every row of a listing has it), not the row's:
-- a column reference would make the subquery correlated, re-run per row.
-- LANGUAGE sql, STABLE and not STRICT so the planner inlines it into the
-- calling query and drops the branch p_type rules out.
CREATE FUNCTION public.media_watch_started(p_user_id uuid, p_type text, p_max_rating_rank integer)
    RETURNS TABLE (item_id uuid, bucket text)
    LANGUAGE sql STABLE
    AS $$
    SELECT ws.media_id, ws.status
    FROM public.user_watch_state ws
    WHERE p_type NOT IN ('show', 'season')
      AND ws.user_id = p_user_id
      AND ws.status IN ('watched', 'in_progress')
    UNION ALL
    SELECT st.container_id,
           CASE WHEN st.watched = (
                    SELECT count(*)
                    FROM public.episode_ancestry ea
                    WHERE ea.container_id = st.container_id
                      AND (p_max_rating_rank IS NULL
                           OR public.content_rating_rank(ea.content_rating) <= p_max_rating_rank))
                THEN 'watched' ELSE 'in_progress' END
    FROM (
        SELECT ea.container_id,
               count(*) FILTER (WHERE ws.status = 'watched') AS watched
        FROM public.user_watch_state ws
        JOIN public.episode_ancestry ea ON ea.episode_id = ws.media_id
        WHERE p_type IN ('show', 'season')
          AND ws.user_id = p_user_id
          AND ws.status IN ('watched', 'in_progress')
          AND (p_max_rating_rank IS NULL
               OR public.content_rating_rank(ea.content_rating) <= p_max_rating_rank)
        GROUP BY ea.container_id
    ) st
    JOIN public.media_items c ON c.id = st.container_id AND c.type = p_type
$$;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP FUNCTION IF EXISTS public.media_watch_started(uuid, text, integer);
-- +goose StatementEnd
