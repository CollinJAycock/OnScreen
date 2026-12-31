-- name: ListLinks :many
SELECT * FROM links ORDER BY created_at, id;

-- name: GetLink :one
SELECT * FROM links WHERE id = $1;

-- name: SaveLinkFromCode :one
-- An admin here used the peer's code. If the peer had already used one of
-- ours and was waiting, both sides have agreed and the link is active.
INSERT INTO links (peer_fingerprint, peer_name, status, addresses, learned_addresses, last_address, kind)
VALUES (sqlc.arg(peer_fingerprint), sqlc.arg(peer_name), 'awaiting_peer', sqlc.arg(addresses), sqlc.arg(learned_addresses), sqlc.arg(last_address), sqlc.arg(kind))
ON CONFLICT (peer_fingerprint) DO UPDATE
SET peer_name         = EXCLUDED.peer_name,
    kind              = EXCLUDED.kind,
    addresses         = CASE WHEN cardinality(EXCLUDED.addresses) > 0 THEN EXCLUDED.addresses ELSE links.addresses END,
    learned_addresses = EXCLUDED.learned_addresses,
    last_address      = EXCLUDED.last_address,
    status            = CASE WHEN links.status IN ('active', 'awaiting_approval') THEN 'active' ELSE 'awaiting_peer' END,
    updated_at        = now()
WHERE links.kind = EXCLUDED.kind OR links.status = 'ended' -- it can't become something else while it is linked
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
    kind              = 'server',
    updated_at        = now()
WHERE links.kind = 'server' OR links.status = 'ended' -- it can't become something else while it is linked
RETURNING *;

-- name: SaveOutpostFromInvite :one
-- An outpost used its setup code. The admin chose the household when making the
-- code, so there is nothing left to approve. Whatever this server's key was linked
-- as before, it is an outpost now.
INSERT INTO links (peer_fingerprint, peer_name, peer_version, status, addresses, learned_addresses, last_seen_at, kind)
VALUES (sqlc.arg(peer_fingerprint), sqlc.arg(peer_name), sqlc.arg(peer_version), 'active', '{}', '{}', sqlc.arg(now)::timestamptz, 'outpost')
ON CONFLICT (peer_fingerprint) DO UPDATE
SET peer_name = EXCLUDED.peer_name, peer_version = EXCLUDED.peer_version, addresses = '{}', learned_addresses = '{}',
    last_seen_at = EXCLUDED.last_seen_at, status = 'active', kind = 'outpost', updated_at = now()
RETURNING *;

-- name: GetActiveOutpost :one
SELECT * FROM links WHERE peer_fingerprint = $1 AND kind = 'outpost' AND status = 'active';

-- name: DeleteLinkAccounts :exec
DELETE FROM link_accounts WHERE link_id = $1;

-- name: TakeInviteAccounts :execrows
-- The household of a setup code becomes that of the outpost that used it.
INSERT INTO link_accounts (link_id, user_id, caretaker)
SELECT sqlc.arg(link_id), a.user_id, a.caretaker FROM link_invite_accounts a WHERE a.invite_id = sqlc.arg(invite_id);

-- name: InsertInviteAccount :execrows
-- Only accounts of their own: a profile comes with the account it belongs to.
INSERT INTO link_invite_accounts (invite_id, user_id, caretaker)
SELECT sqlc.arg(invite_id), u.id, sqlc.arg(caretaker) FROM users u WHERE u.id = sqlc.arg(user_id) AND u.parent_user_id IS NULL;

-- name: InsertLinkAccount :execrows
INSERT INTO link_accounts (link_id, user_id, caretaker)
SELECT k.id, u.id, sqlc.arg(caretaker) FROM links k, users u
WHERE k.id = sqlc.arg(link_id) AND k.kind = 'outpost' AND k.status = 'active' AND u.id = sqlc.arg(user_id) AND u.parent_user_id IS NULL;

-- name: ListOutpostAccounts :many
-- The households of all outposts, and those of the setup codes not used yet.
SELECT a.link_id AS owner_id, u.id, u.username, a.caretaker,
       (SELECT count(*) FROM users p WHERE p.parent_user_id = u.id)::int AS profiles
FROM link_accounts a JOIN users u ON u.id = a.user_id
UNION ALL
SELECT i.invite_id, u.id, u.username, i.caretaker, (SELECT count(*) FROM users p WHERE p.parent_user_id = u.id)::int
FROM link_invite_accounts i JOIN users u ON u.id = i.user_id
ORDER BY username;

-- name: ListHouseholdCandidates :many
-- Who can be on an outpost: accounts of their own. Profiles come with them.
SELECT u.id, u.username, u.is_admin, (SELECT count(*) FROM users p WHERE p.parent_user_id = u.id)::int AS profiles
FROM users u WHERE u.parent_user_id IS NULL ORDER BY u.username LIMIT 1000;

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

-- name: RememberRemovedOutpost :exec
INSERT INTO removed_outposts (peer_fingerprint) VALUES ($1) ON CONFLICT (peer_fingerprint) DO UPDATE SET removed_at = now();

-- name: ForgetRemovedOutpost :exec
-- It was set up again.
DELETE FROM removed_outposts WHERE peer_fingerprint = $1;

-- name: ListRemovedOutposts :many
SELECT peer_fingerprint FROM removed_outposts;

-- name: CreateLinkInvite :one
INSERT INTO link_invites (secret_hash, created_by, expires_at, kind) VALUES ($1, $2, $3, $4) RETURNING *;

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
