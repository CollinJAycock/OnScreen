# OnScreen Production Deployment Guide

## Prerequisites

| Dependency | Version | Purpose |
|------------|---------|---------|
| PostgreSQL | 16+ | Primary data store. Uses the `pg_trgm`, `pgcrypto` and `unaccent` extensions, which ship with PostgreSQL. |
| Valkey or Redis | 7+ | Sessions, job queue, rate limiting |
| FFmpeg | Latest stable | Transcoding, `ffprobe` media analysis |
| Go | 1.26+ | Building from source (bare metal only) |
| Node.js | 26+ | Building frontend from source (bare metal only) |
| goose | v3 | Running database migrations (bundled in the Docker image) |

---

## Ports

| Port (default) | Env | Purpose | Exposure guidance |
|---|---|---|---|
| `:7070` | `LISTEN_ADDR` | HTTP/S API + web UI | Public (front with TLS / reverse proxy) |
| `127.0.0.1:7071` | `METRICS_ADDR` | Prometheus `/metrics` **and unauthenticated `/debug/pprof`** | Loopback by default — keep private. pprof leaks heap/goroutine memory (live tokens), cmdline, and webhook URLs. Only widen behind a firewall. |
| `:1935` | `RTMP_LISTEN_ADDR` (only with `RTMP_ENABLED=true`; off by default) | RTMP "go live" ingest | Reachable by broadcasters; publishes require a valid stream key. Until a publish is authorized a peer may send at most 64 KiB, and at most 64 such unauthenticated connections are open at once (8 per source IP, or per IPv6 /64); more are hung up on. |
| `:7369` | `LINK_LISTEN_ADDR` (only while Settings ▸ General ▸ Linked servers lets others connect; off by default) | Other homes' OnScreen servers | Only needed when they don't connect through the web address. Forward it straight to the server, not through a reverse proxy or CDN. Refuses every caller that isn't a linked server; see [security.md](security.md). |
| `:7073` | `WORKER_ADDR` (standalone `cmd/worker`) | Transcode-fleet HLS segment server | Requires a `SECRET_KEY`-derived bearer, so every fleet node needs the same `SECRET_KEY`. The embedded worker binds loopback. |
| `:7368/udp` | `DISCOVERY_PORT` | LAN auto-discovery | Unauthenticated; answers only loopback / private / link-local senders with server name / machine-id / version. Set `DISCOVERY_ENABLED=false` on untrusted L2 segments. |

The standalone worker also serves `/health/live` and `/health/ready` on
`WORKER_HEALTH_ADDR` (default `:7074`). See [security.md](security.md) for the
rest of the network posture.

---

## Environment Variables

### Required

| Variable | Description | Example |
|----------|-------------|---------|
| `DATABASE_URL` | PostgreSQL connection string | `postgres://onscreen:secret@localhost:5432/onscreen?sslmode=disable` |
| `VALKEY_URL` | Valkey/Redis connection string | `redis://localhost:6379` |
| `SECRET_KEY` | AES-256-GCM encryption key (32 bytes). Accepts hex (64 chars), base64 (~44 chars), or a raw string (32+ chars) | `openssl rand -hex 32` |

### Database

| Variable | Default | Description |
|----------|---------|-------------|
| `DATABASE_RO_URL` | Falls back to `DATABASE_URL` | Read-replica connection string. Set this if you run a read replica for query offloading, or to change the read pool's 30-second statement timeout (see below). |

Each of the two connection pools (read-write and read) holds 2 connections per CPU, at least 4 and at most 20. To size them yourself, add `pool_max_conns` (and optionally `pool_min_conns`) to the connection string, e.g. `...?sslmode=disable&pool_max_conns=10`; a value there wins over the default. Keep both pools together under PostgreSQL's `max_connections` (default 100).

Only the server's pools read the `pool_*` parameters. PostgreSQL refuses them as connection settings, so the `goose` CLI, which passes them on, fails to connect, and `psql`, `pg_dump` and `pg_restore` refuse the whole connection string. OnScreen drops them wherever it hands the URL on: backups (`pg_dump`), restores, migrations (`server migrate`, `AUTO_MIGRATE`, and the goose runs in `make migrate`, the Linux package's `migrate.sh` and `docker/deploy-gpu.sh`) and the settings it reads at boot. For backups it also drops pgx's own `default_query_exec_mode`, which the HA compose sets and libpq refuses too. A tool you run on the URL yourself needs a copy without them; for the `pool_*` ones, `printf '%s' "$DATABASE_URL" | sh scripts/dsn-without-pool-params.sh` prints it.

The read pool cancels any statement that runs longer than 30 seconds (`statement_timeout`, set with a `SET` after each connection opens, which works through pgBouncer in session mode). A few background reads on it have a longer budget of their own and run in their own read-only transaction with that limit instead: the home page's Trending row (2 minutes; it is fetched in the background and cached) and the static-ABR pre-encode's popularity pass (10 minutes). The read-write pool, which also runs migrations, refreshes, backups and purges, has no limit.

To change the read pool's limit when it connects straight to PostgreSQL, set `DATABASE_RO_URL` to a copy of `DATABASE_URL` with `statement_timeout` added (e.g. `...?sslmode=disable&statement_timeout=60s`, or `0` for none). Do this on a single-node install too: there `DATABASE_RO_URL` is normally unset and falls back to `DATABASE_URL`. **Never add `statement_timeout` to `DATABASE_URL`.** `psql`, `pg_dump` and `pg_restore` refuse it in a connection string, so backups fail, and every connection the server opens from `DATABASE_URL` (the read-write pool, `server migrate`, `AUTO_MIGRATE`) would get the limit, cancelling any migration, matview refresh or purge that runs longer. pgBouncer refuses the parameter as well, so don't add it to a URL that points at pgBouncer; the 30-second limit applies there.

### Cache

| Variable | Default | Description |
|----------|---------|-------------|
| `CACHE_PATH` | `~/.onscreen/cache/artwork` | Directory for resized artwork cache. Override to put the cache on a faster disk. |

### Server

Many of these are the *initial default* for a value editable in the admin UI; a
saved value wins over the env var, and a change takes effect on the next restart.

- **Per-node** (Settings ▸ Nodes): `LISTEN_ADDR`, `METRICS_ADDR`, `CACHE_PATH`,
  `WORKER_HEALTH_ADDR`, `STATIC_ABR_ROOT`, `SITE_ID`, `TRANSCODE_QSV_DECODE`,
  `DISABLE_EMBEDDED_WORKER`.
- **Cluster-wide** (Settings ▸ System): `RETAIN_MONTHS`, `SERVER_NAME`,
  `DISCOVERY_ENABLED`, `DISCOVERY_PORT`, `TMDB_RATE_LIMIT`, `PUBLIC_ASSET_CACHE`,
  `STATIC_ABR_ENABLED`, and the scan settings below.
- **Settings ▸ Transcode:** the output ceilings and ABR ladder (see
  [Transcoding](#transcoding)).
- **Env-only:** `NODE_ID`, `IGNORE_NODE_DB_CONFIG` and the connection strings
  (needed before the settings tables are reachable), and every other variable
  on this page not listed above.

The public URL and the log level have no env var: set them in **Settings ▸
General ▸ Server** (restart-required).

| Variable | Default | Description |
|----------|---------|-------------|
| `NODE_ID` | host name | Identity used to key this node's row in `node_settings` (Settings ▸ Nodes) and to route DVR post-processing. A container's host name changes every time it is recreated (an upgrade), so set a fixed value on a single-server install; the shipped `docker-compose.yml`, TrueNAS compose file and Unraid template set `NODE_ID=onscreen` (add it to a compose file you wrote yourself). Must be unique per replica: leave it unset on replicas that share one configuration (the HA stack), so each keeps its own host name. An install that pinned `hostname:` or uses host networking has its per-node settings saved under that host name (still listed under Settings ▸ Nodes): set `NODE_ID` to the old host name when upgrading to keep them. |
| `IGNORE_NODE_DB_CONFIG` | `false` | Break-glass: boot from env/defaults only, ignoring the `node_settings` row. Recovers a node locked out by a bad bind address. |
| `LISTEN_ADDR` | `:7070` | Address the HTTP server binds to (per-node UI override). |
| `METRICS_ADDR` | `127.0.0.1:7071` | Address for the Prometheus metrics endpoint and `/debug/pprof` (per-node UI override). In a container, set `0.0.0.0:7071` and keep the published port loopback-only. |
| `RETAIN_MONTHS` | `24` | How many months of watch history to retain |
| `TLS_CERT_FILE` | (none) | PEM-encoded certificate chain. When set with `TLS_KEY_FILE`, serves HTTPS from files (these win over an uploaded cert). See [Built-in HTTPS](#built-in-https). |
| `TLS_KEY_FILE` | (none) | PEM-encoded private key. Must be paired with `TLS_CERT_FILE`; setting only one is a startup error. |
| `TRUSTED_PROXIES` | (none) | Comma-separated CIDRs or IPs allowed to set `X-Forwarded-*`, e.g. `127.0.0.1,172.18.0.0/16`. Unset means any loopback or private-network peer, which lets a LAN client forge its address for rate limits and the audit log. Set it to your reverse proxy's address. |
| `PUBLIC_SEGMENT_BASE_URL` | (none) | Host that HLS segments are fetched from instead of the main host. See [Split segment access](#split-segment-access-bypass-a-cdntunnel-for-video). |
| `SERVER_NAME` | `OnScreen` | Name shown in LAN discovery and capability responses. |
| `DISCOVERY_ENABLED` | `true` | Answer LAN auto-discovery broadcasts. |
| `DISCOVERY_PORT` | `7368` | UDP port for LAN discovery. |
| `TZ` | (host zone; UTC in the images) | Default household time zone (IANA name, e.g. `America/Chicago`) for parental watch limits: allowed hours and the daily-limit reset. Settings ▸ System ▸ **Time zone** overrides it for every node without a restart. The compose files pass it through from `.env`. |
| `AUTO_MIGRATE` | `false` | Apply pending database migrations at startup, before serving. Use it when there is no separate migrate step (single-container installs). The run (here and in `server migrate`) may take 2 minutes, or 15 when a pending migration builds an index `CONCURRENTLY` (00070): such a build first waits for every transaction already open on the database, a running `pg_dump` or a long refresh on another replica included. While it waits the server logs, every 30 seconds, which session it is waiting on (`migration waiting on another session`, with that session's pid, client and query). A run that times out fails the boot; the next start picks up where it stopped. |
| `ALLOW_PUBLIC_SETUP` | `false` | First-run setup (creating the first admin) is accepted only from the local network or a local host name. Set `true` only if you must finish setup over the internet, and finish it promptly. |
| `PUBLIC_ASSET_CACHE` | `false` | Send resized artwork with `Cache-Control: public` so a CDN in front can cache it. Only set it with a CDN deployed. |
| `S3_CLIENT_PRESIGN` | `false` | With object storage **and a CDN base** set in Storage settings, redirect clients (direct play, download, artwork, OPDS cover, static-ABR segments) to time-limited presigned bucket URLs instead of streaming those bytes through the server. Set it only when the bucket endpoint is reachable from every client and allows the web app's origin in its CORS rule. Without a CDN base clients always get presigned URLs. See [High Availability, Object Storage & Multi-Site](#high-availability-object-storage--multi-site). |
| `STATIC_ABR_ENABLED` | `false` | Pre-encode the ABR ladder for the most-played titles to the media store. Worthwhile mainly with object storage and a CDN. |
| `STATIC_ABR_ROOT` | (none) | Key prefix for static-ABR output. Leave empty for object storage; set a directory for a local static root. |
| `SITE_ID` | (none) | This deployment's site name for multi-site DR, reported on `/health/cluster`. |
| `BACKUP_ALLOWED_DIRS` | (none) | Comma-separated network shares (`\\nas\backups`) or `\\?\` device paths the scheduled `backup_database` task may write to. Any local absolute directory needs no entry; a network or device `output_dir` outside this list is refused. See [Database backups](#database-backups). |
| `LIBRARY_LINK_ROOTS` | (none) | Comma-separated absolute directories, besides each library's own folders, that a symbolic link in a library folder may point into for OnScreen to read it as artwork or a sidecar (`.lrc` lyrics, `.nfo` metadata, folder / cover art). A link that resolves anywhere else is not read: its artwork is served only decoded and re-encoded (so a link to a non-image file is a 404) and its sidecars are skipped. Media files themselves may still link anywhere (debrid / rclone mounts); they are served only when the scan found media in them and the file the link leads to still has the size and content hash the scan recorded (a link re-pointed since the last scan is a 404 until the next scan re-reads it; the first play of a linked title reads 12 MiB of it to check). Set it if your posters or sidecars are links into a shared folder outside the library. |
| `VALKEY_SENTINEL_ADDRS` | (none) | Comma-separated Sentinel addresses. When set, Valkey is reached through Sentinel; `VALKEY_URL` still supplies auth, db and TLS (its host is ignored). |
| `VALKEY_SENTINEL_MASTER` | `onscreen` | Sentinel master name. |
| `VALKEY_SENTINEL_PASSWORD` | (none) | Password for the Sentinels themselves. |

### Rate limits

| Variable | Default | Description |
|----------|---------|-------------|
| `OS_AUTH_RATE_LIMIT_PER_MIN` | `10` | Requests per minute to the credential endpoints (sign-in, PIN switch, pairing claims). |
| `OS_AUTH_RATE_LIMIT_FAIL_CLOSED` | `false` | When Valkey is unreachable, refuse those requests with `503` instead of letting them through unlimited. |
| `OS_TRANSCODE_START_RATE_LIMIT_PER_MIN` | `10` | Transcode session starts per minute. |

An empty, zero or unparseable value falls back to the default.

### RTMP ingest

| Variable | Default | Description |
|----------|---------|-------------|
| `RTMP_ENABLED` | `false` | Run the embedded RTMP server that accepts OBS/ffmpeg pushes as Live TV channels. Off by default: the listener reads a peer's messages before any stream key is checked, so only turn it on (and only publish the port) if you broadcast. A bind failure is logged and the rest of the server still starts. Earlier releases defaulted to `true`. |
| `RTMP_LISTEN_ADDR` | `:1935` | RTMP listen address. Must be reachable by broadcasters. |
| `RTMP_PUBLIC_HOST` | (none) | Host name shown in the ingest URL in the broadcast admin UI. Empty uses the request's host. |

### Linked servers

| Variable | Default | Description |
|----------|---------|-------------|
| `LINK_LISTEN_ADDR` | `:7369` | Where other homes' OnScreen servers connect. Nothing listens until an admin turns on Settings ▸ General ▸ Linked servers and "Let other servers connect here". |
| `NODE_ADDRESS` | (found out) | Only with more than one server node, or transcode workers that can't reach the media folders: where those reach this node, as `host` or `host:port`. Set it when a node has several networks, or the address it finds isn't reachable from the others. |

Only one of the two homes has to be reachable. The other one connects out, and
everything then runs over that connection in both directions. There are two ways
to be reachable, and you can use both:

**Through the web address.** If people already open your server at an address like
`https://films.example.net`, tick "Through this server's web address". There is
nothing to open or forward.

- It works through a reverse proxy and through a Cloudflare Tunnel, if they pass
  WebSocket connections on. Cloudflare and Caddy do so without being asked; for
  nginx see the `map` block and the two lines with `Upgrade` in the
  [example below](#reverse-proxy-nginx).
- The encryption between the two servers runs inside that connection, from one
  server to the other. The proxy can't read or change what they send.
- The address has to have a valid certificate, sent with the ones in between (Let's
  Encrypt's `fullchain.pem`, not `cert.pem`), and must not ask for
  a sign-in of its own (Cloudflare Access, basic authentication): let
  `/link/connect` through without one.
- Films that the other home plays take the same way. Cloudflare's terms restrict
  video on its network, as they do for your own streams through a Tunnel, and it
  may be slower than a direct connection.
- Restarting the proxy interrupts the connection. It comes back by itself, and
  what is playing goes on.

**On a port of its own.** Faster, because nothing is in between. Where a server has
both, the port is tried first each time they connect. After opening the port later,
untick the web address, or the link stays on it until the next time it breaks.

- **Docker:** publish the port (`7369:7369`; the compose files here do). A
  compose file you copied earlier needs that line.
- **Router:** forward TCP 7369 to the server, or let OnScreen ask the router
  ("Ask my router to open the port automatically"). As with Remote access,
  asking the router works only with host networking or outside Docker: from a
  bridged container it would forward to an address the router can't reach.
- **Changing public address:** use a name that follows it (dynamic DNS) as the
  home's public address. It matters only when the home whose port is open gets
  a new address; the other one can change freely.

In both cases:

- **More than one server node:** only the active node listens on the port. Put a
  plain TCP load balancer in front that checks it, never an HTTP one. The web
  address may lead to any node; that one passes the connection on. The other
  nodes use the active one's connections, through its ordinary port (`LISTEN_ADDR`). They
  find each other's addresses through Valkey; if that doesn't work, set
  `NODE_ADDRESS`.
- **What others play from here** comes over your upload. On the page of the
  other server you set how many of its viewers may watch at the same time (2
  unless you change it) and how fast all of them together may load. It shows in
  Now Playing under that server's name, without saying who it is, and you can
  stop it there.
- **A title that is too much for the connection** is converted by the server it
  is on, for 2 viewers of each linked server at a time unless you change it.
  "Never convert it for them" turns that off for a library. Servers test the
  speed of their connection once a day, with up to 16 MB.
- **A restored backup** carries the server's key. Don't run the copy next to
  the original with linked servers on; the page on the other server warns when
  that happens.

### Outposts

| Variable | Default | Description |
|----------|---------|-------------|
| `OUTPOST` | `false` | Makes this server an outpost of another one: a small server in a household's home. Its first page asks for a setup code in place of an admin account. For a new, empty server only; see [outposts.md](outposts.md). |
| `KEEP_PATH` | `$CACHE_PATH/kept` | On an outpost: where it keeps films and shows of its main server. It needs a big disk. |

### DVR post-processing

The rest of DVR post-processing (remux, transcode, delete original, commercials) is set under **Settings ▸ Live TV**. The programs it runs can only be set here, never in the web UI: a program path an admin session could change would be code execution for anyone holding one. The settings page shows them read-only.

| Variable | Default | Description |
|----------|---------|-------------|
| `ONSCREEN_DVR_POSTPROCESS_SCRIPT` | (none) | Program run after each recording is post-processed, with the recording's path as its only argument (run directly, no shell). 30-minute timeout; its output goes to the server log. |
| `ONSCREEN_COMSKIP_PATH` | (none) | comskip executable for commercial detection. Unset uses the built-in black-frame + silence detector. |
| `ONSCREEN_COMSKIP_INI` | (none) | comskip `.ini` file, passed as `--ini=<file>` when set. |

With several server replicas (the HA stack), every replica runs the DVR. A
recording is captured by the replica that claims it first (only that one tunes
the channel), into its own `CACHE_PATH/dvr`, and that replica heartbeats it.
Another replica marks a recording "interrupted" only once that heartbeat is
three minutes old, so restarting one replica no longer stops the recordings the
others are capturing. The capture limits (8 at once, 3 per user) count every
replica's captures and are checked inside the claim, so replicas starting
recordings at the same moment can't exceed them.

Post-processing is queued for the replica that captured the recording, keyed by
its `NODE_ID`, because the capture sits in that replica's own `CACHE_PATH/dvr`.
Keep each replica's `NODE_ID` unique. It need not be stable: the host name
default changes whenever a container is recreated, so the old name stops
heartbeating, and three minutes later any server that can see the capture file
(Docker Compose gives a recreated container the previous one's cache volume)
takes the job over. A job that no server can see is failed after 15 minutes
with "the server that captured this recording is no longer running", and can be
queued again from a server that has the file.

### Worker

| Variable | Default | Description |
|----------|---------|-------------|
| `WORKER_ADDR` | `:7073` | Address the standalone worker's segment server binds **and** registers for the API to proxy HLS to, so it must be routable from the server, e.g. `worker:7073`. A bare `:7073` only works when the API runs on the same host. |
| `WORKER_HEALTH_ADDR` | `:7074` | Standalone worker health server (`/health/live`, `/health/ready`). |
| `DISABLE_EMBEDDED_WORKER` | `false` | Server only: skip the in-process transcode worker and use standalone workers only. |
| `TRANSCODE_QSV_DECODE` | `false` | Standalone worker: Intel Quick Sync HEVC decode into system memory. Opt in once the worker's QSV stack is known good. |
| `TRANSCODE_QSV_VRAM` | `true` | Standalone worker: keep decode, scale and encode in GPU memory when a QSV encoder is selected (SDR only). Falls back to software decode per job. Set `false` to force the software path. |
| `TRANSCODE_VAAPI_VRAM` | `true` | Standalone worker: the VAAPI equivalent of `TRANSCODE_QSV_VRAM`. |
| `TRANSCODE_ENCODER_FAILOVER` | `true` | When the hardware encoder can't get the GPU (for example GeForce NVENC's session cap), retry the job on the next encoder the box has (QSV, then software). No effect on single-GPU boxes. |

### Converted downloads

Lower-quality download copies are encoded on the server into `CACHE_PATH/downloads`, with the server's configured H.264 encoder. Optimized versions (`CACHE_PATH/optimized`, never evicted) go through the same runner and share `DOWNLOAD_MAX_CONVERSIONS`, with downloads first. Each conversion also holds one of the embedded worker's transcode slots while it runs.

| Variable | Default | Description |
|----------|---------|-------------|
| `DOWNLOAD_MAX_CONVERSIONS` | `1` | How many conversions encode at once on this server (1 or 2). |
| `DOWNLOAD_CACHE_MAX_GB` | `50` | Size limit of the download cache. The hourly cleanup task evicts the least recently used files past it. |
| `DOWNLOAD_CACHE_TTL_HOURS` | `168` | How long a finished file is kept after it was last requested or fetched. |

### Scanning

These are the initial defaults; the effective values are editable in the admin UI
under **Settings ▸ System** (restart-required, a saved value wins over the env var).

| Variable | Default | Description |
|----------|---------|-------------|
| `SCAN_FILE_CONCURRENCY` | `NumCPU * 2` | Concurrent file scan goroutines (I/O-bound) |
| `SCAN_LIBRARY_CONCURRENCY` | `2` | Concurrent library scans |
| `MISSING_FILE_GRACE_PERIOD` | `720h` | How long a file that has disappeared is remembered (30 days). The next full scan hides it; if it, or another copy of it, is back within this time, its watch progress and edits are too. After that, a full scan that still doesn't find it deletes its entry |

### Transcoding

`TRANSCODE_MAX_SESSIONS`, `TRANSCODE_ENCODERS` and the NVENC tuning are read at
startup, so change them and restart (per-worker session caps and encoders can
also be set in the fleet section of **Settings ▸ Transcode**). The
output ceilings (`TRANSCODE_MAX_BITRATE_KBPS` / `_WIDTH` / `_HEIGHT`) and the
adaptive-bitrate ladder (`TRANSCODE_ABR`, `TRANSCODE_ABR_MAX_HEIGHT`,
`TRANSCODE_ABR_AUTO_MAX_HEIGHT`) are the initial defaults — edit the effective
values in the admin UI under **Settings ▸ Transcode** ▸ *Output Limits* /
*Adaptive Bitrate* (restart-required; a saved value wins).

| Variable | Default | Description |
|----------|---------|-------------|
| `TRANSCODE_MAX_SESSIONS` | `max(1, NumCPU/2)` | Maximum concurrent transcode sessions |
| `TRANSCODE_ENCODERS` | auto-detect | Encoder priority, e.g. `nvenc,software` or `software` |
| `TRANSCODE_MAX_BITRATE_KBPS` | `40000` | Max transcode output bitrate in kbps |
| `TRANSCODE_MAX_WIDTH` | `3840` | Max transcode output width |
| `TRANSCODE_MAX_HEIGHT` | `2160` | Max transcode output height |
| `TRANSCODE_ABR` | `false` | Serve an adaptive-bitrate ladder (multi-rendition master playlist) instead of a single rendition. |
| `TRANSCODE_VOD_REMUX` | `true` | Serve a remux of an indexed MKV as one complete VOD playlist to clients that send `vodRemux=1` (see docs/capability-profiles.md). `false` gives every remux the growing EVENT playlist. |
| `TRANSCODE_ABR_MAX_HEIGHT` | `0` | Hard cap on the ladder's top rung. `0` = up to the source resolution. |
| `TRANSCODE_ABR_AUTO_MAX_HEIGHT` | `1080` | Top rung when the client hasn't picked a quality. An explicit pick overrides it; `TRANSCODE_ABR_MAX_HEIGHT` still applies. `0` = up to the source resolution. |
| `TRANSCODE_NVENC_PRESET` | `p4` | NVENC preset: `p1` (fastest) through `p7` (best quality). Lower presets reduce GPU load at the cost of quality. |
| `TRANSCODE_NVENC_TUNE` | `hq` | NVENC tuning mode: `hq` (high quality, recommended for VOD), `ll` (low latency), `ull` (ultra-low latency) |
| `TRANSCODE_NVENC_RC` | `vbr` | NVENC rate control: `vbr` (variable bitrate, best quality per bit), `cbr` (constant bitrate), `constqp` (constant quantizer) |
| `TRANSCODE_MAXRATE_RATIO` | `1.5` | Peak-to-average bitrate ratio for all encoders. `maxrate = bitrate × ratio`. Use `1.0` to cap bandwidth tightly, `2.0` for high-bandwidth LANs. |

### Metadata

| Variable | Default | Description |
|----------|---------|-------------|
| `TMDB_API_KEY` | (none) | TMDB API key for cover art, ratings, and genre metadata |
| `TMDB_RATE_LIMIT` | `5` | TMDB API requests per second |
| `TVDB_API_KEY` | (none) | TheTVDB v4 project key; enables episode metadata fallback |

### Observability

OpenTelemetry tracing (OTLP/gRPC) is configured from the admin Settings UI
under **Settings → Observability** rather than environment variables. The
tracer provider is built once at process startup, so a server/worker restart
is required after changing the endpoint, sample ratio, or deployment env tag.

### Single sign-on

OIDC, SAML and LDAP have no env vars; configure them in the admin UI. See
[Single sign-on (OIDC, SAML, LDAP)](#single-sign-on-oidc-saml-ldap).

### Development (ignored in production)

| Variable | Default | Description |
|----------|---------|-------------|
| `DEV_FRONTEND_URL` | (none) | Proxies non-API requests to Vite dev server (dev builds only) |

---

## Docker Compose Deployment (Recommended)

This is the simplest way to run OnScreen in production.

### 1. Create a project directory

```bash
mkdir onscreen && cd onscreen
```

### 2. Create a `.env` file

```bash
# Generate a secret key
SECRET_KEY=$(openssl rand -hex 32)

cat > .env <<EOF
DB_PASS=$(openssl rand -hex 24)
SECRET_KEY=${SECRET_KEY}
TMDB_API_KEY=your-tmdb-api-key
EOF
```

`DB_PASS` is required (compose refuses to start without it) and `SECRET_KEY`
must be a real random key: the server refuses to boot with a placeholder value.

### 3. Create `init-app-role.sql`

Postgres runs this once, when it creates its data directory. It gives OnScreen
an ordinary database role, `onscreen`, instead of the image's superuser. Leave
the file in place afterwards: the compose file mounts it at every start. (It is
[`docker/postgres/init-app-role.sql`](../docker/postgres/init-app-role.sql)
without the comments.)

```bash
cat > init-app-role.sql <<'EOF'
\getenv pw POSTGRES_PASSWORD
SET log_statement = 'none';
SET log_min_duration_statement = -1;
SET log_min_error_statement = 'panic';
CREATE ROLE onscreen LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS
	PASSWORD :'pw';
ALTER DATABASE :"DBNAME" OWNER TO onscreen;
ALTER ROLE CURRENT_USER PASSWORD NULL;
EOF
```

### 4. Create `docker-compose.yml`

```yaml
name: onscreen

services:
  postgres:
    image: pgvector/pgvector:pg16   # same as docker/docker-compose.yml; any PostgreSQL 16+ image works
    environment:
      POSTGRES_PASSWORD: ${DB_PASS:?DB_PASS is required}
      POSTGRES_DB: onscreen
    ports:
      - "127.0.0.1:5432:5432"
    volumes:
      - postgres_data:/var/lib/postgresql/data
      - ./init-app-role.sql:/docker-entrypoint-initdb.d/05-app-role.sql:ro
    healthcheck:
      test: ["CMD-SHELL", "pg_isready -h 127.0.0.1 -U onscreen"]
      interval: 5s
      timeout: 3s
      retries: 10
    restart: unless-stopped

  valkey:
    image: valkey/valkey:8-alpine
    ports:
      - "127.0.0.1:6379:6379"
    healthcheck:
      test: ["CMD", "valkey-cli", "ping"]
      interval: 5s
      timeout: 3s
      retries: 10
    restart: unless-stopped

  # Runs the goose binary and migrations bundled in the OnScreen image, so
  # the schema always matches the image version.
  migrate:
    image: ghcr.io/collinjaycock/onscreen:3.3
    entrypoint: ["/usr/local/bin/goose"]
    depends_on:
      postgres:
        condition: service_healthy
    command: >
      -dir /migrations postgres
      "postgres://onscreen:${DB_PASS:?DB_PASS is required}@postgres:5432/onscreen?sslmode=disable" up
    restart: "no"

  server:
    image: ghcr.io/collinjaycock/onscreen:3.3
    depends_on:
      migrate:
        condition: service_completed_successfully
      valkey:
        condition: service_healthy
    environment:
      DATABASE_URL: postgres://onscreen:${DB_PASS:?DB_PASS is required}@postgres:5432/onscreen?sslmode=disable
      VALKEY_URL: redis://valkey:6379
      SECRET_KEY: ${SECRET_KEY:?SECRET_KEY required}
      TMDB_API_KEY: ${TMDB_API_KEY:-}
      # This server's name under Settings ▸ Nodes. Without it the container's
      # host name is used, which changes at every upgrade.
      NODE_ID: onscreen
      # Household time zone for parental watch limits. Set TZ in .env.
      TZ: ${TZ:-UTC}
      # Container loopback is unreachable through a port publish; the host
      # side stays loopback-only.
      METRICS_ADDR: "0.0.0.0:7071"
    restart: unless-stopped
    ports:
      - "7070:7070"
      - "127.0.0.1:7071:7071"
    volumes:
      - /path/to/your/media:/media:ro
      # Where the scheduled database backup writes (see "Backup and Maintenance").
      - backup_data:/var/backups/onscreen
    healthcheck:
      test: ["CMD-SHELL", "wget -qO- http://localhost:7070/health/live || exit 1"]
      interval: 10s
      timeout: 3s
      retries: 10

  worker:
    image: ghcr.io/collinjaycock/onscreen:3.3
    entrypoint: ["/usr/local/bin/worker"]
    depends_on:
      migrate:
        condition: service_completed_successfully
      valkey:
        condition: service_healthy
    environment:
      DATABASE_URL: postgres://onscreen:${DB_PASS:?DB_PASS is required}@postgres:5432/onscreen?sslmode=disable
      VALKEY_URL: redis://valkey:6379
      SECRET_KEY: ${SECRET_KEY:?SECRET_KEY required}
      TMDB_API_KEY: ${TMDB_API_KEY:-}
      # Bind + advertised address: must be routable from the server container.
      WORKER_ADDR: "worker:7073"
    restart: unless-stopped
    # The image's built-in health check probes the server's :7070, which the
    # worker doesn't serve; point it at the worker's own health port.
    healthcheck:
      test: ["CMD", "wget", "--spider", "-q", "http://localhost:7074/health/ready"]
      interval: 10s
      timeout: 3s
      retries: 5
    volumes:
      - /path/to/your/media:/media:ro

volumes:
  postgres_data:
  backup_data:
```

Replace `/path/to/your/media` with the actual path to your media library. Remove `:ro` if transcoding writes output alongside source files.

Release images are published as `ghcr.io/collinjaycock/onscreen:<version>`,
with `:<major>.<minor>` (used above) and `:<major>` tags that follow the latest
patch release. Pin a full version such as `:3.3.0` if you want upgrades only
when you change the tag.

If you'd rather not run a separate `migrate` service, drop it (and the
`depends_on: migrate` entries) and set `AUTO_MIGRATE: "true"` on the server: it
then applies pending migrations at startup, before serving.

The `migrate` service, here and in the compose files in `docker/`, runs plain
`goose`. A migration that builds an index `CONCURRENTLY` (00070) first waits
for every transaction already open on the database to end: a scheduled
backup's `pg_dump`, or a long refresh or scan on the old server if it is still
running. `goose` waits for as long as that takes, with no time limit and
nothing in its log, and the server doesn't start until it is done; `server
migrate` and `AUTO_MIGRATE` give the run 15 minutes and log every 30 seconds
which session they are waiting on. If `migrate` sits at 00070 (or 00075), list the
sessions it waits for, then let them finish or end one with
`SELECT pg_terminate_backend(<pid>)` (on an install from before v3.3 that was
not converted, use `-U onscreen`):

```bash
docker compose exec postgres psql -U postgres -d onscreen -c "
  SELECT b.pid, now() - b.xact_start AS open_for, b.application_name, left(b.query, 80) AS query
  FROM pg_stat_activity w
  CROSS JOIN LATERAL unnest(pg_blocking_pids(w.pid)) AS bp(pid)
  JOIN pg_stat_activity b ON b.pid = bp.pid
  WHERE w.query ILIKE '%INDEX CONCURRENTLY%'"
```

To get the server's time limit and log lines instead, have the `migrate`
service run the server's migrate step: keep its image, `depends_on` and
`restart`, and replace `entrypoint` and `command` with

```yaml
  migrate:
    entrypoint: ["/usr/local/bin/server", "migrate"]
    environment:
      DATABASE_URL: postgres://onscreen:${DB_PASS:?DB_PASS is required}@postgres:5432/onscreen?sslmode=disable
```

### 5. Start everything

```bash
docker compose up -d
```

The `migrate` service runs once, applies pending migrations, then exits. The server starts after migrations complete.

On a fresh install the users table is empty, and whoever completes first-run
setup becomes the admin. That is accepted only from the local network or a
local host name unless you set `ALLOW_PUBLIC_SETUP=true`.

### 6. Verify

```bash
# Check health
curl http://localhost:7070/health/live

# View logs
docker compose logs -f server
```

Open `http://your-server:7070` in a browser and create your admin account.

---

## GPU-Accelerated Deployment (NVIDIA)

For hardware-accelerated transcoding with NVENC/NVDEC, use the GPU Docker images. This requires the [NVIDIA Container Toolkit](https://docs.nvidia.com/datacenter/cloud-native/container-toolkit/latest/install-guide.html) on the host.

### Driver and CUDA requirements

The FFmpeg image is built on **CUDA 12.8** (`ARG CUDA_VERSION` in `docker/Dockerfile.ffmpeg`) — deliberately, not CUDA 13 — for broad hardware compatibility:

- **CUDA 12.8** needs NVIDIA driver **≥ 570** and supports GPUs from **Maxwell through Blackwell**.
- **CUDA 13** would require driver **≥ 580** (only released mid-2025) and drops every GPU older than Turing (compute < 7.5) — breaking GPU acceleration on the drivers most distros/NAS appliances actually ship (535/550/560/570) and on common cards like the GTX 10-series and Quadro P2000.

Check the host with `nvidia-smi`: the driver must be **≥ 570** (the table's "CUDA Version" shows the max the driver supports — needs ≥ 12.8). NVENC/NVDEC themselves work on older drivers via the codec SDK, but the CUDA-runtime scaler (`scale_cuda`) needs the matched driver. The `nvidia/cuda` base is pinned in `.github/dependabot.yml` so it isn't auto-bumped back to 13; only raise `CUDA_VERSION` once a 580+ driver is broadly deployed.

### 1. Build the FFmpeg base image (one-time)

```bash
docker build -f docker/Dockerfile.ffmpeg -t onscreen-ffmpeg:latest .
```

This builds a custom FFmpeg with NVENC, NVDEC, CUDA hwaccel (`scale_cuda`), the patched-in `tonemap_cuda` filter, and the libplacebo Vulkan tonemap. It rarely changes, so the layer cache makes subsequent rebuilds fast — **except** when `CUDA_VERSION` changes, which busts the cache for a full (~15–20 min) rebuild.

### 2. Build the GPU application image

```bash
docker build -f docker/Dockerfile.gpu -t onscreen:gpu .
```

### 3. Run with GPU access

```yaml
# docker-compose.gpu.yml (worker service override)
worker:
  image: onscreen:gpu
  entrypoint: ["/usr/local/bin/worker"]
  deploy:
    resources:
      reservations:
        devices:
          - driver: nvidia
            count: 1
            capabilities: [gpu, compute, video, graphics, utility]
  environment:
    NVIDIA_VISIBLE_DEVICES: all
    NVIDIA_DRIVER_CAPABILITIES: all
    TRANSCODE_ENCODERS: nvenc,software
  healthcheck:   # the image's default probes the server's :7070
    test: ["CMD", "wget", "--spider", "-q", "http://localhost:7074/health/ready"]
  volumes:
    - onscreen_cache:/var/cache/onscreen   # MUST persist — see below
```

Or run directly:

```bash
docker run --gpus all -e TRANSCODE_ENCODERS=nvenc,software \
  -v onscreen_cache:/var/cache/onscreen onscreen:gpu
```

Two settings here are easy to miss and each silently disables a GPU path:

- **`graphics` capability / `NVIDIA_DRIVER_CAPABILITIES` must include `graphics`** (or `all`). `nvidia-container-toolkit` only injects the NVIDIA Vulkan ICD when `graphics` is requested, and the libplacebo HDR tonemap (which also does the GPU downscale) needs it. Without it the worker logs `libplacebo=false` and falls back to a software scale/tonemap. The image bakes `NVIDIA_DRIVER_CAPABILITIES=all` in, but **orchestrators can override it** — notably TrueNAS apps, where you must set it explicitly in the app's environment.
- **`/var/cache/onscreen` must be a persistent volume.** It holds the CUDA JIT cache (`CUDA_CACHE_PATH`). FFmpeg ships `scale_cuda` as PTX that the driver JIT-compiles to your GPU's SASS on first use — CPU-bound, up to ~90s cold on older arches. With a persistent volume that cost is paid **once**; on an ephemeral volume it recurs every deploy (non-blocking, but each fresh container re-warms for ~90s before `cuda_scale` turns on).

### Verifying GPU acceleration

On startup the worker probes the hardware and logs a `transcode worker ready` line. Check it:

```bash
docker logs <container> 2>&1 | grep "worker ready"
```

The flags that matter:

| Flag | Meaning | Needs |
|------|---------|-------|
| `nvdec_hevc` | NVDEC HEVC decode to system memory (offloads the decode) | NVENC GPU + driver |
| `cuda_scale` | Full-VRAM `cuvid → scale_cuda → NVENC` (GPU downscale, 4K SDR) | matched CUDA/driver + warm JIT cache |
| `tonemap_cuda` | All-VRAM `cuvid → scale_cuda → tonemap_cuda → NVENC` HDR→SDR (4K HDR, no Vulkan) | matched CUDA/driver + warm JIT cache |
| `libplacebo` | Vulkan GPU HDR→SDR tonemap **and** scale (4K HDR) | `graphics` capability |

`cuda_scale` and `tonemap_cuda` are probed **in the background** and read `false` in the initial `worker ready` line; on a cold JIT cache they flip on ~90s later (logged as `cuda_scale enabled (full-VRAM scale_cuda path)` and `tonemap_cuda enabled (all-VRAM CUDA HDR→SDR path)`), and within ~2s on warm boots. So a healthy GPU node ends up with all four `true`. `libplacebo` can stay `false` where Vulkan won't initialize (TrueNAS, WSL2); HDR then uses `tonemap_cuda`. If another flag stays `false`, see [Troubleshooting](#troubleshooting-gpu-acceleration).

### NVENC tuning

Configure NVENC quality/performance via environment variables (read at startup; restart after a change):

- `TRANSCODE_NVENC_PRESET`: `p1` (fastest) to `p7` (best quality), default `p4`
- `TRANSCODE_NVENC_TUNE`: `hq` (recommended), `ll`, or `ull`
- `TRANSCODE_NVENC_RC`: `vbr` (default), `cbr`, or `constqp`
- `TRANSCODE_MAXRATE_RATIO`: Peak-to-average bitrate ratio, default `1.5`

### HDR tonemapping

HDR content is automatically tonemapped to SDR for clients that don't support HDR. The worker picks the best available filter at runtime, in priority order:

1. **tonemap_cuda** (NVIDIA) — `scale_cuda` + `tonemap_cuda` entirely in VRAM, straight to NVENC. Plain CUDA, no Vulkan, so it also works where libplacebo can't start (TrueNAS). Used once the `tonemap_cuda` probe passes, for HEVC/H.264 sources on an NVENC encoder.
2. **libplacebo (Vulkan)** — GPU tonemap **and** scale in one pass, any vendor. Requires the `graphics` capability (see above).
3. **scale_cuda + zscale** (NVIDIA) — GPU downscale, then the CPU tonemap on the smaller frame. Used when neither of the above is available.
4. **tonemap_vaapi** (VAAPI encoders, which skip libplacebo) — scale and tonemap on VA surfaces; enabled only where the startup probe passes.
5. **zscale + tonemap** — CPU software fallback (requires libzimg).

> `tonemap_cuda` is not in mainline FFmpeg. `docker/Dockerfile.ffmpeg` applies jellyfin-ffmpeg's CUDA tonemap patches (`docker/patches/`) on top of mainline and builds the CUDA kernels with clang. `tonemap_opencl` is no longer used; it shows in the `worker ready` line for diagnostics only.

The player displays a notice when tonemapping is active, recommending users enable HDR on their display.

### Troubleshooting GPU acceleration

Symptoms are read off the `worker ready` log line (see [Verifying GPU acceleration](#verifying-gpu-acceleration)).

**`libplacebo=false` (4K HDR slow / software tonemap):** the container isn't getting the Vulkan ICD. Ensure `NVIDIA_DRIVER_CAPABILITIES` includes `graphics` (or `all`) **as actually applied to the container** — on TrueNAS/orchestrators the app layer can override the image default, so set it in the app env. Confirm inside the container: `ffmpeg -init_hw_device vulkan -f lavfi -i color=c=black:s=64x64 -frames:v 1 -f null -` should succeed.

**`cuda_scale=false` (4K SDR slow / software scale):** almost always one of:
- *CUDA/driver mismatch* — the image's CUDA toolkit is newer than the host driver supports. Check `nvidia-smi` driver ≥ 570 and that the container reports `/usr/local/cuda-12.8` (`docker exec <c> ls -d /usr/local/cuda-*`). NVENC/NVDEC will still work (they don't use the CUDA runtime), which is why `nvdec_hevc=true` but `cuda_scale=false`.
- *Cold/non-persistent JIT cache* — if `/var/cache/onscreen` isn't a persistent, writable volume, the `scale_cuda` PTX re-JITs (~90s) on every process and the probe times out. Verify `CUDA_CACHE_PATH=/var/cache/onscreen/nv` resolves to a writable volume; after the first warm-up the dir should contain an `index` file. A quick reproducer in the container — run twice, expect cold (~90s) then warm (~2s):
  ```bash
  ffmpeg -hide_banner -loglevel error -y -f lavfi -i testsrc2=s=640x480:r=10:d=1 -c:v hevc_nvenc -frames:v 10 /tmp/t.hevc
  time ffmpeg -hide_banner -loglevel error -hwaccel cuda -hwaccel_output_format cuda -c:v hevc_cuvid -i /tmp/t.hevc -vf scale_cuda=320:240 -c:v hevc_nvenc -frames:v 5 -f null -
  ```

**`tonemap_cuda=false` (4K HDR on NVIDIA uses libplacebo or the CPU tonemap):** same causes as `cuda_scale=false` above. The worker logs `tonemap_cuda unavailable; HDR falls back to …` when its probe fails, which can also happen on a GPU generation the patched kernels don't run on; HDR then falls back down the list in [HDR tonemapping](#hdr-tonemapping).

**First transcode after a fresh deploy is slow, then fine:** expected — that's the one-time cold `scale_cuda` JIT warming the cache. Persist `/var/cache/onscreen` so it doesn't recur.

### Local GPU testing on Docker Desktop (Windows/WSL2)

For contributors validating the GPU image on Windows: Docker Desktop's `--gpus` passthrough injects CUDA compute (`libcuda`) but **not** the NVENC/NVDEC codec libraries, so `hevc_nvenc`/`hevc_cuvid` fail with "Cannot load libnvidia-encode.so.1". Mount them from the WSL VM:

```bash
MSYS_NO_PATHCONV=1 docker run --rm --gpus all \
  -v /usr/lib/wsl/lib:/wsllib:ro -e LD_LIBRARY_PATH=/wsllib \
  onscreen-ffmpeg:latest bash -c 'ffmpeg ...'
```

`MSYS_NO_PATHCONV=1` is only needed in Git Bash (it stops the `/usr/lib/wsl/lib` path being mangled to a Windows path). For the full stack, put the same `volumes`/`environment` in a local-only `docker/docker-compose.local-gpu.yml` (gitignored) layered as an extra `-f`. Note: libplacebo/Vulkan still won't initialize in WSL2 containers — that path can only be validated on real Linux.

---

## GPU-Accelerated Deployment (Intel and AMD)

The standard image transcodes on Intel and AMD GPUs through VA-API, and on Intel also through Quick Sync. It carries the drivers. They are new in v3.1 and not yet tested on Intel or AMD hardware, so check the worker's `ready` line as described below. On amd64 that is Mesa `radeonsi` for AMD, plus Intel's `iHD` driver (Broadwell / 5th-gen Core and newer) and the Quick Sync runtime. On arm64 it carries the AMD driver only. The container only needs the host's GPU device and permission to open it. This works on a Linux host. Docker Desktop on Windows and macOS has no `/dev/dri` to pass in: on Windows, AMD GPUs encode through AMF in the [native Windows server](#bare-metal-deployment).

Pass the render node in, and add the host's `render` group by number. The app runs as the non-root `onscreen` user, and group names differ between hosts. With compose, layer [`docker/docker-compose.vaapi.yml`](../docker/docker-compose.vaapi.yml):

```bash
RENDER_GID=$(getent group render | cut -d: -f3) \
  docker compose -f docker/docker-compose.yml -f docker/docker-compose.vaapi.yml up -d
```

Or run directly:

```bash
docker run --device /dev/dri:/dev/dri --group-add "$(getent group render | cut -d: -f3)" … ghcr.io/collinjaycock/onscreen:3
```

On a host without a `render` group (older distributions), use the group that owns `/dev/dri/renderD128` (`stat -c %g /dev/dri/renderD128`).

**More than one GPU:** the worker uses `/dev/dri/renderD128`. If the Intel or AMD GPU is a different node, map that node to `renderD128` instead of passing the whole directory (`--device /dev/dri/renderD129:/dev/dri/renderD128`). Find it with `ls -l /dev/dri/by-path`, or read the vendor in `/sys/class/drm/renderD*/device/vendor` (`0x8086` Intel, `0x1002` AMD).

**Check it:** the worker's `transcode worker ready` line ([Verifying GPU acceleration](#verifying-gpu-acceleration)) lists the encoders it found. Expect `h264_vaapi` and `hevc_vaapi`, plus `av1_vaapi` where the GPU encodes AV1. Intel also shows `h264_qsv` and `hevc_qsv`. `tonemap_vaapi=true` means HDR→SDR runs on the GPU too. With only `libx264` listed, the device or group didn't reach the container. Check that `ls -l /dev/dri` inside it shows the node, owned by the group you added. `TRANSCODE_ENCODERS` (e.g. `vaapi,software`) pins the choice, and `TRANSCODE_VAAPI_VRAM` and `TRANSCODE_QSV_VRAM` keep decode, scale and encode in GPU memory ([Worker](#worker)).

---

## Bare Metal Deployment

### 1. Install dependencies

```bash
# Debian/Ubuntu
sudo apt install postgresql-16 valkey ffmpeg

# Arch
sudo pacman -S postgresql valkey ffmpeg
```

### 2. Build from source

```bash
git clone https://github.com/CollinJAycock/OnScreen.git
cd OnScreen

# Builds the web UI and the TV app, copies them into the Go embed
# directories, then builds bin/server and bin/worker
make build
```

Use `make build` rather than a bare `go build`: the server embeds the web UI
from `internal/webui/dist`, and `make build` refreshes that copy from
`web/dist` (a plain `go build` ships whatever stale copy is there).

### 3. Configure

```bash
export DATABASE_URL="postgres://onscreen:secret@localhost:5432/onscreen?sslmode=disable"
export VALKEY_URL="redis://localhost:6379"
export SECRET_KEY="$(openssl rand -hex 32)"
export TMDB_API_KEY="your-key"
```

Or place these in an environment file and load with your init system (see systemd example below).
Either way, make `SECRET_KEY` only once and keep it: with another key the server
[can't read what it has stored](key-rotation.md).

### 4. Run migrations

```bash
make migrate DATABASE_URL="$DATABASE_URL"
# or directly (goose refuses pool_* parameters; make migrate drops them):
goose -dir internal/db/migrations postgres "$DATABASE_URL" up
```

### 5. Start

```bash
DISABLE_EMBEDDED_WORKER=true ./bin/server &
./bin/worker &
```

The server has a worker of its own, which is off here because the separate one
does the work. Don't run two on one machine: each clears the folder for streams
when it starts, and with it the streams the other one is serving.

### systemd service example

```ini
# /etc/systemd/system/onscreen-server.service
[Unit]
Description=OnScreen Server
After=network.target postgresql.service valkey.service

[Service]
Type=simple
User=onscreen
Group=onscreen
EnvironmentFile=/etc/onscreen/env
# onscreen-worker.service does the converting: one worker per machine
Environment=DISABLE_EMBEDDED_WORKER=true
ExecStart=/usr/local/bin/server
Restart=on-failure
RestartSec=5

[Install]
WantedBy=multi-user.target
```

```ini
# /etc/systemd/system/onscreen-worker.service
[Unit]
Description=OnScreen Worker
After=network.target postgresql.service valkey.service

[Service]
Type=simple
User=onscreen
Group=onscreen
EnvironmentFile=/etc/onscreen/env
ExecStart=/usr/local/bin/worker
Restart=on-failure
RestartSec=5

[Install]
WantedBy=multi-user.target
```

```bash
sudo systemctl daemon-reload
sudo systemctl enable --now onscreen-server onscreen-worker
```

---

## Database Setup

OnScreen uses PostgreSQL 16+. Migrations are managed by [goose](https://github.com/pressly/goose).

### Create the database

```sql
CREATE USER onscreen WITH PASSWORD 'your-password';
CREATE DATABASE onscreen OWNER onscreen;
```

OnScreen needs nothing more than a role that owns its database. Don't give it
a superuser: an SQL injection or a crafted backup could then run commands on
the database host. The server logs a warning at startup if it has one.

The first migration creates the `pg_trgm`, `pgcrypto` and `unaccent`
extensions. They ship with PostgreSQL and are trusted extensions, so the
database owner can create them. If your role can't, create them once as a
superuser:

```sql
\c onscreen
CREATE EXTENSION IF NOT EXISTS pg_trgm;
CREATE EXTENSION IF NOT EXISTS pgcrypto;
CREATE EXTENSION IF NOT EXISTS unaccent;
```

### Run as an ordinary database role

New installs already do. In Docker installs created before v3.3, `onscreen` is
the Postgres superuser. They keep working, with a warning in the server log at
startup. Converting one is optional and takes a minute; the role keeps its name
and password, so `DATABASE_URL` and `DB_PASS` don't change.

1. Take a backup and download it (**Settings ▸ Backup**, or `pg_dump`).
2. Stop everything that uses the database, then run
   [`convert-app-role.sql`](../docker/postgres/convert-app-role.sql) inside the
   Postgres container. In the folder with your compose file (add your `-f`
   options if you use them):

   ```bash
   curl -fsSLO https://raw.githubusercontent.com/CollinJAycock/OnScreen/main/docker/postgres/convert-app-role.sql
   docker compose stop server worker
   docker compose exec -T postgres psql -X -U onscreen -d onscreen < convert-app-role.sql
   docker compose start server worker
   ```

   Name the services you have. In the high-availability stack they are
   `onscreen`, `worker` and `pgbouncer`, which keeps connections open; in
   `docker-compose.postgres-ha.yml` the database is `postgres-primary`.
   In Windows PowerShell, write `curl.exe` instead of `curl`, which is another
   command there, and instead of the line with `<` use `Get-Content -Raw
   convert-app-role.sql | docker compose exec -T postgres psql -X -U onscreen
   -d onscreen`.
3. Take another backup, to see that it still works: OnScreen's role can't read
   tables that belong to other roles any more.

It either finishes with `Done` or changes nothing and says why, and it can be
run again. In a primary/standby pair, run it on the primary only. Extensions,
other databases in the same Postgres and settings you made on the role yourself
stay with `postgres`. To go back:
`docker compose exec postgres psql -U postgres -c "ALTER ROLE onscreen SUPERUSER"`.

From then on, administer Postgres as `postgres`, from inside the container
(that role has no password, so it can't log in over the network):

```bash
docker compose exec postgres psql -U postgres -d onscreen
```

For a Postgres you run yourself, make a role that owns the database (above),
dump the old database, restore it into the new one with
`pg_restore --no-owner --no-acl`, and point `DATABASE_URL` at it. The Windows
installer sets new installs up this way too, and keeps the superuser's password
in `%ProgramData%\OnScreen\postgres-superuser-password.txt` (administrators
only). Servers it set up before v3.3 keep connecting as `postgres` for now and
log the same warning; nothing needs doing there.

### Run migrations

```bash
# Using Make
make migrate DATABASE_URL="postgres://onscreen:pass@localhost:5432/onscreen?sslmode=disable"

# Using goose directly
goose -dir internal/db/migrations postgres \
  "postgres://onscreen:pass@localhost:5432/onscreen?sslmode=disable" up

# Using the OnScreen image's bundled goose and migrations (no local goose needed)
docker run --rm --network host --entrypoint /usr/local/bin/goose \
  ghcr.io/collinjaycock/onscreen:3.3 \
  -dir /migrations postgres \
  "postgres://onscreen:pass@localhost:5432/onscreen?sslmode=disable" up

# Using the server binary (it embeds the migrations and reads DATABASE_URL)
DATABASE_URL="postgres://onscreen:pass@localhost:5432/onscreen?sslmode=disable" ./bin/server migrate
```

Only `server migrate` (and `AUTO_MIGRATE`) bounds a run and reports what a
`CONCURRENTLY` index build (00070) is waiting on. `make migrate`, the Linux
package's `migrate.sh`, `docker/deploy-gpu.sh` and the `goose` commands above
wait silently for as long as an open transaction holds the build up. The
`migrate` service note under
[Docker Compose Deployment](#docker-compose-deployment-recommended) shows how
to find the session it waits on.

### Check migration status

```bash
make migrate-status DATABASE_URL="$DATABASE_URL"
# or (goose refuses pool_* parameters; make migrate-status drops them)
goose -dir internal/db/migrations postgres "$DATABASE_URL" status
```

Current migrations (the pre-v2.2 set was squashed into `00001_init.sql`
at the v2.2.0 cut — the table below matches `internal/db/migrations/`):

| File | Purpose |
|------|---------|
| `00001_init.sql` | Initial schema (squashed v2.2.0 baseline) |
| `00002_fk_cascade_indexes.sql` | Index the FK cascade columns the squash missed |
| `00003_totp_2fa.sql` | TOTP two-factor authentication (secrets, recovery codes) |
| `00004_watch_plays_matview.sql` | `watch_plays` materialized view (popularity for static ABR) |
| `00005_node_settings.sql` | Per-node configuration table (Settings ▸ Nodes) |
| `00006_create_first_admin_atomic.sql` | Atomic first-admin creation (setup race fix) |
| `00007_user_scrobble.sql` | Per-user scrobbling credentials (ListenBrainz) |
| `00008_parental_watch_limits.sql` | Daily-minutes + allowed-hours watch limits |
| `00009_video_bit_depth.sql` | Per-file video bit depth from ffprobe |
| `00010_library_type_cartoons.sql` | `cartoons` library type |
| `00011_user_ratings.sql` | Per-user star ratings + community average |
| `00012_user_stream_caps.sql` | Admin per-user streaming caps (bitrate/height/streams) |
| `00013_tuner_type_rtmp.sql` | RTMP live-ingest tuner type |
| `00014_watch_events_decision.sql` | Playback decision recorded on watch events |
| `00015_user_hub_layout.sql` | Per-user hub row visibility + ordering |
| `00016_content_rating_rank_anime.sql` | Anime content-rating rank mapping |
| `00017_collections_type_photo_album.sql` | `photo_album` collections type |
| `00018_sessions_prev_token_hash.sql` | Refresh-token reuse detection (previous token hash) |
| `00019_media_file_integrity.sql` | Integrity-probe verdict per media file |
| `00020_request_auto_approve.sql` | Per-user request auto-approve (movies / TV) |
| `00021_notification_types.sql` | Notification type format check (request notifications were rejected) |
| `00022_request_quotas.sql` | Per-user request quotas + can-request switch |
| `00023_watch_marks.sql` | `watch_progress` rollup, manual watched marks, Continue Watching dismissals; drops the `watch_state` matview |
| `00024_library_trickplay.sql` | Per-library automatic seek-bar thumbnails (on for existing video libraries) |
| `00025_request_download_status.sql` | Live Radarr/Sonarr download status on requests |
| `00026_media_issues.sql` | User problem reports |
| `00027_franchise_collections.sql` | TMDB franchise collections |
| `00028_request_seasons.sql` | Season-level TV requests |
| `00029_notification_agents.sql` | Notification agents (Discord / Telegram / ntfy / Gotify / email) |
| `00030_track_disc_number.sql` | A track's disc number; album tracks keyed and ordered by (disc, track) |
| `00031_scrobble_lastfm_trakt.sql` | Per-user Last.fm and Trakt scrobbling credentials |
| `00032_audiobook_listening.sql` | Per-user audiobook listening speed and bookmarks |
| `00033_audiobook_merge_repair.sql` | Cutoff for repairing audiobooks the old dedupe merged (the next full audiobook scan re-imports the affected authors' files) |
| `00034_renumber_zero_led_chapters.sql` | Clears the chapter numbers of audiobooks with a zero-led chapter file ("00 - Prologue"), so the next scan renumbers them with the prologue first |
| `00035_watch_progress_keep_duration.sql` | A watch event without a duration keeps the stored duration in `watch_progress` instead of clearing it (completion is still judged only against the event's own duration) |
| `00036_media_file_dv_profile.sql` | A file's Dolby Vision profile (`media_files.dv_profile`); `hdr_type` now follows the base layer |
| `00037_manual_collections.sql` | Admin-made `manual` collections: member order (`item_order`) and a chosen cover member (`poster_item_id`) |
| `00038_collections_phase2.sql` | Collections on the home screen (`promoted`), smart collection rules, uploaded covers, collections imported from NFO files |
| `00039_podcast_feeds.sql` | Podcast RSS subscriptions and their episodes |
| `00040_import_jobs.sql` | Plex / Jellyfin / Emby import runs (the source token is never stored) |
| `00041_external_ratings.sql` | IMDb, Rotten Tomatoes and Metacritic scores from OMDb, one row per IMDb ID |
| `00042_external_ratings_hourly.sql` | Moves the external-ratings task from daily to hourly (a changed schedule is kept) |
| `00043_metadata_locks.sql` | Per-item metadata field locks (`media_items.locked_fields`) |
| `00044_episode_numbering.sql` | Multi-episode files (`index_end`) and a show's or library's episode order (aired / DVD / absolute) |
| `00045_media_file_edition_parts.sql` | A file's edition label and multi-part movie part number |
| `00046_remote_stream_limit.sql` | Per-user internet streaming cap |
| `00047_label_restrictions.sql` | Admin labels on items and per-user blocked / allowed labels |
| `00048_music_loudness_credits.sql` | Where a file's ReplayGain came from (tags / analyzed), loudness measurements, featured-artist credits |
| `00049_artwork_studios_nfo.sql` | Clear logo, banner and disc art paths; studios and networks; the library "save NFO files" setting |
| `00050_api_keys_reading_progress_subtitle_auto.sql` | Personal API keys (hashed), synced book reading positions, automatic subtitle download overrides and attempt log |
| `00051_download_conversions.sql` | Converted (lower-quality) downloads and their jobs; chapter thumbnail count on trickplay status |
| `00052_dvr_postprocess.sql` | DVR post-processing jobs and commercial markers |
| `00054_user_stats_digest.sql` | Index for per-user stats on `watch_plays`; per-user digest email setting |
| `00055_subtitle_offsets.sql` | Server-side subtitle timing offsets (downloaded and embedded subtitles) |
| `00056_optimized_versions.sql` | Optimized versions as `download_conversions` rows (`purpose`, source hash, output size and bitrate) |
| `00057_photo_raw_faces.sql` | Per-library photo settings (RAW + JPEG pairing), faces and people; photos leave the title-uniqueness index |
| `00058_plugin_tasks.sql` | Scheduled tasks for task plugins, one per plugin |
| `00059_default_backup_task.sql` | A daily `Database backup` task, on new installs only |
| `00060_video_profile_level.sql` | A file's video codec profile and level |
| `00061_label_check_inline.sql` | A label permission check the query planner can see into |
| `00062_search_fold.sql` | A folded copy of every title for search: lower case, no accents (rewrites `media_items`) |
| `00063_ui_language.sql` | A user's interface language |
| `00064_read_path_indexes.sql` | Indexes for library grids and other busy pages |
| `00065_task_run_heartbeat.sql` | A heartbeat per running task, so one whose server died is closed as failed |
| `00066_english_track_defaults.sql` | English audio and subtitles by default, and the subtitle mode |
| `00067_resume_floor.sql` | A film, episode or home video counts as started after 2 minutes, or 5% of a short one |
| `00068_api_key_created_session.sql` | Which sign-in made each personal API key |
| `00069_dvr_capture_owner.sql` | Which server captures and post-processes a recording |
| `00070_taken_at_sort_indexes.sql` | Indexes for the "Date taken" sort, built `CONCURRENTLY` |
| `00071_watch_progress_media_type.sql` | The item's type on `watch_progress`, so watch state reads one table |
| `00072_media_watch_started.sql` | The function behind the library's watched / unwatched filter |
| `00073_lookup_indexes.sql` | Indexes for playlist import and unnamed photo faces |
| `00074_intro_detection_attempts.sql` | What intro detection has already tried |
| `00075_dedupe_norm_index.sql` | Index for finding duplicate titles after a folder scan, built `CONCURRENTLY` |

There is no `00053`.

`00023` backfills `watch_progress` from the `watch_events` history still
inside the retention window; on a large install it takes longer than the
others, and new watch events wait on its lock until it commits. Set `AUTO_MIGRATE=true` to apply pending migrations on startup, or run
the migrate step above before starting the new binary; `/health/ready` stays
unready until they're applied.

---

## Upgrading

Back up the database first (see [Database backups](#database-backups)).

### v3.2.x → v3.3.0

1. **Back up** the database (above), and keep that backup. Seven migrations,
   00076 to 00082, add empty tables and columns for linked servers and outposts, and triggers
   that do nothing for people without an outpost. They run the
   way migrations always do in your install and take a moment. You can go back to v3.2.1 if you
   need to; the tables don't disturb it (not with the full server from the
   Windows installer: its database doesn't start there). v3.2.1 refuses a backup
   made by v3.3, and its scans delete the entries of files that are away. If
   nothing is mounted at
   `/var/backups/onscreen`, the nightly backups are inside the container, and
   updating deletes them: [copy them out first](#database-backups), then add
   the volume. That is so with `docker-compose.truenas.yml`,
   `docker-compose.ha.yml` and the Compose file in the admin guide until now
   (the new ones have it), and perhaps with a compose file, a `docker run`
   command or a TrueNAS app of your own. If you used the README's `docker run`
   command, the `SECRET_KEY` is only in the container as well:
   [save it](../README.md#docker-recommended) before you remove that.
2. **Pull the new image** (`ghcr.io/collinjaycock/onscreen:3.3`, or `:3.3.0`;
   `:3` follows it too) or install the new binaries. Nothing has to be
   configured, and a compose file you already have keeps working. In the file
   from on-screen.tv, change the number after `onscreen:`. With the Windows
   installer, run the new one over the old. If its full server never came up (its
   database couldn't start before v3.3), uninstall it first and answer Yes to
   deleting its data, which is still empty; and if another PostgreSQL on the PC
   uses port 5432, give that one another port, because OnScreen's database needs
   it. If your server works because it uses a PostgreSQL of your own, have that
   running.
3. **Remote transcode workers:** upgrade them with the server. Night mode,
   converted video above normal speed and the fixes for sped-up audiobooks on
   Samsung and Roku and for resuming films on Roku need a v3.3 worker. With
   only older workers, night mode and those speeds are declined and the title
   plays as before. An older worker also still deletes the entries of missing
   files, 15 minutes after a scan. If the server's own worker is on (the default), it takes
   those jobs itself, even when an older worker with a graphics card is free.
4. **Apps:** the web app, the Xbox app and Steam Deck TV mode come with the
   server. Update the desktop app too; it carries its own copy of the web app.
   The other apps keep working as they are. They get night mode, the scores
   and (except Samsung, Roku and Kodi) video speed with a later update of
   their own.
5. **Scripts:** `POST /api/v1/admin/restore` answers with an error status and a
   code when nothing was restored, no longer with a 200 that has `exit_error`
   and `stderr`. After a 200, look at `migrate_error` too.
6. **Tables or views of your own** in OnScreen's database: a restore now
   replaces everything OnScreen's role owns in the `public` schema and leaves
   other schemas alone. See [Database backups](#database-backups).
7. **Copies of our compose files:** they now mount `postgres/init-app-role.sql`
   from the folder they are in. Copy it to the same place beside yours and
   leave it there, even for a database you already have: without it, the
   Postgres container doesn't start. In a file you keep, add
   `restart: unless-stopped` to `postgres` and `valkey`, unless they have it:
   without it they stay off after a reboot, and OnScreen with them.
8. **High-availability stack:** take the new `docker-compose.ha.yml` and
   `nginx.conf`; the old compose file can't download its images. The database
   connections are unencrypted now unless you set `DB_SSLMODE=require`: do that
   if you gave Postgres and pgBouncer certificates. pgBouncer's settings have
   other names now.
9. **Unraid:** the template now installs version 3; until now it still named
   version 2. If your container's Repository ends in `:2`, follow the steps
   from v2.7.x → v3.0.0 on, then change it to `:3`.
10. **Clean up,** unless you use Docker or the Linux tarball's service, where
    these files go with the update: if you ever restored a backup of more than
    32 MB through the page, delete the files named `multipart-…` in the server's
    temp folder. They hold every account's password hash. For the Windows
    service, look in `C:\Windows\SystemTemp` and `C:\Windows\Temp` as an
    administrator; for a systemd unit of your own without `PrivateTmp=true`, in
    `/tmp`; for a server started by hand, in your own temp folder.
11. **Scan the libraries.** The first full scan takes apart entries that older
    versions have mixed up, such as two albums with one title. If you have ever
    saved Settings ▸ System, set "Remember missing files for" there to 30 days; it
    is still 15 minutes. For music and audiobooks that you retagged or gave new
    covers before, run "Re-probe technical metadata" in Settings ▸ Maintenance once.
12. **Optional:** Docker installs from before v3.3 connect to Postgres as a
    superuser, and the server now logs a warning about it at startup. See
    [Run as an ordinary database role](#run-as-an-ordinary-database-role).
    Installs made by the Windows installer log it too; there is no conversion
    for them yet.

Coming from v3.1.x, follow the v3.1.x → v3.2.0 steps below as well, with the
v3.3 image: migrations 00068 to 00078 run then, and you can't go back past v3.2.

### v3.2.0 → v3.2.1

Pull the new image (`ghcr.io/collinjaycock/onscreen:3.2`, or `:3.2.1`) or
install the new binaries, and upgrade remote transcode workers with the
server as usual. There are no migrations and nothing to configure.

Coming from v3.1.x, follow the v3.1.x → v3.2.0 steps below; they apply to
v3.2.1 too.

### v3.1.x → v3.2.0

1. **Back up** the database (above), **and don't plan to roll back**: the
   first start re-seals two-factor, webhook and ListenBrainz secrets in a
   format an older build can't read (users with 2FA couldn't sign in,
   webhooks would stop). In an HA stack, upgrade every replica together.
2. **Decide on watch history first.** Retention now runs: the first startup
   or monthly run drops every month older than Watch History Retention
   (`RETAIN_MONTHS`, default 24). Raise it before upgrading to keep more.
3. **Pull the new image** (`ghcr.io/collinjaycock/onscreen:3.2`, or
   `:3.2.0`; `:3` follows it too) or install the new binaries. Migrations
   00068 to 00075 apply at startup with `AUTO_MIGRATE=true`, or run the
   migrate step first. 00070 and 00075 build indexes `CONCURRENTLY`: each
   waits for every transaction already open, and `server migrate` /
   `AUTO_MIGRATE` allow 15 minutes and log what they wait on. The plain
   goose `migrate` service waits without a limit;
   [step 4, Create `docker-compose.yml`](#4-create-docker-composeyml), shows
   how to list the sessions it waits for.
4. **Check the environment:**
   - `NODE_ID` is `onscreen` in the shipped compose files and the Unraid
     template. If you pinned `hostname:` or use host networking, set
     `NODE_ID` to that name so per-node settings keep applying.
   - `RTMP_ENABLED` defaults to `false`. Set it to `true` and publish 1935
     only if you broadcast into Live TV.
   - Object storage with a CDN base: client bytes now pass through the
     server unless you set `S3_CLIENT_PRESIGN=true`.
   - Debrid/rclone: list the mount in `LIBRARY_LINK_ROOTS` if sidecars or
     posters are links into it.
   - Backups to a network share: add it to `BACKUP_ALLOWED_DIRS`.
   - Never put `statement_timeout` in `DATABASE_URL`; the read-only pool
     cancels after 30 s by default (`DATABASE_RO_URL` to change it).
   - Behind HAProxy: `http-request set-header X-Real-IP %[src]`.
5. **Remote transcode workers:** upgrade them with the server.
6. **Desktop app:** update it too. Older builds can't download backups or
   enable 2FA against v3.2.
7. **Scripts:**
   - backup downloads need a ticket from `POST /api/v1/admin/backup/ticket`
     ([restore-drill.md](restore-drill.md) has the curl commands);
   - `POST /auth/totp/setup` takes the password;
   - personal API keys can't create, change or run scheduled tasks.

### v3.0.x → v3.1.0

1. **Back up** the database (above).
2. **Pull the new image** (`ghcr.io/collinjaycock/onscreen:3.1`, or
   `:3.1.0`; `:3` follows it too) or install the new binaries. Migrations
   00066 and 00067 apply at startup with `AUTO_MIGRATE=true`, or run the
   migrate step first; both take a moment. 00066 gives every account that
   hadn't chosen languages English audio and subtitles, with subtitles
   "when the audio isn't in my language" (CHANGELOG › Upgrade notes).
   00067 sets the resume floor, which takes titles watched for only a few
   seconds out of Continue Watching at once.
3. **The image is about 380 MB larger** (Alpine 3.25, ffmpeg 9.1, and the
   Intel and AMD GPU drivers). To transcode on an Intel or AMD GPU, pass it
   in: [GPU-Accelerated Deployment (Intel and AMD)](#gpu-accelerated-deployment-intel-and-amd).
   Those drivers are new and not yet tested on hardware, so check the
   worker's `ready` line.
4. **GPU image (NVIDIA):** rebuild the `onscreen-ffmpeg` base image
   (ffmpeg 9.1) before `onscreen:gpu`.
5. **Remote transcode workers:** upgrade them with the server. A v3.0
   worker keeps working without this release's worker fixes (portrait clips
   on the hardware encoder, damage checks after a failed play, burned-in
   Blu-ray subtitles on ffmpeg 9.1).
6. **Scripts:** an outside service that fails (TMDB, imports, feeds,
   OpenSubtitles, LDAP…) now answers `503` instead of `502`, and a failed
   subtitle extraction answers `500` instead of `504`; match on the error
   `code`.

### v2.7.x → v3.0.0

1. **Back up** the database (above).
2. **Pull the new image** (`ghcr.io/collinjaycock/onscreen:3.0`, or
   `:3.0.0`; an install pinned to `:2` or `:2.7` stays on v2.7) or install
   the new binaries. Migrations 00062 to 00065 apply at startup with
   `AUTO_MIGRATE=true`, or run the migrate step first. 00062 adds a folded
   copy of every title for search and so rewrites every `media_items` row
   under a table lock: leave free disk for a second copy of that table and
   its indexes, and expect about 15 s per 500k items. The others take a
   few seconds at most.
3. **Remote transcode workers:** upgrade them with the server. Only a v3
   worker (the embedded one is) runs the whole-file (VOD) remux that Roku
   1.2 asks for; with v2.7 workers alone, Roku gets the growing playlist it
   had before.
4. **Scripts and integrations:** the `/api/v1` routes and fields no
   OnScreen app used are gone (CHANGELOG › Removed from the API), and an API
   error's `message` now follows `Accept-Language`; branch on its `code`.
5. **SAML:** an IdP that uses the artifact binding must switch to
   HTTP-POST.
6. **Time zone:** for parental time windows in local time, set `TZ` on the
   server (the bundled compose files pass it, default `UTC`) or **Settings ▸
   System ▸ Time zone**.

### v2.6.x → v2.7.0

1. **Back up** the database (above).
2. **Pull the new image** (`ghcr.io/collinjaycock/onscreen:2.7`, or
   `:2.7.0`) or install the new binaries. Migrations 00058 to 00061 apply at
   startup with `AUTO_MIGRATE=true`, or run the migrate step first. They
   add plugin tasks, the video profile/level columns and a faster label
   permission check; none rewrites existing rows.
3. **Remote transcode workers:** upgrade them too. A v2.6 worker still
   works, but it ignores the new encoder level flags and picks the level
   itself.
4. **Backups:** a fresh v2.7 install gets a daily `Database backup` task; an
   upgraded server doesn't, so create it in **Settings ▸ Tasks** if you
   don't back up another way. In Docker, mount a volume at
   `/var/backups/onscreen` (the bundled compose file now has
   `backup_data`), or the dumps go when the container is recreated.
5. **Optional:** to match files against a client's H.264 / HEVC profile and
   level, re-probe the library (`POST /api/v1/maintenance/reprobe-metadata`,
   then a scan). Until then files are matched as before.

v2.6.2 was never tagged; its changes are in v2.7.0.

### v2.6.1 → v2.6.2

Pull the new image (`ghcr.io/collinjaycock/onscreen:2.6`, or `:2.6.2`). No
migrations and no settings change; it changes only the web app. Remote
transcode workers can stay on v2.6.0.

### v2.6.0 → v2.6.1

Pull the new image (`ghcr.io/collinjaycock/onscreen:2.6`, or `:2.6.1`). No
migrations and no settings change. Remote transcode workers can stay on
v2.6.0.

### v2.5.x → v2.6.0

1. **Pull the new image** (`ghcr.io/collinjaycock/onscreen:2.6`, or `:2.6.0`)
   or build the new binaries.
2. **Apply migrations 00037–00057** (there is no 00053; 00036 came with
   v2.5.1), either with the compose `migrate` service / `make migrate` before
   starting the new server, or with `AUTO_MIGRATE=true`. `/health/ready` stays
   unready until they're applied.
3. **Upgrade remote transcode workers too.** Burned-in picture subtitles and
   TrueHD / DTS passthrough only go to workers that advertise them (v2.6
   workers do; the embedded worker always does). With only older remote
   workers, a burn-in request is refused with 503 `BURN_IN_UNAVAILABLE` and
   TrueHD / DTS keep being converted to AAC.
4. **Behind a reverse proxy or Cloudflare, set `TRUSTED_PROXIES`** if you use
   the new internet streaming limit. The limit judges the viewer's address; if
   the proxy isn't trusted, every viewer looks local and the limit never
   applies.
5. **Check four settings that used to be ignored** and now apply, if they
   were ever set:
   - a library's metadata language (applies on the next metadata refresh);
   - a user's concurrent-stream limit (now counts direct plays);
   - a user's quality profile (now converts anything above it, at home too);
   - Settings ▸ Transcode's encoder tuning (NVENC preset, tune, rate control
     and peak-bitrate ratio), which now overrides `TRANSCODE_NVENC_*` /
     `TRANSCODE_MAXRATE_RATIO` on the server itself after a restart. Remote
     workers keep their own environment settings.

Behaviour that changes without any action from you:

- The next library scan does one-off work without re-probing files: an
  episode filed as `E01` whose file is `E01-E02` becomes one multi-episode
  item, movie editions and multi-part movies are read from file names,
  featured-artist credits are read, and photos are regrouped (they are now
  told apart by file, not by name; RAW + JPEG pairs become one photo).
- `GET /media/stream` follows the play decision. A video the server would
  convert for the viewer (over the internet limit from outside the home
  network, or over their quality profile) is refused with 409
  `TRANSCODE_REQUIRED`, and a damaged one with 422 `FILE_DAMAGED`. Current
  apps never hit this; older app builds that decide on their own lose the
  original file for those viewers. Music, audiobooks, books and downloads are
  not affected.
- New tasks stay off until you enable them in Settings ▸ Tasks: music
  loudness analysis, photo face detection, chapter-thumbnail backfill and
  automatic subtitle download.

New optional settings: the environment variables
`ONSCREEN_DVR_POSTPROCESS_SCRIPT`, `ONSCREEN_COMSKIP_PATH`,
`ONSCREEN_COMSKIP_INI` (see [DVR post-processing](#dvr-post-processing)) and
`DOWNLOAD_MAX_CONVERSIONS`, `DOWNLOAD_CACHE_TTL_HOURS`,
`DOWNLOAD_CACHE_MAX_GB` (see [Converted downloads](#converted-downloads));
OMDb and fanart.tv API keys in Settings ▸ General.

The full list, including client changes, is under "Upgrade notes (from
v2.5.x)" in [CHANGELOG.md](../CHANGELOG.md).

### v2.5.0 → v2.5.1

Pull the new image (`ghcr.io/collinjaycock/onscreen:2.5`, or `:2.5.1`).
Migration 00036 only adds a column (`media_files.dv_profile`). Then **run a
scan of your movie and show libraries**. Files an earlier scan tagged Dolby
Vision are re-read once and play from their HDR10, HLG or SDR base layer. Only
profile 5 stays refused. Until that scan, the clients keep refusing them.

### v2.4.x → v2.5.0

1. **Pull the new image** (`ghcr.io/collinjaycock/onscreen:2.5`) or build the
   new binaries, and **re-copy `docker/nginx.conf`** if you use it: headers
   moved to server level, and `X-Forwarded-For` is now replaced rather than
   appended. Set `TRUSTED_PROXIES` to your proxy's address.
2. **Make sure `DB_PASS` is set** for compose. There's no `onscreen` default any
   more, so compose refuses to start without it. Use the password your Postgres
   volume was created with.
3. **Check `SECRET_KEY`.** A placeholder value is now refused at boot; rotate it
   with `cmd/rotate-key` (see [Troubleshooting](#server-wont-start-secret_key-must-be-at-least-32-bytes)).
4. **Apply migrations 00018–00035**, either with the compose `migrate` service
   / `make migrate` before starting the new server, or with
   `AUTO_MIGRATE=true`. `/health/ready` stays unready until they're applied.
   - `00023` rebuilds watch state from `watch_events` and holds new watch
     events back while it runs, so it takes longest on a long history. It drops
     the `watch_state` materialized view; anything outside OnScreen that
     queried it must move to the `user_watch_state` view.
   - `00024` turns seek-bar thumbnails (trickplay) on for existing video
     libraries, so the nightly backfill adds CPU load and the cache disk grows.
     Turn it off in a library's settings if you don't want that.
5. **Run a music scan and an audiobook scan** afterwards: multi-disc albums an
   older scan folded together split again, and audiobooks a scan merged into
   one are separated.
6. **Rotate your Radarr/Sonarr API key** if anyone pressed Save on the *arr
   settings under v2.4.x. That save could store the webhook key as `****`,
   which then authenticated anyone.

Behaviour that changes without any action from you:

- Sign-ins now last at most 90 days. Sessions that exist at upgrade get 90 days
  from the upgrade, so nobody is signed out by it; after that each device signs
  in again (TVs re-pair) every 90 days.
- First-run setup works only from the local network or a local host name
  unless `ALLOW_PUBLIC_SETUP=true`. This only matters for a fresh install.

The full list, including client changes, is under "Upgrade notes (from
v2.4.x)" in [CHANGELOG.md](../CHANGELOG.md).

---

## Built-in HTTPS

For deployments that don't want a reverse proxy in front (single-host installs, intranets, dev/test, or hosts where you already manage certs another way), the server can terminate TLS itself.

Set both `TLS_CERT_FILE` and `TLS_KEY_FILE` to PEM-encoded files readable by the server process:

```bash
TLS_CERT_FILE=/etc/onscreen/tls/fullchain.pem
TLS_KEY_FILE=/etc/onscreen/tls/privkey.pem
```

When both are set the server uses `ListenAndServeTLS` on `LISTEN_ADDR` (commonly retargeted to `:443`). Setting only one is a startup error so you don't accidentally deploy thinking HTTPS is on.

With Docker, mount both files into the container, readable for the user it runs as, and name both variables under the server's `environment:` in the Compose file, or in the app's settings. In `.env` alone they do nothing. The container then counts as unhealthy although the server works, with an uploaded certificate too, because its health check asks port 7070 over plain HTTP. Let it ask the metrics port instead, which stays plain HTTP: under the server's `healthcheck:`, write `test: ["CMD-SHELL", "wget -qO- http://127.0.0.1:7071/health/live || exit 1"]`.

On Windows, restart the service after you have added them to `.env`. If you change them later, run the installer, or `install-service.ps1`, again: the service may have a copy of its own by then.

**Or upload a cert in the UI.** If you'd rather not put cert files on disk, leave the env vars unset and paste the certificate + key under **Settings ▸ Security ▸ HTTPS / TLS** instead. They're stored encrypted in the database and loaded into memory at startup (restart-required). The env file paths, when set, take precedence. This is cluster-wide — the common single-host / wildcard-cert case; for per-host certs across a cluster, use the env path on each node or a reverse proxy. The same renewal caveat applies: the server doesn't auto-renew, so re-upload and restart on renewal.

Where the certs come from is your call:

- **mkcert** — quick local CA for LAN deployments and dev.
- **Corporate / private CA** — drop the issued chain + key on the host.
- **Let's Encrypt** — run [certbot](https://certbot.eff.org/) on the host (e.g. `certbot certonly --standalone` or DNS-01) and point the env vars at the issued files. The server does **not** auto-renew or reload — restart on cert renewal, or run a reverse proxy (next section) which handles renewal natively.

If you need automated renewal, ACME, or want to share TLS termination with other services, use a reverse proxy (Caddy is the simplest path).

---

## Reverse Proxy (nginx)

OnScreen listens on port 7070. In production, put it behind a reverse proxy with TLS termination — or use [built-in HTTPS](#built-in-https) for simpler deployments.

```nginx
upstream onscreen {
    server 127.0.0.1:7070;
}

map $http_upgrade $connection_upgrade {
    default upgrade;
    ''      '';
}

server {
    listen 80;
    server_name media.example.com;
    return 301 https://$host$request_uri;
}

server {
    listen 443 ssl http2;
    server_name media.example.com;

    ssl_certificate     /etc/letsencrypt/live/media.example.com/fullchain.pem;
    ssl_certificate_key /etc/letsencrypt/live/media.example.com/privkey.pem;

    # Modern TLS
    ssl_protocols TLSv1.2 TLSv1.3;
    ssl_ciphers ECDHE-ECDSA-AES128-GCM-SHA256:ECDHE-RSA-AES128-GCM-SHA256:ECDHE-ECDSA-AES256-GCM-SHA384:ECDHE-RSA-AES256-GCM-SHA384;
    ssl_prefer_server_ciphers off;

    # Large media files and long-running transcode streams
    client_max_body_size 0;
    proxy_buffering off;
    proxy_request_buffering off;

    location / {
        proxy_pass http://onscreen;
        proxy_set_header Host $host;
        proxy_set_header X-Real-IP $remote_addr;
        # nginx is the edge here, so REPLACE any client-sent X-Forwarded-For
        # rather than appending to it ($proxy_add_x_forwarded_for): a forged
        # entry could otherwise pick the IP OnScreen rate-limits and audits.
        # Behind a CDN, use real_ip_header/set_real_ip_from instead.
        proxy_set_header X-Forwarded-For $remote_addr;
        proxy_set_header X-Forwarded-Proto $scheme;

        proxy_http_version 1.1;

        # WebSocket: only for linked servers and outposts that connect here
        proxy_set_header Upgrade $http_upgrade;
        proxy_set_header Connection $connection_upgrade;

        # Long timeouts for transcoding streams and the notification
        # event stream (SSE), which stays open as long as a tab is open
        proxy_read_timeout 3600s;
        proxy_send_timeout 3600s;
    }

    # Metrics endpoint should not be public
    location /metrics {
        deny all;
    }
}
```

Two kinds of connection stay open for long. The server-sent events stream at
`/api/v1/notifications/stream` needs `proxy_buffering off` (set above; the server
also sends `X-Accel-Buffering: no`) and a read timeout well above a few minutes.
And linked servers and outposts that connect through the web address use a
WebSocket at `/link/connect`; nothing else does.

For a fuller nginx setup, start from `docker/nginx.conf` in the repository. It
keeps every `proxy_set_header` at server level: nginx drops inherited
`proxy_set_header` lines for any location that sets one of its own, which loses
`X-Forwarded-For` and `X-Forwarded-Proto` for that location. Set
`TRUSTED_PROXIES` to the proxy's address either way. Outside Docker, put your
server's address in the `upstream` block and leave out both `resolver` lines
and the word `resolve`, which nginx knows only from 1.27.3 on.

If you use Caddy instead:

```
media.example.com {
    reverse_proxy localhost:7070 {
        flush_interval -1
    }
}
```

If you use HAProxy, `option forwardfor` adds its own `X-Forwarded-For` line
next to any the client sent; OnScreen reads every line and takes the
right-most address that isn't a trusted proxy, so that's fine. HAProxy does
not set `X-Real-IP`, though, so a value the client sends passes straight
through and OnScreen falls back to it when every `X-Forwarded-For` address is
a trusted one. Strip or overwrite it in the frontend:

```
frontend https
    option forwardfor
    http-request set-header X-Real-IP %[src]
    http-request set-header X-Forwarded-Proto https
```

---

## Post-quantum TLS

Someone who records encrypted traffic today could decrypt it later, once a
large quantum computer exists ("harvest now, decrypt later"). A *hybrid* key
exchange closes that: X25519MLKEM768 combines classical X25519 with ML-KEM-768
(NIST FIPS 203), so a connection is at least as strong as X25519 alone. A
connection gets it only when both the client and whatever terminates TLS
support it. Otherwise the two sides agree on a classical exchange, so turning
it on breaks nothing.

| TLS terminator | Post-quantum key exchange |
|---|---|
| [Built-in HTTPS](#built-in-https) | On by default (X25519MLKEM768, SecP256r1MLKEM768, SecP384r1MLKEM1024). Nothing to configure. |
| Caddy, Traefik | On by default in releases built with Go 1.24 or newer, unless `curves` (Caddy) or `curvePreferences` (Traefik) lists only classical curves. |
| nginx, HAProxy, Apache | Needs OpenSSL 3.5 or newer, whose default groups put X25519MLKEM768 first (`nginx -V` shows the OpenSSL nginx runs with). Leave `ssl_ecdh_curve` (nginx), `curves` (HAProxy) and `SSLOpenSSLConfCmd Groups` (Apache) unset, or put `X25519MLKEM768` first. The nginx example above sets none of them. |
| Cloudflare (proxy or Tunnel) | On between the browser and Cloudflare. The Cloudflare → origin leg is a separate connection: `cloudflared` uses post-quantum key agreement to Cloudflare, and a direct origin gets it when the origin supports it (one of the rows above). |

**Clients.** Current Chrome, Edge, Firefox and Safari (iOS and macOS 26 and
later) offer it. In the desktop app, the window is Chromium (WebView2) or
WebKitGTK, and the app's own audio player, downloads and server checks have
offered it since v3.1. The Android TV, Fire TV, phone, Roku, LG, Samsung, Xbox,
Kodi and Chromecast apps use their platform's TLS, which OnScreen can't change.
Many of them still negotiate X25519 only.

**Checking.** Under built-in HTTPS every request log line carries
`tls_group`. `X25519MLKEM768` (or `SecP256r1MLKEM768` / `SecP384r1MLKEM1024`)
is post-quantum. `X25519`, `CurveP256`, `CurveP384` or `CurveP521` means
that client fell back to a classical exchange (servers built with Go
1.26.12 or newer prefer P-384 when the client offers it). Behind a proxy, test the edge with OpenSSL 3.5 or newer.
The handshake completes and names X25519MLKEM768 if the edge supports it, and
fails with a handshake alert if it doesn't:

```bash
openssl s_client -connect media.example.com:443 -groups X25519MLKEM768 </dev/null
```

In Chrome, DevTools ▸ Security shows the key exchange for the page.

Certificates stay classical (RSA or ECDSA): no public CA issues post-quantum
certificates yet. Forging a signature needs a quantum computer at the moment of
the connection, so recorded traffic isn't at risk from that.

---

## Single sign-on (OIDC, SAML, LDAP)

OnScreen supports OpenID Connect, SAML 2.0 and LDAP sign-in. There are no env
vars for them: configure each one under **Settings ▸ Users ▸ SSO**, where the
page also shows the URLs to register with your identity provider:

- **OIDC** (Authentik, Keycloak, Auth0, Azure AD, ...): redirect URI
  `https://media.example.com/api/v1/auth/oidc/callback`.
- **SAML**: SP metadata at `https://media.example.com/api/v1/auth/saml/metadata`;
  point OnScreen at your IdP's metadata URL.
- **LDAP**: host, bind credentials, StartTLS or LDAPS.

Set the server's public URL in **Settings ▸ General ▸ Server** first (and
restart) so the redirect URIs OnScreen generates use your public host name.

---

## Backup and Maintenance

### Database backups

**Scheduled backups.** A fresh install (v2.7 and later) comes with a
`Database backup` task in **Settings ▸ Tasks**: daily at 03:11 server time,
writing `onscreen-backup-<timestamp>.dump` (pg_dump custom format, owner-only)
to `/var/backups/onscreen` and keeping the newest 7. An upgraded server gets no
task added: create one in **Settings ▸ Tasks** (type `backup_database`) if you
don't already back up another way. A failed run sends the `backup_failed`
notification.

- **Docker:** the images pre-create `/var/backups/onscreen`; mount a volume
  there (`backup_data:/var/backups/onscreen`, as in the compose files above),
  or every update deletes the dumps together with the old container.
  `docker-compose.truenas.yml`, `docker-compose.ha.yml` and the Compose file in
  the admin guide have that volume since v3.3. Where there is none yet, copy the
  dumps out of the running container before you change or update anything. Adding
  the mount replaces the container too:

  ```bash
  docker compose cp server:/var/backups/onscreen ./onscreen-backups
  ```

  (Add `-f` and the file's name if it isn't `docker-compose.yml`. In the
  high-availability stack the service is `onscreen`, and each of its three
  containers may hold some: run it with `--index 1`, `2` and `3` and a folder
  for each. Without Compose: `docker cp CONTAINER:/var/backups/onscreen
  ./onscreen-backups`. That works on a stopped container as well, so an old one
  that you haven't removed still has its dumps.) A TrueNAS app gets the folder in its storage settings;
  the image's user, `onscreen`, has to be able to write there.
- **Linux installer:** `install-service.sh` creates the directory for the
  service user.
- **Windows:** the path resolves to `\var\backups\onscreen` on the install
  drive; the installer creates it readable by SYSTEM and Administrators only.
  Point the task elsewhere (an absolute path) if that doesn't suit.
- **Network shares:** an `output_dir` that is a UNC share (`\\nas\backups`,
  `//nas/backups`) or a `\\?\` / `\\.\` device path is refused unless the
  server's `BACKUP_ALLOWED_DIRS` lists it (or a directory above it). A dump
  holds every credential hash, and on Windows writing to a share also sends the
  service account's sign-in to that host, so only the operator who controls the
  server's environment can name one. Local directories need no entry. A task
  whose `output_dir` is refused fails its run with that reason (and sends the
  `backup_failed` notification) until the directory is changed or allowed.

Copy dumps off the host regularly; a dump on the same disk as the database
doesn't survive losing that disk.

**On demand.** **Settings ▸ Backup ▸ Download backup** streams a dump named
with its schema version. It asks for the admin's password (and 2FA code) first:
the step-up (`POST /api/v1/admin/backup/ticket`) mints a one-time ticket, valid
for a minute, that `GET /api/v1/admin/backup?ticket=…` spends;
**Restore database** (`POST /api/v1/admin/restore`) replaces the database with
one and migrates an older dump forward. It is all or nothing: the file is read
to its end first, everything OnScreen's role owns in the `public` schema is
replaced in one transaction, and if that fails, nothing has changed. If the
migrations after it fail, the backup is in place, and the answer says so. The
server answers nothing else meanwhile, and the restore goes on if the browser
or a proxy stops waiting. Until it is done, the database's disk needs room for a
second copy of the database, and the server's temp folder for two copies of the
file. Restart the server and its workers afterwards: some settings (public URL,
server name, HTTPS, Settings ▸ System) are read only at startup.

Tables, views and functions of your own in the `public` schema are replaced too
if OnScreen's role owns them, so keep yours in another schema. Create it, and
what is in it, as `onscreen`, not as `postgres`: backups run as that role, and
`pg_dump` stops at a table it can't read. A backup has that schema as well, but
a restore leaves it alone: on a new server, create the schema (first, if a view
in `public` reads from it) and fetch it from the dump with
`pg_restore --schema=NAME`. A view of yours that reads OnScreen's tables has to
be dropped before a restore and made again after it; while it is there, the
restore is refused, and the message names it.

**Rehearse restores.** [Restore drill](restore-drill.md) walks through
restoring a backup into a throwaway server and checking it, via the API and by
hand with `pg_restore`. Run it quarterly and after major upgrades. Keep
`SECRET_KEY` with your backups: encrypted settings in a dump are unreadable
without it, and accounts with two-factor on can sign in only with a recovery
code ([what to do then](key-rotation.md#if-the-old-key-is-gone)).

**Manually, or for larger setups:** `pg_dump -Fc` from cron, or
[pgBackRest](https://pgbackrest.org/) for point-in-time recovery.

```bash
# Full backup
pg_dump -U onscreen -Fc onscreen > onscreen_$(date +%Y%m%d).dump

# Restore into an empty database (server and worker stopped; then run migrations)
dropdb -U postgres onscreen && createdb -U postgres -O onscreen onscreen && pg_restore -U onscreen -d onscreen --no-owner --no-acl onscreen_20260328.dump
```

The restore is one line, so that it stops if the old database can't be dropped.
On Windows, run it in the Command Prompt, in the install folder's `pgsql\bin`:
Windows PowerShell has no `&&`.

An install from before v3.3 that wasn't converted has a single role. Write its
name in all of these places: `onscreen` with Docker, `postgres` on Windows.

Restoring over the existing database with `pg_restore --clean` leaves a mix of
old and current data if a newer version has updated it since; see the
[restore drill](restore-drill.md#by-hand-with-pg_restore-when-the-server-wont-start).

### Media path considerations

- Each library's directory must be readable by the onscreen process (and writable if transcoding writes alongside source files). Library paths are configured per-library in the admin UI, not via a global env var.
- In Docker, bind-mount your host media directory and point libraries at the container path. Use `:ro` if you do not need transcoding to write alongside source files.
- New and changed files are found within seconds where the file system reports changes (a local disk does, most network shares don't), and otherwise by the next scheduled scan. Removed files are noticed only by a full scan: the next scheduled one, or one you start from the web UI. After a restart, it can take some minutes until every folder of a large library is watched.
- The artwork cache (`CACHE_PATH`) can be safely deleted; it will be regenerated on demand.

### Configuration changes require a restart

**Nothing is hot-reloadable.** `SIGHUP` is still handled, but it applies no
setting — it logs a warning saying so. Earlier revisions of this page listed
`LOG_LEVEL`, `TRANSCODE_MAX_SESSIONS` and the NVENC knobs as reloadable; none of
them were still wired to a live reader, so an operator sending `SIGHUP` was told
"config reloaded" while the running values never changed.

Settings now flow one of two ways, and both take effect on the next restart:

- **Admin UI** (Settings ▸ General / ▸ System / ▸ Transcode / ▸ Nodes) — stored
  in the database; the matching env var, where there is one, is only the
  initial default.
- **Environment** — the bootstrap set that must be readable before the settings
  tables are (`DATABASE_URL`, `VALKEY_URL`, `SECRET_KEY`, `NODE_ID`), plus bind
  addresses and paths.

Restart the process after any change.

### Watch history retention

The `RETAIN_MONTHS` variable (default: 24) controls how long watch history is kept. Older records are purged automatically.

Watch events are stored in one partition per month. At startup and on the 1st
of each month, partitions that end before the retention horizon are dropped.
The drop needs a brief exclusive lock on `watch_events`, so each attempt waits
at most 2 seconds for it and is retried a few times; if a long-running query
(a backup, an analytics export) holds the table the whole time, the log shows
`failed to drop old partition` and the next run (the next restart or the 1st
of next month) tries again. Events that fell into `watch_events_default` (a
month with no partition when they were written) are not removed by retention.

---

## Troubleshooting

### Server won't start: "SECRET_KEY must be at least 32 bytes"

Your `SECRET_KEY` is too short. Generate a valid one:

```bash
openssl rand -hex 32
```

This produces a 64-character hex string encoding 32 bytes.

The server also refuses a key that looks like a placeholder (one containing
`change-me`, `example`, `your-secret` and similar). If an existing install used
one, rotate it with `cmd/rotate-key` (built from source; a dry run unless you
pass `-apply`) rather than just replacing it, so the secrets encrypted under the
old key are re-encrypted instead of lost. A placeholder key is a leaked key:
add `-revoke-sessions` so the sign-ins and API keys anyone could have minted
with it end too (everyone signs in again), and review the audit log, as
[Rotating SECRET_KEY](key-rotation.md#if-the-old-key-leaked) describes.

### Server won't start: "DATABASE_URL is required"

All three required environment variables must be set: `DATABASE_URL`, `VALKEY_URL`, `SECRET_KEY`. Double-check your `.env` file or systemd `EnvironmentFile`.

### Database connection refused

- Verify PostgreSQL is running: `pg_isready -h localhost -p 5432`
- Check the connection string includes `?sslmode=disable` for local connections.
- In Docker Compose, services connect via container names (`postgres`, `valkey`), not `localhost`.

### Migrations fail

- `password authentication failed for user "onscreen"` on a **new** Docker install: the script that creates the role didn't run on the first start, usually because `init-app-role.sql` was missing or unreadable. Put the file in place, run `docker compose up -d --force-recreate postgres`, then run it by hand: `docker compose exec postgres psql -U postgres -d onscreen -f /docker-entrypoint-initdb.d/05-app-role.sql`. On an install that worked before, `DB_PASS` no longer matches the database's password instead.
- The first migration creates the `pg_trgm`, `pgcrypto` and `unaccent` extensions. If it fails on one of them, create them as a superuser (see [Create the database](#create-the-database)); on distributions that split them out, install the PostgreSQL contrib package.
- Check that the database user has schema creation privileges.
- Run `goose status` to see which migrations have been applied.

### No metadata (missing cover art, genres)

- Set `TMDB_API_KEY` to a valid TMDB API v3 key. Get one at [themoviedb.org/settings/api](https://www.themoviedb.org/settings/api).
- Check logs for TMDB rate limit errors. Lower `TMDB_RATE_LIMIT` if needed.

### Media files not appearing after scan

- Verify each library's path points to the correct directory and the onscreen process can read it.
- In Docker, confirm the volume mount is correct (`docker compose exec server ls /media`).
- Check logs for scan errors: `docker compose logs server | grep -i scan`

### Transcode sessions failing

- Verify FFmpeg is installed and on `PATH`: `ffmpeg -version`
- In the Docker image, FFmpeg is bundled. For bare metal, install it separately.
- If using hardware encoding (`TRANSCODE_ENCODERS=nvenc`), ensure the GPU drivers and NVIDIA Container Toolkit are installed.

### Notifications don't arrive live behind a reverse proxy

Live notifications use a server-sent events stream (`/api/v1/notifications/stream`), not WebSockets. If they only show up after a page reload, the proxy is buffering the stream or timing it out: set `proxy_buffering off` and a long `proxy_read_timeout` (nginx), or `flush_interval -1` (Caddy). See the reverse-proxy examples above.

### PostgreSQL connection exhaustion

If you see "remaining connection slots are reserved for non-replication superuser connections", the server has leaked connections. This was fixed in v1.1.1 — the connection pool is now capped at 20 with health checks and idle timeouts. To recover:

```sql
-- Check active connections
SELECT count(*) FROM pg_stat_activity WHERE datname = 'onscreen';

-- Terminate stale connections (safe — the pool will reconnect)
SELECT pg_terminate_backend(pid) FROM pg_stat_activity
WHERE datname = 'onscreen' AND state = 'idle' AND query_start < now() - interval '5 minutes';
```

Ensure Docker containers use `STOPSIGNAL SIGTERM` and a stop grace period of at least 35s so the server can drain connections on shutdown.

### High memory usage during scans

Lower the file scan concurrency in **Settings ▸ System** (or `SCAN_FILE_CONCURRENCY`, which is only the initial default) and restart. The default is `NumCPU * 2`, which may be aggressive on memory-constrained systems.

### Health check endpoint

The server exposes `GET /health/live` on the main listen address. A `200` response means the server is running. Use this for load balancer health checks. `GET /health/ready` additionally verifies DB + Valkey reachability and that no migrations are pending.

### Metrics endpoint

The metrics endpoint at `METRICS_ADDR` (default `127.0.0.1:7071`) exposes Prometheus
exposition format (`text/plain; version=0.0.4`). It's a dedicated mux — only
`/metrics` is served, no app routes leak onto it. **Keep this port firewalled
from public access.**

Beyond the standard `go_*` runtime and `process_*` collectors, the server
exports an `onscreen_*` set:

| Metric | Labels | What it tracks |
|---|---|---|
| `onscreen_http_requests_total` | `method`, `path`, `status` | Per-request count. `path` is the chi **route template** (e.g. `/api/v1/items/{id}`), so per-ID URLs collapse to one series — no cardinality blow-up |
| `onscreen_http_request_duration_seconds` | `method`, `path` | Request-duration histogram, same path-template label |
| `onscreen_db_query_duration_seconds` | `query` | Query duration histogram, `query` = SQL verb (`SELECT`, `INSERT`, …, or `other`). pgx tracer wraps the existing OTel one |
| `onscreen_transcode_sessions_active` | — | Gauge of active transcode sessions, set from the live Valkey session index (multi-instance / TTL-correct, not a drifting local inc/dec) |
| `onscreen_transcode_jobs_total` | `status` | Job dispatch counter; `status` is `dispatched`, `queued`, or `error` |
| `onscreen_scanner_files_scanned_total` | `library_id` | Files scanned per library, incremented at scan completion |
| `onscreen_watch_events_total` | `event_type` | Watch events ingested (`play` / `pause` / `stop` / `scrobble` / …) |
| `onscreen_webhook_failures_total` | `url` | Webhook delivery failures after all retries are exhausted |
| `onscreen_ratelimit_failopen_total` | — | Counter of requests allowed through because the Valkey rate-limiter was unavailable |

Label-bearing counters/histograms only emit a series once they've been observed
at least once — a freshly-restarted server may show only the runtime + gauge
metrics until traffic / a scan / a transcode session / a watch event fires.

### Dashboards and alerts

[`deploy/monitoring/`](../deploy/monitoring/) has a ready-made Grafana
dashboard and Prometheus alert rules built on the metrics above:

| File | What it is |
|---|---|
| `onscreen-dashboard.json` | Grafana dashboard: overview stats, HTTP rate/5xx/latency by route, DB query latency by statement type, transcode sessions and dispatch results, scans, watch events, webhook failures, rate-limiter fail-open, Go runtime |
| `onscreen-alerts.yml` | Prometheus alerting rules (below) |
| `onscreen-alerts.test.yml` | `promtool test rules` unit tests for the rules |
| `prometheus.example.yml` | Scrape config, `rule_files`, Alertmanager target, optional worker health probes |

Everything assumes the server is scraped as `job="onscreen"`; list every API
replica as a target of that job. To load them:

1. **Prometheus.** Copy `onscreen-alerts.yml` next to your `prometheus.yml`
   (for example `/etc/prometheus/rules/`), add it under `rule_files:` as in
   `prometheus.example.yml`, and reload Prometheus
   (`kill -HUP <pid>`, or `POST /-/reload` with `--web.enable-lifecycle`).
   Check it first with `promtool check rules onscreen-alerts.yml`.
2. **Alertmanager.** Point Prometheus at it (`alerting:` in the example) and
   route on the `severity` label (`critical` / `warning`) to email, Slack,
   ntfy or whatever you use. OnScreen's own notification channels
   (**Settings ▸ Notifications**) are separate and cover in-app events like
   failed backups; these rules cover the server from the outside, including
   when it is down.
3. **Grafana.** **Dashboards ▸ New ▸ Import**, upload
   `onscreen-dashboard.json`, pick your Prometheus data source. To provision
   it instead, drop the file into a dashboards provider directory; the
   `datasource` variable picks the default Prometheus source.

The rules:

| Alert | Severity | Fires when |
|---|---|---|
| `OnScreenDown` / `OnScreenMetricsAbsent` | critical / warning | An instance can't be scraped for 2 min / there is no `onscreen` target at all |
| `OnScreenHigh5xxRate` / `OnScreenVeryHigh5xxRate` | warning / critical | Over 5% of requests return 5xx for 10 min / over 20% for 5 min |
| `OnScreenDBQueryLatencyHigh` / `…Critical` | warning / critical | p99 of a statement type over 1 s for 10 min / p95 over 2.5 s for 5 min |
| `OnScreenRateLimiterFailOpen` | warning | `onscreen_ratelimit_failopen_total` increased: Valkey unreachable, rate limits not enforced |
| `OnScreenTranscodeNoWorkers` | critical | A transcode job found no worker with a live registration (all workers down, disabled, or cut off from Valkey) |
| `OnScreenTranscodeDispatchErrors` | warning | More than 3 dispatch errors in 10 min (no capable worker, or Valkey push failed) |
| `OnScreenLibraryScansStalled` | warning | A library that has completed scans before hasn't completed one in 50 h (two missed daily scans) |
| `OnScreenScanRequestFailing` | warning | Starting a scan returned 5xx |
| `OnScreenWebhookFailureStorm` | warning | More than 10 webhook deliveries failed after retries in 15 min |
| `OnScreenWorkerUnhealthy` | warning | Optional: a worker's `/health/ready` probe fails for 2 min (needs the blackbox exporter job in the example) |

Two gaps to know about: there is no scanner-error counter, so scan failures
show up as a library whose completed-scan counter stops growing (or as 5xx on
the scan endpoint); and transcode workers export no metrics, so individual
worker health needs the blackbox probe. The webhook alert is summed over
endpoints on purpose: the `url` label holds full webhook URLs, which often
carry tokens.

---

## High Availability, Object Storage & Multi-Site

Every HA/scale feature is **opt-in and off by default** — the deployment above is a standard single node. To go further:

- **Object storage** (remove the local-disk SPOF; enable CDN offload): configure S3 / MinIO / Backblaze B2 / Wasabi / Cloudflare R2 from **Settings ▸ Integrations ▸ Storage** (no env var — it hot-swaps live). Every read and write path then routes through it.
- **Valkey Sentinel** (HA lock/session/cache): deploy `docker/docker-compose.valkey-ha.yml`, set `VALKEY_SENTINEL_ADDRS`.
- **PostgreSQL failover**: deploy `docker/docker-compose.postgres-ha.yml`, point `DATABASE_URL` at a multi-host failover DSN; add a promotion orchestrator (managed Multi-AZ / Patroni).
- **CDN offload**: with object storage, clients are redirected to time-limited presigned bucket URLs, which the bucket itself checks; a direct-play or download URL lives for the title's runtime plus 2 h (capped at 24 h). Because the bucket then serves every later Range request without OnScreen's per-request checks, viewers with a rating ceiling or label restriction, a parental watch limit or an admin-set stream limit get those bytes streamed through the server instead (plan bandwidth for them). A **CDN base** set in Storage settings is **unauthenticated**: its URLs are `cdnBase/objectKey`, with no signature and no expiry, so anyone who knows an object's path can fetch it. OnScreen therefore never hands a CDN URL to a client (stream, download, artwork, OPDS cover, static ABR); it uses the CDN base only for its transcode workers' source reads. Signed CDN URLs are not supported yet. **With a CDN base set, those client bytes stream through the server by default** (plan its bandwidth): such deployments used to send clients to the CDN, so their bucket endpoint is often reachable only from the LAN or the CDN (a self-hosted MinIO behind a tunnel, plain http) and has no CORS rule for the web app. Set `S3_CLIENT_PRESIGN=true` to redirect clients to presigned bucket URLs instead, once that endpoint is reachable from every client over a scheme they accept (https for a browser on an https page) and its CORS rule allows the web app's origin (`GET`, `HEAD`, the `Range` header) — as it already has to be without a CDN base. For local-disk artwork set `PUBLIC_ASSET_CACHE=true`.
- **Static-ABR** (`STATIC_ABR_ENABLED=true`): pre-encodes popular titles' ABR ladders to the store so hot-title playback serves from the bucket (presigned segment URLs), not the live fleet.
- **Multi-site DR**: set `SITE_ID`, monitor `GET /health/cluster` (`{site_id, role, replication_lag_seconds}`), and follow the failover/fail-back procedures.

### Split segment access (bypass a CDN/tunnel for video)

Some remote-access setups can't put bulk video through the main hostname — e.g. a
**Cloudflare Tunnel**, whose terms restrict proxying self-hosted video through the
CDN and which can throttle sustained streams. Set `PUBLIC_SEGMENT_BASE_URL` to a
host that reaches **this same server** by a *direct* path (a DNS-only / "grey-cloud"
record, a `stream.` subdomain port-forwarded to the origin, a Tailscale name, etc.):

```bash
PUBLIC_SEGMENT_BASE_URL=https://stream.example.com
```

The HLS **manifests** (small, re-polled) keep coming from the main host, but every
**segment / rung-playlist URL** inside them is rewritten to
`https://stream.example.com/api/v1/transcode/...` — so the bandwidth-heavy bytes
ride the direct host while the UI/API stay behind the tunnel. Notes:

- `stream.example.com` must terminate TLS and reach the **same** OnScreen origin —
  it's a different *network path*, not a different backend (segment tokens and
  session state are shared). Leave unset for a normal single-host deploy.
- Covers single-stream, ABR (master + rungs), and static-ABR playlists. Direct-play
  (`/media/stream/...`), artwork, and subtitles are small and stay on the main host.

---

Full operational procedures — enabling each tier, monitoring, and failover/fail-back: **[dr-runbook.md](dr-runbook.md)**. Design and rationale: **[ha-roadmap.md](ha-roadmap.md)**.
