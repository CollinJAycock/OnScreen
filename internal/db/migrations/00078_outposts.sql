-- +goose Up
-- Outposts, phase 1 (docs/outposts-design.md): small servers in people's homes
-- that belong to a household with accounts here.

-- What the other end of a link is: 'server', another admin's server; 'outpost',
-- an outpost of this server; 'main', the main server of this outpost.
-- +goose StatementBegin
ALTER TABLE public.links
    ADD COLUMN kind text NOT NULL DEFAULT 'server',
    ADD CONSTRAINT links_kind_check CHECK (kind IN ('server', 'outpost', 'main'));
-- +goose StatementEnd

-- An outpost has one main server at a time.
-- +goose StatementBegin
CREATE UNIQUE INDEX links_one_main ON public.links (kind) WHERE kind = 'main' AND status <> 'ended';
-- +goose StatementEnd

-- Outposts that an admin removed. One that was off then calls some day, and is told
-- to delete what it has. (Any other server without a link is hung up on.)
-- +goose StatementBegin
CREATE TABLE public.removed_outposts (
    peer_fingerprint bytea       PRIMARY KEY,
    removed_at       timestamptz NOT NULL DEFAULT now()
);
-- +goose StatementEnd

-- When an account was last signed out everywhere. An outpost keeps sign-ins of its
-- own, and ends them when this changes.
-- +goose StatementBegin
CREATE TABLE public.sign_outs (
    user_id uuid        PRIMARY KEY REFERENCES public.users (id) ON DELETE CASCADE,
    at      timestamptz NOT NULL
);
-- +goose StatementEnd

-- The household: the accounts that may use an outpost. Their profiles come with
-- them. At most one of them looks after the box in the home.
-- +goose StatementBegin
CREATE TABLE public.link_accounts (
    link_id    uuid        NOT NULL REFERENCES public.links (id) ON DELETE CASCADE,
    user_id    uuid        NOT NULL REFERENCES public.users (id) ON DELETE CASCADE,
    caretaker  boolean     NOT NULL DEFAULT false,
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (link_id, user_id)
);
CREATE INDEX idx_link_accounts_user ON public.link_accounts (user_id);
CREATE UNIQUE INDEX link_accounts_one_caretaker ON public.link_accounts (link_id) WHERE caretaker;
-- +goose StatementEnd

-- A setup code for an outpost has its household already.
-- +goose StatementBegin
ALTER TABLE public.link_invites
    ADD COLUMN kind text NOT NULL DEFAULT 'server',
    ADD CONSTRAINT link_invites_kind_check CHECK (kind IN ('server', 'outpost'));
CREATE TABLE public.link_invite_accounts (
    invite_id uuid    NOT NULL REFERENCES public.link_invites (id) ON DELETE CASCADE,
    user_id   uuid    NOT NULL REFERENCES public.users (id) ON DELETE CASCADE,
    caretaker boolean NOT NULL DEFAULT false,
    PRIMARY KEY (invite_id, user_id)
);
CREATE UNIQUE INDEX link_invite_accounts_one_caretaker ON public.link_invite_accounts (invite_id) WHERE caretaker;
-- +goose StatementEnd

-- Who may see which library over a link, and up to what. Another admin's server
-- is one viewer, without a user, with the limits of link_shares. An outpost has
-- a row for each person of the household and each library that person can open
-- here, with that person's own limits (the rule of ListAllowedLibraryIDsForUser;
-- an admin can open all). ListSharedItems is the only one to apply them.
-- +goose StatementBegin
CREATE VIEW public.link_viewers AS
SELECT s.link_id, s.library_id, NULL::uuid AS user_id, s.max_rating, s.blocked_labels, '{}'::text[] AS allowed_labels
FROM public.link_shares s
JOIN public.links k ON k.id = s.link_id AND k.kind = 'server'
UNION ALL
SELECT a.link_id, l.id, u.id, NULLIF(u.max_content_rating, ''), u.blocked_labels, u.allowed_labels
FROM public.link_accounts a
JOIN public.links k ON k.id = a.link_id AND k.kind = 'outpost'
JOIN public.users u ON u.id = a.user_id OR u.parent_user_id = a.user_id
JOIN public.libraries l ON l.type IN ('movie', 'show', 'anime', 'cartoons', 'music')
WHERE u.is_admin
   OR NOT l.is_private
   OR EXISTS (SELECT 1 FROM public.library_access la
              WHERE la.library_id = l.id
                AND la.user_id = CASE WHEN u.parent_user_id IS NOT NULL AND u.inherit_library_access THEN u.parent_user_id ELSE u.id END);
-- +goose StatementEnd

-- On an outpost: the people of its household, as the main server last told it. The
-- ids are theirs on the main server.
-- +goose StatementBegin
CREATE TABLE public.outpost_people (
    user_id      uuid    PRIMARY KEY REFERENCES public.users (id) ON DELETE CASCADE,
    caretaker    boolean NOT NULL DEFAULT false,
    -- They are other ones after a password or PIN was changed on the main
    -- server, or the account was signed out everywhere. What is kept here for
    -- signing in offline is then dropped.
    password_tag text    NOT NULL DEFAULT '',
    pin_tag      text    NOT NULL DEFAULT ''
);
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DELETE FROM public.users u USING public.outpost_people p WHERE p.user_id = u.id;
DROP TABLE IF EXISTS public.outpost_people;
DROP VIEW IF EXISTS public.link_viewers;
DROP TABLE IF EXISTS public.link_invite_accounts;
DELETE FROM public.link_invites WHERE kind <> 'server';
ALTER TABLE public.link_invites DROP CONSTRAINT IF EXISTS link_invites_kind_check, DROP COLUMN IF EXISTS kind;
DROP TABLE IF EXISTS public.link_accounts;
DROP TABLE IF EXISTS public.sign_outs;
DROP TABLE IF EXISTS public.removed_outposts;
DROP INDEX IF EXISTS public.links_one_main;
DELETE FROM public.links WHERE kind <> 'server';
ALTER TABLE public.links DROP CONSTRAINT IF EXISTS links_kind_check, DROP COLUMN IF EXISTS kind;
-- +goose StatementEnd
