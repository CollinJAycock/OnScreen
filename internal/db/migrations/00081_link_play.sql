-- +goose Up
-- Playing over a link (docs/federation-design.md, section 5): how many of its viewers
-- another admin's server may have watching at a time, and how fast it gets files, in
-- kilobits a second. 0: no limit.
-- +goose StatementBegin
ALTER TABLE public.links
    ADD COLUMN max_streams integer NOT NULL DEFAULT 2 CHECK (max_streams BETWEEN 0 AND 100),
    ADD COLUMN max_kbps    integer NOT NULL DEFAULT 0 CHECK (max_kbps >= 0);
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
ALTER TABLE public.links DROP COLUMN IF EXISTS max_kbps, DROP COLUMN IF EXISTS max_streams;
-- +goose StatementEnd
