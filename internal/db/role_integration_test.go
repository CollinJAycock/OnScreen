//go:build integration

package db_test

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pressly/goose/v3"

	"github.com/onscreen/onscreen/internal/db"
	"github.com/onscreen/onscreen/internal/db/migrations"
	"github.com/onscreen/onscreen/internal/testdb"
)

// assertOrdinaryRole checks that pool's role can't reach past its database,
// and owns all of it.
func assertOrdinaryRole(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	ctx := context.Background()

	if super, err := db.IsSuperuser(ctx, pool); err != nil || super {
		t.Errorf("IsSuperuser = %v, %v; want false", super, err)
	}
	for _, stmt := range []string{
		`COPY (SELECT 1) TO PROGRAM 'cat'`,
		`SELECT pg_read_file('postgresql.conf')`,
		`CREATE ROLE intruder SUPERUSER`,
		`ALTER SYSTEM SET log_statement = 'all'`,
	} {
		var pgErr *pgconn.PgError
		if _, err := pool.Exec(ctx, stmt); !errors.As(err, &pgErr) || pgErr.Code != "42501" {
			t.Errorf("%s: got %v, want insufficient_privilege (42501)", stmt, err)
		}
	}

	var foreign int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM pg_class c
		WHERE c.relnamespace = 'public'::regnamespace AND c.relkind IN ('r','p','v','m','S','f')
		  AND pg_get_userbyid(c.relowner) <> current_user`).Scan(&foreign); err != nil {
		t.Fatal(err)
	}
	if foreign != 0 {
		t.Errorf("%d relations not owned by the app role", foreign)
	}
}

// TestAppRole_NewInstall_Integration: init-app-role.sql (which testdb runs)
// leaves an ordinary role that every migration has just run as.
func TestAppRole_NewInstall_Integration(t *testing.T) {
	assertOrdinaryRole(t, testdb.New(t))
}

// TestAppRole_Converted_Integration: convert-app-role.sql turns an existing
// install's superuser into an ordinary role with the same name and password,
// keeps the data, and leaves it able to run migrations.
func TestAppRole_Converted_Integration(t *testing.T) {
	ctx := context.Background()
	pool, dsn := testdb.NewConvertedWithDSN(t, func(old *pgxpool.Pool) {
		if super, err := db.IsSuperuser(ctx, old); err != nil || !super {
			t.Fatalf("before converting: IsSuperuser = %v, %v; want true", super, err)
		}
		if _, err := old.Exec(ctx, `INSERT INTO server_settings (key, value) VALUES ('role_sentinel', '"kept"')`); err != nil {
			t.Fatal(err)
		}
	})
	assertOrdinaryRole(t, pool)

	var got string
	if err := pool.QueryRow(ctx, `SELECT value FROM server_settings WHERE key = 'role_sentinel'`).Scan(&got); err != nil || got != `"kept"` {
		t.Errorf("sentinel = %q, %v", got, err)
	}

	// Dropping and rebuilding recent schema needs ownership of all of it.
	conn, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	goose.SetBaseFS(migrations.FS)
	if err := goose.SetDialect("postgres"); err != nil {
		t.Fatal(err)
	}
	if err := goose.DownToContext(ctx, conn, ".", 60); err != nil {
		t.Fatalf("migrate down: %v", err)
	}
	if err := goose.UpContext(ctx, conn, "."); err != nil {
		t.Fatalf("migrate up: %v", err)
	}
}
