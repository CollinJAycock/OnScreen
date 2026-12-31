-- On an outpost: the people of its household, and who may see which title. What the
-- main server says about it is kept as labels, because every list, search, picture
-- and stream already goes by those: a title has 'for:<person>' for each one who may
-- see it and 'not:<person>' for each one who may not; a person is shown only what
-- has the first, and nothing in or under anything that has the second.

-- name: ListOutpostPeople :many
SELECT p.*, u.username, u.parent_user_id, u.max_content_rating, (u.password_hash IS NOT NULL)::boolean AS has_password
FROM outpost_people p JOIN users u ON u.id = p.user_id
ORDER BY u.parent_user_id NULLS FIRST, u.username;

-- name: GetOutpostPerson :one
SELECT p.* FROM outpost_people p WHERE p.user_id = $1;

-- name: AddOutpostUser :exec
-- Nobody is an admin on an outpost, and nobody inherits access: each one's is said
-- one by one. A profile that isn't an account's any more would be one of its own, so
-- the parent has to be there.
INSERT INTO users (id, username, parent_user_id, is_admin, max_content_rating, inherit_library_access, blocked_labels, allowed_labels,
                   preferred_audio_lang, preferred_subtitle_lang, can_request, pin)
VALUES (sqlc.arg(id), sqlc.arg(username), sqlc.narg(parent_user_id), false, sqlc.narg(max_content_rating), false,
        ARRAY['not:' || sqlc.arg(id)::uuid::text], ARRAY['for:' || sqlc.arg(id)::uuid::text],
        sqlc.narg(preferred_audio_lang), sqlc.narg(preferred_subtitle_lang), false, sqlc.narg(pin));

-- name: LimitOutpostUser :exec
-- Tokens carry the limit, so those from before end.
UPDATE users SET max_content_rating = sqlc.narg(max_content_rating), session_epoch = session_epoch + 1, updated_at = now()
WHERE id = sqlc.arg(id) AND max_content_rating IS DISTINCT FROM sqlc.narg(max_content_rating);

-- name: RenameOutpostUsers :exec
-- Names can be swapped, and two people can't have one at the same time: first
-- everybody gets one that nobody else has.
UPDATE users SET username = '~' || id::text WHERE id = ANY (sqlc.arg(ids)::uuid[]);

-- name: RenameOutpostUser :exec
UPDATE users SET username = sqlc.arg(username), updated_at = now() WHERE id = sqlc.arg(id);

-- name: UpsertOutpostPerson :exec
INSERT INTO outpost_people (user_id, caretaker, password_tag, pin_tag)
VALUES (sqlc.arg(user_id), sqlc.arg(caretaker), sqlc.arg(password_tag), sqlc.arg(pin_tag))
ON CONFLICT (user_id) DO UPDATE
SET caretaker = EXCLUDED.caretaker, password_tag = EXCLUDED.password_tag, pin_tag = EXCLUDED.pin_tag;

-- name: ForgetPassword :exec
-- The password was changed on the main server, or the account was signed out
-- everywhere: signing in needs it again, on every device, and API keys end too.
WITH gone AS (DELETE FROM sessions s WHERE s.user_id = sqlc.arg(user_id)),
     keys AS (DELETE FROM api_keys k WHERE k.user_id = sqlc.arg(user_id))
UPDATE users SET password_hash = NULL, session_epoch = users.session_epoch + 1, updated_at = now() WHERE users.id = sqlc.arg(user_id);

-- name: SetOutpostPIN :exec
UPDATE users SET pin = sqlc.narg(pin), updated_at = now() WHERE id = sqlc.arg(id);

-- name: KeepOutpostPIN :exec
-- As KeepOutpostPassword.
UPDATE users SET pin = sqlc.arg(pin)::text, updated_at = now()
WHERE id = sqlc.arg(id) AND EXISTS (SELECT 1 FROM outpost_people p WHERE p.user_id = sqlc.arg(id) AND p.pin_tag = sqlc.arg(tag));

-- name: KeepOutpostPassword :exec
-- The main server said that a password is right. If it was changed there since (the
-- tag is another one), this one isn't kept.
UPDATE users SET password_hash = sqlc.arg(password_hash)::text, updated_at = now()
WHERE id = sqlc.arg(id) AND EXISTS (SELECT 1 FROM outpost_people p WHERE p.user_id = sqlc.arg(id) AND p.password_tag = sqlc.arg(tag));

-- name: DropOutpostPassword :exec
UPDATE users SET password_hash = NULL, updated_at = now() WHERE id = $1;

-- name: ForgetOutpostLabels :exec
-- What titles say about somebody who left. If they come back, it is said anew.
UPDATE media_items SET labels = array_remove(array_remove(labels, 'for:' || sqlc.arg(person)::uuid::text), 'not:' || sqlc.arg(person)::uuid::text)
WHERE labels && ARRAY['for:' || sqlc.arg(person)::uuid::text, 'not:' || sqlc.arg(person)::uuid::text];

-- name: DeleteOutpostPeopleExcept :many
-- Who isn't of the household any more goes, with everything that was theirs.
DELETE FROM users u USING outpost_people p
WHERE p.user_id = u.id AND NOT (u.id = ANY (sqlc.arg(keep)::uuid[]))
RETURNING u.id;

-- name: SetOutpostAccess :exec
-- Who can open a library is exactly these, of those who are here.
WITH gone AS (
    DELETE FROM library_access la WHERE la.library_id = sqlc.arg(library_id) AND NOT (la.user_id = ANY (sqlc.arg(viewers)::uuid[]))
)
INSERT INTO library_access (user_id, library_id)
SELECT p.user_id, sqlc.arg(library_id)::uuid FROM outpost_people p WHERE p.user_id = ANY (sqlc.arg(viewers)::uuid[])
ON CONFLICT DO NOTHING;

-- name: SetOutpostLabels :exec
-- 'away' is about whether it is kept (LabelAway): a new title isn't.
UPDATE media_items SET labels = sqlc.arg(labels)::text[] || CASE WHEN labels = '{}' OR labels @> ARRAY['away'] THEN ARRAY['away'] ELSE '{}'::text[] END
WHERE id = sqlc.arg(id);

-- name: CloseOutpostTitles :execrows
-- Every title that doesn't say that this person may see it says that they may not.
-- Titles they may not see haven't changed for the main server when they join, so
-- those aren't copied again.
UPDATE media_items mi
SET labels = array_append(mi.labels, 'not:' || sqlc.arg(person)::uuid::text)
FROM libraries l
WHERE l.id = mi.library_id AND l.link_id IS NOT NULL
  AND NOT (mi.labels @> ARRAY['for:' || sqlc.arg(person)::uuid::text])
  AND NOT (mi.labels @> ARRAY['not:' || sqlc.arg(person)::uuid::text]);

-- name: DropBackupTask :exec
-- An outpost has nothing to back up: its main server has it all. A dump would only
-- keep people who have left, and their password hashes.
DELETE FROM scheduled_tasks WHERE task_type = 'backup_database';
