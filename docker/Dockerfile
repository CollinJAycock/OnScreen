# syntax=docker/dockerfile:1

# The build stages run on the build machine's own platform ($BUILDPLATFORM):
# the web apps are plain JS/HTML and Go cross-compiles, so a multi-arch build
# (the release's linux/amd64 + linux/arm64) compiles nothing under QEMU. Only
# the runtime stage is per-platform. Building the arm64 image emulated took
# over an hour on GitHub's runners whenever the layer cache missed (v2.7.0).

# ── Stage 1: build frontend ───────────────────────────────────────────────────
FROM --platform=$BUILDPLATFORM node:26-alpine AS frontend
WORKDIR /app/web
COPY web/package.json web/package-lock.json ./
# npm ci, not npm install: installs exactly what package-lock.json pins (and
# checks its integrity hashes) instead of re-resolving ranges at build time.
RUN --mount=type=cache,target=/root/.npm \
    npm ci --no-audit --no-fund
COPY web/ ./
RUN npm run build

# ── Stage 1b: build the TV web app (clients/xbox, served at /tvapp/) ───────────
FROM --platform=$BUILDPLATFORM node:26-alpine AS tvui
WORKDIR /app/clients/xbox
COPY clients/xbox/package.json clients/xbox/package-lock.json ./
RUN --mount=type=cache,target=/root/.npm \
    npm ci --no-audit --no-fund
COPY clients/xbox/ ./
RUN npm run build

# ── Stage 2: build Go binaries ───────────────────────────────────────────────
# Use a minor-version tag rather than a pinned patch so the image picks up
# Go patch releases without a Dockerfile bump on every Go security release.
# It may be ahead of go.mod's `go` directive, which is only a minimum.
FROM --platform=$BUILDPLATFORM golang:1.27-alpine AS builder
WORKDIR /app
# Set by BuildKit from --platform: the image being built, not this stage.
ARG TARGETOS
ARG TARGETARCH

COPY go.mod go.sum ./
# Patched dependencies the go.mod replace directives point at; go mod
# download needs their go.mod files.
COPY third_party/ ./third_party/
RUN --mount=type=cache,target=/go/pkg/mod \
    go mod download

COPY . .
COPY --from=frontend /app/web/dist ./internal/webui/dist
COPY --from=tvui /app/clients/xbox/build ./internal/tvui/dist

ARG VERSION=dev
ARG BUILD_TIME
# A cross-compiled `go install` puts goose in bin/<os>_<arch>/, a native one
# in bin/.
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    set -e && \
    export CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} && \
    go build \
      -ldflags "-X main.version=${VERSION} -X main.buildTime=${BUILD_TIME}" \
      -o /bin/server ./cmd/server && \
    go build \
      -ldflags "-X main.version=${VERSION} -X main.buildTime=${BUILD_TIME}" \
      -o /bin/worker ./cmd/worker && \
    go install github.com/pressly/goose/v3/cmd/goose@v3.24.1 && \
    goose="$(go env GOPATH)/bin/${GOOS}_${GOARCH}/goose" && \
    { [ -x "$goose" ] || goose="$(go env GOPATH)/bin/goose"; } && \
    cp "$goose" /bin/goose && \
    test -x /bin/server && test -x /bin/worker && test -x /bin/goose

# ── Stage 2b: ffmpeg packages ─────────────────────────────────────────────────
# Alpine's own ffmpeg packages rebuilt with OnScreen's Dolby Vision patch
# (profile 7 -> 8.1 on a remux; docker/ffmpeg-alpine, published by the
# ffmpeg-alpine workflow). Same configure flags as Alpine's, so the same
# codecs and hardware paths. Pinned by digest; the image holds only .apk
# files, per platform.
FROM ghcr.io/collinjaycock/onscreen-ffmpeg-alpine:9.1-r100@sha256:c65e58aab369b50800ab841824c63ab5fba778162e2ec492a6347644d3559c66 AS ffmpeg-apks

# ── Stage 3: minimal runtime image ────────────────────────────────────────────
FROM alpine:3.25
# The ffmpeg packages come from a bind mount, so the .apk files never land in
# a layer; their dependencies install from Alpine's repositories as usual.
RUN --mount=type=bind,from=ffmpeg-apks,source=/apks,target=/tmp/ffmpeg-apks \
    apk add --no-cache --allow-untrusted /tmp/ffmpeg-apks/*.apk \
      ca-certificates tzdata chromaprint postgresql17-client \
      tesseract-ocr tesseract-ocr-data-eng tesseract-ocr-data-spa \
      tesseract-ocr-data-fra tesseract-ocr-data-deu tesseract-ocr-data-ita \
      tesseract-ocr-data-por tesseract-ocr-data-jpn tesseract-ocr-data-chi_sim \
      tesseract-ocr-data-chi_tra tesseract-ocr-data-kor tesseract-ocr-data-rus \
      tesseract-ocr-data-ara

# GPU drivers for the hardware encoders ffmpeg already has. Without them the
# worker's probe finds no VA-API or Quick Sync driver behind /dev/dri and every
# Intel or AMD host transcodes in software:
#   mesa-va-gallium     AMD (Mesa radeonsi) VA-API, both architectures
#   intel-media-driver  Intel iHD VA-API, Broadwell and newer (x86_64 only)
#   onevpl-intel-gpu    Intel Quick Sync runtime behind libvpl (x86_64 only)
# They load only when a /dev/dri render node is passed in (docs/deployment.md,
# docker/docker-compose.vaapi.yml); CI checks they are present and resolve.
ARG TARGETARCH
RUN apk add --no-cache mesa-va-gallium && \
    if [ "$TARGETARCH" = "amd64" ]; then \
      apk add --no-cache intel-media-driver onevpl-intel-gpu; \
    fi

# Non-root user. Pin CACHE_PATH to /var/cache/onscreen rather than relying on
# the user's home directory: alpine's `adduser -S` historically created
# /home/<user> and made it writable for the user, but the behaviour drifted
# between alpine releases (the 3.21 → 3.23 bump in PR #13 broke it in QA)
# and the failure mode was a silent one — the resize handler swallowed the
# EACCES from MkdirAll, every artwork request re-decoded from scratch, hub
# pages loaded slowly with no log breadcrumb. /var/cache/onscreen sidesteps
# that whole class of failure: we own the directory at image-build time and
# the env var pins the application path regardless of $HOME.
# /var/backups/onscreen is the scheduled-backup task's default output_dir;
# the runtime user can't create it under root-owned /var, and dumps hold the
# whole database, so it is owner-only. /kept is where an outpost keeps films
# (docs/outposts.md).
RUN addgroup -S onscreen && adduser -S onscreen -G onscreen \
 && mkdir -p /var/cache/onscreen /var/backups/onscreen /kept \
 && chown -R onscreen:onscreen /var/cache/onscreen /var/backups/onscreen /kept \
 && chmod 0700 /var/backups/onscreen
USER onscreen
ENV CACHE_PATH=/var/cache/onscreen

COPY --from=builder /bin/server  /usr/local/bin/server
COPY --from=builder /bin/worker  /usr/local/bin/worker
COPY --from=builder /bin/goose   /usr/local/bin/goose

# Migrations are bundled; goose is run as a pipeline step, not on startup.
COPY --chown=onscreen:onscreen internal/db/migrations /migrations

# Resize cache + animedb cache + other regenerable per-runtime state. The
# server's startup writability probe (cmd/server/main.go) checks this at boot
# and logs a loud error if it ever drifts back to non-writable.
VOLUME /var/cache/onscreen

EXPOSE 7070 7071 7369

HEALTHCHECK --interval=10s --timeout=3s --start-period=15s \
  CMD wget -qO- http://localhost:7070/health/ready || exit 1

STOPSIGNAL SIGTERM
LABEL com.docker.compose.stop-grace-period="35s"

ENTRYPOINT ["/usr/local/bin/server"]
