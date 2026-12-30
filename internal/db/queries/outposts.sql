-- On an outpost: the people of its household, and who may see which title. What the
-- main server says about it is kept as labels, because every list, search, picture
-- and stream already goes by those: a title has 'for:<person>' for each one who may
-- see it and 'not:<person>' for each one who may not; a person is shown only what
-- has the first, and nothing in or under anything that has the second.

-- name: ListOutpostPeople :many
SELECT p.*, u.username, u.parent_user_id, (u.password_hash IS NOT NULL)::boolean AS has_password
FROM outpost_people p JOIN users u ON u.id = p.user_id
ORDER BY u.parent_user_id NULLS FIRST, u.username;

-- name: GetOutpostPerson :one
SELECT p.* FROM outpost_people p WHERE p.user_id = $1;

-- name: UpsertOutpostUser :exec
-- Nobody is an admin on an outpost, and nobody inherits access: each one's is said
-- one by one. A profile that isn't an account's any more would be one of its own, so
-- the parent has to be there.
INSERT INTO users (id, username, parent_user_id, is_admin, max_content_rating, inherit_library_access, blocked_labels, allowed_labels,
                   preferred_audio_lang, preferred_subtitle_lang, can_request, pin)
VALUES (sqlc.arg(id), sqlc.arg(username), sqlc.narg(parent_user_id), false, sqlc.narg(max_content_rating), false,
        ARRAY['not:' || sqlc.arg(id)::uuid::text], ARRAY['for:' || sqlc.arg(id)::uuid::text],
        sqlc.narg(preferred_audio_lang), sqlc.narg(preferred_subtitle_lang), false, sqlc.narg(pin))
ON CONFLICT (id) DO UPDATE
SET username = EXCLUDED.username, max_content_rating = EXCLUDED.max_content_rating, updated_at = now();

-- name: UpsertOutpostPerson :exec
INSERT INTO outpost_people (user_id, caretaker, password_tag, pin_tag)
VALUES (sqlc.arg(user_id), sqlc.arg(caretaker), sqlc.arg(password_tag), sqlc.arg(pin_tag))
ON CONFLICT (user_id) DO UPDATE
SET caretaker = EXCLUDED.caretaker, password_tag = EXCLUDED.password_tag, pin_tag = EXCLUDED.pin_tag;

-- name: ForgetPassword :exec
-- The password was changed on the main server: signing in needs it again, on every
-- device.
WITH gone AS (DELETE FROM sessions s WHERE s.user_id = sqlc.arg(user_id))
UPDATE users SET password_hash = NULL, session_epoch = users.session_epoch + 1, updated_at = now() WHERE users.id = sqlc.arg(user_id);

-- name: SetOutpostPIN :exec
UPDATE users SET pin = sqlc.narg(pin), updated_at = now() WHERE id = sqlc.arg(id);

-- name: SetOutpostPassword :exec
UPDATE users SET password_hash = sqlc.narg(password_hash), updated_at = now() WHERE id = sqlc.arg(id);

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
UPDATE media_items SET labels = sqlc.arg(labels)::text[] WHERE id = sqlc.arg(id);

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
