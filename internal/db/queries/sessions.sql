-- name: CreateSession :one
-- absolute_expires_at anchors a hard ceiling to creation time. Rotation slides
-- expires_at forward on every refresh, so without this a continuously-refreshed
-- chain never ends.
INSERT INTO sessions (user_id, token_hash, client_id, client_name, device_id, platform, ip_addr, expires_at, absolute_expires_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, NOW() + interval '90 days')
RETURNING id, user_id, token_hash, client_id, client_name, device_id, platform,
          ip_addr, created_at, expires_at, last_seen, prev_token_hash,
          absolute_expires_at, paired_by_session_ids;

-- name: CreatePairedSession :one
-- The sign-in a device pair claim mints when the device polls. It records the
-- session that claimed the code, then that session's own pairing chain
-- (paired_by_session_ids, nearest first), so refresh-token reuse detection can
-- revoke the API keys of every session a burned one paired
-- (DeleteAPIKeysForSession). No row when the claiming session can no longer
-- refresh (signed out, revoked, wiped by the theft response) or its chain is
-- already 8 long: the claim no longer stands, and no session is created.
INSERT INTO sessions (user_id, token_hash, client_name, platform, ip_addr,
                      expires_at, absolute_expires_at, paired_by_session_ids)
SELECT p.user_id, sqlc.arg('token_hash')::text, sqlc.narg('client_name')::text,
       sqlc.narg('platform')::text, sqlc.narg('ip_addr')::inet,
       sqlc.arg('expires_at')::timestamptz, NOW() + interval '90 days',
       ARRAY[p.id] || COALESCE(p.paired_by_session_ids, '{}'::uuid[])
FROM sessions p
WHERE p.id = sqlc.arg('paired_by')::uuid
  AND p.user_id = sqlc.arg('user_id')::uuid
  AND p.expires_at > NOW()
  AND (p.absolute_expires_at IS NULL OR p.absolute_expires_at > NOW())
  AND COALESCE(cardinality(p.paired_by_session_ids), 0) < 8
RETURNING id, user_id, token_hash, client_id, client_name, device_id, platform,
          ip_addr, created_at, expires_at, last_seen, prev_token_hash,
          absolute_expires_at, paired_by_session_ids;

-- name: GetSessionByTokenHash :one
SELECT id, user_id, token_hash, client_id, client_name, device_id, platform,
       ip_addr, created_at, expires_at, last_seen, prev_token_hash,
       absolute_expires_at, paired_by_session_ids
FROM sessions
WHERE token_hash = $1
  AND expires_at > NOW()
  AND (absolute_expires_at IS NULL OR absolute_expires_at > NOW());

-- name: GetSessionByAnyTokenHash :one
-- Resolves a refresh token to its session by EITHER the current hash or the
-- immediately-previous one, returning which matched.
--
-- This is what makes reuse detection reachable. Rotation rewrites token_hash in
-- place, so a superseded token used to match nothing and die as a plain
-- "session not found" — indistinguishable from garbage, and identical to what a
-- thief's victim sees minutes after the theft. Resolving it here lets the caller
-- take the theft branch (wipe the family, bump the epoch, log it) instead of
-- returning a bare 401 and letting the attacker's chain live on.
--
-- The absolute cap is deliberately NOT applied here: an expired-by-ceiling
-- session presenting a superseded hash is still a reuse signal worth acting on.
SELECT id, user_id, token_hash, client_id, client_name, device_id, platform,
       ip_addr, created_at, expires_at, last_seen,
       (token_hash = sqlc.arg('token_hash'))::boolean AS is_current
FROM sessions
WHERE (token_hash = sqlc.arg('token_hash') OR prev_token_hash = sqlc.arg('token_hash'))
  AND expires_at > NOW();

-- name: TouchSession :exec
UPDATE sessions SET last_seen = NOW() WHERE id = $1;

-- name: RotateSession :one
UPDATE sessions
SET token_hash = $2,
    expires_at = $3,
    last_seen  = NOW()
WHERE id = $1
RETURNING id, user_id, token_hash, client_id, client_name, device_id, platform,
          ip_addr, created_at, expires_at, last_seen, prev_token_hash,
          absolute_expires_at, paired_by_session_ids;

-- name: RotateSessionConditional :execrows
-- Compare-and-swap rotation: only rewrites token_hash when the row's
-- current token_hash matches `expected_token_hash`. Used by the
-- refresh-token reuse-detection path — if the previous hash doesn't
-- match, somebody else has already rotated the token (i.e. a thief
-- used it before the legitimate client could), and the row count is 0.
-- The caller then invalidates the entire session family for the user.
-- prev_token_hash records the hash being retired so a later presentation of it
-- is recognisable as reuse rather than as an unknown token.
UPDATE sessions
SET token_hash      = $2,
    prev_token_hash = token_hash,
    expires_at      = LEAST($3, COALESCE(absolute_expires_at, $3)),
    last_seen       = NOW()
WHERE id = $1 AND token_hash = $4;

-- name: DeleteSession :exec
DELETE FROM sessions WHERE id = $1;

-- name: DeleteSessionsForUser :exec
-- Signs an account out everywhere; its outposts go by sign_outs.
WITH noted AS (
    INSERT INTO sign_outs (user_id, at) SELECT u.id, clock_timestamp() FROM users u WHERE u.id = $1
    ON CONFLICT ON CONSTRAINT sign_outs_pkey DO UPDATE SET at = EXCLUDED.at
)
DELETE FROM sessions s WHERE s.user_id = $1;

-- name: IsSessionLive :one
SELECT EXISTS (SELECT 1 FROM sessions WHERE id = $1 AND user_id = $2 AND expires_at > NOW()
               AND (absolute_expires_at IS NULL OR absolute_expires_at > NOW()))::boolean;

-- name: DeleteExpiredSessions :execrows
-- Retention, run by the server's retention_purge task (and hourly by the
-- standalone cmd/worker; the delete is idempotent so both may run).
DELETE FROM sessions WHERE expires_at <= NOW();

-- name: ListUserSessions :many
SELECT id, user_id, token_hash, client_id, client_name, device_id, platform,
       ip_addr, created_at, expires_at, last_seen
FROM sessions
WHERE user_id = $1 AND expires_at > NOW()
ORDER BY last_seen DESC
LIMIT 1000;

-- name: ListActiveSessionsForUser :many
-- Signed-in devices for Settings ▸ Security and the admin user page: one row
-- per refresh session that can still refresh. Deliberately omits the token
-- hashes. last_seen moves on sign-in and on every refresh (roughly hourly
-- while a device is in use), never per request.
SELECT id, client_name, platform, ip_addr, created_at, last_seen
FROM sessions
WHERE user_id = $1
  AND expires_at > NOW()
  AND (absolute_expires_at IS NULL OR absolute_expires_at > NOW())
ORDER BY last_seen DESC
LIMIT 200;

-- name: DeleteUserSession :one
-- Revokes one sign-in. Scoped by user_id so a caller can only ever delete a
-- session of the user the route names; no row = no such session for them.
-- Returns the device label for the audit entry.
DELETE FROM sessions WHERE id = $1 AND user_id = $2
RETURNING id, client_name, platform;

-- name: DeleteOtherSessionsForUser :execrows
-- "Sign out everywhere else": every session of the user except the caller's.
WITH noted AS (
    INSERT INTO sign_outs (user_id, at) SELECT u.id, clock_timestamp() FROM users u WHERE u.id = $1
    ON CONFLICT ON CONSTRAINT sign_outs_pkey DO UPDATE SET at = EXCLUDED.at
)
DELETE FROM sessions s WHERE s.user_id = $1 AND s.id <> $2;

-- name: UpdateSessionClient :exec
-- Records where a refresh came from (trusted client IP, device label). Runs
-- once per refresh, never per API request. NULL arguments keep the stored
-- value, so a refresh that can't name its client doesn't erase the label the
-- sign-in recorded.
UPDATE sessions
SET ip_addr     = COALESCE(sqlc.narg('ip_addr')::inet, ip_addr),
    client_name = COALESCE(sqlc.narg('client_name')::text, client_name),
    platform    = COALESCE(sqlc.narg('platform')::text, platform)
WHERE id = sqlc.arg('id');

-- name: ShiftSessions :execrows
-- The system's clock was wrong and has been put right, by "by" (an outpost; see
-- auth.Clock). What was written by the old clock, from since to until, moves along,
-- so a sign-in lasts as long as it would have. Older rows were written by a clock
-- that was right.
UPDATE sessions
SET expires_at          = CASE WHEN last_seen  BETWEEN @since AND @until THEN expires_at + @by::interval ELSE expires_at END,
    absolute_expires_at = CASE WHEN created_at BETWEEN @since AND @until THEN absolute_expires_at + @by::interval ELSE absolute_expires_at END,
    last_seen           = CASE WHEN last_seen  BETWEEN @since AND @until THEN last_seen + @by::interval ELSE last_seen END,
    created_at          = CASE WHEN created_at BETWEEN @since AND @until THEN created_at + @by::interval ELSE created_at END
WHERE last_seen BETWEEN @since::timestamptz AND @until::timestamptz
   OR created_at BETWEEN @since AND @until;
