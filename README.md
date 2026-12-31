# OnScreen

A modern, open-source media server. PostgreSQL-native. Single binary. Native clients across web, desktop, TV, and phone.

> **Status:** v3.3.0 is the current release ([docs/releases/v3.3.0.md](docs/releases/v3.3.0.md)). From v3.2 there are no migrations and nothing to configure. Coming from v3.1 or older, read [docs/releases/v3.2.0.md](docs/releases/v3.2.0.md) and the upgrade notes in [CHANGELOG.md](CHANGELOG.md) first: the first start re-seals 2FA secrets and runs watch-history retention. New in v3.3: **night mode** (quieter loud scenes, clearer speech), a **playback speed for video**, **IMDb, Rotten Tomatoes and Metacritic scores beyond the web app**, a **backup restore that replaces everything or changes nothing**, and new installs that **no longer connect to Postgres as a superuser**. The apps from a store, except Xbox, get the new player features with a later update of their own. v3.2 brought: a **security and performance review of the whole server** with all 65 findings fixed (sign-in, two-factor, backups, object storage, linked media, crafted files), **faster grids, Continue Watching and directory scans**, **watch-history retention that works again**, and **remuxed MP4s that play on Roku**. v3.1 brought: the **desktop app plays video again**; **English audio and subtitles by default**, with subtitles **when the audio isn't in your language**; a **resume floor** so a few seconds of a film don't put it in Continue Watching; **ffmpeg 9.1**; **Intel and AMD GPU drivers in the Docker image** (not yet tested on hardware); and files that fail to play are **checked for damage** at once. Since v2.4, a breaking API change lands only when every first-party client moves with it (see [docs/server-lock.md](docs/server-lock.md)); v3 removes only routes and fields that no OnScreen app used. A private beta is running. v3.0 brought: the apps and the server's own text in **Spanish and Simplified Chinese** (machine translations; corrections welcome); **Dolby Vision profile 5 tone-mapped to SDR**; **Dolby audio encoded for AV receivers**; **search that forgives partial words, accents and typos**, with search inside a library and an **A–Z rail**; Dolby Vision profile 7 → 8.1 in the standard Docker image; **DSD** in the desktop app and **Steam Deck TV mode**; and a security review of the whole server and every client. Headline v2.7: **plugin metadata and scheduled tasks**; **audio passthrough on full transcodes** and video profile/level matching; a **default database backup** task with a restore drill; a **monitoring pack**; the **Xbox app plays HEVC, HDR10 and Dolby Vision**; and Roku seek thumbnails. Per-platform store-submission state in [docs/comparison-matrix.md](docs/comparison-matrix.md).

## Why another media server?

Plex, Jellyfin, and Emby are all great — OnScreen exists because we wanted something that:

- Runs on **PostgreSQL** instead of SQLite, so it scales past a single machine and plays well with existing database tooling.
- Ships as a **single Go binary** plus a static SvelteKit bundle — no plugin host, no runtime metadata server, no Python.
- Treats **watch state as an event log** (immutable play/pause/seek/stop), not a mutable `last_viewed_at` column. A database trigger rolls the log up into per-user progress, so every client reads the same state, and marking something watched never rewrites the log, so play counts and analytics stay intact.
- Has a **native web player** built around HLS with hardware-accelerated transcoding (NVENC, QSV, VAAPI), HDR tonemapping, and proper mobile gestures — not a third-party web-only skin over Plex's stream URLs.
- **Live TV, DVR, and hardware transcoding ship in core**, no Plex Pass / Emby Premiere gate.
- **OIDC, SAML, and LDAP** are first-class auth providers, no plugin install.
- A **native bit-perfect audio engine** (Windows WASAPI exclusive + ReplayGain enforcement; DSD played as PCM on any output, or as DoP on request) ships in the desktop client today.
- Is **AGPLv3**. Forks and self-hosters get the same freedom the code was written with. (The LG webOS client and the Xbox TV app are Apache-2.0; see [License](#license).)

For the full feature comparison vs Plex / Emby / Jellyfin (14 sections, plus "Where OnScreen leads / trails"), see [docs/comparison-matrix.md](docs/comparison-matrix.md). Highlights:

| | OnScreen | Plex | Jellyfin | Emby |
|--|--|--|--|--|
| Database | PostgreSQL | SQLite | SQLite | SQLite |
| License | AGPLv3 (LG webOS + Xbox TV app: Apache-2.0) | Proprietary | GPLv2 | Proprietary |
| Live TV / DVR | ✅ core | 💎 paid | ✅ core | 💎 paid |
| OIDC / SAML / LDAP | ✅ core | ❌ | 🧩 plugins | 💎 LDAP only, paid |
| Hardware transcode | ✅ core | 💎 paid | ✅ core | 💎 paid |
| Bit-perfect WASAPI | ✅ core | Plexamp | ❌ | ❌ |
| Books (CBZ + CBR + EPUB) | ✅ core | ❌ | ✅ core, more formats | ⚠ partial |
| Multi-node transcode fleet | ✅ core | ❌ | ⚠ rffmpeg, shared storage | ❌ |

## Features

**Library**
- Movies, TV shows, **anime** (typed library with AniList primary metadata), music, photos, **audiobooks**, **books / comics** (CBZ + CBR + EPUB), **music videos**, **home videos**, **podcasts** (RSS feed subscriptions with auto-download and retention, or local files); all scanned with ffprobe / EXIF / tag readers
- TMDB + TVDB + AniList + MusicBrainz metadata enrichment with Cover Art Archive fallback
- IMDb, Rotten Tomatoes and Metacritic scores on movies and shows in every app (Kodi: for the movie that is playing); optional OMDb key, and an hourly task keeps them fresh without going over the key's daily limit
- Watching status (Plan to Watch / Watching / On Hold / Completed / Dropped) — generic, not anime-only — synced across every client, with a Watchlist page that lists each status in every app except Kodi, which lists Plan to Watch
- TMDB franchise collections, created automatically once two films of a collection are in the library; the collection page lists the missing films with a Request button
- Audiophile-grade music: ID3/Vorbis/MP4 tag reading, MusicBrainz IDs, ReplayGain (track + album, applied by the web player and the desktop engine), bit depth, sample rate, channel layout, lossless detection
- Audiobook hierarchy: `book_author → book_series → audiobook → audiobook_chapter` with multi-file resume snapping to chapter boundary
- Photo libraries with EXIF (camera, lens, GPS, capture time), date-grouped browsing, EXIF search, a map view of geotagged photos (web app and Android phone app), and photo albums in the web app
- Home videos as a distinct type with on-disk metadata edits (rename file + stamp mtime so user titles travel across tools)
- Admin dedupe for shows/movies (handles `"Title"` vs `"Title YYYY"`, apostrophes, `&` vs `and`, HTML entities; a title that extends another, like a spin-off, is left for Fix Match)

**Playback**
- Native SvelteKit web player with direct play, remux, and full transcode fallback
- HLS transcoding via FFmpeg with hardware encoder auto-detection (NVENC, QuickSync, AMF, VAAPI), AV1 encode on supported hardware
- On-demand adaptive-bitrate HLS ladder (Jellyfin-style — one ffmpeg per rung, transcoded on demand) with H.264 / HEVC / AV1 rungs, capped at the client-requested height
- HDR → SDR tonemapping on the GPU via libplacebo/Vulkan (vendor-agnostic), with OpenCL and software zscale fallbacks
- HEVC direct play on Safari and other HEVC-capable browsers
- Night mode (quieter loud scenes, clearer speech) and a playback speed for video, 0.5× to 2×
- JavaScript subtitle renderer with PTS offset detection and sync adjust in steps of 0.1 s and 1 s
- Subtitle OCR for image-based formats (PGS, VOBSUB, DVB) — ffmpeg + tesseract converts cues to WebVTT
- OpenSubtitles search and download from inside the player; OCR'd and downloaded subs share one `external_subtitles` table
- Per-session supersede — one stream per user/item; opening the same item on a phone stops the in-progress TV session
- Trickplay seek-bar thumbnails, generated automatically after scans with a nightly backfill (per-library switch)
- Intro / credits markers (auto + manual) with per-episode skip prompts
- Chapter navigation (jump-to-chapter, next/prev buttons)
- "Play on…" — send what you're watching in the web player to another of your devices
- Chromecast casting from the web player and the Android phone app, with Google's built-in receiver: any video, remuxed or transcoded to HLS when the Chromecast can't play the file as-is
- Home rows: Continue Watching split into TV / Movies / Other (titles can be removed), Next Up, Plan to Watch, Recently Added per library, Trending; smart playlists (rule-based, query-time eval)
- Mark watched / unwatched on items, seasons and shows; watched badges, unwatched counts, a watch filter and "Surprise me" in library grids
- Event-sourced watch state (immutable `watch_events` partitioned by month, rolled up per user and item by a trigger)

**Native clients**
- **Web** (SvelteKit) — touch-optimised player, bottom-sheet menus, orientation lock, safe-area insets
- **Desktop** (Tauri 2; Windows and Linux installers attached to each GitHub Release, not yet code-signed; macOS isn't built, since cpal fails to compile there with E0277 — see [clients/desktop/README.md](clients/desktop/README.md)) — reuses the SvelteKit bundle in a system webview; native Rust audio engine outside the webview decodes through symphonia 0.6 and writes raw `IAudioClient` in `AUDCLNT_SHAREMODE_EXCLUSIVE` (bit-perfect, OS mixer bypassed); ReplayGain enforcement; OS now-playing widget; OS media keys; system tray. Launched from Steam's Gaming Mode on a Steam Deck it shows the controller-driven TV app instead (not yet checked on a Deck). A Microsoft Store package for Windows is ready but not yet submitted.
- **Android TV / Google TV** (Leanback + Media3) — 1.6.0, [on Google Play](https://play.google.com/store/apps/details?id=tv.onscreen.android).
- **Fire TV** (a `firetv` flavor of the Android TV app) — live on the Amazon Appstore since 2026-06-18; 1.5.0 is the live build, and 1.6.0 is in Amazon's review.
- **Android phone** (Compose + Material 3) — book/comic reader (CBZ/CBR/EPUB), Chromecast casting of any video, Android Auto (music, audiobooks, podcasts), picture-in-picture, WorkManager-backed offline downloads, pair-PIN SSO bridge; on tablets and Chromebooks a navigation rail, two-pane pages and keyboard shortcuts. [On Google Play](https://play.google.com/store/apps/details?id=tv.onscreen.android), the same listing as the TV app.
- **Meta Quest** (a `quest` flavor of the phone app, a 2D panel app) — [in the Meta Horizon Store](https://www.meta.com/experiences/onscreen/1505662011624106/).
- **Samsung Tizen** (SvelteKit + tizen-package) — hardware-verified on a Samsung QN75Q80B 2022 panel; AVPlay HEVC + HDR10 + audio passthrough confirmed. 1.1.1 is in Samsung's certification.
- **LG webOS** (SvelteKit + ares-package) — runs on an LG C1 (webOS 6); 1.0.0 (app ID `com.onscreen.tv`, listed as "OnScreen", webOS 6.0 / 2021 and later) is in LG Content Store QA, with a second package for LG's Full HD models.
- **Roku** (BrightScript + SceneGraph) — runs on a Roku Streaming Stick 4K; 1.0.0 is [in the Roku Channel Store](https://my.roku.com/account/add?channel=V5XPLDR) (US, Canada and UK; code V5XPLDR) since 2026-11-09; 1.2.0 is in Roku's review.
- **Kodi** (Python add-on, Kodi 20+) — browse and play through Kodi's own interface and player, with the server's play decision, remux / transcode sessions, PIN sign-in and progress reports. Install it from the repository at [on-screen.tv/kodi](https://on-screen.tv/kodi/), which keeps it up to date ([clients/kodi/README.md](clients/kodi/README.md)).
- **Xbox** — a UWP shell over the TV web app the server serves at `/tvapp/`, with video in the console's own player: HEVC, 4K HDR10 and Dolby Vision 8.1, the TV switched to the matching mode. Run on an Xbox Series X; [in the Microsoft Store](https://apps.microsoft.com/detail/9N58M48F5XMW) since 2026-11-19.
- **`onscreen-cli`** — a terminal client that browses a server and plays through mpv.
- See [docs/comparison-matrix.md](docs/comparison-matrix.md) for current per-platform store-submission state, and [docs/store-assets/](docs/store-assets/) for all the screenshots / icons / banners uploaded to each console.

**Multi-user & policy**
- OIDC, SAML 2.0 SP-initiated SSO with JIT provisioning, LDAP with group sync — all core, no plugin install
- TOTP two-factor auth for self-hosted local accounts (enrolment + QR provisioning, verify-on-login across web and every native client), no vendor-cloud account required
- PASETO v4 local tokens, refresh rotation, a per-file streaming token (24h, file_id-bound) and a purpose-scoped asset token for cross-origin `?token=` URLs (artwork, SSE, players) — neither honoured as a general API Bearer, so native players don't drop streams at access-token expiry and a leaked asset URL can't become a general credential
- Managed profiles (up to 20 per account) with per-profile watch state, favorites, language prefs
- Library `is_private` flag with public/private union semantics; auto-grant template for new users; admin "view as" middleware
- Parental content-rating ceiling per profile, enforced in hub queries, search, and items
- User favorites, in-app SSE notifications

**Operations**
- Theme toggle (light/dark) with system-preference detection and FOUC prevention
- Image proxy / thumbnailer with `?w=` resize, responsive `srcset`, CDN-friendly cache headers
- Multi-node transcode fleet: a separate `worker` binary joins the primary's queue, with **cost-weighted, capability-aware dispatch** — a 4K stream weighs ~4× a 1080p one (not "one session"), HDR jobs route to GPU-tonemap nodes and AV1 output to AV1-capable nodes, with per-node load % and an admin-settable max-sessions cap in the fleet UI
- **Storage-less workers** pull the source from the primary over HTTP (per-file token) — no shared NFS/SMB mount required on every node; opt-in Intel QSV hardware HEVC decode offload per worker
- **Pluggable media storage** — local disk by default, or S3-compatible object storage (S3 / MinIO / Backblaze B2 / Wasabi / Cloudflare R2) set live from the admin UI; every read **and** write path routes through it, with `SignedURL` CDN offload so cacheable bytes skip the app tier
- **Optional HA across every tier** (all off by default): Valkey Sentinel, a multi-host Postgres failover DSN over streaming replication, **static-ABR** pre-encode of popular titles (served straight from the CDN, not the live fleet), and multi-site active/passive DR with per-site content addressing + a `/health/cluster` role/lag surface — see [docs/dr-runbook.md](docs/dr-runbook.md)
- Webhooks with HMAC-SHA256 signing and retry (compatible with Overseerr/Tautulli receivers)
- Import from Plex, Jellyfin or Emby: each user's watched state, resume points, ratings, favorites, playlists and play history, matched by file path, show folder and TMDB / TVDB / IMDb ID, with a preview before anything is written
- Notification agents — Discord, Telegram, ntfy, Gotify and email — for requests, reported problems, new content, failed tasks/backups and transcode-worker outages
- TMDB discover + request workflow inline in search — no Overseerr / Ombi / Jellyseerr companion needed: per-user auto-approve and quotas, season-level TV requests, an approve dialog (instance / quality profile / root folder), live Radarr/Sonarr download status, and an Upcoming calendar
- "Report a problem" for users, and an admin Library health page (open reports, integrity-probe results, unmatched / missing-art counts) with one-click Radarr/Sonarr re-grab
- `/health/ready` gated on schema-vs-code parity — container stays unhealthy until `goose up` has run; optional `AUTO_MIGRATE=true` applies pending migrations on startup for single-container deploys with no separate migrate step
- Backup/restore round-trip with schema-version gating (`409 DUMP_NEWER_THAN_SERVER` on a too-new dump, an older one is migrated forward); a restore is one transaction: a damaged file changes nothing, and once the file has been sent, closing the browser doesn't stop it
- Prometheus metrics on a separate port
- OpenTelemetry tracing (OTLP/gRPC) — auto-instruments HTTP + Postgres; logs carry trace IDs
- Admin logs API (in-process 2000-entry slog ring buffer) for environments without SSH/kubectl access
- Audit log of admin / playback / auth events
- Analytics dashboard (play counts, bandwidth, codec distribution, top played) with Now Playing — user, device, LAN/remote, decision and transcode reasons — and an admin Stop for any stream

## Quick Start

### Prerequisites

- Go 1.27+ and Node.js 26+ (only for building from source)
- PostgreSQL 16+
- Valkey (or Redis) 7+
- FFmpeg for transcoding — `onscreen-ffmpeg` image if you want NVENC/HDR

### Docker (recommended)

Release images are published to `ghcr.io/collinjaycock/onscreen` (tags `3.3.0`, `3.3`, `3`). The quickest start is the Compose file at [on-screen.tv/install.html](https://on-screen.tv/install.html), which brings PostgreSQL and Valkey with it. To build your own instead: `docker build -f docker/Dockerfile -t onscreen .`

```bash
# Make the key once, keep the file, and run this in the folder it is in:
# OnScreen encrypts the API keys and passwords you enter in Settings with it,
# and can't read them with another key.
# Updating a container that you started without this file? Save its key first:
#   docker inspect -f '{{range .Config.Env}}{{println .}}{{end}}' CONTAINER | grep '^SECRET_KEY=' > onscreen.env
grep -qs '^SECRET_KEY=.' onscreen.env || echo "SECRET_KEY=$(openssl rand -hex 32)" > onscreen.env

docker run -p 7070:7070 \
  --env-file onscreen.env \
  -e DATABASE_URL="postgres://onscreen:${DB_PASS}@postgres:5432/onscreen?sslmode=disable" \
  -e VALKEY_URL="redis://valkey:6379" \
  -v /your/media:/media:ro \
  -v onscreen-backups:/var/backups/onscreen \
  ghcr.io/collinjaycock/onscreen:3.3.0

# Prometheus metrics (and /debug/pprof) bind to 127.0.0.1:7071 inside the
# container by default. To scrape them, add
#   -p 127.0.0.1:7071:7071 -e METRICS_ADDR=0.0.0.0:7071
# and keep that port off the public network.

# Migrations are bundled. Either run them once per release:
docker exec <container> sh -c 'goose -dir /migrations postgres "$DATABASE_URL" up'
# (equivalently: docker exec <container> /usr/local/bin/server migrate, which
#  also copes with pool_* parameters in DATABASE_URL; goose refuses them)
# …or set AUTO_MIGRATE=true on the container to apply them on startup —
# recommended for single-container deploys with no separate migrate step.
```

For GPU transcoding: on Intel and AMD the standard image needs only the GPU device passed in ([docker/docker-compose.vaapi.yml](docker/docker-compose.vaapi.yml)); NVIDIA uses [docker/Dockerfile.gpu](docker/Dockerfile.gpu). Both, and the multi-worker example, are in [docs/deployment.md](docs/deployment.md).

### Dev setup

```bash
# 1. Start dependencies. docker-compose.yml requires a DB password and a
#    SECRET_KEY; keep both in docker/.env (gitignored). The Makefile reads the
#    password from there too.
echo "DB_PASS=$(openssl rand -hex 24)" >> docker/.env
echo "SECRET_KEY=$(openssl rand -hex 32)" >> docker/.env
docker compose -f docker/docker-compose.yml up -d postgres valkey

# 2. Run migrations (DATABASE_URL defaults to the local DB with that password)
make migrate

# 3. Run in dev mode (Go API on :7070, Vite on :5173)
make dev
```

Navigate to `http://localhost:5173`, create your admin account, add a library, and scan.

## Configuration

Bootstrap-class settings — needed before the admin Settings UI exists — live in env vars:

| Variable | Required | Description |
|----------|----------|-------------|
| `DATABASE_URL` | ✓ | PostgreSQL DSN. Accepts a multi-host failover DSN (`…@primary,standby/db?target_session_attrs=read-write`) for HA |
| `VALKEY_URL` | ✓ | Valkey/Redis connection string |
| `SECRET_KEY` | ✓ | 32+ byte secret for token encryption |
| `DATABASE_RO_URL` | | Read replica DSN (falls back to `DATABASE_URL`) |
| `LISTEN_ADDR` | | API server bind address (default `:7070`) |
| `LINK_LISTEN_ADDR` | | Port other homes' OnScreen servers connect to (default `:7369`; nothing listens until Settings ▸ Linked servers turns it on) |
| `OUTPOST` | | `true` makes a new, empty server an outpost of another one (default `false`; see [docs/outposts.md](docs/outposts.md)) |
| `KEEP_PATH` | | Where an outpost keeps films of its main server; needs a big disk (default: `kept` in `CACHE_PATH`) |
| `METRICS_ADDR` | | Prometheus metrics + pprof bind (default `127.0.0.1:7071`; unauthenticated, so expose only on a private network) |
| `TRUSTED_PROXIES` | | Comma-separated CIDRs / IPs allowed to set `X-Forwarded-*` (unset trusts any loopback or private-network peer; set it to your reverse proxy) |
| `TLS_CERT_FILE` / `TLS_KEY_FILE` | | Built-in HTTPS (operator-provided PEM) |
| `PUBLIC_SEGMENT_BASE_URL` | | Host that players fetch HLS playlists / segments from, e.g. a direct connection that bypasses a CDN or tunnel (default same-origin) |
| `RTMP_ENABLED` / `RTMP_LISTEN_ADDR` | | Embedded RTMP ingest for OBS / ffmpeg "go live" broadcasts (default off; set `RTMP_ENABLED=true` to listen on `:1935`) |
| `DISCOVERY_ENABLED` / `DISCOVERY_PORT` | | LAN discovery broadcast (default on, UDP `7368`) |
| `ALLOW_PUBLIC_SETUP` | | Allow first-run admin creation from a public address (default off: loopback / private network only) |
| `NODE_ID` | | This node's identity for its per-node settings row (default the host name) |
| `TMDB_API_KEY` | | TMDB v3 key — seeded into Settings on first run |
| `TVDB_API_KEY` | | TVDB v4 key — seeded into Settings on first run |
| `AUTO_MIGRATE` | | Apply pending DB migrations on startup (default off; for single-container deploys) |
| `VALKEY_SENTINEL_ADDRS` | | Sentinel addrs → HA Valkey failover (default off) |
| `PUBLIC_ASSET_CACHE` | | Make app-served artwork CDN-cacheable (default off; or **Settings ▸ System**) |
| `STATIC_ABR_ENABLED` | | Pre-encode popular titles' ABR ladders to the store (default off; or **Settings ▸ System**) |
| `SITE_ID` | | Names this site for multi-site DR; shown at `/health/cluster` |

Most of the rest — public URL, log level, CORS allow-list, OIDC / SAML / LDAP, SMTP, OpenTelemetry endpoint, transcode tuning, **object storage (S3 / MinIO / Backblaze B2 / Wasabi / R2)**, and cluster-wide toggles (ABR, retention, asset cache, static-ABR) under **Settings ▸ System** — is configured from the admin Settings UI, stored in `server_settings`. Env vars above act as the initial default; a stored override wins. Node/site-specific values (connection strings, secret key, bind addresses, paths, `SITE_ID`, per-worker hardware) stay env, since settings replicate across sites.

See [docs/deployment.md](docs/deployment.md#environment-variables) for every environment variable, and [docs/dr-runbook.md](docs/dr-runbook.md) for HA / multi-site operations.

## Architecture

1. **PostgreSQL-native** — not a SQLite port. Uses partitioned tables, materialized views, and `tsvector` full-text search.
2. **Stateless API tier** — horizontally scalable behind a load balancer; session state lives in Valkey.
3. **Event-sourced watch state** — every play/pause/seek/stop is an immutable row in `watch_events`; current state is derived.
4. **Single binary** — `go build ./cmd/server` produces one executable with the web app and the TV app embedded.
5. **Plain SQL** — queries authored as `.sql` files and compiled to type-safe Go via [sqlc](https://sqlc.dev).

Full design: [ARCHITECTURE.md](ARCHITECTURE.md). REST reference: [docs/api/openapi.yaml](docs/api/openapi.yaml) (error codes: [docs/api/ERROR_CODES.md](docs/api/ERROR_CODES.md)).

## Development

```bash
make help          # show all targets
make build         # build frontend + TV app (/tvapp/) + server + worker
make test-unit     # fast unit tests (<10s)
make test-int      # integration tests (requires Docker)
make lint          # golangci-lint
make generate      # regenerate sqlc code
```

See [CONTRIBUTING.md](CONTRIBUTING.md) for the full dev setup, code style, and PR workflow.

## License

AGPLv3. See [LICENSE](LICENSE).

Two exceptions are licensed under the Apache License 2.0: the LG webOS TV client in [`clients/webos`](clients/webos) (see [clients/webos/LICENSE](clients/webos/LICENSE)) and the Xbox TV app and shell in [`clients/xbox`](clients/xbox) (see [clients/xbox/LICENSE](clients/xbox/LICENSE)). The server embeds the `clients/xbox` build and serves it at `/tvapp/`; that code keeps its Apache-2.0 license inside the AGPLv3 server binary. The server and every other client remain AGPLv3.

By contributing, you agree your work will be licensed under the same terms as the part of the repository it changes: Apache-2.0 under `clients/webos` and `clients/xbox`, AGPLv3 everywhere else.
