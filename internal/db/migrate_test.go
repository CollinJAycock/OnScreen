package db

import (
	"strings"
	"testing"
)

// The server's pools honour pool_* sizing from DATABASE_URL, and `server
// migrate` / AUTO_MIGRATE run on the same DSN through database/sql, where a
// pool_* parameter would reach Postgres as an unknown startup parameter and
// fail the run. Every pool parameter pgxpool knows is dropped, in both DSN
// forms, and nothing else is.
func TestMigrateConnConfig_DropsPoolParams(t *testing.T) {
	const pool = "pool_max_conns=10 pool_min_conns=2 pool_min_idle_conns=1 pool_max_conn_lifetime=1h " +
		"pool_max_conn_idle_time=5m pool_health_check_period=30s pool_max_conn_lifetime_jitter=1m pool_ping_timeout=1s"
	for _, dsn := range []string{
		"postgres://u:p@localhost:5432/onscreen?sslmode=disable&search_path=public&" + strings.ReplaceAll(pool, " ", "&"),
		"host=localhost user=u password=p dbname=onscreen sslmode=disable search_path=public " + pool,
	} {
		cfg, app, err := migrateConnConfig(dsn)
		if err != nil {
			t.Fatalf("migrateConnConfig(%q): %v", dsn, err)
		}
		for k := range cfg.RuntimeParams {
			if strings.HasPrefix(k, "pool_") {
				t.Errorf("%q: %s still reaches the server as a startup parameter", dsn, k)
			}
		}
		if cfg.RuntimeParams["search_path"] != "public" {
			t.Errorf("%q: search_path dropped: %v", dsn, cfg.RuntimeParams)
		}
		if app != migrateAppName || cfg.RuntimeParams["application_name"] != migrateAppName {
			t.Errorf("%q: application_name = %q / %q, want %q", dsn, app, cfg.RuntimeParams["application_name"], migrateAppName)
		}
	}

	_, app, err := migrateConnConfig("postgres://u@localhost/onscreen?application_name=ops&pool_max_conns=3")
	if err != nil {
		t.Fatal(err)
	}
	if app != "ops" {
		t.Errorf("application_name from the DSN = %q, want ops", app)
	}
}
