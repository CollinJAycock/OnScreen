-- name: GetUser :one
SELECT * FROM users WHERE id = $1;

-- name: GetUserByUsername :one
SELECT * FROM users WHERE username = $1;

-- name: ListUsers :many
-- Hard-capped at 1000 — admin user-management UI; if a deployment
-- ever has >1000 users we want to know via paging not by silently
-- truncating, but for now bound the response so a never-paginated
-- admin call doesn't ship a multi-megabyte payload.
SELECT id, username, email, is_admin,
       created_at, updated_at,
       auto_approve_movies, auto_approve_tv,
       max_content_rating,
       can_request, request_quota_movies, request_quota_tv,
       blocked_labels, allowed_labels,
       totp_enabled
FROM users
ORDER BY username
LIMIT 1000;

-- name: CreateUser :one
-- auto_approve_movies / auto_approve_tv carry the admin-set defaults for new
-- full accounts (settings.RequestsConfig); CreateOIDCUser / CreateSAMLUser /
-- CreateLDAPUser take them the same way. Managed profiles
-- (CreateManagedProfile) omit them and start on the column default, false.
INSERT INTO users (username, email, password_hash, is_admin, auto_approve_movies, auto_approve_tv)
VALUES ($1, $2, $3, $4, $5, $6)
RETURNING *;

-- name: UpdateUserPassword :exec
UPDATE users SET password_hash = $2, updated_at = NOW() WHERE id = $1;

-- name: ResetUserLocalPassword :execrows
-- The forgot-password reset's write. Only an account that already signs in
-- with a local password can get a new one this way: a single sign-on / LDAP
-- account (password_hash NULL) or a managed profile would otherwise be handed
-- a password that skips the identity provider's MFA and deprovisioning.
-- 0 rows = no such account, or one with no local password.
UPDATE users SET password_hash = $2, updated_at = NOW()
WHERE id = $1 AND password_hash IS NOT NULL AND parent_user_id IS NULL;

-- name: CountUsers :one
SELECT COUNT(*) FROM users;

-- name: DeleteUser :exec
DELETE FROM users WHERE id = $1;

-- name: SetUserAdmin :exec
UPDATE users SET is_admin = $2, updated_at = NOW() WHERE id = $1;

-- name: CountAdmins :one
SELECT COUNT(*) FROM users WHERE is_admin = true;

-- name: SetUserAdminGuarded :one
-- The admin UI's role change, in one statement: it can never remove the last
-- admin, and the role change, the session-epoch bump (revokes access / asset /
-- stream tokens) and the deletion of the user's sign-ins (revokes refresh
-- tokens) commit together or not at all.
--
-- The guard locks every admin row (FOR UPDATE) before counting. Under READ
-- COMMITTED a plain count subquery reads the statement's snapshot, so two
-- admins demoting each other at the same moment each saw the other still an
-- admin and both succeeded. With the lock the second waits for the first, then
-- re-reads the rows it locked (a demoted row no longer matches is_admin and
-- drops out) and finds no other admin. MATERIALIZED keeps the lock step a
-- separate CTE the guard reads.
--
-- user_exists = false: no such user. updated = false with user_exists: the
-- target is the last admin.
WITH admins AS MATERIALIZED (
    SELECT a.id FROM users a WHERE a.is_admin FOR UPDATE
), upd AS (
    UPDATE users u
    SET is_admin = sqlc.arg('is_admin')::boolean,
        session_epoch = u.session_epoch + 1,
        updated_at = NOW()
    WHERE u.id = sqlc.arg('id')::uuid
      AND (sqlc.arg('is_admin')::boolean
           OR NOT u.is_admin
           OR EXISTS (SELECT 1 FROM admins o WHERE o.id <> sqlc.arg('id')::uuid))
    RETURNING u.id
), del AS (
    DELETE FROM sessions s WHERE s.user_id IN (SELECT id FROM upd)
)
SELECT EXISTS (SELECT 1 FROM users WHERE id = sqlc.arg('id')::uuid)::boolean AS user_exists,
       EXISTS (SELECT 1 FROM upd)::boolean AS updated;

-- name: DeleteUserGuarded :one
-- Deletes a user unless that would remove the last admin, in one statement —
-- the same admin-row lock as SetUserAdminGuarded, so two admins deleting each
-- other (or one deleting themselves while being demoted) can't leave none.
-- The user's sessions, grants and so on go with the row (FK cascades).
--
-- user_exists = false: no such user. deleted = false with user_exists: the
-- target is the last admin.
WITH admins AS MATERIALIZED (
    SELECT a.id FROM users a WHERE a.is_admin FOR UPDATE
), del AS (
    DELETE FROM users u
    WHERE u.id = sqlc.arg('id')::uuid
      AND (NOT u.is_admin
           OR EXISTS (SELECT 1 FROM admins o WHERE o.id <> sqlc.arg('id')::uuid))
    RETURNING u.id
)
SELECT EXISTS (SELECT 1 FROM users WHERE id = sqlc.arg('id')::uuid)::boolean AS user_exists,
       EXISTS (SELECT 1 FROM del)::boolean AS deleted;

-- name: ListSwitchableUsers :many
-- Household profile picker. Returns ONLY the caller's own managed profiles
-- (parent_user_id = the caller), never every account on the server. The old
-- form listed all users unconditionally, which — together with a PIN-switch
-- handler that never checked the caller/target relationship — let any user
-- switch into any non-admin account by guessing its 4-digit PIN. Managed
-- profiles are the only legitimate switch targets: they have no password and
-- are reached solely by their owner picking them here.
SELECT id, username, is_admin, (pin IS NOT NULL) AS has_pin, avatar_url, parent_user_id
FROM users
WHERE parent_user_id = $1
ORDER BY username;

-- name: ListManagedProfiles :many
SELECT id, username, avatar_url, (pin IS NOT NULL) AS has_pin, created_at,
       max_content_rating, inherit_library_access,
       blocked_labels, allowed_labels
FROM users
WHERE parent_user_id = $1
ORDER BY username;

-- name: CreateManagedProfile :one
-- The new profile INHERITS its owner's parental content-rating ceiling.
--
-- Creating a profile is open to every authenticated user, and a profile is a
-- real users row that can be entered with a 4-digit PIN via /auth/pin-switch.
-- Defaulting max_content_rating to NULL (unrestricted) therefore handed any
-- rating-restricted household account a two-request escape from its own
-- ceiling, with no admin involvement. Inheriting at INSERT time closes it
-- atomically — there is no window in which the child exists unrestricted —
-- and an admin can still loosen the child afterwards via
-- PUT /users/{id}/content-rating, which is the intended way to grant it.
-- The label restriction (blocked / allowed labels, migration 00047) is
-- inherited the same way and for the same reason.
INSERT INTO users (username, parent_user_id, avatar_url, pin, is_admin, max_content_rating,
                   blocked_labels, allowed_labels)
VALUES ($1, $2, $3, $4, false, (SELECT max_content_rating FROM users WHERE id = $2),
        COALESCE((SELECT blocked_labels FROM users WHERE id = $2), '{}'::text[]),
        COALESCE((SELECT allowed_labels FROM users WHERE id = $2), '{}'::text[]))
RETURNING id, username, avatar_url, created_at;

-- name: DeleteManagedProfile :exec
DELETE FROM users WHERE id = $1 AND parent_user_id = $2;

-- name: DeleteManagedProfileAdmin :exec
DELETE FROM users WHERE id = $1 AND parent_user_id IS NOT NULL;

-- name: UpdateManagedProfile :one
UPDATE users SET username = $2, avatar_url = $3, updated_at = NOW()
WHERE id = $1 AND parent_user_id = $4
RETURNING id, username, avatar_url, created_at;

-- name: UpdateManagedProfileAdmin :one
UPDATE users SET username = $2, avatar_url = $3, updated_at = NOW()
WHERE id = $1 AND parent_user_id IS NOT NULL
RETURNING id, username, avatar_url, parent_user_id, created_at;

-- name: ListAllManagedProfiles :many
SELECT u.id, u.username, u.avatar_url, (u.pin IS NOT NULL) AS has_pin, u.created_at,
       u.parent_user_id AS owner_id, p.username AS owner_username,
       u.max_content_rating, u.inherit_library_access,
       u.blocked_labels, u.allowed_labels
FROM users u
JOIN users p ON p.id = u.parent_user_id
ORDER BY p.username, u.username;

-- name: GetUserByEmail :one
SELECT * FROM users WHERE email = $1;

-- name: GetUserByGoogleID :one
SELECT * FROM users WHERE google_id = $1;

-- name: LinkGoogleAccount :exec
UPDATE users
SET google_id = $2, google_avatar_url = $3,
    email = COALESCE(email, $4),
    updated_at = NOW()
WHERE id = $1;

-- name: CreateGoogleUser :one
INSERT INTO users (username, email, google_id, google_avatar_url, is_admin)
VALUES ($1, $2, $3, $4, $5)
RETURNING *;

-- name: GetUserByGitHubID :one
SELECT * FROM users WHERE github_id = $1;

-- name: LinkGitHubAccount :exec
UPDATE users
SET github_id = $2,
    email = COALESCE(email, $3),
    updated_at = NOW()
WHERE id = $1;

-- name: CreateGitHubUser :one
INSERT INTO users (username, email, github_id, is_admin)
VALUES ($1, $2, $3, $4)
RETURNING *;

-- name: GetUserByDiscordID :one
SELECT * FROM users WHERE discord_id = $1;

-- name: LinkDiscordAccount :exec
UPDATE users
SET discord_id = $2,
    email = COALESCE(email, $3),
    updated_at = NOW()
WHERE id = $1;

-- name: CreateDiscordUser :one
INSERT INTO users (username, email, discord_id, is_admin)
VALUES ($1, $2, $3, $4)
RETURNING *;

-- name: GetUserByOIDCSubject :one
SELECT * FROM users WHERE oidc_issuer = $1 AND oidc_subject = $2;

-- name: LinkOIDCAccount :exec
UPDATE users
SET oidc_issuer = $2,
    oidc_subject = $3,
    email = COALESCE(email, $4),
    updated_at = NOW()
WHERE id = $1;

-- name: CreateOIDCUser :one
INSERT INTO users (username, email, oidc_issuer, oidc_subject, is_admin, auto_approve_movies, auto_approve_tv)
VALUES ($1, $2, $3, $4, $5, $6, $7)
RETURNING *;

-- name: GetUserBySAMLSubject :one
-- Mirror of GetUserByOIDCSubject — keyed on (saml_issuer, saml_subject).
SELECT * FROM users WHERE saml_issuer = $1 AND saml_subject = $2;

-- name: LinkSAMLAccount :exec
-- Same shape as LinkOIDCAccount; used when a SAML login matches an
-- existing email-only stub user (provisioned via invite, etc.) and we
-- want to attach the SAML identity instead of creating a duplicate.
UPDATE users
SET saml_issuer = $2,
    saml_subject = $3,
    email = COALESCE(email, $4),
    updated_at = NOW()
WHERE id = $1;

-- name: CreateSAMLUser :one
-- JIT provisioning for a SAML login with no matching account.
INSERT INTO users (username, email, saml_issuer, saml_subject, is_admin, auto_approve_movies, auto_approve_tv)
VALUES ($1, $2, $3, $4, $5, $6, $7)
RETURNING *;

-- name: GetUserByLDAPDN :one
SELECT * FROM users WHERE ldap_dn = $1;

-- name: LinkLDAPAccount :exec
UPDATE users
SET ldap_dn = $2,
    email = COALESCE(email, $3),
    updated_at = NOW()
WHERE id = $1;

-- name: CreateLDAPUser :one
INSERT INTO users (username, email, ldap_dn, is_admin, auto_approve_movies, auto_approve_tv)
VALUES ($1, $2, $3, $4, $5, $6)
RETURNING *;

-- name: GetUserPreferences :one
-- Client reads this on login to seed player defaults (language,
-- quality cap, codec preference). All nullable fields = "no preference"
-- → client falls back to its own logic or server defaults.
SELECT preferred_audio_lang, preferred_subtitle_lang, max_content_rating,
       max_video_bitrate_kbps, max_audio_bitrate_kbps, max_video_height,
       preferred_video_codec, forced_subtitles_only, subtitle_mode,
       episode_use_show_poster, hub_layout, ui_language,
       -- Whether the account signs in with a local password (false for SSO /
       -- LDAP-only accounts and managed profiles): the Account page shows the
       -- change-password form only when there is one to change.
       (password_hash IS NOT NULL)::boolean AS has_password
FROM users
WHERE id = $1;

-- name: UpdateUserHubLayout :exec
-- Hub row customization (see migration 00015). Targeted update so the
-- preferences PUT can't clobber it and vice versa.
UPDATE users
SET hub_layout = $2,
    updated_at = NOW()
WHERE id = $1;

-- name: UpdateUserPreferences :exec
-- Language preferences plus the episode-poster substitution toggle.
-- episode_use_show_poster uses COALESCE so a PUT that omits the
-- field doesn't accidentally reset it back to default.
UPDATE users
SET preferred_audio_lang      = $2,
    preferred_subtitle_lang   = $3,
    episode_use_show_poster   = COALESCE(sqlc.narg('episode_use_show_poster')::boolean, episode_use_show_poster),
    updated_at = NOW()
WHERE id = $1;

-- name: UpdateUserUILanguage :exec
-- The interface language (migration 00063). NULL clears the choice so the
-- apps follow the device's language. Targeted so the preferences PUT only
-- touches it when the field is present.
UPDATE users
SET ui_language = sqlc.narg('ui_language'),
    updated_at = NOW()
WHERE id = $1;

-- name: UpdateUserQualityProfile :exec
-- Quality profile update. Pass NULL to clear any of these; client
-- then falls back to its own defaults.
--
-- subtitle_mode (migration 00066): when sent, it wins. An app that predates
-- it sends only forced_subtitles_only: false means "always"; true keeps
-- "forced" or "foreign" and turns "always" into "forced", so such an app
-- saving its stream limits can't wipe a "foreign" set elsewhere.
-- forced_subtitles_only is written as the resulting mode <> 'always' (SET
-- reads the row's old subtitle_mode, hence the repeated expression).
UPDATE users
SET max_video_bitrate_kbps = sqlc.narg('max_video_bitrate_kbps'),
    max_audio_bitrate_kbps = sqlc.narg('max_audio_bitrate_kbps'),
    max_video_height = sqlc.narg('max_video_height'),
    preferred_video_codec = sqlc.narg('preferred_video_codec'),
    subtitle_mode = COALESCE(sqlc.narg('subtitle_mode')::text,
        CASE WHEN NOT sqlc.arg('forced_subtitles_only')::boolean THEN 'always'
             WHEN subtitle_mode = 'always' THEN 'forced'
             ELSE subtitle_mode END),
    forced_subtitles_only = COALESCE(sqlc.narg('subtitle_mode')::text,
        CASE WHEN NOT sqlc.arg('forced_subtitles_only')::boolean THEN 'always'
             WHEN subtitle_mode = 'always' THEN 'forced'
             ELSE subtitle_mode END) <> 'always',
    updated_at = NOW()
WHERE id = sqlc.arg('id');

-- name: UpdateUserContentRating :exec
-- Applies to the target AND every managed profile beneath it.
--
-- The ceiling is copied into a child at creation time, so scoping the write to
-- `id = $1` left pre-existing children on whatever value they inherited. An
-- account that started unrestricted and made a profile kept an unrestricted
-- child forever; a later tightening killed the parent's sessions and never
-- touched the child, which the owner could still PIN-switch into. Since
-- imposing a ceiling in reaction to behaviour is exactly when a profile
-- already exists, the general case (any tightening) was the common one.
--
-- Cascading keeps the invariant the inheriting INSERT was written to
-- establish: a profile can never be less restricted than its owner. An admin
-- who wants a child looser than its parent still sets that on the child
-- afterwards, which is the intended grant path.
UPDATE users
SET max_content_rating = $2,
    updated_at = NOW()
WHERE id = $1 OR parent_user_id = $1;

-- name: ListManagedProfileIDs :many
-- IDs of every managed profile owned by a user. Callers that revoke
-- credentials after a policy change need these so the cascade above is
-- matched by a cascade of session/epoch/segment-token revocation — a child
-- whose ceiling just tightened must not keep streaming on a token minted
-- under the old one.
SELECT id FROM users WHERE parent_user_id = $1;

-- name: GetUserForImpersonation :one
-- Narrow lookup the view-as middleware uses to synthesize the
-- target user's claims. Reading only the fields that affect policy
-- (id, username, is_admin, max_content_rating, the label restriction) keeps the
-- impersonation footprint small — adding a column to users doesn't
-- silently change what an admin can "see as".
SELECT id, username, is_admin, max_content_rating, blocked_labels, allowed_labels
FROM users
WHERE id = $1;

-- name: GetUserRequestPermissions :one
-- Everything the media-request service needs to decide whether a new request
-- is auto-approved, read from the row rather than the caller's token claims
-- (claims can lag an admin's change by a token lifetime). is_admin wins, then a
-- set max_content_rating vetoes, then the per-type toggle decides. can_request
-- and the per-type quotas (NULL = server default, 0 = unlimited) gate Create;
-- username labels the admin "new request" alert.
--
-- A managed profile is held to its owner's request policy. Any user can create
-- profiles, and a new one starts on the column defaults (can_request = true, no
-- quota of its own), so reading the profile's row alone let an account an
-- admin had stopped from requesting create a profile, switch to it, and
-- request anyway — and let any account multiply its quota by its profile
-- count. So:
--   - can_request is the profile's own flag AND its owner's (an admin owner
--     counts as allowed, as admins are never blocked);
--   - a quota the profile doesn't have its own value for is the owner's
--     (still NULL = server default); usage is counted across the household by
--     CountRecentMediaRequestsForUser;
--   - household_pending is the household's open requests, which the
--     pending-request cap counts.
-- The household is the owner plus every profile beneath it; for an account
-- without profiles it is just the account, so nothing changes there.
SELECT u.is_admin, u.max_content_rating, u.auto_approve_movies, u.auto_approve_tv,
       (u.can_request AND (o.id IS NULL OR o.is_admin OR o.can_request))::boolean AS can_request,
       -- o is all NULL for an account that isn't a profile: its own value.
       COALESCE(u.request_quota_movies, o.request_quota_movies) AS request_quota_movies,
       COALESCE(u.request_quota_tv, o.request_quota_tv) AS request_quota_tv,
       u.username,
       (SELECT count(*) FROM media_requests mr
        WHERE mr.status = 'pending'
          AND mr.user_id IN (SELECT h.id FROM users h
                             WHERE h.id = COALESCE(u.parent_user_id, u.id)
                                OR h.parent_user_id = COALESCE(u.parent_user_id, u.id))
       )::bigint AS household_pending
FROM users u
LEFT JOIN users o ON o.id = u.parent_user_id
WHERE u.id = $1;

-- name: ListHouseholdMemberIDs :many
-- The accounts whose streams share a user's concurrent-stream limit: the
-- owning account and every managed profile beneath it, whichever of them asks.
-- An account without profiles is a household of one. Empty for an unknown id.
SELECT h.id
FROM users h
JOIN users u ON u.id = $1
WHERE h.id = COALESCE(u.parent_user_id, u.id)
   OR h.parent_user_id = COALESCE(u.parent_user_id, u.id);

-- name: SetUserRequestPermissions :execrows
-- Admin-set per-user request policy. Every field is optional: a NULL toggle
-- keeps the stored value, and each quota is only written when its set_* flag
-- is true (so a NULL quota can mean "reset to the server default" rather than
-- "leave alone"). Toggles are stored as given even while the user has a
-- content-rating ceiling (which overrides them at request time), so lifting
-- the ceiling later restores what the admin chose. Rows affected lets the
-- handler 404 an unknown id.
UPDATE users
SET auto_approve_movies  = COALESCE(sqlc.narg('auto_approve_movies')::boolean, auto_approve_movies),
    auto_approve_tv      = COALESCE(sqlc.narg('auto_approve_tv')::boolean, auto_approve_tv),
    can_request          = COALESCE(sqlc.narg('can_request')::boolean, can_request),
    request_quota_movies = CASE WHEN @set_quota_movies::boolean
                                THEN sqlc.narg('request_quota_movies')::integer
                                ELSE request_quota_movies END,
    request_quota_tv     = CASE WHEN @set_quota_tv::boolean
                                THEN sqlc.narg('request_quota_tv')::integer
                                ELSE request_quota_tv END,
    updated_at           = NOW()
WHERE id = @id;

-- name: SetProfileInheritLibraryAccess :execrows
-- Toggles whether a managed profile inherits the parent's library
-- grants (true) or uses its own library_access rows (false). v2.1
-- Track G item 3 — see HasLibraryAccess for the read-side semantics.
--
-- The 'owner_id' arg is a nullable parent gate: pass the caller's
-- user_id to enforce ownership (returns 0 rows when the caller is
-- not the parent), pass NULL to bypass the check entirely (admin
-- callers). Returning rows-affected lets the handler distinguish
-- "wrong owner / not a managed profile" (0) from success (1).
UPDATE users
SET inherit_library_access = sqlc.arg('inherit')::bool,
    updated_at = NOW()
WHERE id = sqlc.arg('id')::uuid
  AND parent_user_id IS NOT NULL
  AND (sqlc.narg('owner_id')::uuid IS NULL
       OR parent_user_id = sqlc.narg('owner_id')::uuid);

-- name: BumpSessionEpoch :exec
-- Invalidates all outstanding PASETO access tokens for a user by bumping
-- their session_epoch counter. Called from admin demote, delete, and any
-- other future path that needs "kick this user out NOW" semantics.
UPDATE users
SET session_epoch = session_epoch + 1,
    updated_at = NOW()
WHERE id = $1;

-- name: GetSessionEpoch :one
-- Cheap lookup hit by the auth middleware on every authenticated request
-- so tokens whose epoch doesn't match the current DB row get rejected.
-- Indexed by the existing users PK — no extra index needed.
SELECT session_epoch FROM users WHERE id = $1;

-- name: GetSessionState :one
-- GetSessionEpoch plus the per-sign-in check, in the same round trip: the auth
-- middleware calls this instead when the token names its refresh session
-- (sid claim), so revoking one device (deleting its sessions row) kills that
-- device's access / asset / stream tokens on their next request without an
-- epoch bump that would also cut every other device's in-flight streams.
-- Both lookups are primary-key probes.
SELECT u.session_epoch,
       EXISTS (
           SELECT 1 FROM sessions s
           WHERE s.id = sqlc.arg('session_id') AND s.user_id = u.id
       ) AS session_live
FROM users u
WHERE u.id = sqlc.arg('user_id');

-- name: CreateFirstAdmin :one
-- Atomic "first user is admin" gate — creates the row only if the
-- users table is empty. Returns (zero, pgx.ErrNoRows) when a user
-- already exists, letting the caller fall back to the normal admin-
-- only CreateUser path.
--
-- Implementation lives in PL/pgSQL (migration 00006) because the
-- previous single-statement CTE form couldn't serialize under Read
-- Committed: an advisory lock acquired inside a CTE doesn't move the
-- snapshot, so the WHERE NOT EXISTS subquery still sees stale state
-- after waiting on a winning transaction. PL/pgSQL gives each internal
-- statement its own snapshot, so the SELECT count(*) inside the function
-- runs against post-lock state and sees the winner's committed row.
--
-- The function returns SETOF users: one row on win, zero rows on race
-- loss. sqlc's :one surfaces a zero-row result as pgx.ErrNoRows, which
-- the existing caller already handles as the "someone got there first"
-- signal — no Go-side changes required.
SELECT * FROM create_first_admin_atomic($1, $2, $3);

-- ── TOTP / 2FA ──────────────────────────────────────────────────────────────

-- name: SetUserTOTPSecret :exec
-- Stores the encrypted base32 secret for a pending setup. totp_enabled is
-- left false until ActivateUserTOTP confirms the first code, so an
-- abandoned setup can't lock the user out at next login.
UPDATE users
SET totp_secret = $2, totp_enabled = false, updated_at = NOW()
WHERE id = $1;

-- name: ActivateUserTOTP :exec
-- Flips totp_enabled true once the user proves they can generate a code
-- from the stored secret.
UPDATE users
SET totp_enabled = true, updated_at = NOW()
WHERE id = $1;

-- name: DisableUserTOTP :exec
-- Clears the secret + flag. The caller deletes recovery codes separately
-- (DeleteTOTPRecoveryCodes); both run in the disable handler.
UPDATE users
SET totp_secret = NULL, totp_enabled = false, updated_at = NOW()
WHERE id = $1;

-- name: AdminResetUserTOTP :one
-- An admin's "reset two-factor", in one statement so it lands whole or not at
-- all: clears the secret (enrolled or merely staged) and the flag, deletes
-- every recovery code, ends every sign-in (refresh sessions) and bumps the
-- session epoch (access / asset / stream tokens). It recovers an account whose
-- owner lost their authenticator, or one a hijacked session enrolled its own
-- authenticator on and then signed the owner out of; ending the sign-ins is
-- what evicts that session. Data-modifying CTEs always run to completion.
--
-- user_exists = false: no such user (nothing changed). was_enabled says
-- whether 2FA was on before the reset.
WITH target AS MATERIALIZED (
    SELECT u.id, u.totp_enabled FROM users u
    WHERE u.id = sqlc.arg('id')::uuid
    FOR UPDATE
), upd AS (
    UPDATE users u
    SET totp_secret = NULL,
        totp_enabled = false,
        session_epoch = u.session_epoch + 1,
        updated_at = NOW()
    FROM target t
    WHERE u.id = t.id
    RETURNING u.id
), codes AS (
    DELETE FROM totp_recovery_codes c
    USING target t
    WHERE c.user_id = t.id
    RETURNING c.user_id
), sess AS (
    DELETE FROM sessions s
    USING target t
    WHERE s.user_id = t.id
    RETURNING s.id
)
SELECT EXISTS (SELECT 1 FROM upd)::boolean AS user_exists,
       COALESCE((SELECT t.totp_enabled FROM target t), false)::boolean AS was_enabled,
       (SELECT count(*) FROM sess)::bigint AS sessions_revoked;

-- name: InsertTOTPRecoveryCode :exec
INSERT INTO totp_recovery_codes (user_id, code_hash) VALUES ($1, $2);

-- name: DeleteTOTPRecoveryCodes :exec
DELETE FROM totp_recovery_codes WHERE user_id = $1;

-- name: ConsumeTOTPRecoveryCode :execrows
-- Single-use: marks a matching unused code consumed and reports rows
-- affected (1 = accepted, 0 = unknown or already used). The UPDATE-with-
-- guard is atomic, so two concurrent attempts with the same code can't
-- both succeed.
UPDATE totp_recovery_codes
SET used_at = NOW()
WHERE user_id = $1 AND code_hash = $2 AND used_at IS NULL;

-- name: CountUnusedTOTPRecoveryCodes :one
SELECT count(*) FROM totp_recovery_codes
WHERE user_id = $1 AND used_at IS NULL;
