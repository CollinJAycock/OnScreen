-- +goose Up
-- The apps find an outpost by themselves: signed in on the main server, they hear from it
-- where the outpost is in the home, and how to tell that it is the right one.

-- On the main server ───────────────────────────────────────────────────────────
-- +goose StatementBegin
ALTER TABLE public.outposts
    -- What the outpost proves with that it is this one, to the apps of its household.
    ADD COLUMN home_key       text   NOT NULL DEFAULT '',
    ADD COLUMN home_addresses text[] NOT NULL DEFAULT '{}';

-- Devices that are at home and couldn't reach it there.
CREATE TABLE public.outpost_misses (
    link_id   uuid        NOT NULL REFERENCES public.links (id) ON DELETE CASCADE,
    -- What an app calls itself, for as long as it is installed.
    device_id text        NOT NULL,
    device    text        NOT NULL,
    address   text        NOT NULL,
    missed_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (link_id, device_id)
);
-- +goose StatementEnd

-- On the outpost ──────────────────────────────────────────────────────────────
-- +goose StatementBegin
ALTER TABLE public.outpost_box ADD COLUMN home_key text NOT NULL DEFAULT '';

-- Where devices in the home have reached it.
CREATE TABLE public.outpost_addresses (
    address text        PRIMARY KEY,
    seen_at timestamptz NOT NULL DEFAULT now()
);
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP TABLE public.outpost_addresses;
ALTER TABLE public.outpost_box DROP COLUMN home_key;
DROP TABLE public.outpost_misses;
ALTER TABLE public.outposts DROP COLUMN home_addresses, DROP COLUMN home_key;
-- +goose StatementEnd
