-- +goose Up
-- Outposts, phase 2 (docs/outposts-design.md): what an outpost keeps on its disk.

-- On the main server ───────────────────────────────────────────────────────────

-- What the admin set for an outpost, and what it last said about itself. No row:
-- the defaults, and it never said anything.
-- +goose StatementBegin
CREATE TABLE public.outposts (
    link_id     uuid PRIMARY KEY REFERENCES public.links (id) ON DELETE CASCADE,
    -- After so many days without contact it stops playing what it keeps. 0: never.
    lock_days   integer NOT NULL DEFAULT 60 CHECK (lock_days BETWEEN 0 AND 3650),
    report      jsonb   NOT NULL DEFAULT '{}',
    reported_at timestamptz
);
-- +goose StatementEnd

-- Libraries whose files an outpost doesn't get. Their titles are still listed there.
-- +goose StatementBegin
CREATE TABLE public.outpost_withheld (
    link_id    uuid NOT NULL REFERENCES public.links (id) ON DELETE CASCADE,
    library_id uuid NOT NULL REFERENCES public.libraries (id) ON DELETE CASCADE,
    PRIMARY KEY (link_id, library_id)
);
-- +goose StatementEnd

-- What somebody of the household always wants to have there: a film, a show, a
-- season, an album, or a playlist.
-- +goose StatementBegin
CREATE TABLE public.outpost_pins (
    link_id       uuid        NOT NULL REFERENCES public.links (id) ON DELETE CASCADE,
    user_id       uuid        NOT NULL REFERENCES public.users (id) ON DELETE CASCADE,
    item_id       uuid        REFERENCES public.media_items (id) ON DELETE CASCADE,
    collection_id uuid        REFERENCES public.collections (id) ON DELETE CASCADE,
    created_at    timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT outpost_pins_one CHECK (num_nonnulls(item_id, collection_id) = 1),
    CONSTRAINT outpost_pins_key UNIQUE NULLS NOT DISTINCT (link_id, user_id, item_id, collection_id)
);
CREATE INDEX idx_outpost_pins_item ON public.outpost_pins (item_id);
CREATE INDEX idx_outpost_pins_collection ON public.outpost_pins (collection_id);
-- +goose StatementEnd

-- Libraries that somebody wants the newest titles of there.
-- +goose StatementBegin
CREATE TABLE public.outpost_news (
    link_id    uuid NOT NULL REFERENCES public.links (id) ON DELETE CASCADE,
    user_id    uuid NOT NULL REFERENCES public.users (id) ON DELETE CASCADE,
    library_id uuid NOT NULL REFERENCES public.libraries (id) ON DELETE CASCADE,
    PRIMARY KEY (link_id, user_id, library_id)
);
-- +goose StatementEnd

-- On the outpost ──────────────────────────────────────────────────────────────

-- One row: what the caretaker set, and what the outpost has to remember.
-- +goose StatementBegin
CREATE TABLE public.outpost_box (
    one          boolean     PRIMARY KEY DEFAULT true CHECK (one),
    lock_days    integer     NOT NULL DEFAULT 60,
    -- When it was last connected to its main server, and for how long it has been
    -- running without that since. The clock alone won't do: it can be wrong.
    contact_at   timestamptz,
    away_seconds bigint      NOT NULL DEFAULT 0,
    -- NULL: as much as the disk has.
    limit_bytes  bigint      CHECK (limit_bytes > 0),
    -- When files may be copied, in minutes since midnight. NULL: always.
    from_minute  smallint    CHECK (from_minute BETWEEN 0 AND 1439),
    until_minute smallint    CHECK (until_minute BETWEEN 0 AND 1439),
    kbps         integer     CHECK (kbps > 0),
    -- How fast it converts video, measured once (linkshare.Speed).
    speed        jsonb       NOT NULL DEFAULT '{}',
    -- What a file on the disk says too. Otherwise a disk that isn't there after a
    -- restart would look like one that is empty.
    disk_id      text        NOT NULL DEFAULT ''
);
INSERT INTO public.outpost_box DEFAULT VALUES;
-- +goose StatementEnd

-- What each of the household wants, as the main server last said it, the most
-- important first. item_id is the title here. It may have gone since.
-- +goose StatementBegin
CREATE TABLE public.outpost_wanted (
    user_id uuid    NOT NULL REFERENCES public.users (id) ON DELETE CASCADE,
    place   integer NOT NULL,
    item_id uuid    NOT NULL,
    why     text    NOT NULL,
    PRIMARY KEY (user_id, place)
);
CREATE INDEX idx_outpost_wanted_item ON public.outpost_wanted (item_id);
-- +goose StatementEnd

-- The titles it keeps, or has begun to copy. No foreign key on purpose: the row has
-- to outlive the title until its files are off the disk.
-- +goose StatementBegin
CREATE TABLE public.outpost_titles (
    item_id    uuid        PRIMARY KEY,
    -- The title on the main server.
    remote_id  uuid        NOT NULL,
    kept       boolean     NOT NULL DEFAULT false,
    -- Stands for its files, subtitles and seek pictures as they are here, and as
    -- they are on the main server.
    tag        text        NOT NULL DEFAULT '',
    latest_tag text        NOT NULL DEFAULT '',
    -- Somebody has watched it, and nobody is in the middle of it.
    watched    boolean     NOT NULL DEFAULT false,
    problem    text        NOT NULL DEFAULT '',
    tries      integer     NOT NULL DEFAULT 0,
    retry_at   timestamptz,
    kept_at    timestamptz,
    created_at timestamptz NOT NULL DEFAULT now()
);
CREATE TABLE public.outpost_files (
    file_id   uuid    PRIMARY KEY,
    item_id   uuid    NOT NULL REFERENCES public.outpost_titles (item_id) ON DELETE CASCADE,
    remote_id uuid    NOT NULL,
    path      text    NOT NULL,
    size      bigint  NOT NULL,
    -- How much of it is safely on the disk. All of it only once it was compared with
    -- the original.
    done      bigint  NOT NULL DEFAULT 0,
    tag       text    NOT NULL DEFAULT '',
    hash      text    NOT NULL DEFAULT '',
    -- It is what plays. While another version is copied, the one from before still does.
    used      boolean NOT NULL DEFAULT false
);
CREATE INDEX idx_outpost_files_item ON public.outpost_files (item_id);
-- +goose StatementEnd

-- The titles that play from this disk right now. One whose file was replaced on the main
-- server doesn't, until the new one is here.
-- +goose StatementBegin
CREATE VIEW public.outpost_here AS
SELECT t.item_id
FROM public.outpost_titles t
WHERE t.kept
  AND EXISTS (SELECT 1 FROM public.outpost_files f WHERE f.item_id = t.item_id AND f.used)
  AND NOT EXISTS (SELECT 1 FROM public.outpost_files f LEFT JOIN public.media_files m ON m.id = f.file_id
                  WHERE f.item_id = t.item_id AND f.used AND m.file_path IS DISTINCT FROM f.path);
-- +goose StatementEnd

-- What people watch on here, for telling beforehand what will play without the
-- main server.
-- +goose StatementBegin
CREATE TABLE public.outpost_devices (
    id       uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    platform text        NOT NULL,
    name     text        NOT NULL,
    address  text        NOT NULL,
    caps     text        NOT NULL,
    label    text        NOT NULL DEFAULT '',
    seen_at  timestamptz NOT NULL DEFAULT now(),
    UNIQUE (platform, name, address)
);
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP VIEW IF EXISTS public.outpost_here;
DROP TABLE IF EXISTS public.outpost_devices;
DROP TABLE IF EXISTS public.outpost_files;
DROP TABLE IF EXISTS public.outpost_titles;
DROP TABLE IF EXISTS public.outpost_wanted;
DROP TABLE IF EXISTS public.outpost_box;
DROP TABLE IF EXISTS public.outpost_news;
DROP TABLE IF EXISTS public.outpost_pins;
DROP TABLE IF EXISTS public.outpost_withheld;
DROP TABLE IF EXISTS public.outposts;
-- +goose StatementEnd
