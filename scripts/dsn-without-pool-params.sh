#!/bin/sh
# Reads a PostgreSQL connection string on stdin and writes it to stdout
# without pgxpool's pool_* parameters (pool_max_conns, pool_min_conns, ...).
# Those size the server's connection pools (docs/deployment.md) and only the
# server's pools read them: goose's pgx driver sends them to PostgreSQL as
# startup parameters, which it refuses ("unrecognized configuration
# parameter"), and libpq tools (psql, pg_dump) reject them outright.
#
# The DSN comes on stdin rather than argv so it never shows in the process
# table:
#
#   printf '%s' "$DATABASE_URL" | sh scripts/dsn-without-pool-params.sh
#
# Used by the Makefile's migrate targets and docker/deploy-gpu.sh.
# installer/linux/migrate.sh carries a copy of the function (the tarball has
# no scripts/), and the server's own copy is dbtools.StripPoolParams: keep
# the three in step.
set -eu

without_pool_params() {
    case $1 in
    postgres://* | postgresql://*)
        # libpq's grammar: the user info runs to the first '@' ahead of any
        # '/' (a password may hold '?' or '&'), the query starts at the next
        # '?', and libpq refuses an empty pair. Only the query is touched.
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

without_pool_params "$(cat)"
