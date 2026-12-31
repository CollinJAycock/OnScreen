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
-- Taken off: it goes as soon as nobody is watching it.
ALTER TABLE public.outpost_titles ADD COLUMN dropped boolean NOT NULL DEFAULT false;
-- What somebody has watched is known here already.
ALTER TABLE public.outpost_titles DROP COLUMN watched;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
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
