#!/usr/bin/env bash
# Build the GPU image and apply any pending schema migrations.
# Run from the repo root on the TrueNAS host:  ./docker/deploy-gpu.sh
#
# Restarting the server container itself is left to the TrueNAS app UI
# (or `docker restart <name>`) — this script only handles the build and
# the one step that's easy to forget.

set -euo pipefail

IMAGE="${IMAGE:-onscreen:gpu}"
FFMPEG_IMAGE="${FFMPEG_IMAGE:-onscreen-ffmpeg:latest}"
SERVER_CONTAINER="${SERVER_CONTAINER:-}"
DATABASE_URL="${DATABASE_URL:-}"
REBUILD_FFMPEG="${REBUILD_FFMPEG:-0}"

cd "$(dirname "$0")/.."

# Build the ffmpeg base image if missing or if explicitly requested. This one
# is slow (~30 min on first build), so skip it when a cached copy is already
# available.
if [[ "$REBUILD_FFMPEG" == "1" ]] || ! sudo docker image inspect "$FFMPEG_IMAGE" >/dev/null 2>&1; then
    echo "==> Building $FFMPEG_IMAGE (base)"
    sudo docker build -f docker/Dockerfile.ffmpeg -t "$FFMPEG_IMAGE" .
else
    echo "==> Using cached $FFMPEG_IMAGE (set REBUILD_FFMPEG=1 to force)"
fi

echo "==> Building $IMAGE"
# Stamp the binary with the git revision + build time so the running server can
# report exactly what's deployed (GET /health/version, startup log). Without
# these build-args the Dockerfile defaults to version=dev / empty build time,
# which makes "is the new code actually live?" a guessing game.
# safe.directory: run as root (sudo ./docker/deploy-gpu.sh), git refuses a repo
# another user owns ("dubious ownership") and the version silently became dev.
GIT=(git -c safe.directory="$PWD")
BUILD_VERSION="$("${GIT[@]}" describe --tags --always --dirty 2>/dev/null || "${GIT[@]}" rev-parse --short HEAD 2>/dev/null || echo dev)"
BUILD_TIME="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
echo "    version=$BUILD_VERSION build_time=$BUILD_TIME"
# To bake in default TMDB/OpenSubtitles keys, export DEFAULT_TMDB_KEY /
# DEFAULT_OPENSUBTITLES_KEY and add (these are optional — the Dockerfile leaves
# the bundled key empty when the secret is absent, falling back to the
# operator-configured key, and BuildKit secret mounts keep the key out of image
# history, unlike a --build-arg):
#   --secret id=default_tmdb_key,env=DEFAULT_TMDB_KEY \
#   --secret id=default_opensubtitles_key,env=DEFAULT_OPENSUBTITLES_KEY \
sudo DOCKER_BUILDKIT=1 docker build -f docker/Dockerfile.gpu \
    --build-arg "VERSION=$BUILD_VERSION" \
    --build-arg "BUILD_TIME=$BUILD_TIME" \
    -t "$IMAGE" .

if [[ -z "$DATABASE_URL" ]]; then
    # Try: a ~/.onscreen-deploy.env file with DATABASE_URL=...
    if [[ -f "$HOME/.onscreen-deploy.env" ]]; then
        # shellcheck disable=SC1091
        set -a; . "$HOME/.onscreen-deploy.env"; set +a
    fi
fi

if [[ -z "$DATABASE_URL" ]]; then
    # Try: pull from a running server container (by image, then by name pattern,
    # including stopped containers as a last resort).
    if [[ -z "$SERVER_CONTAINER" ]]; then
        SERVER_CONTAINER=$(sudo docker ps --filter "ancestor=$IMAGE" --format '{{.Names}}' | head -n1 || true)
    fi
    if [[ -z "$SERVER_CONTAINER" ]]; then
        SERVER_CONTAINER=$(sudo docker ps -a --format '{{.Names}}' | grep -iE '^(ix-)?onscreen(-server)?$|onscreen[_-]server' | head -n1 || true)
    fi
    if [[ -n "$SERVER_CONTAINER" ]]; then
        DATABASE_URL=$(sudo docker inspect --format '{{range .Config.Env}}{{println .}}{{end}}' "$SERVER_CONTAINER" | grep '^DATABASE_URL=' | head -n1 | cut -d= -f2- || true)
    fi
fi

if [[ -z "$DATABASE_URL" ]]; then
    echo "!! DATABASE_URL not found. Either:" >&2
    echo "   a) pass it inline:   DATABASE_URL='postgres://...' ./docker/deploy-gpu.sh" >&2
    echo "   b) save it once:     echo \"DATABASE_URL='postgres://...'\" > ~/.onscreen-deploy.env" >&2
    echo "   c) name the container:  SERVER_CONTAINER=<name> ./docker/deploy-gpu.sh" >&2
    exit 1
fi

echo "==> Applying migrations"
# Hand the DSN to goose through an --env-file (goose reads GOOSE_DBSTRING)
# rather than argv: an argument to `docker run` / goose, password included, is
# readable by every local user via `ps` / /proc/<pid>/cmdline. `-e VAR=value`
# would leak the same way, and a bare `-e VAR` doesn't survive sudo's env
# reset. The file is created 0600 and removed on exit. The server container's
# DATABASE_URL may size its pools with pool_* parameters, which goose's driver
# would send to PostgreSQL and fail on; the helper drops them (DSN on stdin).
GOOSE_ENV_FILE="$(umask 077 && mktemp)"
trap 'rm -f "$GOOSE_ENV_FILE"' EXIT
printf 'GOOSE_DBSTRING=%s\n' "$(printf '%s' "$DATABASE_URL" | sh scripts/dsn-without-pool-params.sh)" > "$GOOSE_ENV_FILE"
sudo docker run --rm --network host --env-file "$GOOSE_ENV_FILE" \
    --entrypoint /usr/local/bin/goose \
    "$IMAGE" -dir /migrations postgres up

echo "==> Done. Restart the server container to pick up the new image."
