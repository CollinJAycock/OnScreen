package db

import (
	"testing"
	"time"
)

// buildPoolConfig is the unit-testable half of NewPool (no live DB needed). The
// case that matters most for HA is the connection-lifetime branch: a multi-host
// DSN must shorten MaxConnLifetime so writes re-home promptly after a graceful
// Postgres switchover, while a single-host DSN keeps the long lifetime.

func TestBuildPoolConfig_SingleHostKeepsLongLifetime(t *testing.T) {
	cfg, err := buildPoolConfig("postgres://u:p@localhost:5432/onscreen?sslmode=disable")
	if err != nil {
		t.Fatalf("buildPoolConfig: %v", err)
	}
	if got := len(cfg.ConnConfig.Fallbacks); got != 0 {
		t.Fatalf("single-host DSN should have 0 fallbacks, got %d", got)
	}
	if cfg.MaxConnLifetime != 15*time.Minute {
		t.Errorf("single-host MaxConnLifetime = %v, want 15m (minimise reconnect churn)", cfg.MaxConnLifetime)
	}
}

func TestBuildPoolConfig_MultiHostShortensLifetime(t *testing.T) {
	// Two hosts → pgconn records the second as a Fallback → HA topology.
	cfg, err := buildPoolConfig(
		"postgres://u:p@primary:5432,replica:5432/onscreen?target_session_attrs=read-write&sslmode=disable")
	if err != nil {
		t.Fatalf("buildPoolConfig: %v", err)
	}
	if got := len(cfg.ConnConfig.Fallbacks); got == 0 {
		t.Fatal("multi-host DSN should record fallback hosts, got 0 (HA detection broken)")
	}
	if cfg.MaxConnLifetime != 60*time.Second {
		t.Errorf("multi-host MaxConnLifetime = %v, want 60s (re-home after switchover)", cfg.MaxConnLifetime)
	}
}

func TestBuildPoolConfig_AppliesPoolTuning(t *testing.T) {
	// The tuning invariants the pool relies on regardless of topology: bounded
	// MaxConns (so a hard-kill can't exhaust PostgreSQL's slots) and MinConns
	// never exceeding MaxConns.
	cfg, err := buildPoolConfig("postgres://u:p@localhost:5432/onscreen")
	if err != nil {
		t.Fatalf("buildPoolConfig: %v", err)
	}
	if cfg.MaxConns < 4 || cfg.MaxConns > 20 {
		t.Errorf("MaxConns = %d, want clamped to [4,20]", cfg.MaxConns)
	}
	if cfg.MinConns > cfg.MaxConns {
		t.Errorf("MinConns %d > MaxConns %d", cfg.MinConns, cfg.MaxConns)
	}
}

func TestBuildPoolConfig_RejectsBadDSN(t *testing.T) {
	if _, err := buildPoolConfig("://nonsense"); err == nil {
		t.Error("expected error for unparseable DSN, got nil")
	}
}

// An operator who sizes the pool in DATABASE_URL keeps that size: the tuning
// used to overwrite pool_max_conns with its 2×CPU default.
func TestBuildPoolConfig_HonoursDSNPoolSize(t *testing.T) {
	for _, dsn := range []string{
		"postgres://u:p@localhost:5432/onscreen?pool_max_conns=37&pool_min_conns=3",
		"host=localhost user=u dbname=onscreen pool_max_conns=37 pool_min_conns=3",
	} {
		cfg, err := buildPoolConfig(dsn)
		if err != nil {
			t.Fatalf("buildPoolConfig(%q): %v", dsn, err)
		}
		if cfg.MaxConns != 37 || cfg.MinConns != 3 {
			t.Errorf("%q: MaxConns %d MinConns %d, want the DSN's 37 / 3", dsn, cfg.MaxConns, cfg.MinConns)
		}
	}
	// Only the max given: the min is derived from it and never above it.
	cfg, err := buildPoolConfig("postgres://u:p@localhost/onscreen?pool_max_conns=2")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MaxConns != 2 || cfg.MinConns > 1 {
		t.Errorf("MaxConns %d MinConns %d, want 2 / <=1", cfg.MaxConns, cfg.MinConns)
	}
	// A min above the default max is clamped to the max.
	cfg, err = buildPoolConfig("postgres://u:p@localhost/onscreen?pool_min_conns=500")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MinConns > cfg.MaxConns {
		t.Errorf("MinConns %d > MaxConns %d", cfg.MinConns, cfg.MaxConns)
	}
}

func TestDSNSets(t *testing.T) {
	cases := []struct {
		dsn  string
		want bool
	}{
		{"postgres://u:p@h/db?pool_max_conns=8", true},
		{"postgresql://u:p@h/db?sslmode=disable&pool_max_conns=8", true},
		{"postgres://u:p@h/db?sslmode=disable", false},
		{"postgres://u:pool_max_conns=1@h/db", false}, // a password, not a parameter
		{"pool_max_conns=8 host=h", true},
		{"host=h  pool_max_conns = 8", true},
		{"host=h password=xpool_max_conns=8", false},
	}
	for _, c := range cases {
		if got := dsnSets(c.dsn, "pool_max_conns"); got != c.want {
			t.Errorf("dsnSets(%q) = %v, want %v", c.dsn, got, c.want)
		}
	}
}

// The read pool's statement_timeout is a SET after connect, never a startup
// parameter (pgBouncer in the HA stack refuses unknown ones), and a DSN that
// sets statement_timeout itself wins.
func TestWithStatementTimeout(t *testing.T) {
	cfg, err := buildPoolConfig("postgres://u:p@localhost:5432/onscreen")
	if err != nil {
		t.Fatal(err)
	}
	WithStatementTimeout(30 * time.Second)(cfg)
	if cfg.AfterConnect == nil {
		t.Fatal("no AfterConnect: the timeout is never applied")
	}
	if _, ok := cfg.ConnConfig.RuntimeParams["statement_timeout"]; ok {
		t.Error("statement_timeout set as a startup parameter; pgBouncer rejects it")
	}

	cfg, err = buildPoolConfig("postgres://u:p@localhost:5432/onscreen?statement_timeout=0")
	if err != nil {
		t.Fatal(err)
	}
	WithStatementTimeout(30 * time.Second)(cfg)
	if cfg.AfterConnect != nil {
		t.Error("AfterConnect set although the DSN chose its own statement_timeout")
	}

	cfg, err = buildPoolConfig("postgres://u:p@localhost:5432/onscreen")
	if err != nil {
		t.Fatal(err)
	}
	WithStatementTimeout(0)(cfg)
	if cfg.AfterConnect != nil {
		t.Error("a zero timeout should leave the pool alone")
	}
}
