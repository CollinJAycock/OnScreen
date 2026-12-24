-- name: ListLinks :many
SELECT * FROM links ORDER BY created_at, id;

-- name: GetLink :one
SELECT * FROM links WHERE id = $1;

-- name: SaveLinkFromCode :one
-- An admin here used the peer's code. If the peer had already used one of
-- ours and was waiting, both sides have agreed and the link is active.
INSERT INTO links (peer_fingerprint, peer_name, status, addresses, learned_addresses, last_address)
VALUES (sqlc.arg(peer_fingerprint), sqlc.arg(peer_name), 'awaiting_peer', sqlc.arg(addresses), sqlc.arg(learned_addresses), sqlc.arg(last_address))
ON CONFLICT (peer_fingerprint) DO UPDATE
SET peer_name         = EXCLUDED.peer_name,
    addresses         = CASE WHEN cardinality(EXCLUDED.addresses) > 0 THEN EXCLUDED.addresses ELSE links.addresses END,
    learned_addresses = EXCLUDED.learned_addresses,
    last_address      = EXCLUDED.last_address,
    status            = CASE WHEN links.status IN ('active', 'awaiting_approval') THEN 'active' ELSE 'awaiting_peer' END,
    updated_at        = now()
RETURNING *;

-- name: SaveLinkFromInvite :one
-- The peer used an invite of ours. An admin must approve it, unless an admin
-- here has already used one of the peer's codes.
INSERT INTO links (peer_fingerprint, peer_name, peer_version, status, addresses, learned_addresses, last_seen_at)
VALUES (sqlc.arg(peer_fingerprint), sqlc.arg(peer_name), sqlc.arg(peer_version), 'awaiting_approval', sqlc.arg(addresses), sqlc.arg(learned_addresses), sqlc.arg(now)::timestamptz)
ON CONFLICT (peer_fingerprint) DO UPDATE
SET peer_name         = EXCLUDED.peer_name,
    peer_version      = EXCLUDED.peer_version,
    addresses         = CASE WHEN cardinality(EXCLUDED.addresses) > 0 THEN EXCLUDED.addresses ELSE links.addresses END,
    learned_addresses = EXCLUDED.learned_addresses,
    last_seen_at      = EXCLUDED.last_seen_at,
    status            = CASE WHEN links.status IN ('active', 'awaiting_peer') THEN 'active' ELSE 'awaiting_approval' END,
    updated_at        = now()
RETURNING *;

-- name: ApproveLink :execrows
UPDATE links SET status = 'active', updated_at = now() WHERE id = $1 AND status = 'awaiting_approval';

-- name: ActivateLink :execrows
UPDATE links SET status = 'active', updated_at = now() WHERE id = $1 AND status IN ('awaiting_approval', 'awaiting_peer');

-- name: EndLink :one
UPDATE links SET status = 'ended', updated_at = now() WHERE id = $1 RETURNING *;

-- name: RecordLinkSeen :exec
UPDATE links
SET peer_name         = sqlc.arg(peer_name),
    peer_version      = sqlc.arg(peer_version),
    learned_addresses = sqlc.arg(learned_addresses),
    last_address      = CASE WHEN sqlc.arg(last_address)::text = '' THEN last_address ELSE sqlc.arg(last_address)::text END,
    last_seen_at      = sqlc.arg(seen_at)::timestamptz
WHERE id = sqlc.arg(id);

-- name: UpdateLink :one
UPDATE links SET label = sqlc.arg(label), addresses = sqlc.arg(addresses), updated_at = now()
WHERE id = sqlc.arg(id)
RETURNING *;

-- name: DeleteLink :one
DELETE FROM links WHERE id = $1 RETURNING *;

-- name: CreateLinkInvite :one
INSERT INTO link_invites (secret_hash, created_by, expires_at) VALUES ($1, $2, $3) RETURNING *;

-- name: ListOpenLinkInvites :many
SELECT * FROM link_invites WHERE used_by IS NULL AND expires_at > now() ORDER BY created_at;

-- name: ListUsableLinkInvites :many
SELECT id, secret_hash FROM link_invites
WHERE expires_at > sqlc.arg(now)::timestamptz AND (used_by IS NULL OR used_at > sqlc.arg(used_since)::timestamptz);

-- name: LockLinkInvite :one
SELECT * FROM link_invites WHERE id = $1 FOR UPDATE;

-- name: UseLinkInvite :exec
UPDATE link_invites SET used_by = sqlc.arg(used_by)::bytea, used_at = COALESCE(used_at, sqlc.arg(now)::timestamptz) WHERE id = sqlc.arg(id);

-- name: DeleteLinkInvitesUsedBy :exec
-- A link that is removed or ended takes the invite it came from with it, so
-- the same server can't present that invite again.
DELETE FROM link_invites WHERE used_by = sqlc.arg(used_by)::bytea;

-- name: DeleteLinkInvite :execrows
DELETE FROM link_invites WHERE id = $1 AND used_by IS NULL;

-- name: DeleteOldLinkInvites :exec
DELETE FROM link_invites WHERE expires_at < now() - interval '7 days';
