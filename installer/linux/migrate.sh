#!/usr/bin/env bash
# Apply pending DB migrations. Idempotent — goose tracks applied versions
# in goose_db_version and only runs what's missing. Called automatically
# by start.sh and by the systemd unit's ExecStartPre, so the operator
# never has to remember to run it manually.
#
# Reads DATABASE_URL from .env if it isn't already in the environment
# (systemd's EnvironmentFile populates it for us; start.sh sources .env
# before calling this script).

set -euo pipefail
cd "$(dirname "$0")"

if [ -z "${DATABASE_URL:-}" ]; then
    if [ ! -f .env ]; then
        echo "ERROR: DATABASE_URL not set and no .env to load from." >&2
        exit 1
    fi
    set -a
    # shellcheck source=/dev/null
    . ./.env
    set +a
fi

if [ -z "${DATABASE_URL:-}" ]; then
    echo "ERROR: DATABASE_URL is empty after loading .env." >&2
    exit 1
fi

if [ ! -x ./goose ]; then
    echo "ERROR: ./goose missing or not executable. Re-run chmod +x goose." >&2
    exit 1
fi

if [ ! -d ./migrations ]; then
    echo "ERROR: ./migrations directory missing — was the tarball extracted cleanly?" >&2
    exit 1
fi

# without_pool_params DSN: DSN without pgxpool's pool_* parameters
# (pool_max_conns, pool_min_conns, ...). They size the server's connection
# pools from the same DATABASE_URL (docs/deployment.md), but goose's pgx
# driver would send them to PostgreSQL, which refuses the connection, and the
# service would never start. A copy of scripts/dsn-without-pool-params.sh in
# the repository (the tarball has no scripts/): keep the two in step.
without_pool_params() {
    case $1 in
    postgres://* | postgresql://*)
        # libpq's grammar: the user info runs to the first '@' ahead of any
        # '/' (a password may hold '?' or '&'), the query starts at the next
        # '?', and libpq refuses an empty pair. Only the query is touched.
        local prefix rest query
        prefix=${1%%://*}://
        rest=${1#*://}
        case ${rest%%/*} in
        *@*)
            prefix=$prefix${rest%%@*}@
            rest=${rest#*@}
            ;;
        esac
        case $rest in
        *\?*) ;;
        *)
            printf '%s' "$1"
            return
            ;;
        esac
        query=$(printf '%s\n' "${rest#*\?}" | tr '&' '\n' | sed '/^pool_/d; /^$/d' | paste -sd '&' -)
        printf '%s%s' "$prefix" "${rest%%\?*}"
        if [ -n "$query" ]; then
            printf '?%s' "$query"
        fi
        ;;
    *)
        # keyword/value: drop each pool_*=value pair, the value bare or quoted.
        printf '%s' "$1" |
            sed -E "s/(^|[[:space:]])pool_[A-Za-z0-9_]+[[:space:]]*=[[:space:]]*('[^']*'|[^[:space:]]*)//g"
        ;;
    esac
}

# Hand goose the DSN via GOOSE_DBSTRING (env) rather than argv: arguments are
# world-readable through ps / /proc/<pid>/cmdline, and this runs as the unit's
# ExecStartPre on every service start. goose v3 slots it in after the driver.
GOOSE_DBSTRING="$(without_pool_params "$DATABASE_URL")" exec ./goose -dir migrations postgres up
