// Command rotate-key re-encrypts every at-rest secret from an old SECRET_KEY to
// a new one, so rotating SECRET_KEY isn't destructive.
//
// OnScreen encrypts a handful of values at rest with AES-256-GCM derived from
// SECRET_KEY: secret-bearing server_settings (TMDB/TVDB/arr/OpenSubtitles/OIDC/
// SAML/LDAP/SMTP/storage/TLS — stored with an `encv1:` prefix), webhook signing
// secrets (webhook_endpoints.secret), per-user TOTP secrets
// (users.totp_secret), *arr API keys, ListenBrainz tokens, and notification
// agent credentials (notification_agents.secret). Rotating SECRET_KEY without re-encrypting these orphans
// them: the new key can't decrypt them, webhook delivery refuses to send
// unsigned, and 2FA logins break.
//
// This tool decrypts each value with the OLD key and re-encrypts with the NEW
// key, in a single transaction. It's a DRY RUN by default — pass -apply to
// commit. Values that don't decrypt with the old key are left untouched and
// reported (so a wrong old key shows "rotated=0" rather than corrupting data).
//
// Usage:
//
//	OLD_SECRET_KEY=<current> SECRET_KEY=<new> DATABASE_URL=<dsn> rotate-key        # dry run
//	OLD_SECRET_KEY=<current> SECRET_KEY=<new> DATABASE_URL=<dsn> rotate-key -apply # commit
//	... rotate-key -apply -revoke-sessions # also end every sign-in and API key
//
// Run it with the server stopped (or in a maintenance window): after rotation,
// every PASETO access, asset and stream token and HLS segment token signed by
// the old key is invalid. Refresh tokens and API keys are NOT: they are plain
// SHA-256 hashes, so sessions refresh under the new key and keys keep working.
// When the old key leaked, anything minted with it (a forged admin's API key,
// a refresh session from a claimed pairing code) survives a plain rotation;
// -revoke-sessions deletes every sign-in and API key and bumps every session
// epoch in the same transaction. It is opt-in because it signs every user out
// and breaks every integration's API key.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/arrcrypt"
	"github.com/onscreen/onscreen/internal/auth"
	"github.com/onscreen/onscreen/internal/domain/settings"
	"github.com/onscreen/onscreen/internal/notifyagents"
	"github.com/onscreen/onscreen/internal/scrobble"
)

// encPrefix must match internal/domain/settings.encPrefix — the sentinel that
// marks an encrypted server_settings value. It's a persisted on-disk format
// marker, so it only changes alongside a migration.
const encPrefix = "encv1:"

// encPrefixV2 is the current settings envelope: AES-GCM with the settings KEY
// NAME as associated data, so a ciphertext only decrypts in the row it was
// written for. Rotation is also the upgrade path — every settings row this
// tool rewrites comes out as v2 regardless of which envelope it went in as.
const encPrefixV2 = "encv2:"

func main() {
	var apply, revoke bool
	var oldKey, newKey, dsn string
	flag.BoolVar(&apply, "apply", false, "commit the rotation (default: dry run)")
	flag.BoolVar(&revoke, "revoke-sessions", false,
		"also delete every sign-in (refresh session) and API key and bump every session epoch, in the same transaction: "+
			"use when the old key leaked (signs everyone out; integrations need new API keys)")
	flag.StringVar(&oldKey, "old-key", os.Getenv("OLD_SECRET_KEY"), "current SECRET_KEY (or OLD_SECRET_KEY env)")
	flag.StringVar(&newKey, "new-key", os.Getenv("SECRET_KEY"), "new SECRET_KEY (or SECRET_KEY env)")
	flag.StringVar(&dsn, "database-url", os.Getenv("DATABASE_URL"), "PostgreSQL DSN (or DATABASE_URL env)")
	flag.Parse()

	if oldKey == "" || newKey == "" || dsn == "" {
		fmt.Fprintln(os.Stderr, "rotate-key: re-encrypt at-rest secrets old SECRET_KEY -> new SECRET_KEY")
		fmt.Fprintln(os.Stderr, "  set OLD_SECRET_KEY, SECRET_KEY, DATABASE_URL (or pass -old-key/-new-key/-database-url)")
		fmt.Fprintln(os.Stderr, "  dry run by default; pass -apply to commit")
		fmt.Fprintln(os.Stderr, "  -revoke-sessions also ends every sign-in and API key (use when the old key leaked)")
		os.Exit(2)
	}
	if oldKey == newKey {
		fmt.Fprintln(os.Stderr, "rotate-key: old and new keys are identical — nothing to do")
		os.Exit(2)
	}

	oldEnc, err := auth.NewEncryptor(auth.DeriveKey32(oldKey))
	if err != nil {
		fatal("invalid old key: %v", err)
	}
	newEnc, err := auth.NewEncryptor(auth.DeriveKey32(newKey))
	if err != nil {
		fatal("invalid new key: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		fatal("connect db: %v", err)
	}
	defer pool.Close()

	tx, err := pool.Begin(ctx)
	if err != nil {
		fatal("begin tx: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() // no-op after a successful Commit

	jobs := []struct {
		name string
		fn   func(context.Context, pgx.Tx, *auth.Encryptor, *auth.Encryptor) (rotated, skipped int, err error)
	}{
		{"server_settings", rotateSettings},
		{"webhook_endpoints.secret", rotateWebhookSecrets},
		{"users.totp_secret", rotateTOTPSecrets},
		{"user_scrobble.listenbrainz_token", rotateScrobbleTokens},
		{"user_scrobble.lastfm_session_key", rotateScrobbleCredential(scrobble.ColumnLastFMSessionKey)},
		{"user_scrobble.trakt_access_token", rotateScrobbleCredential(scrobble.ColumnTraktAccessToken)},
		{"user_scrobble.trakt_refresh_token", rotateScrobbleCredential(scrobble.ColumnTraktRefreshToken)},
		{"arr_services.api_key", rotateArrAPIKeys},
		{"notification_agents.secret", rotateNotificationAgentSecrets},
	}

	var totalRot, totalSkip int
	for _, j := range jobs {
		rot, skip, err := j.fn(ctx, tx, oldEnc, newEnc)
		if err != nil {
			fatal("%s: %v", j.name, err)
		}
		fmt.Printf("  %-34s rotated=%-4d skipped=%d\n", j.name, rot, skip)
		totalRot += rot
		totalSkip += skip
	}

	var revoked revokeCounts
	if revoke {
		revoked, err = revokeCredentials(ctx, tx)
		if err != nil {
			fatal("revoke sessions: %v", err)
		}
		fmt.Printf("  %-34s %d\n", "users.session_epoch bumped", revoked.epochsBumped)
		fmt.Printf("  %-34s %d\n", "sessions deleted", revoked.sessionsDeleted)
		fmt.Printf("  %-34s %d\n", "api_keys deleted", revoked.apiKeysDeleted)
	}

	if apply {
		if err := tx.Commit(ctx); err != nil {
			fatal("commit: %v", err)
		}
		fmt.Printf("APPLIED: re-encrypted %d secret(s); %d skipped (not decryptable with the old key).\n", totalRot, totalSkip)
		if totalRot == 0 {
			fmt.Println("note: nothing was rotated — double-check OLD_SECRET_KEY is the key currently in use.")
		}
		if revoke {
			fmt.Printf("REVOKED: %d sign-in(s) and %d API key(s) deleted; every user signs in again.\n",
				revoked.sessionsDeleted, revoked.apiKeysDeleted)
		} else {
			fmt.Println("note: sign-ins and API keys were kept. If the old key leaked, re-run with -revoke-sessions (see docs/key-rotation.md).")
		}
		return
	}
	fmt.Printf("DRY RUN: would re-encrypt %d secret(s); %d skipped. Re-run with -apply to commit.\n", totalRot, totalSkip)
	if totalRot == 0 && totalSkip > 0 {
		fmt.Println("note: every value was skipped — OLD_SECRET_KEY is probably not the key currently in use.")
	}
}

// reEncrypt decrypts stored with oldEnc and re-encrypts with newEnc. Used for
// the raw, prefix-less columns (webhook secrets, TOTP secrets, scrobble
// tokens). ok=false means the old key couldn't decrypt it (wrong key, already
// rotated, or plaintext) — the caller skips it.
func reEncrypt(oldEnc, newEnc *auth.Encryptor, stored string) (out string, ok bool) {
	plain, err := oldEnc.Decrypt(stored)
	if err != nil {
		return "", false
	}
	reEnc, err := newEnc.Encrypt(plain)
	if err != nil {
		return "", false
	}
	return reEnc, true
}

// reEncryptSetting decrypts a server_settings value under whichever envelope it
// carries and re-encrypts it as v2, binding the key name as associated data.
// This is what upgrades a legacy v1 row: rotation rewrites it in the current
// format rather than preserving the weaker one.
func reEncryptSetting(oldEnc, newEnc *auth.Encryptor, key, stored string) (out string, ok bool) {
	var (
		plain string
		err   error
	)
	switch {
	case strings.HasPrefix(stored, encPrefixV2):
		plain, err = oldEnc.DecryptContext(strings.TrimPrefix(stored, encPrefixV2), key)
	case strings.HasPrefix(stored, encPrefix):
		// A v1 value is only genuine on a secret-bearing key. On any other
		// key it is a no-AAD ciphertext (TOTP, webhook secret) pasted into a
		// plain setting; upgrading it would bind it to that key as v2, which
		// the server decrypts and echoes back.
		if !settings.IsSecretKey(key) {
			return "", false
		}
		plain, err = oldEnc.Decrypt(strings.TrimPrefix(stored, encPrefix))
	default:
		return "", false
	}
	if err != nil {
		return "", false
	}
	reEnc, err := newEnc.EncryptContext(plain, key)
	if err != nil {
		return "", false
	}
	return encPrefixV2 + reEnc, true
}

// rotateSettings re-encrypts every encv1:-prefixed server_settings value. Keyed
// on the prefix rather than a hardcoded key list, so it stays correct if new
// secret-bearing settings are added later.
func rotateSettings(ctx context.Context, tx pgx.Tx, oldEnc, newEnc *auth.Encryptor) (int, int, error) {
	type row struct{ key, value string }
	var rows []row
	q, err := tx.Query(ctx,
		`SELECT key, value FROM server_settings WHERE value LIKE $1 OR value LIKE $2`,
		encPrefix+"%", encPrefixV2+"%")
	if err != nil {
		return 0, 0, fmt.Errorf("select: %w", err)
	}
	for q.Next() {
		var r row
		if err := q.Scan(&r.key, &r.value); err != nil {
			q.Close()
			return 0, 0, fmt.Errorf("scan: %w", err)
		}
		rows = append(rows, r)
	}
	q.Close()
	if err := q.Err(); err != nil {
		return 0, 0, fmt.Errorf("iterate: %w", err)
	}

	var rotated, skipped int
	for _, r := range rows {
		out, ok := reEncryptSetting(oldEnc, newEnc, r.key, r.value)
		if !ok {
			skipped++
			continue
		}
		if _, err := tx.Exec(ctx, `UPDATE server_settings SET value = $1 WHERE key = $2`, out, r.key); err != nil {
			return 0, 0, fmt.Errorf("update %q: %w", r.key, err)
		}
		rotated++
	}
	return rotated, skipped, nil
}

// rotateWebhookSecrets re-encrypts webhook_endpoints.secret (raw base64, no
// prefix).
func rotateWebhookSecrets(ctx context.Context, tx pgx.Tx, oldEnc, newEnc *auth.Encryptor) (int, int, error) {
	return rotateRawColumn(ctx, tx, oldEnc, newEnc,
		`SELECT id::text, secret FROM webhook_endpoints WHERE secret IS NOT NULL AND secret <> ''`,
		`UPDATE webhook_endpoints SET secret = $1 WHERE id = $2::uuid`)
}

// rotateTOTPSecrets re-encrypts users.totp_secret (raw base64, no prefix).
func rotateTOTPSecrets(ctx context.Context, tx pgx.Tx, oldEnc, newEnc *auth.Encryptor) (int, int, error) {
	return rotateRawColumn(ctx, tx, oldEnc, newEnc,
		`SELECT id::text, totp_secret FROM users WHERE totp_secret IS NOT NULL AND totp_secret <> ''`,
		`UPDATE users SET totp_secret = $1 WHERE id = $2::uuid`)
}

// rotateScrobbleTokens re-encrypts user_scrobble.listenbrainz_token (raw
// base64, no prefix).
//
// This sink was MISSING from the job list. Every other at-rest secret was
// rotated, so a documented SECRET_KEY rotation looked completely successful
// while silently orphaning every user's ListenBrainz token — undecryptable
// afterwards, with no error surfaced until scrobbling quietly stopped working.
func rotateScrobbleTokens(ctx context.Context, tx pgx.Tx, oldEnc, newEnc *auth.Encryptor) (int, int, error) {
	return rotateRawColumn(ctx, tx, oldEnc, newEnc,
		`SELECT user_id::text, listenbrainz_token FROM user_scrobble WHERE listenbrainz_token IS NOT NULL AND listenbrainz_token <> ''`,
		`UPDATE user_scrobble SET listenbrainz_token = $1 WHERE user_id = $2::uuid`)
}

// reSealScrobbleCredential re-seals one Last.fm / Trakt credential. Unlike
// the ListenBrainz token these are bound to their column and user
// (scrobble.CredentialContext). ok=false leaves the row alone: it didn't open
// with the old key (wrong key, or sealed for another slot).
func reSealScrobbleCredential(oldEnc, newEnc *auth.Encryptor, column string, userID uuid.UUID, stored string) (out string, ok bool) {
	plain, err := oldEnc.DecryptContext(stored, scrobble.CredentialContext(column, userID))
	if err != nil {
		return "", false
	}
	sealed, err := newEnc.EncryptContext(plain, scrobble.CredentialContext(column, userID))
	if err != nil {
		return "", false
	}
	return sealed, true
}

// rotateScrobbleCredential re-seals one bound user_scrobble column. column is
// one of scrobble.BoundColumns, never input, so it is safe to splice into SQL.
func rotateScrobbleCredential(column string) func(context.Context, pgx.Tx, *auth.Encryptor, *auth.Encryptor) (int, int, error) {
	return func(ctx context.Context, tx pgx.Tx, oldEnc, newEnc *auth.Encryptor) (int, int, error) {
		type row struct {
			userID uuid.UUID
			secret string
		}
		var rows []row
		q, err := tx.Query(ctx, fmt.Sprintf(
			`SELECT user_id, %[1]s FROM user_scrobble WHERE %[1]s IS NOT NULL AND %[1]s <> ''`, column))
		if err != nil {
			return 0, 0, fmt.Errorf("select: %w", err)
		}
		for q.Next() {
			var r row
			if err := q.Scan(&r.userID, &r.secret); err != nil {
				q.Close()
				return 0, 0, fmt.Errorf("scan: %w", err)
			}
			rows = append(rows, r)
		}
		q.Close()
		if err := q.Err(); err != nil {
			return 0, 0, fmt.Errorf("iterate: %w", err)
		}

		var rotated, skipped int
		for _, r := range rows {
			sealed, ok := reSealScrobbleCredential(oldEnc, newEnc, column, r.userID, r.secret)
			if !ok {
				skipped++
				continue
			}
			if _, err := tx.Exec(ctx, fmt.Sprintf(
				`UPDATE user_scrobble SET %s = $1 WHERE user_id = $2`, column), sealed, r.userID); err != nil {
				return rotated, skipped, fmt.Errorf("update %s: %w", r.userID, err)
			}
			rotated++
		}
		return rotated, skipped, nil
	}
}

// rotateArrAPIKeys re-seals arr_services.api_key. Unlike the raw columns this
// one is prefixed AND bound to its row id as associated data, so it needs its
// own pass: the id is both the AAD and the WHERE key.
//
// This is also the upgrade path for rows predating at-rest encryption. Those
// are stored as plaintext with no sentinel, so there is nothing to decrypt —
// arrcrypt.Open hands them back unchanged and we seal them with the new key.
// That means a rotation run converts a legacy database in one pass, and a row
// already sealed with the new key is a no-op rather than a double-encrypt.
func rotateArrAPIKeys(ctx context.Context, tx pgx.Tx, oldEnc, newEnc *auth.Encryptor) (int, int, error) {
	type row struct {
		id     uuid.UUID
		apiKey string
	}
	var rows []row
	q, err := tx.Query(ctx,
		`SELECT id, api_key FROM arr_services WHERE api_key <> ''`)
	if err != nil {
		return 0, 0, fmt.Errorf("select: %w", err)
	}
	for q.Next() {
		var r row
		if err := q.Scan(&r.id, &r.apiKey); err != nil {
			q.Close()
			return 0, 0, fmt.Errorf("scan: %w", err)
		}
		rows = append(rows, r)
	}
	q.Close()
	if err := q.Err(); err != nil {
		return 0, 0, fmt.Errorf("iterate: %w", err)
	}

	var rotated, skipped int
	for _, r := range rows {
		plain, oerr := arrcrypt.Open(oldEnc, r.id, r.apiKey)
		if oerr != nil {
			// Wrong old key or a corrupted ciphertext. Leave it alone and
			// report, so a mistyped -old-key shows up as skips instead of
			// destroying credentials.
			skipped++
			continue
		}
		sealed, serr := arrcrypt.Seal(newEnc, r.id, plain)
		if serr != nil {
			return rotated, skipped, fmt.Errorf("seal %s: %w", r.id, serr)
		}
		if sealed == r.apiKey {
			skipped++
			continue
		}
		if _, err := tx.Exec(ctx,
			`UPDATE arr_services SET api_key = $1 WHERE id = $2`, sealed, r.id); err != nil {
			return rotated, skipped, fmt.Errorf("update %s: %w", r.id, err)
		}
		rotated++
	}
	return rotated, skipped, nil
}

// reEncryptAgentSecret re-seals one notification agent credential. Like the
// *arr keys it's bound to its row id (notifyagents.SecretContext), so the id is
// both the associated data and the WHERE key. ok=false leaves the row alone:
// it didn't open with the old key (wrong key, or sealed for another row).
func reEncryptAgentSecret(oldEnc, newEnc *auth.Encryptor, id uuid.UUID, stored string) (out string, ok bool) {
	plain, err := oldEnc.DecryptContext(stored, notifyagents.SecretContext(id))
	if err != nil {
		return "", false
	}
	sealed, err := newEnc.EncryptContext(plain, notifyagents.SecretContext(id))
	if err != nil {
		return "", false
	}
	return sealed, true
}

// rotateNotificationAgentSecrets re-seals notification_agents.secret (Discord
// webhook URL, Telegram bot token, ntfy/Gotify tokens).
func rotateNotificationAgentSecrets(ctx context.Context, tx pgx.Tx, oldEnc, newEnc *auth.Encryptor) (int, int, error) {
	type row struct {
		id     uuid.UUID
		secret string
	}
	var rows []row
	q, err := tx.Query(ctx,
		`SELECT id, secret FROM notification_agents WHERE secret IS NOT NULL AND secret <> ''`)
	if err != nil {
		return 0, 0, fmt.Errorf("select: %w", err)
	}
	for q.Next() {
		var r row
		if err := q.Scan(&r.id, &r.secret); err != nil {
			q.Close()
			return 0, 0, fmt.Errorf("scan: %w", err)
		}
		rows = append(rows, r)
	}
	q.Close()
	if err := q.Err(); err != nil {
		return 0, 0, fmt.Errorf("iterate: %w", err)
	}

	var rotated, skipped int
	for _, r := range rows {
		sealed, ok := reEncryptAgentSecret(oldEnc, newEnc, r.id, r.secret)
		if !ok {
			skipped++
			continue
		}
		if _, err := tx.Exec(ctx,
			`UPDATE notification_agents SET secret = $1 WHERE id = $2`, sealed, r.id); err != nil {
			return rotated, skipped, fmt.Errorf("update %s: %w", r.id, err)
		}
		rotated++
	}
	return rotated, skipped, nil
}

// rotateRawColumn rotates a (id, secret) result set where secret is a raw
// base64 AES-GCM blob (no encv1: prefix). selectSQL must yield two text columns
// (id, secret); updateSQL takes ($1=new secret, $2=id).
func rotateRawColumn(ctx context.Context, tx pgx.Tx, oldEnc, newEnc *auth.Encryptor, selectSQL, updateSQL string) (int, int, error) {
	type row struct{ id, secret string }
	var rows []row
	q, err := tx.Query(ctx, selectSQL)
	if err != nil {
		return 0, 0, fmt.Errorf("select: %w", err)
	}
	for q.Next() {
		var r row
		if err := q.Scan(&r.id, &r.secret); err != nil {
			q.Close()
			return 0, 0, fmt.Errorf("scan: %w", err)
		}
		rows = append(rows, r)
	}
	q.Close()
	if err := q.Err(); err != nil {
		return 0, 0, fmt.Errorf("iterate: %w", err)
	}

	var rotated, skipped int
	for _, r := range rows {
		out, ok := reEncrypt(oldEnc, newEnc, r.secret)
		if !ok {
			skipped++
			continue
		}
		if _, err := tx.Exec(ctx, updateSQL, out, r.id); err != nil {
			return 0, 0, fmt.Errorf("update %s: %w", r.id, err)
		}
		rotated++
	}
	return rotated, skipped, nil
}

// revokeCounts is what revokeCredentials changed.
type revokeCounts struct {
	epochsBumped    int64
	sessionsDeleted int64
	apiKeysDeleted  int64
}

// revokeCredentials ends every credential a new SECRET_KEY doesn't end by
// itself, inside the rotation's transaction: refresh sessions and API keys
// are unkeyed SHA-256 hashes and stay valid under any key, so both tables are
// emptied, and every session epoch is bumped so a token that somehow still
// validates (a server not yet restarted on the new key) is refused too. In a
// dry run the transaction rolls back and only the counts are reported.
func revokeCredentials(ctx context.Context, tx pgx.Tx) (revokeCounts, error) {
	var c revokeCounts
	tag, err := tx.Exec(ctx, `UPDATE users SET session_epoch = session_epoch + 1, updated_at = NOW()`)
	if err != nil {
		return c, fmt.Errorf("bump session epochs: %w", err)
	}
	c.epochsBumped = tag.RowsAffected()
	if tag, err = tx.Exec(ctx, `DELETE FROM sessions`); err != nil {
		return c, fmt.Errorf("delete sessions: %w", err)
	}
	c.sessionsDeleted = tag.RowsAffected()
	if tag, err = tx.Exec(ctx, `DELETE FROM api_keys`); err != nil {
		return c, fmt.Errorf("delete api keys: %w", err)
	}
	c.apiKeysDeleted = tag.RowsAffected()
	return c, nil
}

func fatal(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "rotate-key: "+format+"\n", args...)
	os.Exit(1)
}
