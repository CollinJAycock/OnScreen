BINARY       := onscreen
MODULE       := github.com/onscreen/onscreen
GO           := go
GOFLAGS      :=
BUILD_DIR    := bin
CMD_SERVER   := ./cmd/server
CMD_WORKER   := ./cmd/worker

# Version info injected at build time
VERSION      ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo "dev")
BUILD_TIME   := $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
# OnScreen's own registered application keys, injected only on release builds so
# a fresh install has working metadata + subtitle search without the operator
# registering a personal key. Empty by default → operator-key-or-nothing.
DEFAULT_TMDB_KEY          ?=
DEFAULT_OPENSUBTITLES_KEY ?=
LDFLAGS      := -X main.version=$(VERSION) -X main.buildTime=$(BUILD_TIME) -X main.defaultTMDBAPIKey=$(DEFAULT_TMDB_KEY) -X main.defaultOpenSubtitlesAPIKey=$(DEFAULT_OPENSUBTITLES_KEY)

.PHONY: all build build-server build-worker frontend tvui generate migrate test-unit test-int test-e2e test-browser test-browser-install lint fmt coverage docker docker-up docker-down check clean dev help client-deps client-check client-dev client-build client-build-linux installer-windows installer-windows-msi installer-linux

## all: build everything (frontend + server + worker)
all: build

## build: build frontend + TV app then server and worker binaries
build: frontend tvui
	mkdir -p $(BUILD_DIR)
	$(GO) build $(GOFLAGS) -ldflags "$(LDFLAGS)" -o $(BUILD_DIR)/server $(CMD_SERVER)
	$(GO) build $(GOFLAGS) -ldflags "$(LDFLAGS)" -o $(BUILD_DIR)/worker $(CMD_WORKER)

## build-server: build server binary only (syncs frontend / TV app builds that exist)
build-server:
	@if [ -d web/dist ]; then rm -rf internal/webui/dist && cp -r web/dist internal/webui/dist; fi
	@if [ -f clients/xbox/build/index.html ]; then $(TVUI_SYNC); fi
	mkdir -p $(BUILD_DIR)
	$(GO) build $(GOFLAGS) -ldflags "$(LDFLAGS)" -o $(BUILD_DIR)/server $(CMD_SERVER)

## build-worker: build worker binary only
build-worker:
	mkdir -p $(BUILD_DIR)
	$(GO) build $(GOFLAGS) -ldflags "$(LDFLAGS)" -o $(BUILD_DIR)/worker $(CMD_WORKER)

## installer-windows: build the portable Windows test zip (dist/onscreen-windows-amd64-<ver>.zip)
installer-windows:
	powershell -NoProfile -ExecutionPolicy Bypass -File installer/windows/build.ps1

## installer-windows-msi: build the all-in-one Windows installer .exe (dist/OnScreen-Setup-<ver>.exe)
installer-windows-msi:
	powershell -NoProfile -ExecutionPolicy Bypass -File installer/windows-msi/build.ps1

## installer-linux: build the portable Linux test tarball (dist/onscreen-linux-amd64-<ver>.tar.gz)
## Linux ships WITHOUT bundled ffmpeg — the distro's ffmpeg wires up the
## correct VAAPI driver (radeonsi/iHD) per GPU, and a bundled static
## build can miss that. The tarball README tells operators to apt/dnf
## install ffmpeg. Pass nothing to bundle (-NoFfmpeg is the default here).
installer-linux:
	powershell -NoProfile -ExecutionPolicy Bypass -File installer/linux/build.ps1 -NoFfmpeg

## frontend: build SvelteKit SPA and sync into Go embed directory
frontend:
	cd web && npm ci && npm run build
	rm -rf internal/webui/dist
	cp -r web/dist internal/webui/dist

## tvui: build the TV web app (clients/xbox, served at /tvapp/) and sync it into its Go embed directory
## Skipped when clients/xbox isn't in the tree: the server then embeds a
## placeholder page instead (internal/tvui). Only dist/.gitkeep is tracked,
## so it is put back after the copy to keep `git status` clean.
TVUI_SYNC := rm -rf internal/tvui/dist && cp -r clients/xbox/build internal/tvui/dist && touch internal/tvui/dist/.gitkeep
tvui:
	@if [ -f clients/xbox/package.json ]; then \
	  (cd clients/xbox && npm ci && npm run build) && $(TVUI_SYNC); \
	else \
	  echo "==> clients/xbox not found; the server will serve the TV-app placeholder"; \
	fi

## generate: run sqlc code generation
generate:
	sqlc generate

## migrate: run pending goose migrations (requires DATABASE_URL)
##
## The DSN (password included) is handed to goose via the GOOSE_DBSTRING
## environment variable, not argv: a command-line argument is readable by
## every local user through `ps` / /proc/<pid>/cmdline while goose runs.
## (goose v3 merges GOOSE_DBSTRING in after the driver argument.)
# pool_* parameters (pool_max_conns, ...) are dropped from it first: they size
# the server's connection pools (docs/deployment.md), and goose's pgx driver
# would send them to PostgreSQL, which refuses the connection. The DSN reaches
# the helper on stdin, so it stays out of argv there too.
migrate migrate-status: export GOOSE_DBSTRING = $(DATABASE_URL)
GOOSE_WITHOUT_POOL_PARAMS = GOOSE_DBSTRING="$$(printf '%s' "$$GOOSE_DBSTRING" | sh scripts/dsn-without-pool-params.sh)"
migrate:
	$(GOOSE_WITHOUT_POOL_PARAMS) goose -dir internal/db/migrations postgres up

## migrate-status: show migration status
migrate-status:
	$(GOOSE_WITHOUT_POOL_PARAMS) goose -dir internal/db/migrations postgres status

## test-unit: run unit tests only (no external deps, <10s)
test-unit:
	$(GO) test -tags dev -count=1 -short ./internal/...

## test-int: run integration tests (testcontainers-go, requires Docker, <2min)
##
## The `integration` build tag is required: every testcontainer-backed
## test in internal/db/gen, internal/api/v1, internal/domain/settings,
## and internal/db/migrations sits behind a `//go:build integration`
## guard so it doesn't slow `make test-unit`. Without it those files
## don't even compile in and the suite silently runs ~18 transcode
## tests instead of the full DB-backed surface.
test-int:
	$(GO) test -tags 'dev integration' -count=1 -run Integration ./cmd/... ./internal/... ./test/...

## test-e2e: run full stack tests via docker-compose (<5min)
##
## Runs under its OWN compose project (onscreen-e2e) on non-default host
## ports, so it never collides with -- or tears down -- a dev stack started
## by `make docker-up`, or a native Postgres/Valkey on 5432/6379.
##
## Volumes are dropped before AND after. The suite needs a virgin database:
## TestE2E_SetupAndAuth asserts setup_required=true and registers the first
## admin, so a second run against a used volume 403s on register and every
## later test cascades from having no admin token. `down` without -v left
## that volume behind, which made this target single-use per machine.
## Dropping Valkey too resets the 10 req/min auth rate limiter that a
## back-to-back run otherwise trips.
##
## SECRET_KEY is ephemeral: the stack is destroyed at the end, so nothing
## encrypted under it outlives the run.
##
## DB_PASS is ephemeral for the same reason: docker-compose.yml no longer has
## a default database password, so the throwaway stack gets a random one.
##
## A failing run prints the migrate / server / worker logs before the stack
## goes, since `down -v` takes them with it. CI runs this nightly
## (.github/workflows/e2e-nightly.yml).
E2E_SECRET  := $(shell openssl rand -hex 32)
E2E_DBPASS  := $(shell openssl rand -hex 16)
E2E_PROJECT ?= onscreen-e2e
E2E_COMPOSE := docker compose -p $(E2E_PROJECT) -f docker/docker-compose.yml
E2E_ENV     := PG_PORT=55432 VALKEY_PORT=56379 SERVER_PORT=7090 DEBUG_PORT=7091 ONSCREEN_IMAGE=$(E2E_PROJECT)-server SECRET_KEY=$(E2E_SECRET) DB_PASS=$(E2E_DBPASS)
test-e2e:
	@$(E2E_ENV) $(E2E_COMPOSE) down -v >/dev/null 2>&1 || true
	$(E2E_ENV) $(E2E_COMPOSE) up -d --build --wait
	ONSCREEN_BASE_URL=http://localhost:7090 $(GO) test -tags e2e -count=1 -run E2E ./test/e2e/... ; ret=$$?; \
	[ $$ret -eq 0 ] || $(E2E_ENV) $(E2E_COMPOSE) logs --no-color --tail=300 migrate server worker; \
	$(E2E_ENV) $(E2E_COMPOSE) down -v; exit $$ret

## test-browser: run Playwright browser-driven specs from web/tests/e2e
## Requires a running OnScreen server reachable at $$BASE_URL (default
## http://localhost:7070) plus E2E_USERNAME / E2E_PASSWORD for the auth
## paths and E2E_GAPLESS_ALBUM for the gapless rollover spec. First
## run only: `make test-browser-install` to download browser engines.
## A fresh server needs its admin and a library first:
## `cd web && node tests/e2e/seed.mjs` (same env). CI runs the Chromium
## project nightly against a compose stack (.github/workflows/e2e-nightly.yml).
##
## Auto-rebuilds the embedded webui first if any file under web/src has
## changed since the last sync — a stale internal/webui/dist used to
## cause Playwright failures that looked like Svelte regressions but
## were really just "Go server still serving yesterday's bundle". The
## `find -newer` probe is cheap when nothing has changed.
test-browser:
	@if [ ! -f internal/webui/dist/_app/version.json ] || \
	    [ -n "$$(find web/src -type f -newer internal/webui/dist/_app/version.json -print -quit)" ]; then \
	  echo "==> embedded webui is stale relative to web/src; rebuilding"; \
	  cd web && npm run build && cd ..; \
	  rm -rf internal/webui/dist && cp -r web/dist internal/webui/dist; \
	fi
	cd web && npx playwright test

test-browser-install:
	cd web && npx playwright install --with-deps

## lint: run golangci-lint
lint:
	golangci-lint run ./cmd/... ./internal/...

## dev: start Vite dev server + Go server in dev mode side-by-side
## Override any var on the command line: make dev DATABASE_URL=...
##
## SECRET_KEY: when not supplied (env or `make dev SECRET_KEY=...`), a random
## per-checkout key is generated once into $(DEV_SECRET_FILE) (mode 0600,
## gitignored) and reused, so encrypted settings in the dev DB stay readable
## across runs. It used to default to a constant published in this file, and
## anyone who knows the SECRET_KEY can forge admin tokens and decrypt stored
## API keys. Upgrading a dev DB that was set up under the old constant: put
## that old value into $(DEV_SECRET_FILE) (or pass SECRET_KEY) to keep its
## encrypted settings readable.
## DB_PASS: docker-compose.yml requires it and reads it from docker/.env, so
## the dev DSN reads the same file and always matches the password the local
## Postgres container was initialised with. There is no default password.
DB_PASS          ?= $(shell sed -n 's/^DB_PASS=//p' docker/.env 2>/dev/null | tr -d "\"'")
DATABASE_URL     ?= postgres://onscreen:$(DB_PASS)@localhost:5432/onscreen?sslmode=disable
VALKEY_URL       ?= redis://localhost:6379
DEV_SECRET_FILE  := .dev-secret-key
dev:
	@if [ -z "$$SECRET_KEY" ] && [ ! -s $(DEV_SECRET_FILE) ]; then \
	  (umask 077 && openssl rand -hex 32 > $(DEV_SECRET_FILE)) && \
	  echo "==> generated a random dev SECRET_KEY in $(DEV_SECRET_FILE)"; \
	fi
	DATABASE_URL=$(DATABASE_URL) \
	VALKEY_URL=$(VALKEY_URL) \
	SECRET_KEY="$${SECRET_KEY:-$$(cat $(DEV_SECRET_FILE))}" \
	DEV_FRONTEND_URL=http://localhost:5173 \
	$(GO) run -tags dev $(CMD_SERVER) & GO_PID=$$!; \
	trap "kill $$GO_PID 2>/dev/null" EXIT; \
	cd web && npm run dev; \
	kill $$GO_PID 2>/dev/null

## docker: build Docker image
docker:
	docker build -f docker/Dockerfile -t onscreen .

## docker-up: start all services via docker-compose
docker-up:
	docker compose -f docker/docker-compose.yml up -d

## docker-down: stop all services
docker-down:
	docker compose -f docker/docker-compose.yml down

## coverage: generate test coverage report
coverage:
	$(GO) test -tags dev -count=1 -coverprofile=coverage.out ./internal/...
	$(GO) tool cover -html=coverage.out -o coverage.html
	@echo "Coverage report: coverage.html"

## fmt: format Go and frontend code
# Only the repo's own Go files: third_party/ holds patched copies kept
# byte-for-byte upstream outside the patch hunks (see each README.onscreen.md),
# and a plain `goimports -w .` would also walk node_modules and any
# .claude/worktrees checkouts. xargs keeps the file list under the Windows
# command-line limit.
fmt:
	git ls-files -z --cached --others --exclude-standard -- '*.go' ':!:third_party/' | xargs -0 goimports -w
	cd web && npx prettier --write .

## check: run lint + unit tests (pre-push convenience)
check: lint test-unit
	cd web && npm run check

## deploy: full build + migrate + restart (requires DATABASE_URL, server running on :7070)
deploy: frontend tvui
	mkdir -p $(BUILD_DIR)
	$(GO) build $(GOFLAGS) -ldflags "$(LDFLAGS)" -o $(BUILD_DIR)/server $(CMD_SERVER)
	$(GO) build $(GOFLAGS) -ldflags "$(LDFLAGS)" -o $(BUILD_DIR)/worker $(CMD_WORKER)
	$(MAKE) --no-print-directory migrate
	@echo "Build complete. Restart the server to pick up changes."

## clean: remove build artifacts
clean:
	rm -rf $(BUILD_DIR)
	rm -rf web/dist web/.svelte-kit internal/webui/dist
	rm -rf clients/xbox/build clients/xbox/.svelte-kit
	find internal/tvui/dist -mindepth 1 ! -name .gitkeep -exec rm -rf {} +
	rm -rf clients/desktop/src-tauri/target

# ── Desktop client (Tauri 2) ───────────────────────────────────────────────
# Build pipeline for clients/desktop. First run on a new machine
# needs `make client-deps` to install the Tauri CLI; subsequent
# `client-check` / `client-dev` / `client-build` calls assume it's
# present.

CLIENT_DESKTOP_DIR := clients/desktop/src-tauri
# Same pin as .github/workflows/desktop-client.yml, linux-build/Dockerfile
# and clients/desktop/build.ps1.
TAURI_CLI_VERSION  := 2.13.1

## client-deps: install the Tauri 2 CLI globally (one-time per dev box)
client-deps:
	cargo install tauri-cli --locked --version "$(TAURI_CLI_VERSION)"

## client-check: cargo check the desktop client (~30s after first cache fill)
## Fast smoke test that proves the Rust + cpal + claxon + ureq stack
## (and its unit tests) compiles without going through a full bundle.
## Run this first when you don't trust a Rust change; CI runs the tests.
client-check:
	cd $(CLIENT_DESKTOP_DIR) && cargo check --locked --all-targets

## client-dev: launch the desktop client pointing at the Vite dev server
## Starts Vite in the background (web/dev mode at :5173) and runs
## tauri dev so the webview hot-reloads on Svelte changes. Tauri config
## already points devUrl at :5173 — this target just orchestrates the
## two processes and tears Vite down on exit so you don't have to.
client-dev:
	cd web && npm run dev & VITE_PID=$$!; \
	trap "kill $$VITE_PID 2>/dev/null" EXIT; \
	cd $(CLIENT_DESKTOP_DIR) && cargo tauri dev; \
	kill $$VITE_PID 2>/dev/null

## client-build: produce the platform installer in target/release/bundle
## On first run after a clean checkout the cargo step downloads ~300+
## crates and takes 5-10 minutes; subsequent builds with a warm cache
## land in 30-90 seconds. Output paths printed by tauri at the end.
## --locked: the committed Cargo.lock, as CI builds it.
client-build: frontend
	cd $(CLIENT_DESKTOP_DIR) && cargo tauri build -- --locked

## client-build-linux: Linux desktop installers (.deb/.rpm/.AppImage) in Docker -> dist/desktop-linux
## Needs only Docker (no Rust or GTK headers on the host): the image in
## clients/desktop/linux-build matches CI's Linux leg. The named volumes keep
## cargo's target dir and registry between runs. DESKTOP_VERSION=X.Y.Z stamps
## that version instead of tauri.conf.json's, as CI does from a v* tag.
client-build-linux: frontend
	docker build -t onscreen-desktop-linux clients/desktop/linux-build
	mkdir -p dist/desktop-linux
	docker run --rm -v "$(CURDIR):/src:ro" -v "$(CURDIR)/dist/desktop-linux:/out" \
		-v onscreen-desktop-target:/target \
		-v onscreen-desktop-cargo:/usr/local/cargo/registry \
		$(if $(DESKTOP_VERSION),-e DESKTOP_VERSION=$(DESKTOP_VERSION)) \
		onscreen-desktop-linux

## help: display this help
help:
	@grep -E '^## ' $(MAKEFILE_LIST) | sed 's/## //'
