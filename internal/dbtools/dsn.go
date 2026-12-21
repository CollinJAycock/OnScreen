package dbtools

import (
	"net/url"
	"os"
	"strings"
)

// CommandDSN returns the arguments and environment for invoking a libpq client
// tool (pg_dump, pg_restore) against dsn WITHOUT putting the password on the
// command line.
//
// A password inside argv is visible to every local user via the process table
// (ps, /proc/<pid>/cmdline, Windows process listings) for the life of the
// command, and it leaks into any error message that echoes the command. For a
// URL-form DSN (postgres://user:pass@host/db) the password is removed from the
// DSN and supplied through PGPASSWORD in the child's environment instead, where
// only the process owner can read it. A key/value DSN (its password, if any,
// left in place) and a URL without a password come back with the parent
// environment.
//
// The DSN is first reduced to what libpq accepts (LibpqDSN): DATABASE_URL may
// carry pgxpool's pool_* sizing or a pgx-only setting, and libpq refuses the
// whole connection string over either.
func CommandDSN(dsn string) (cleanDSN string, env []string) {
	env = os.Environ()
	dsn = LibpqDSN(dsn)
	if !isURLDSN(dsn) {
		return dsn, env
	}
	u, err := url.Parse(dsn)
	if err != nil || u.User == nil {
		return dsn, env
	}
	pw, hasPW := u.User.Password()
	if !hasPW {
		return dsn, env
	}
	u.User = url.User(u.User.Username())
	return u.String(), append(env, "PGPASSWORD="+pw)
}

// IsPoolParam reports whether key is one of pgxpool's own connection-string
// parameters: pool_max_conns, pool_min_conns, pool_min_idle_conns,
// pool_max_conn_lifetime, pool_max_conn_idle_time, pool_health_check_period,
// pool_max_conn_lifetime_jitter, pool_ping_timeout. The server's pools honour
// them from DATABASE_URL (docs/deployment.md), but only pgxpool.ParseConfig
// consumes them. pgx.Connect and database/sql (goose) send them to the server
// as startup parameters, which PostgreSQL refuses (FATAL: unrecognized
// configuration parameter "pool_max_conns"), and libpq tools reject them
// outright. No libpq keyword or PostgreSQL setting starts with pool_, so the
// whole prefix is matched, which also covers the ones pgx adds later.
func IsPoolParam(key string) bool {
	return strings.HasPrefix(key, "pool_")
}

// pgxOnlyParams are pgx's own connection-string parameters. pgx.ParseConfig
// consumes them; libpq refuses them (invalid URI query parameter). The HA
// compose's DATABASE_URL sets default_query_exec_mode for pgBouncer.
var pgxOnlyParams = map[string]bool{
	"default_query_exec_mode":    true,
	"statement_cache_capacity":   true,
	"description_cache_capacity": true,
}

// StripPoolParams returns dsn without pgxpool's pool_* parameters
// (IsPoolParam), for a pgx consumer that is not a pool: pgx.Connect, or
// database/sql through pgx's stdlib driver (goose). Both the URL form
// (postgres://…?sslmode=disable&pool_max_conns=10) and the keyword/value form
// ("host=db pool_max_conns=10") are handled; every other parameter is kept as
// written. A DSN with none, or one that doesn't parse, is returned unchanged.
func StripPoolParams(dsn string) string {
	return stripParams(dsn, IsPoolParam)
}

// LibpqDSN returns dsn reduced to what a libpq program (pg_dump, pg_restore,
// psql) accepts: without pgxpool's pool_* parameters and pgx's own
// (default_query_exec_mode, statement_cache_capacity,
// description_cache_capacity). Otherwise as StripPoolParams.
func LibpqDSN(dsn string) string {
	return stripParams(dsn, func(key string) bool {
		return IsPoolParam(key) || pgxOnlyParams[key]
	})
}

func isURLDSN(dsn string) bool {
	return strings.HasPrefix(dsn, "postgres://") || strings.HasPrefix(dsn, "postgresql://")
}

// stripParams drops the parameters drop selects, splitting dsn the way
// pgconn.ParseConfig (and libpq) does: a URL when it starts with postgres://
// or postgresql://, keyword/value otherwise.
func stripParams(dsn string, drop func(key string) bool) string {
	if isURLDSN(dsn) {
		return stripURLParams(dsn, drop)
	}
	return stripKeywordParams(dsn, drop)
}

// stripURLParams finds the query of a URL DSN where libpq and pgconn do,
// which is not where net/url does: the user info runs to the first '@' ahead
// of any '/' (so a password may hold '?', '&' or '#'), the query starts at
// the next '?', and there is no fragment. It drops the selected parameters
// (keys percent-decoded, '+' literal) and keeps everything else byte for
// byte, so a password or host is never re-encoded. libpq refuses an empty
// pair, so none is left behind.
func stripURLParams(dsn string, drop func(string) bool) string {
	start := strings.Index(dsn, "://") + len("://")
	if i := strings.IndexAny(dsn[start:], "@/"); i >= 0 && dsn[start+i] == '@' {
		start += i + 1
	}
	q := strings.IndexByte(dsn[start:], '?')
	if q < 0 {
		return dsn
	}
	base, query := dsn[:start+q], dsn[start+q+1:]
	var kept []string
	dropped := false
	for _, part := range strings.Split(query, "&") {
		key, _, _ := strings.Cut(part, "=")
		if k, err := url.PathUnescape(key); err == nil && drop(k) {
			dropped = true
			continue
		}
		if part != "" {
			kept = append(kept, part)
		}
	}
	if !dropped {
		return dsn
	}
	if len(kept) == 0 {
		return base
	}
	return base + "?" + strings.Join(kept, "&")
}

// stripKeywordParams walks a keyword/value DSN with pgconn's grammar
// (key = value, a value either 'single-quoted' or up to the next space, with
// backslash escapes in both) and rebuilds it from the pairs it keeps, each as
// written, separated by one space.
func stripKeywordParams(dsn string, drop func(string) bool) string {
	const space = " \t\n\r\v\f"
	isSpace := func(c byte) bool { return strings.IndexByte(space, c) >= 0 }
	var kept []string
	dropped := false
	s := dsn
	for {
		s = strings.TrimLeft(s, space)
		if s == "" {
			break
		}
		eq := strings.IndexByte(s, '=')
		if eq < 0 {
			return dsn
		}
		key := strings.TrimRight(s[:eq], space)
		i := eq + 1
		for i < len(s) && isSpace(s[i]) {
			i++
		}
		if i < len(s) && s[i] == '\'' {
			for i++; i < len(s) && s[i] != '\''; i++ {
				if s[i] == '\\' {
					i++
				}
			}
			if i >= len(s) {
				return dsn // unterminated quote
			}
			i++ // the closing quote
		} else {
			for ; i < len(s) && !isSpace(s[i]); i++ {
				if s[i] == '\\' {
					if i++; i == len(s) {
						break // a trailing backslash ends the value, as in pgconn
					}
				}
			}
		}
		if drop(key) {
			dropped = true
		} else {
			kept = append(kept, s[:i])
		}
		s = s[i:]
	}
	if !dropped {
		return dsn
	}
	return strings.Join(kept, " ")
}
