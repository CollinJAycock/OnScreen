-- +goose Up
-- Linked servers (docs/federation-design.md): other people's OnScreen servers
-- this one is linked to, and the invites it has handed out.

-- +goose StatementBegin
CREATE TABLE public.links (
    id                uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    -- The peer is its key: addresses and names change, this doesn't.
    -- peer_key_type is stored so another algorithm can be added later.
    peer_key_type     text        NOT NULL DEFAULT 'ml-dsa-65',
    peer_fingerprint  bytea       NOT NULL,
    peer_name         text        NOT NULL DEFAULT '',
    -- label is this admin's own name for the peer; '' shows peer_name.
    label             text        NOT NULL DEFAULT '',
    peer_version      text        NOT NULL DEFAULT '',
    status            text        NOT NULL,
    -- addresses were typed here and may be on the local network;
    -- learned_addresses came from the peer and must be public.
    addresses         text[]      NOT NULL DEFAULT '{}',
    learned_addresses text[]      NOT NULL DEFAULT '{}',
    last_address      text        NOT NULL DEFAULT '',
    last_seen_at      timestamptz,
    created_at        timestamptz NOT NULL DEFAULT now(),
    updated_at        timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT links_peer_fingerprint_key UNIQUE (peer_fingerprint),
    CONSTRAINT links_peer_fingerprint_len CHECK (octet_length(peer_fingerprint) = 32),
    CONSTRAINT links_status_check CHECK (status IN ('awaiting_approval', 'awaiting_peer', 'active', 'ended'))
);
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TABLE public.link_invites (
    id          uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    -- SHA-256 of the one-time secret. The code itself is shown once.
    secret_hash bytea       NOT NULL,
    created_by  uuid REFERENCES public.users (id) ON DELETE SET NULL,
    created_at  timestamptz NOT NULL DEFAULT now(),
    expires_at  timestamptz NOT NULL,
    -- The key that used it, and when. The same key may present it again for a
    -- few minutes (a lost reply).
    used_by     bytea,
    used_at     timestamptz
);
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP TABLE IF EXISTS public.link_invites;
-- +goose StatementEnd
-- +goose StatementBegin
DROP TABLE IF EXISTS public.links;
-- +goose StatementEnd
