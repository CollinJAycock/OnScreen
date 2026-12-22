//go:build integration

// Package testdb spins up a real PostgreSQL testcontainer, runs all goose
// migrations, and returns a pgxpool.Pool for integration tests.
//
// Usage:
//
//	func TestSomething(t *testing.T) {
//	    pool := testdb.New(t)
//	    q := gen.New(pool)
//	    // ... use q as you would in production
//	}
//
// Each call creates a fresh database — tests are fully isolated. The container
// is torn down by t.Cleanup when the test finishes.
//
// A package with many such tests can share one container instead: a Cluster
// starts it and migrates a template database once, and each Cluster.NewDB is
// a fresh copy of that template (CREATE DATABASE … TEMPLATE), as isolated as
// a new container but without the container start and the migration run.
//
// Build-tagged `integration` because the only callers are *_integration_test.go
// files that share the same tag, and tagging here keeps the transitive
// testcontainers → docker dependency off the production build graph (and out
// of govulncheck's reach for non-test scans).
package testdb

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pressly/goose/v3"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"

	_ "github.com/jackc/pgx/v5/stdlib" // goose needs the stdlib driver

	"github.com/onscreen/onscreen/internal/db/migrations"
)

// templateDB is the database the container starts with; a Cluster migrates
// it and clones it.
const templateDB = "onscreen_test"

// New starts a PostgreSQL container, runs all migrations, and returns a pool.
// The container is terminated and the pool closed via t.Cleanup.
func New(t *testing.T) *pgxpool.Pool {
	t.Helper()
	pool, _ := NewWithDSN(t)
	return pool
}

// NewWithDSN is the same as New but also returns the connection string so
// tests that need to invoke external tooling (pg_dump, pg_restore, goose)
// against the same database can do so.
func NewWithDSN(t *testing.T) (*pgxpool.Pool, string) {
	t.Helper()

	ctx := context.Background()

	container, connStr, err := startContainer(ctx)
	if container != nil {
		t.Cleanup(func() {
			if err := container.Terminate(ctx); err != nil {
				t.Logf("testdb: terminate container: %v", err)
			}
		})
	}
	if err != nil {
		t.Fatalf("testdb: %v", err)
	}

	// Run goose migrations.
	if err := runMigrations(connStr); err != nil {
		t.Fatalf("testdb: migrations: %v", err)
	}

	// Open pgxpool.
	pool, err := pgxpool.New(ctx, connStr)
	if err != nil {
		t.Fatalf("testdb: open pool: %v", err)
	}
	t.Cleanup(pool.Close)

	return pool, connStr
}

// startContainer starts a PostgreSQL container and returns its connection
// string. The container is returned (for Terminate) even with an error
// after it started.
func startContainer(ctx context.Context) (*postgres.PostgresContainer, string, error) {
	container, err := postgres.RunContainer(ctx,
		testcontainers.WithImage("pgvector/pgvector:pg16"),
		postgres.WithDatabase(templateDB),
		postgres.WithUsername("onscreen"),
		postgres.WithPassword("onscreen"),
		testcontainers.WithWaitStrategy(
			wait.ForLog("database system is ready to accept connections").
				WithOccurrence(2).
				WithStartupTimeout(60*time.Second),
		),
	)
	if err != nil {
		return container, "", fmt.Errorf("start container: %w", err)
	}
	connStr, err := container.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		return container, "", fmt.Errorf("connection string: %w", err)
	}
	return container, connStr, nil
}

// Cluster is one PostgreSQL container with every migration applied to its
// template database. NewDB hands out fresh copies of it.
type Cluster struct {
	container *postgres.PostgresContainer
	connStr   string        // the template database
	admin     *pgxpool.Pool // the maintenance database, for CREATE DATABASE
	seq       atomic.Int64
}

// StartCluster starts the container and migrates the template database.
// Close terminates it.
func StartCluster(ctx context.Context) (*Cluster, error) {
	container, connStr, err := startContainer(ctx)
	c := &Cluster{container: container, connStr: connStr}
	if err != nil {
		c.Close()
		return nil, err
	}
	if err := runMigrations(connStr); err != nil {
		c.Close()
		return nil, fmt.Errorf("migrations: %w", err)
	}
	adminDSN, err := withDatabase(connStr, "postgres")
	if err != nil {
		c.Close()
		return nil, err
	}
	if c.admin, err = pgxpool.New(ctx, adminDSN); err != nil {
		c.Close()
		return nil, fmt.Errorf("open admin pool: %w", err)
	}
	return c, nil
}

// NewDB creates a database copied from the migrated template and returns a
// pool on it and its connection string. Nothing else touches it; the pool
// is the caller's to close (Close terminates the container regardless).
func (c *Cluster) NewDB(ctx context.Context) (*pgxpool.Pool, string, error) {
	name := fmt.Sprintf("t%04d", c.seq.Add(1))
	// The migration run's connection may take a moment to leave the
	// template, and CREATE DATABASE refuses a template in use (55006).
	for attempt := 0; ; attempt++ {
		_, err := c.admin.Exec(ctx, "CREATE DATABASE "+name+" TEMPLATE "+templateDB)
		if err == nil {
			break
		}
		var pgErr *pgconn.PgError
		if attempt >= 50 || !errors.As(err, &pgErr) || pgErr.Code != "55006" {
			return nil, "", fmt.Errorf("create database %s: %w", name, err)
		}
		time.Sleep(100 * time.Millisecond)
	}
	dsn, err := withDatabase(c.connStr, name)
	if err != nil {
		return nil, "", err
	}
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		return nil, "", fmt.Errorf("open pool on %s: %w", name, err)
	}
	return pool, dsn, nil
}

// NewTestDB is NewDB for one test: the pool closes when t ends.
func (c *Cluster) NewTestDB(t *testing.T) *pgxpool.Pool {
	t.Helper()
	pool, _, err := c.NewDB(context.Background())
	if err != nil {
		t.Fatalf("testdb: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// Close closes the admin pool and terminates the container.
func (c *Cluster) Close() {
	if c == nil {
		return
	}
	if c.admin != nil {
		c.admin.Close()
	}
	if c.container != nil {
		_ = c.container.Terminate(context.Background())
	}
}

// withDatabase is connStr (a postgres:// URL) pointed at database name.
func withDatabase(connStr, name string) (string, error) {
	u, err := url.Parse(connStr)
	if err != nil {
		return "", fmt.Errorf("parse connection string: %w", err)
	}
	u.Path = "/" + name
	return u.String(), nil
}

func runMigrations(connStr string) error {
	db, err := goose.OpenDBWithDriver("pgx", connStr)
	if err != nil {
		return fmt.Errorf("open db for migrations: %w", err)
	}
	defer db.Close()

	// Embed-backed FS works regardless of the test's working directory; the
	// previous filesystem-relative path broke the moment a test outside
	// internal/db/ used this helper.
	goose.SetBaseFS(migrations.FS)

	if err := goose.SetDialect("postgres"); err != nil {
		return fmt.Errorf("set dialect: %w", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	if err := goose.UpContext(ctx, db, "."); err != nil {
		return fmt.Errorf("goose up: %w", err)
	}
	return nil
}
