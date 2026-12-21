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

-- +goose StatementBegin
ALTER TABLE public.api_keys ADD COLUMN created_session_id uuid;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
ALTER TABLE public.api_keys DROP COLUMN IF EXISTS created_session_id;
-- +goose StatementEnd
