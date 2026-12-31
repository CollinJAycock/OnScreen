-- +goose Up
-- Converting for a linked server whose line, or box, is too slow for the original
-- (docs/federation-design.md, section 5).

-- For how many of its viewers another admin's server may have something converted here at a
-- time. 0: no limit.
-- +goose StatementBegin
ALTER TABLE public.links ADD COLUMN max_conversions integer NOT NULL DEFAULT 2 CHECK (max_conversions BETWEEN 0 AND 100);
-- +goose StatementEnd

-- direct_only: nothing of this library is converted for the other server.
-- downloads: its viewers may take files with them.
-- +goose StatementBegin
ALTER TABLE public.link_shares
    ADD COLUMN direct_only boolean NOT NULL DEFAULT false,
    ADD COLUMN downloads   boolean NOT NULL DEFAULT false;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
ALTER TABLE public.link_shares DROP COLUMN IF EXISTS downloads, DROP COLUMN IF EXISTS direct_only;
ALTER TABLE public.links DROP COLUMN IF EXISTS max_conversions;
-- +goose StatementEnd
