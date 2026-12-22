package dbtools

import (
	"maps"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestCommandDSN_MovesPasswordToEnv(t *testing.T) {
	clean, env := CommandDSN("postgres://onscreen:s3cret@db:5432/onscreen?sslmode=disable")
	if strings.Contains(clean, "s3cret") {
		t.Fatalf("password must not remain in the DSN passed on argv: %s", clean)
	}
	if !strings.Contains(clean, "onscreen@db:5432/onscreen") || !strings.Contains(clean, "sslmode=disable") {
		t.Errorf("DSN otherwise changed unexpectedly: %s", clean)
	}
	found := false
	for _, e := range env {
		if e == "PGPASSWORD=s3cret" {
			found = true
		}
	}
	if !found {
		t.Error("expected PGPASSWORD in the child environment")
	}
}

func TestCommandDSN_NoPasswordUnchanged(t *testing.T) {
	in := "postgres://onscreen@db/onscreen"
	if clean, _ := CommandDSN(in); clean != in {
		t.Errorf("got %q, want unchanged %q", clean, in)
	}
	kv := "host=db user=onscreen dbname=onscreen"
	if clean, _ := CommandDSN(kv); clean != kv {
		t.Errorf("key/value DSN must pass through unchanged; got %q", clean)
	}
}

// pg_dump and pg_restore get DATABASE_URL through CommandDSN. A pool_* size
// there (docs/deployment.md) or the HA compose's default_query_exec_mode
// made libpq refuse the connection string ("invalid URI query parameter"),
// so every backup and restore failed.
func TestCommandDSN_DropsParamsLibpqRefuses(t *testing.T) {
	clean, env := CommandDSN("postgres://onscreen:s3cret@pgbouncer:5432/onscreen?sslmode=require" +
		"&default_query_exec_mode=exec&pool_max_conns=10&pool_min_conns=2&statement_cache_capacity=0")
	if want := "postgres://onscreen@pgbouncer:5432/onscreen?sslmode=require"; clean != want {
		t.Errorf("URL: got %q, want %q", clean, want)
	}
	if !containsEnv(env, "PGPASSWORD=s3cret") {
		t.Error("URL: expected PGPASSWORD in the child environment")
	}

	clean, _ = CommandDSN("host=db user=onscreen pool_max_conns=10 dbname=onscreen default_query_exec_mode=exec")
	if want := "host=db user=onscreen dbname=onscreen"; clean != want {
		t.Errorf("key/value: got %q, want %q", clean, want)
	}
}

func containsEnv(env []string, kv string) bool {
	for _, e := range env {
		if e == kv {
			return true
		}
	}
	return false
}

func TestStripPoolParams(t *testing.T) {
	cases := []struct {
		name, in, want string
	}{
		{"url", "postgres://u:p@db:5432/onscreen?sslmode=disable&pool_max_conns=10&pool_min_conns=2",
			"postgres://u:p@db:5432/onscreen?sslmode=disable"},
		{"url every pool parameter",
			"postgresql://u:p@db/onscreen?pool_max_conns=10&pool_min_conns=2&pool_max_conn_lifetime=1h" +
				"&pool_max_conn_idle_time=5m&pool_health_check_period=30s&pool_max_conn_lifetime_jitter=1m" +
				"&pool_min_idle_conns=1&pool_ping_timeout=1s",
			"postgresql://u:p@db/onscreen"},
		{"url keeps the rest in order, pgx's own included",
			"postgres://u@h/db?pool_max_conns=4&sslmode=require&application_name=x&default_query_exec_mode=exec",
			"postgres://u@h/db?sslmode=require&application_name=x&default_query_exec_mode=exec"},
		{"url escaped key", "postgres://u@h/db?pool%5Fmax_conns=4&sslmode=disable",
			"postgres://u@h/db?sslmode=disable"},
		{"url password left as written", "postgres://u:p%40ss%2Fw@h/db?pool_max_conns=4",
			"postgres://u:p%40ss%2Fw@h/db"},
		{"url password that looks like one", "postgres://u:pool_max_conns=1@h/db?sslmode=disable",
			"postgres://u:pool_max_conns=1@h/db?sslmode=disable"},
		// libpq's user info runs to the first '@' ahead of any '/', so this
		// password is "p?x&pool_max_conns=1#y" and the query is the second '?'.
		{"url password holding ? & #", "postgres://u:p?x&pool_max_conns=1#y@h/db?sslmode=disable&pool_max_conns=4",
			"postgres://u:p?x&pool_max_conns=1#y@h/db?sslmode=disable"},
		{"url no path", "postgres://u@h:5432?pool_max_conns=4&sslmode=disable",
			"postgres://u@h:5432?sslmode=disable"},
		{"url value holding #", "postgres://u@h/db?application_name=a#b&pool_min_conns=1",
			"postgres://u@h/db?application_name=a#b"},
		{"url multi-host", "postgres://u:p@h1:5432,h2:5432/db?target_session_attrs=read-write&pool_max_conns=6",
			"postgres://u:p@h1:5432,h2:5432/db?target_session_attrs=read-write"},
		{"url none", "postgres://u:p@h/db?sslmode=disable&&application_name=x",
			"postgres://u:p@h/db?sslmode=disable&&application_name=x"},
		{"keyword/value", "host=db user=u password=secret dbname=onscreen pool_max_conns=10 sslmode=disable",
			"host=db user=u password=secret dbname=onscreen sslmode=disable"},
		{"keyword/value spaced and quoted", "host=db  pool_max_conns = 10 pool_max_conn_lifetime='1h'  dbname=onscreen",
			"host=db dbname=onscreen"},
		{"keyword/value quoted value that looks like one", "password='a pool_max_conns=1 b' host=db pool_min_conns=1",
			"password='a pool_max_conns=1 b' host=db"},
		{"keyword/value escaped quote", `password='it\'s' pool_max_conns=3 host=db`,
			`password='it\'s' host=db`},
		{"keyword/value trailing backslash", `pool_max_conns=3 host=db password=x\`, `host=db password=x\`},
		{"keyword/value none", "host=db   dbname=onscreen", "host=db   dbname=onscreen"},
		{"keyword/value unparseable", "host=db pool_max_conns", "host=db pool_max_conns"},
		{"empty", "", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := StripPoolParams(c.in)
			if got != c.want {
				t.Fatalf("StripPoolParams(%q) = %q, want %q", c.in, got, c.want)
			}
			if got != c.in {
				assertSameConnection(t, c.in, got)
			}
		})
	}
}

// assertSameConnection: pgx (no pool) reads the stripped DSN as pgxpool reads
// the original one, the same server and settings with no pool_* parameter
// left to send to PostgreSQL.
func assertSameConnection(t *testing.T, original, stripped string) {
	t.Helper()
	want, err := pgxpool.ParseConfig(original)
	if err != nil {
		t.Fatalf("pgxpool.ParseConfig(original): %v", err)
	}
	got, err := pgx.ParseConfig(stripped)
	if err != nil {
		t.Fatalf("pgx.ParseConfig(stripped %q): %v", stripped, err)
	}
	for k := range got.RuntimeParams {
		if IsPoolParam(k) {
			t.Errorf("%s still reaches the server as a startup parameter", k)
		}
	}
	w := want.ConnConfig
	if got.Host != w.Host || got.Port != w.Port || got.User != w.User || got.Password != w.Password ||
		got.Database != w.Database || len(got.Fallbacks) != len(w.Fallbacks) ||
		!maps.Equal(got.RuntimeParams, w.RuntimeParams) || got.DefaultQueryExecMode != w.DefaultQueryExecMode {
		t.Errorf("stripped DSN connects differently:\n got  %s@%s:%d/%s %v %v\n want %s@%s:%d/%s %v %v",
			got.User, got.Host, got.Port, got.Database, got.RuntimeParams, got.DefaultQueryExecMode,
			w.User, w.Host, w.Port, w.Database, w.RuntimeParams, w.DefaultQueryExecMode)
	}
}

func TestLibpqDSN(t *testing.T) {
	cases := []struct{ in, want string }{
		{"postgres://u:p@pgbouncer:5432/onscreen?sslmode=require&default_query_exec_mode=exec" +
			"&pool_max_conns=10&statement_cache_capacity=0&description_cache_capacity=0&application_name=x",
			"postgres://u:p@pgbouncer:5432/onscreen?sslmode=require&application_name=x"},
		{"host=db default_query_exec_mode=exec pool_max_conns=10 dbname=onscreen", "host=db dbname=onscreen"},
		{"postgres://u:p@h/db?sslmode=disable", "postgres://u:p@h/db?sslmode=disable"},
	}
	for _, c := range cases {
		if got := LibpqDSN(c.in); got != c.want {
			t.Errorf("LibpqDSN(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}
