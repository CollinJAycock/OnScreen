// Package secretseal seals the per-row secrets that live in their own columns
// (users.totp_secret, webhook_endpoints.secret,
// user_scrobble.listenbrainz_token) bound to the slot they were written for.
//
// These columns used to hold a bare AES-GCM ciphertext with no associated
// data. Such a ciphertext opens wherever it is pasted, so anyone who can
// write the database (a restored dump, a SQL injection, an admin with a
// backup) could move one into a slot whose plaintext is echoed back or used
// on their behalf. Sealing with associated data that names the column and the
// row makes a relocated value fail to authenticate instead.
//
// The envelope is a sentinel prefix plus an [auth.Encryptor.EncryptContext]
// ciphertext. Reads are prefix-dispatched: a value without the prefix is a
// legacy no-AAD ciphertext and still opens, so rows written before the change
// keep working. [UpgradeLegacy] re-seals those at startup, and rotate-key
// writes every value it touches in the bound form.
package secretseal

import (
	"context"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/onscreen/onscreen/internal/auth"
)

// Prefix marks a value sealed by [Seal]. Standard base64 never contains ':',
// so it can't collide with a legacy ciphertext. It is a persisted format
// marker: it only changes alongside a re-seal of every row.
const Prefix = "aad1:"

// TOTPContext is the associated data for users.totp_secret.
func TOTPContext(userID uuid.UUID) string { return "users.totp_secret:" + userID.String() }

// WebhookContext is the associated data for webhook_endpoints.secret.
func WebhookContext(endpointID uuid.UUID) string {
	return "webhook_endpoints.secret:" + endpointID.String()
}

// ListenBrainzContext is the associated data for
// user_scrobble.listenbrainz_token. It has the same shape as the Last.fm and
// Trakt credentials' scrobble.CredentialContext.
func ListenBrainzContext(userID uuid.UUID) string {
	return "user_scrobble.listenbrainz_token:" + userID.String()
}

// Seal encrypts plaintext bound to context and returns the stored form.
func Seal(enc *auth.Encryptor, plaintext, context string) (string, error) {
	if enc == nil {
		return "", errNoEncryptor
	}
	ct, err := enc.EncryptContext(plaintext, context)
	if err != nil {
		return "", err
	}
	return Prefix + ct, nil
}

// Open decrypts a stored value. A prefixed value must have been sealed for
// context; an unprefixed one is a legacy no-AAD ciphertext.
func Open(enc *auth.Encryptor, stored, context string) (string, error) {
	if enc == nil {
		return "", errNoEncryptor
	}
	if ct, ok := strings.CutPrefix(stored, Prefix); ok {
		return enc.DecryptContext(ct, context)
	}
	return enc.Decrypt(stored)
}

// IsSealed reports whether stored is in the bound form.
func IsSealed(stored string) bool { return strings.HasPrefix(stored, Prefix) }

// Column describes one sealed column: the table, its row key, the secret
// column and the context a row's value is bound to. Every field is a
// constant, never input, so the names are safe to splice into SQL.
type Column struct {
	Table   string
	IDCol   string
	Col     string
	Context func(uuid.UUID) string
}

// Name is "table.column", for logs and reports.
func (c Column) Name() string { return c.Table + "." + c.Col }

// SelectSQL lists every row with a stored value: ($id, $value).
func (c Column) SelectSQL() string {
	return fmt.Sprintf(`SELECT %[1]s, %[2]s FROM %[3]s WHERE %[2]s IS NOT NULL AND %[2]s <> ''`,
		c.IDCol, c.Col, c.Table)
}

// legacySelectSQL lists only rows still in the legacy form.
func (c Column) legacySelectSQL() string {
	return fmt.Sprintf(`SELECT %[1]s, %[2]s FROM %[3]s WHERE %[2]s IS NOT NULL AND %[2]s <> '' AND %[2]s NOT LIKE '%[4]s%%'`,
		c.IDCol, c.Col, c.Table, Prefix)
}

// SwapSQL replaces a row's value only if it still holds the one that was
// read: ($1 new, $2 id, $3 old). A concurrent change (another replica's
// upgrade, a user re-enrolling 2FA) wins, and the row is left alone.
func (c Column) SwapSQL() string {
	return fmt.Sprintf(`UPDATE %[1]s SET %[2]s = $1 WHERE %[3]s = $2 AND %[2]s = $3`,
		c.Table, c.Col, c.IDCol)
}

// Columns lists every column this package seals.
var Columns = []Column{
	{Table: "users", IDCol: "id", Col: "totp_secret", Context: TOTPContext},
	{Table: "webhook_endpoints", IDCol: "id", Col: "secret", Context: WebhookContext},
	{Table: "user_scrobble", IDCol: "user_id", Col: "listenbrainz_token", Context: ListenBrainzContext},
}

// DB is what UpgradeLegacy needs: a pool or a transaction.
type DB interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// Row is one stored value.
type Row struct {
	ID    uuid.UUID
	Value string
}

// ReadRows runs sql, which must yield (uuid, text), and collects the rows.
func ReadRows(ctx context.Context, db DB, sql string) ([]Row, error) {
	q, err := db.Query(ctx, sql)
	if err != nil {
		return nil, fmt.Errorf("select: %w", err)
	}
	defer q.Close()
	var rows []Row
	for q.Next() {
		var r Row
		if err := q.Scan(&r.ID, &r.Value); err != nil {
			return nil, fmt.Errorf("scan: %w", err)
		}
		rows = append(rows, r)
	}
	if err := q.Err(); err != nil {
		return nil, fmt.Errorf("iterate: %w", err)
	}
	return rows, nil
}

// Result counts what UpgradeLegacy did to one column.
type Result struct {
	Column string
	// Upgraded rows were re-sealed in the bound form.
	Upgraded int
	// Undecryptable rows didn't open with the current key (SECRET_KEY was
	// changed without rotate-key, or the value is corrupt). They are left
	// as they are: the server can't use them either way.
	Undecryptable int
	// Raced rows changed between the read and the write; the newer value
	// stands.
	Raced int
}

// UpgradeLegacy re-seals every legacy value in [Columns] in the bound form,
// using the current key. It is idempotent (only unprefixed rows are read)
// and safe to run on several replicas at once (each write is a
// compare-and-swap). It stops at the first database error; the rows done by
// then stay done.
func UpgradeLegacy(ctx context.Context, db DB, enc *auth.Encryptor) ([]Result, error) {
	if enc == nil {
		return nil, errNoEncryptor
	}
	out := make([]Result, 0, len(Columns))
	for _, c := range Columns {
		res := Result{Column: c.Name()}
		rows, err := ReadRows(ctx, db, c.legacySelectSQL())
		if err != nil {
			return out, fmt.Errorf("%s: %w", c.Name(), err)
		}
		for _, r := range rows {
			plain, err := enc.Decrypt(r.Value)
			if err != nil {
				res.Undecryptable++
				continue
			}
			sealed, err := Seal(enc, plain, c.Context(r.ID))
			if err != nil {
				return out, fmt.Errorf("%s: seal %s: %w", c.Name(), r.ID, err)
			}
			tag, err := db.Exec(ctx, c.SwapSQL(), sealed, r.ID, r.Value)
			if err != nil {
				return out, fmt.Errorf("%s: update %s: %w", c.Name(), r.ID, err)
			}
			if tag.RowsAffected() == 0 {
				res.Raced++
				continue
			}
			res.Upgraded++
		}
		out = append(out, res)
	}
	return out, nil
}

type constErr string

func (e constErr) Error() string { return string(e) }

const errNoEncryptor = constErr("secretseal: no encryptor configured")
