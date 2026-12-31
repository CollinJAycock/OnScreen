-- What people watched, marked, rated and listed is the same on an outpost and on its main
-- server (docs/outposts-design.md, section 7). These are for the outpost; the exchange
-- itself is in internal/linkshare/history_sql.go.

-- name: AnyNewChanges :one
SELECT EXISTS (SELECT 1 FROM personal_changes WHERE seq IS NULL);

-- name: SaveOutpostClock :exec
UPDATE outpost_box SET clock_fix = sqlc.arg(fix)::interval, clock_at = sqlc.arg(at)::timestamptz;

-- name: SaveHistoryPlace :exec
-- How far the two have come. What people played is noted only until it is sent.
WITH box AS (UPDATE outpost_box SET history_sent = sqlc.arg(sent)::bigint, history_heard = sqlc.arg(heard)::bigint)
DELETE FROM personal_changes WHERE kind = 'event' AND seq <= sqlc.arg(sent)::bigint;

-- name: BeginHistory :exec
-- Nobody was asked about yet: that is done now, for all titles that are here.
WITH box AS (UPDATE outpost_box SET history_heard = sqlc.arg(heard))
UPDATE link_items i SET history = true FROM libraries l WHERE l.id = i.library_id AND l.link_id = sqlc.arg(link_id)::uuid AND NOT i.history;

-- name: RepeatHistory :exec
-- The main server was restored from a backup: both say everything again.
WITH box AS (UPDATE outpost_box SET history_sent = 0, history_heard = sqlc.arg(heard)),
     people AS (UPDATE outpost_people SET history_at = NULL)
UPDATE personal_changes SET seq = NULL;

-- name: ListPeopleToAskAbout :many
-- Somebody new. The others once a week, in case something was missed.
SELECT user_id FROM outpost_people WHERE history_at IS NULL OR history_at < clock_now() - interval '7 days' ORDER BY history_at NULLS FIRST, user_id;

-- name: CountAskedAbout :one
SELECT count(*) FROM outpost_people WHERE history_at IS NOT NULL;

-- name: AskedAbout :exec
UPDATE outpost_people SET history_at = clock_now() WHERE user_id = $1;

-- name: ListTitlesToAskAbout :many
-- Titles that came after their people were asked about.
SELECT i.item_id, i.remote_id FROM link_items i JOIN libraries l ON l.id = i.library_id AND l.link_id = sqlc.arg(link_id)::uuid
WHERE NOT i.history LIMIT sqlc.arg(most)::int;

-- name: AskedAboutTitles :exec
UPDATE link_items SET history = true WHERE item_id = ANY (sqlc.arg(ids)::uuid[]);

-- name: ListTitlesHere :many
-- What the main server's titles are here.
SELECT i.remote_id, i.item_id FROM link_items i JOIN libraries l ON l.id = i.library_id AND l.link_id = sqlc.arg(link_id)::uuid
WHERE i.remote_id = ANY (sqlc.arg(ids)::uuid[]);
