-- +goose Up
-- An outpost keeps only what the person who looks after it picks. Nothing is chosen for
-- them any more: not what somebody watches, nor what is on a watchlist or new.

-- On the main server ───────────────────────────────────────────────────────────

-- The picks belong to the outpost, whoever looks after it.
-- +goose StatementBegin
DELETE FROM public.outpost_pins p
WHERE NOT EXISTS (SELECT 1 FROM public.link_accounts a WHERE a.link_id = p.link_id AND a.user_id = p.user_id AND a.caretaker);
ALTER TABLE public.outpost_pins DROP CONSTRAINT outpost_pins_key;
ALTER TABLE public.outpost_pins DROP COLUMN user_id;
ALTER TABLE public.outpost_pins ADD CONSTRAINT outpost_pins_key UNIQUE NULLS NOT DISTINCT (link_id, item_id, collection_id);
DROP TABLE public.outpost_news;
-- +goose StatementEnd

-- What was taken off. Only that is deleted on an outpost. A title that just isn't among the
-- picks any more (after a merge, or a restored backup) stays there until somebody says so.
-- +goose StatementBegin
CREATE TABLE public.outpost_off (
    link_id uuid        NOT NULL REFERENCES public.links (id) ON DELETE CASCADE,
    item_id uuid        NOT NULL REFERENCES public.media_items (id) ON DELETE CASCADE,
    at      timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (link_id, item_id)
);
CREATE INDEX idx_outpost_off_item ON public.outpost_off (item_id);

-- The picks that count. A playlist does as long as the one whose it is looks after the
-- outpost: it can change without anybody else knowing, and its name is theirs.
CREATE VIEW public.outpost_picks AS
SELECT p.link_id, p.item_id, p.collection_id, p.created_at
FROM public.outpost_pins p LEFT JOIN public.collections c ON c.id = p.collection_id
WHERE p.item_id IS NOT NULL
   OR c.type = 'playlist' AND (c.user_id IS NULL
        OR EXISTS (SELECT 1 FROM public.link_accounts a WHERE a.link_id = p.link_id AND a.user_id = c.user_id AND a.caretaker));

-- Every title that they cover, and what is in it, whether its files are there right now or not.
CREATE VIEW public.outpost_covered AS
WITH top AS (
    SELECT p.link_id, p.item_id AS id FROM public.outpost_picks p WHERE p.item_id IS NOT NULL
    UNION SELECT p.link_id, ci.media_item_id FROM public.outpost_picks p JOIN public.collection_items ci ON ci.collection_id = p.collection_id
)
SELECT top.link_id, top.id AS item_id FROM top
UNION SELECT top.link_id, c.id FROM top JOIN public.media_items c ON c.parent_id = top.id
UNION SELECT top.link_id, g.id FROM top JOIN public.media_items c ON c.parent_id = top.id JOIN public.media_items g ON g.parent_id = c.id;
-- +goose StatementEnd

-- On the outpost ──────────────────────────────────────────────────────────────

-- What was picked, as the main server last said it: the titles that play, in the order in
-- which they are copied. item_id is the title here. It may have gone since.
-- +goose StatementBegin
DROP TABLE public.outpost_wanted;
CREATE TABLE public.outpost_wanted (
    place   integer PRIMARY KEY,
    item_id uuid    NOT NULL
);
CREATE INDEX idx_outpost_wanted_item ON public.outpost_wanted (item_id);
-- Taken off on the main server: it goes as soon as nobody is watching it.
ALTER TABLE public.outpost_titles ADD COLUMN dropped boolean NOT NULL DEFAULT false;
-- What somebody has watched is known here already.
ALTER TABLE public.outpost_titles DROP COLUMN watched;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP VIEW public.outpost_covered;
DROP VIEW public.outpost_picks;
DROP TABLE public.outpost_off;
ALTER TABLE public.outpost_titles ADD COLUMN watched boolean NOT NULL DEFAULT false;
ALTER TABLE public.outpost_titles DROP COLUMN dropped;
DROP TABLE public.outpost_wanted;
CREATE TABLE public.outpost_wanted (
    user_id uuid    NOT NULL REFERENCES public.users (id) ON DELETE CASCADE,
    place   integer NOT NULL,
    item_id uuid    NOT NULL,
    why     text    NOT NULL,
    PRIMARY KEY (user_id, place)
);
CREATE INDEX idx_outpost_wanted_item ON public.outpost_wanted (item_id);
CREATE TABLE public.outpost_news (
    link_id    uuid NOT NULL REFERENCES public.links (id) ON DELETE CASCADE,
    user_id    uuid NOT NULL REFERENCES public.users (id) ON DELETE CASCADE,
    library_id uuid NOT NULL REFERENCES public.libraries (id) ON DELETE CASCADE,
    PRIMARY KEY (link_id, user_id, library_id)
);
ALTER TABLE public.outpost_pins DROP CONSTRAINT outpost_pins_key;
ALTER TABLE public.outpost_pins ADD COLUMN user_id uuid REFERENCES public.users (id) ON DELETE CASCADE;
UPDATE public.outpost_pins p SET user_id = a.user_id FROM public.link_accounts a WHERE a.link_id = p.link_id AND a.caretaker;
DELETE FROM public.outpost_pins WHERE user_id IS NULL;
ALTER TABLE public.outpost_pins ALTER COLUMN user_id SET NOT NULL;
ALTER TABLE public.outpost_pins ADD CONSTRAINT outpost_pins_key UNIQUE NULLS NOT DISTINCT (link_id, user_id, item_id, collection_id);
-- +goose StatementEnd
