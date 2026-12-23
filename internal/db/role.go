package db

import (
	"context"
	"log/slog"

	"github.com/jackc/pgx/v5"
)

// rowQuerier is the part of pgxpool.Pool that IsSuperuser needs.
type rowQuerier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// IsSuperuser reports whether the connection's role is a Postgres superuser.
func IsSuperuser(ctx context.Context, q rowQuerier) (bool, error) {
	var super bool
	err := q.QueryRow(ctx, `SELECT current_setting('is_superuser') = 'on'`).Scan(&super)
	return super, err
}

// WarnIfSuperuser logs a warning when OnScreen connects as a Postgres
// superuser. It needs no more than a role that owns its database; as a
// superuser, an SQL injection or a crafted backup could run commands on the
// database host (COPY ... TO PROGRAM). Installs created before v3.3 are set up
// that way and keep working, so this only says so. A failed check is not worth
// a word in the log above debug: the server's own queries will tell.
func WarnIfSuperuser(ctx context.Context, q rowQuerier, logger *slog.Logger) {
	super, err := IsSuperuser(ctx, q)
	if err != nil {
		logger.DebugContext(ctx, "database role check failed", "err", err)
		return
	}
	if super {
		logger.WarnContext(ctx, "OnScreen connects to Postgres as a superuser, which it doesn't need; "+
			"see \"Run as an ordinary database role\" in docs/deployment.md")
	}
}
