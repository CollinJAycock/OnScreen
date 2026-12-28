-- +goose Up
-- Linked servers, phase 2 (docs/federation-design.md): sharing libraries with
-- a linked server, and the copies of what linked servers share.

-- What this server shares with a linked server.
-- +goose StatementBegin
CREATE TABLE public.link_shares (
    link_id        uuid        NOT NULL REFERENCES public.links (id) ON DELETE CASCADE,
    library_id     uuid        NOT NULL REFERENCES public.libraries (id) ON DELETE CASCADE,
    -- Titles above max_rating, or with one of blocked_labels, are never sent.
    -- NULL is no limit.
    max_rating     text,
    blocked_labels text[]      NOT NULL DEFAULT '{}',
    created_at     timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (link_id, library_id)
);
CREATE INDEX idx_link_shares_library ON public.link_shares (library_id);
-- +goose StatementEnd

-- What a linked server last said it shares with this one: a JSON array of
-- {id, name, type, items}.
-- +goose StatementBegin
ALTER TABLE public.links ADD COLUMN offers jsonb NOT NULL DEFAULT '[]';
-- +goose StatementEnd

-- A library with a link_id is a copy of one on a linked server. Its files are
-- link://<link id>/<file id>: nothing here may scan, analyse, edit or clean it
-- up. link_id has no foreign key on purpose: the mark must outlive the link
-- while the library is being removed.
-- +goose StatementBegin
ALTER TABLE public.libraries
    ADD COLUMN link_id         uuid,
    ADD COLUMN link_library_id uuid,
    ADD COLUMN link_synced_at  timestamptz,
    -- '' is fine; 'withdrawn': no longer shared with this server; 'failed':
    -- the last copy didn't finish; 'removed': deleted, with nothing left
    -- behind.
    ADD COLUMN link_state      text NOT NULL DEFAULT '',
    ADD CONSTRAINT libraries_link_private CHECK (link_id IS NULL OR (is_private AND NOT auto_grant_new_users)),
    ADD CONSTRAINT libraries_link_pair CHECK ((link_id IS NULL) = (link_library_id IS NULL));
CREATE UNIQUE INDEX libraries_link_library_key ON public.libraries (link_id, link_library_id)
    WHERE link_id IS NOT NULL AND deleted_at IS NULL;
-- +goose StatementEnd

-- The titles the linked server has right now. A title it no longer has loses
-- its row here and is deleted, or, when somebody here has watched, rated or
-- listed it, only soft-deleted, so that is still there if it returns.
-- +goose StatementBegin
CREATE TABLE public.link_items (
    item_id    uuid    PRIMARY KEY REFERENCES public.media_items (id) ON DELETE CASCADE,
    library_id uuid    NOT NULL REFERENCES public.libraries (id) ON DELETE CASCADE,
    remote_id  uuid    NOT NULL,
    -- The linked server's fingerprint of the details stored here. NULL: fetch
    -- them again.
    hash       bigint,
    -- The size of those details as they came, for the limit on a library.
    bytes      integer NOT NULL DEFAULT 0,
    -- The scores that came with it. external_ratings is keyed by IMDb id and
    -- shared by all titles, so another server doesn't get to write there.
    imdb_rating     double precision,
    imdb_votes      integer,
    rotten_tomatoes smallint,
    metacritic      smallint,
    -- This server has the title itself. The copy is soft-deleted, which is
    -- what every list, search and count already leaves out.
    duplicate  boolean NOT NULL DEFAULT false
);
CREATE INDEX idx_link_items_library ON public.link_items (library_id);
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DELETE FROM public.libraries WHERE link_id IS NOT NULL;
DROP TABLE IF EXISTS public.link_items;
DROP TABLE IF EXISTS public.link_shares;
ALTER TABLE public.links DROP COLUMN IF EXISTS offers;
ALTER TABLE public.libraries
    DROP CONSTRAINT IF EXISTS libraries_link_pair,
    DROP CONSTRAINT IF EXISTS libraries_link_private,
    DROP COLUMN IF EXISTS link_state,
    DROP COLUMN IF EXISTS link_synced_at,
    DROP COLUMN IF EXISTS link_library_id,
    DROP COLUMN IF EXISTS link_id;
-- +goose StatementEnd
