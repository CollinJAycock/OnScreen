-- +goose Up
-- Which sign-in minted each personal API key. Refresh-token reuse detection
-- (the theft response) signs the user out everywhere and bumps their session
-- epoch, but a key carries no session and reads the user's CURRENT epoch on
-- every request, so a key a thief minted from the stolen session survived the
-- wipe. With the creating session recorded, the theft response also revokes
-- the keys minted by the burned session (sessions keep their id across
-- refresh-token rotation, so every token of that sign-in carries it), without
-- touching keys the owner made from their other devices.
--
-- No foreign key: sessions are deleted on sign-out and by the theft response
-- itself, and the key must keep its provenance after that. NULL = minted by a
-- token that carried no session id (issued before sessions were named in
-- tokens), or by a key created before this migration; those are left alone.
-- The theft-response delete filters on user_id first (idx_api_keys_user), so
-- no extra index is needed.
--
-- A stolen session can also sign in a NEW device: claim a pairing PIN, and
-- the device's poll mints an independent session, whose keys name that
-- session, not the stolen one. So a session minted by a pair claim records
-- the claiming session and that session's own pairing chain
-- (sessions.paired_by_session_ids, nearest first), and a key copies its
-- creating session's chain (api_keys.created_session_paired_by). The theft
-- response revokes the keys of the burned session and of every session it
-- paired, directly or through other paired devices, without walking sessions
-- at all: the chain is on the key, so signing a paired device out first
-- doesn't hide its keys. NULL = a sign-in that presented its own credential.
-- The chain is at most 8 long (a pair claim deeper than that is refused).

-- +goose StatementBegin
ALTER TABLE public.api_keys ADD COLUMN created_session_id uuid;
ALTER TABLE public.api_keys ADD COLUMN created_session_paired_by uuid[];
ALTER TABLE public.sessions ADD COLUMN paired_by_session_ids uuid[];
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
ALTER TABLE public.sessions DROP COLUMN IF EXISTS paired_by_session_ids;
ALTER TABLE public.api_keys DROP COLUMN IF EXISTS created_session_paired_by;
ALTER TABLE public.api_keys DROP COLUMN IF EXISTS created_session_id;
-- +goose StatementEnd
