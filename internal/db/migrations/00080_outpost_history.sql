-- +goose Up
-- Outposts, phase 3 (docs/outposts-design.md, section 7): what people watched, marked,
-- rated and listed is the same on an outpost and on its main server.

-- A small box often has no battery for its clock. After a power cut without internet it
-- starts at an old date. clock_fix is what to add to its clock, clock_at the latest time
-- it has seen, which it never goes back behind. history_* say how far it has exchanged:
-- what the main server has taken over, and what the outpost has; and up to where it only
-- repeats what was sent before. All stay as they are on a main server.
-- +goose StatementBegin
ALTER TABLE public.outpost_box
    ADD COLUMN clock_fix       interval    NOT NULL DEFAULT '0',
    ADD COLUMN clock_at        timestamptz,
    ADD COLUMN history_sent    bigint      NOT NULL DEFAULT 0,
    ADD COLUMN history_heard   bigint      NOT NULL DEFAULT 0,
    ADD COLUMN history_repeat  bigint      NOT NULL DEFAULT 0;
-- On the main server: the highest number an outpost was told. One that knows a higher one
-- has it from before this server was restored from a backup.
ALTER TABLE public.outposts ADD COLUMN history_told bigint NOT NULL DEFAULT 0;
-- When the outpost last asked for everything about somebody.
ALTER TABLE public.outpost_people ADD COLUMN history_at timestamptz;
-- The outpost has asked what its people did with this title before it came.
ALTER TABLE public.link_items ADD COLUMN history boolean NOT NULL DEFAULT false;
CREATE INDEX idx_link_items_no_history ON public.link_items (library_id) WHERE NOT history;
CREATE INDEX idx_link_items_remote ON public.link_items (remote_id);
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION public.clock_fix() RETURNS interval
    LANGUAGE sql STABLE
    AS $$ SELECT COALESCE((SELECT b.clock_fix FROM public.outpost_box b), interval '0') $$;
-- +goose StatementEnd
-- +goose StatementBegin
CREATE FUNCTION public.clock_now() RETURNS timestamptz
    LANGUAGE sql STABLE
    AS $$ SELECT now() + public.clock_fix() $$;
-- +goose StatementEnd

-- When somebody of an outpost's household last changed something, on either side. The
-- values are where they always were; one that isn't there any more was taken away.
--
--   kind      own_id    title_id
--   progress            title      how far they are, and "watched" or "not watched"
--   event     event     title      they stopped playing it
--   dismissed           title      not in Continue Watching
--   status              title      on their watchlist
--   favorite            title
--   rating              title
--   list      playlist             its name
--   listed    playlist  title      it is on it, and where
--
-- What isn't used is the nil UUID. seq puts them in an order in which the other side can
-- ask for what is new. NULL: it doesn't have a number yet; it gets one when somebody asks,
-- since numbers handed out while writing could become visible in another order. 0: the
-- other side has it already. -1, on an outpost: the main server doesn't take it right now,
-- because the title is away.
--
-- No foreign key to titles on purpose: what was taken away has to outlive them.
-- +goose StatementBegin
CREATE TABLE public.personal_changes (
    user_id    uuid        NOT NULL REFERENCES public.users (id) ON DELETE CASCADE,
    kind       text        NOT NULL,
    own_id     uuid        NOT NULL DEFAULT '00000000-0000-0000-0000-000000000000',
    title_id   uuid        NOT NULL DEFAULT '00000000-0000-0000-0000-000000000000',
    changed_at timestamptz NOT NULL,
    seq        bigint,
    PRIMARY KEY (user_id, kind, own_id, title_id)
);
CREATE INDEX idx_personal_changes_seq ON public.personal_changes (seq);
CREATE SEQUENCE public.personal_changes_seq OWNED BY public.personal_changes.seq;
-- +goose StatementEnd

-- How long somebody with viewing hours has watched on another server: for the main server,
-- on each outpost; for an outpost, everywhere else.
-- +goose StatementBegin
CREATE TABLE public.watch_usage_elsewhere (
    user_id         uuid    NOT NULL REFERENCES public.users (id) ON DELETE CASCADE,
    day             date    NOT NULL,
    link_id         uuid    NOT NULL REFERENCES public.links (id) ON DELETE CASCADE,
    watched_seconds integer NOT NULL,
    PRIMARY KEY (user_id, day, link_id)
);
CREATE INDEX idx_watch_usage_elsewhere_link ON public.watch_usage_elsewhere (link_id);
-- +goose StatementEnd

-- Notes that somebody changed something, if they live with an outpost. Not while the
-- changes of the other side are taken over: those are noted with their own times.
--
-- Whoever was noted once always is, except for what they play. Somebody can be taken out of
-- a household and added again before the outpost notices, and it has to hear what they took
-- away meanwhile.
-- +goose StatementBegin
CREATE FUNCTION public.note_personal_change(p_user uuid, p_kind text, p_own uuid, p_title uuid, p_at timestamptz) RETURNS void
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF p_user IS NULL OR current_setting('onscreen.taking_over', true) = 'on' THEN
        RETURN;
    END IF;
    IF NOT EXISTS (SELECT 1 FROM public.outpost_people o WHERE o.user_id = p_user)
       AND NOT EXISTS (SELECT 1 FROM public.link_accounts a
                       JOIN public.links k ON k.id = a.link_id AND k.kind = 'outpost' AND k.status <> 'ended'
                       JOIN public.users u ON u.id = a.user_id OR u.parent_user_id = a.user_id
                       WHERE u.id = p_user)
       AND (p_kind = 'event' OR NOT EXISTS (SELECT 1 FROM public.personal_changes c WHERE c.user_id = p_user)) THEN
        RETURN;
    END IF;
    -- They are being deleted.
    IF NOT EXISTS (SELECT 1 FROM public.users u WHERE u.id = p_user) THEN
        RETURN;
    END IF;
    INSERT INTO public.personal_changes AS c (user_id, kind, own_id, title_id, changed_at)
    VALUES (p_user, p_kind, COALESCE(p_own, '00000000-0000-0000-0000-000000000000'), COALESCE(p_title, '00000000-0000-0000-0000-000000000000'), p_at)
    ON CONFLICT (user_id, kind, own_id, title_id) DO UPDATE
        -- Always later than what it replaces: that can come from a clock that is a bit ahead.
        SET changed_at = GREATEST(c.changed_at + interval '1 microsecond', EXCLUDED.changed_at), seq = NULL;
END;
$$;
-- +goose StatementEnd

-- For tables with one row for each person and title. The arguments are the kind and the
-- title's column. A row that goes because its title does isn't something anybody did, so
-- it is only forgotten here: should the title come back, the other side still knows.
-- +goose StatementBegin
CREATE FUNCTION public.note_title_change() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
    v_row   jsonb := to_jsonb(CASE WHEN TG_OP = 'DELETE' THEN OLD ELSE NEW END);
    v_title uuid  := (v_row ->> TG_ARGV[1])::uuid;
BEGIN
    IF TG_OP = 'DELETE' AND NOT EXISTS (SELECT 1 FROM public.media_items m WHERE m.id = v_title) THEN
        DELETE FROM public.personal_changes c
        WHERE c.user_id = (v_row ->> 'user_id')::uuid AND c.kind = TG_ARGV[0] AND c.own_id = '00000000-0000-0000-0000-000000000000' AND c.title_id = v_title;
        RETURN NULL;
    END IF;
    PERFORM public.note_personal_change((v_row ->> 'user_id')::uuid, TG_ARGV[0], NULL, v_title, public.clock_now());
    RETURN NULL;
END;
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER watch_progress_note_insert AFTER INSERT ON public.watch_progress
    FOR EACH ROW EXECUTE FUNCTION public.note_title_change('progress', 'media_id');
CREATE TRIGGER watch_progress_note_update AFTER UPDATE ON public.watch_progress
    FOR EACH ROW WHEN ((OLD.media_id, OLD.last_event_at, OLD.last_completed_at, OLD.marked_at)
                       IS DISTINCT FROM (NEW.media_id, NEW.last_event_at, NEW.last_completed_at, NEW.marked_at))
    EXECUTE FUNCTION public.note_title_change('progress', 'media_id');
CREATE TRIGGER continue_watching_dismissals_note AFTER INSERT OR UPDATE ON public.continue_watching_dismissals
    FOR EACH ROW EXECUTE FUNCTION public.note_title_change('dismissed', 'media_id');
CREATE TRIGGER user_watch_status_note AFTER INSERT OR UPDATE OR DELETE ON public.user_watch_status
    FOR EACH ROW EXECUTE FUNCTION public.note_title_change('status', 'media_item_id');
CREATE TRIGGER user_favorites_note AFTER INSERT OR UPDATE OR DELETE ON public.user_favorites
    FOR EACH ROW EXECUTE FUNCTION public.note_title_change('favorite', 'media_id');
CREATE TRIGGER user_ratings_note AFTER INSERT OR UPDATE OR DELETE ON public.user_ratings
    FOR EACH ROW EXECUTE FUNCTION public.note_title_change('rating', 'media_item_id');
-- +goose StatementEnd

-- An event is noted with its own time, which finds it again.
-- +goose StatementBegin
CREATE FUNCTION public.note_watch_event() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    PERFORM public.note_personal_change(NEW.user_id, 'event', NEW.id, NEW.media_id, NEW.occurred_at);
    RETURN NULL;
END;
$$;
CREATE TRIGGER watch_events_note AFTER INSERT ON public.watch_events
    FOR EACH ROW WHEN (NEW.event_type IN ('stop', 'scrobble')) EXECUTE FUNCTION public.note_watch_event();
-- +goose StatementEnd

-- Playlists.
-- +goose StatementBegin
CREATE FUNCTION public.note_playlist_change() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        IF OLD.type IN ('playlist', 'smart_playlist') THEN
            PERFORM public.note_personal_change(OLD.user_id, 'list', OLD.id, NULL, public.clock_now());
            DELETE FROM public.personal_changes c WHERE c.user_id = OLD.user_id AND c.kind = 'listed' AND c.own_id = OLD.id;
        END IF;
    ELSIF NEW.type IN ('playlist', 'smart_playlist') THEN
        PERFORM public.note_personal_change(NEW.user_id, 'list', NEW.id, NULL, public.clock_now());
    END IF;
    RETURN NULL;
END;
$$;
CREATE TRIGGER collections_note_insert AFTER INSERT OR DELETE ON public.collections
    FOR EACH ROW EXECUTE FUNCTION public.note_playlist_change();
CREATE TRIGGER collections_note_update AFTER UPDATE ON public.collections
    FOR EACH ROW WHEN ((OLD.name, OLD.description, OLD.type, OLD.rules) IS DISTINCT FROM (NEW.name, NEW.description, NEW.type, NEW.rules))
    EXECUTE FUNCTION public.note_playlist_change();
CREATE FUNCTION public.note_playlist_title() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
    v_list  uuid := CASE WHEN TG_OP = 'DELETE' THEN OLD.collection_id ELSE NEW.collection_id END;
    v_title uuid := CASE WHEN TG_OP = 'DELETE' THEN OLD.media_item_id ELSE NEW.media_item_id END;
    v_owner uuid := (SELECT c.user_id FROM public.collections c WHERE c.id = v_list AND c.type = 'playlist');
BEGIN
    IF v_owner IS NULL THEN
        RETURN NULL; -- nobody's, or it went with the playlist
    END IF;
    IF TG_OP = 'DELETE' AND NOT EXISTS (SELECT 1 FROM public.media_items m WHERE m.id = v_title) THEN
        DELETE FROM public.personal_changes c WHERE c.user_id = v_owner AND c.kind = 'listed' AND c.own_id = v_list AND c.title_id = v_title;
        RETURN NULL;
    END IF;
    PERFORM public.note_personal_change(v_owner, 'listed', v_list, v_title, public.clock_now());
    RETURN NULL;
END;
$$;
CREATE TRIGGER collection_items_note AFTER INSERT OR DELETE ON public.collection_items
    FOR EACH ROW EXECUTE FUNCTION public.note_playlist_title();
CREATE TRIGGER collection_items_note_update AFTER UPDATE ON public.collection_items
    FOR EACH ROW WHEN ((OLD.collection_id, OLD.media_item_id, OLD.position) IS DISTINCT FROM (NEW.collection_id, NEW.media_item_id, NEW.position))
    EXECUTE FUNCTION public.note_playlist_title();
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP TRIGGER IF EXISTS collection_items_note_update ON public.collection_items;
DROP TRIGGER IF EXISTS collection_items_note ON public.collection_items;
DROP TRIGGER IF EXISTS collections_note_update ON public.collections;
DROP TRIGGER IF EXISTS collections_note_insert ON public.collections;
DROP TRIGGER IF EXISTS watch_events_note ON public.watch_events;
DROP TRIGGER IF EXISTS user_ratings_note ON public.user_ratings;
DROP TRIGGER IF EXISTS user_favorites_note ON public.user_favorites;
DROP TRIGGER IF EXISTS user_watch_status_note ON public.user_watch_status;
DROP TRIGGER IF EXISTS continue_watching_dismissals_note ON public.continue_watching_dismissals;
DROP TRIGGER IF EXISTS watch_progress_note_update ON public.watch_progress;
DROP TRIGGER IF EXISTS watch_progress_note_insert ON public.watch_progress;
DROP FUNCTION IF EXISTS public.note_playlist_title();
DROP FUNCTION IF EXISTS public.note_playlist_change();
DROP FUNCTION IF EXISTS public.note_watch_event();
DROP FUNCTION IF EXISTS public.note_title_change();
DROP FUNCTION IF EXISTS public.note_personal_change(uuid, text, uuid, uuid, timestamptz);
DROP TABLE IF EXISTS public.watch_usage_elsewhere;
DROP TABLE IF EXISTS public.personal_changes;
DROP FUNCTION IF EXISTS public.clock_now();
DROP FUNCTION IF EXISTS public.clock_fix();
DROP INDEX IF EXISTS public.idx_link_items_remote;
DROP INDEX IF EXISTS public.idx_link_items_no_history;
ALTER TABLE public.link_items DROP COLUMN IF EXISTS history;
ALTER TABLE public.outpost_people DROP COLUMN IF EXISTS history_at;
ALTER TABLE public.outposts DROP COLUMN IF EXISTS history_told;
ALTER TABLE public.outpost_box
    DROP COLUMN IF EXISTS history_repeat,
    DROP COLUMN IF EXISTS history_heard,
    DROP COLUMN IF EXISTS history_sent,
    DROP COLUMN IF EXISTS clock_at,
    DROP COLUMN IF EXISTS clock_fix;
-- +goose StatementEnd
