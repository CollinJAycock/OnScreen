# High Availability & Scale Roadmap

**Status:** planning. This is the path from "horizontally-scalable single-cluster"
(where OnScreen is today) to "no single point of failure, scales to very large
concurrent load." It is deliberately split from the fantasy of *being Netflix* —
see [Non-goals](#non-goals).

## Goal

Run OnScreen such that **any single node can fail without an outage**, and the
serving tier scales with concurrent streams rather than with one box's limits.
Concretely: survive the loss of an API instance, a Postgres node, a Valkey node,
a transcode worker, or a storage node, with automatic recovery and no manual
intervention.

## Non-goals

- **Being Netflix's *catalog*.** A licensed studio catalog requires certified DRM
  (Widevine L1 / PlayReady SL3000 / FairPlay) plus device attestation. An
  open-source, self-hostable server structurally cannot hold those keys, so a
  licensed-content service is out of scope. OnScreen's model is *content you own
  or have rights to* — no DRM required. This is a positioning choice, not a
  limitation to "fix."
- **Multi-region active/active writes** (single Postgres primary makes this hard).
  Read-local replicas + CDN edge cover most of the latency win; defer true
  multi-region until a concrete global customer needs it.

---

## Where we already are

A large share of the HA architecture already exists — this is the structural
advantage over SQLite-based servers (Plex/Emby/Jellyfin), which cannot do any of
the below:

| Capability | Status | Where |
|---|---|---|
| Stateless API tier, N replicas behind a load balancer | ✅ | `docker/docker-compose.ha.yml` (3 replicas + pgBouncer) |
| Connection pooling | ✅ | pgBouncer session mode (ADR-020) |
| Automatic leader failover for singleton work | ✅ | `internal/worker/master.go` — Valkey lease, 15s TTL, any instance takes over |
| Read/write DB pool split (read replicas) | ✅ | `DATABASE_RO_URL` (ADR-021) |
| Distributed transcode tier | ✅ | `cmd/worker` fleet, cost- + capability-aware dispatch |
| Event-sourced state + materialized views | ✅ | `watch_events` + trigger-maintained `watch_progress` / `watch_plays` |
| Cacheable, signed asset delivery (CDN-shaped) | ✅ | purpose-scoped asset token in `?token=` URLs |

The singleton background work (hub/matview refresh, partition maintenance,
scheduled scans) is already HA: it runs only on the leader, and leadership
re-elects automatically when the holder's Valkey lease expires.

---

## The three remaining single points of failure

Even `docker-compose.ha.yml` runs these as singletons.

### 1. PostgreSQL primary  ✅ app-side + substrate landed
Reads scale via replicas, but a primary failure stops writes.

**Close it:** streaming replication + automated failover. Options, easiest first:
- Managed HA Postgres (RDS / Cloud SQL Multi-AZ, Crunchy Bridge) — failover is the provider's problem.
- Self-managed: **Patroni** (or **CloudNativePG** on k8s) for leader election + automated promotion, with **pgBouncer/HAProxy** pointed at a floating primary endpoint.

**Done (app side):** `DATABASE_URL` accepts a multi-host failover DSN
(`primary,replica/db?target_session_attrs=read-write`); pgx records the extra
hosts as fallbacks, connects to whichever is read-write, and re-homes to a
promoted primary. The pool shortens `MaxConnLifetime` to 60s when fallbacks are
present (`buildPoolConfig`, [`internal/db/db.go`](../internal/db/db.go)) so writes
re-home within ~1 min of a graceful switchover; a crash failover recovers at once.
The RW/RO split (`DATABASE_RO_URL`) already exists.

**Done (substrate):** a 1-primary + 1-streaming-standby stack is in
[`docker/docker-compose.postgres-ha.yml`](../docker/docker-compose.postgres-ha.yml)
(standby self-bootstraps via `pg_basebackup -R`). Validated locally: primary→replica
propagation, replica rejects writes, and a `read-write` DSN listing the replica
first still lands on the primary.

**Still to do (ops):** the **automatic promotion** layer — managed Multi-AZ, or
Patroni/repmgr/CloudNativePG — on top of this substrate, plus a floating primary
endpoint. The app side needs nothing further.

### 2. Valkey  ✅ client support landed
Holds sessions, the **leader lock**, transcode dispatch counters, rate limits,
and caches. If it dies, the singleton tier loses its lock and sessions drop —
so it must be HA *before* the leader-election guarantee actually means anything.

**Done:** the client speaks **Sentinel** — set `VALKEY_SENTINEL_ADDRS` (+
`VALKEY_SENTINEL_MASTER`) and the server/worker connect via `valkey.NewFailover`
(go-redis `FailoverClient`, same `*redis.Client` downstream, so the master lock /
rate-limiter / caches are unchanged). `VALKEY_URL` still supplies auth/db. A
deployable stack is in [`docker/docker-compose.valkey-ha.yml`](../docker/docker-compose.valkey-ha.yml)
(1 master + 2 replicas + 3 sentinels, quorum 2, ~10s failover < the 15s lock TTL).

**Validated:** topology + replication on Docker; full master-loss promotion must
be exercised on a stable-clock Linux host (Docker Desktop's VM clock trips
Sentinel's TILT guard and suppresses local failover).

**Still to do:** **Valkey Cluster** (sharding) for when one node can't hold the
keyspace/throughput — Sentinel covers failover but not horizontal data scale.

### 3. Storage  ✅ abstraction landed (local backend); object-storage + offload next
Streaming was `http.ServeFile(file.FilePath)` — a local filesystem path. That's a
SPOF *and* the scaling ceiling, and it's the largest net-new piece of work.

**Close it:** a storage abstraction behind the current `FilePath`, with backends
for local FS, network FS, and **object storage (S3/GCS)**.

**Done:** the abstraction is [`internal/mediastore`](../internal/mediastore/mediastore.go) —
a `Store` interface (`Open` / `Stat` / `SignedURL`) plus a `Local` backend (wraps
`os.Open`) and a `Serve` helper.

```go
type Store interface {
    Open(ctx context.Context, key string) (io.ReadSeekCloser, error)
    Stat(ctx context.Context, key string) (FileInfo, error)
    // "" (nil err) means "can't offload" → caller streams/reads through the app.
    SignedURL(ctx context.Context, key string, ttl time.Duration) (string, error)
}
```

Byte paths routed through it so far:
- **Direct play / download** — `StreamFile`, `Download` in
  [`internal/api/v1/items.go`](../internal/api/v1/items.go) call `mediastore.Serve`,
  which streams with full Range support today, or — when the backend can
  presign for clients (`mediastore.ClientURL`) — 302-redirects the client to a
  time-limited presigned bucket URL. Never to a CDN base: its URLs carry no
  signature or expiry. With a CDN base set, client bytes stream through the app
  unless `S3_CLIENT_PRESIGN=true`.
- **Transcode source** — `buildSourceURL` in
  [`internal/api/v1/transcode.go`](../internal/api/v1/transcode.go) prefers the
  store's `SignedURL`, so a worker reads source straight from object storage / a
  CDN; otherwise it falls back to the existing LAN stream-token URL.
- **Artwork** — the `/artwork/*` route + `artwork.Manager.Resize`
  ([`internal/artwork/artwork.go`](../internal/artwork/artwork.go)) read source
  images (existence check, full-size serve, and resize decode) through the store,
  so posters/fanart stored next to media (ADR-006) resolve from the bucket. The
  resize cache stays local — it's a regenerable server-side cache, not media bytes.

Every site is opt-in via `WithMediaStore`, and `Local.SignedURL` returns `""`
(can't offload), so single-node and shared-storage installs are byte-for-byte the
pre-abstraction behaviour: a non-breaking refactor that *enables* object storage
rather than requiring it.

**Object-storage backend — landed.** [`internal/mediastore/s3.go`](../internal/mediastore/s3.go)
is an S3-compatible `Store` (AWS S3 / MinIO / Backblaze B2 / Wasabi / Cloudflare
R2) on minio-go: `Open`/`Stat` range-read the bucket, `SignedURL` (server-side
readers only) returns a CDN URL when a CDN base is set else a presigned bucket
URL, `PresignedURL` (the only URL a client is sent to) is always a presigned
bucket URL, and `Ping` backs the
admin "Test connection". A `mediastore.Provider` makes the active backend
hot-swappable, so enabling object storage applies without a restart. Config lives
in `server_settings` (encrypted) and is set from **Settings ▸ Integrations ▸
Storage** ([`web/src/routes/settings/storage`](../web/src/routes/settings/storage/+page.svelte))
via `GET`/`PUT`/`POST /settings/storage[/test]`. Default stays local FS.

**Listing primitive — landed.** The discovery gap the scanner needs is now an
optional `Lister` capability on the store: `Walk(ctx, prefix, fn)` enumerates
objects under a prefix. `Local` walks the FS tree; `S3` lists the bucket and maps
object keys back to the FilePath namespace so a walked key feeds straight into
`Open`/`Stat`; `Provider` delegates (clear error if the backend can't list). Unit-
and MinIO-integration-tested. Also the enumerator static-ABR pre-encode will use.

**Scanner — core path wired.** The scanner now reads through the store
([`internal/scanner/scanner.go`](../internal/scanner/scanner.go),
[`hash.go`](../internal/scanner/hash.go)):
- **discovery** auto-branches — local roots keep the optimised `filepath.WalkDir`
  with subtree pruning; a remote backend uses `store.Walk`, applying the
  trash/`.artwork` exclusions per key segment (`pathHasSkippedDir`);
- **stat + fast-skip** and the content **hash** (`HashFileStore`) read through the
  store;
- **ffprobe** runs against a short-lived presigned URL when the source isn't local
  (`ffprobe -i <url>`), else the local path.

Result: **movies / shows / anime** libraries scan fully from object storage — their
per-type processing is pure filename parsing, no byte reads. For the default local
backend nothing changes (the store is `Local`, every call resolves to the same
syscall).

**Per-type reads — extended.** Music tags, image dimensions, photo EXIF, and the
serve-time **MP4 faststart** probe now read through the store
(`ReadMusicTagsStore`, `ProbeImageReader`, `ExtractEXIFReader`, `IsFaststartReader`
via `ItemHandler.faststart`), so **music** and **photo** libraries enrich from
object storage and direct-play of object-storage MP4s gets a correct faststart
hint. Path-based wrappers remain for local callers.

**Cover/folder-art write-back — landed (via `Putter`).** The store now has a
`Putter` capability (`Put(ctx, key, bytes)` → `Local` atomic write, `S3`
`PutObject`), and the embedded-cover + folder-art extraction for **music
(album + artist)** and **audiobooks** routes its discovery, idempotency check, and
write-back through it (`Scanner.findArt` / `posterExists` / `writePoster`). So those
covers extract and persist to object storage; a read-only backend errors loudly
rather than silently dropping art. `Putter` is also the prerequisite for writing
pre-encoded static-ABR segments (step 5).

**All art write paths routed.** Beyond music/audiobook embedded + folder-art, the
write/download paths now go through the store too:
- **`artwork.Manager.download`** (movies / shows / music external posters, fanart,
  thumbs) writes via `Putter` and checks existence via `Stat` — `Local.Put` keeps
  the atomic temp+rename; object storage gets a `PutObject`.
- **Book covers** (CBZ/CBR/EPUB) extract through `Scanner.readBookCover`: local
  parses in place; a remote source is staged to a local temp file so the
  random-access zip/rar parsers work unchanged, then the cover is written via the
  store.
- **Scanner external-art downloads** (audiobook/book from Wikipedia / OpenLibrary)
  write via `writePoster`.

**Still to do (minor):** home-video thumbnail extraction (ffmpeg writes directly
to a path — needs a pipe-to-`Put`), the book **page-count** read (`countCBZPages`,
still local; degrades to 0 for a remote source), `resolveArtworkPath` (a local
resolver), and the fsnotify **watcher** (object storage has no inotify; live
ingest needs bucket event notifications — a separate effort).

**Content addressing — resolved per site.** A store key is still the absolute
`FilePath`, but it now resolves locally at each site: the **S3** backend strips a
per-site `MediaRoot` (so the same content keys to the same object at any site),
and the **`Local`** backend takes a `Remap` ([`PathMapping`](../internal/mediastore/mediastore.go))
that rewrites the primary's path prefix onto a standby's mount — set via
**Settings ▸ Storage ▸ Multi-site path mappings**. That's what makes a
Postgres-replicated standby serve content despite different mount points, i.e. the
active/passive DR model below.

`ClientURL` (client redirects to presigned URLs) and `SignedURL` (server-side
readers) are the hinges for offload (§ below).

Closing all three = genuine HA: no SPOF, rolling deploys, survive any single node.

---

## Scaling out (beyond HA): the byte-delivery problem

At high concurrency the bottleneck isn't the database — it's **moving bytes**.
Today every byte flows through the app/fleet tier.

### CDN in front of cacheable assets  ✅ offload paths landed
Artwork, direct-play files, and *static* segments are cacheable. Two offload
paths now exist:

- **Object storage** → the client serve paths (direct play, download, artwork
  full-size, OPDS cover, static-ABR segments) 302-redirect to a time-limited
  presigned bucket URL (`mediastore.ClientURL`), so the bytes never touch the
  app tier; viewers whose gates run per request (rating ceiling, labels, watch
  limit, stream limit) are streamed through the app instead. A CDN base is
  unauthenticated (`cdnBase/objectKey`, no signature or expiry), so it serves
  only the transcode workers' source reads (`SignedURL`) and is never handed to
  a client; while one is set, client bytes stream through the app unless
  `S3_CLIENT_PRESIGN=true` (such a bucket endpoint is often LAN-only and has no
  CORS rule). Signed CDN URLs (CloudFront / Cloudflare) are still to do.
- **App-served assets** (local-disk deployments) → set `PUBLIC_ASSET_CACHE=true`
  and the immutable, user-independent resized artwork emits `Cache-Control:
  public`, so CloudFront / Cloudflare / Fastly fronting the app caches the
  cacheable majority (configure the CDN to key `/artwork` on the URL, ignoring the
  `?token=` param). Off by default — the safe private posture.

The remaining CDN win is **static segments**, which only become cacheable once
they're pre-encoded — see Static ABR below.

### Static ABR for popular titles — the highest-leverage scale change  🚧 foundation landed
Live ABR transcode segments are **per-session** and don't cache. The fix is to
**pre-encode the ABR ladder once** for popular titles, store the segments in
object storage, and serve them from the CDN forever; only the long tail is
live-transcoded on the fleet.

- Popularity signal already exists: top-played from `watch_plays` (the analytics
  matview) picks the pre-encode set.
- The encode jobs reuse the existing fleet + dispatcher.
- Segments are written via the new `Putter` and served via presigned bucket URLs
  (`ClientURL`); a CDN in front needs signed CDN URLs, which are still to do.
- Result: the expensive live-transcode tier only handles cold/rare content, and
  the hot path is static CDN bytes — the difference between "scales with GPUs"
  and "scales with cache."

**Foundation + orchestration landed:** [`internal/staticabr`](../internal/staticabr/staticabr.go) —
the media-store **key scheme** (`MasterKey` / `RungPlaylistKey` / `SegmentKey` /
`HashKey`, all under one `Prefix` so a `Walk` enumerates/prunes a ladder), the
popularity-driven **`Plan`** (selects top-played titles whose ladder is missing or
stale-by-source-hash, min-plays + limit), a store-backed **`StoreChecker`** (master
exists + source hash matches), and the **`Service`** orchestration
([`service.go`](../internal/staticabr/service.go)) — one `RunOnce` pass:
`PopularitySource` → `SourceResolver` → `Plan` → `LadderEncoder.Encode`, with
per-title failures logged and skipped. All injected interfaces, fully unit-tested.

**Encoder + activation landed.** The real encoder is
[`internal/preencode`](../internal/preencode/encoder.go): per `BuildLadder` rung
it runs ffmpeg (software encoders) to VOD HLS, `Put`s the segments + rung
playlist, composes the master via `BuildMasterPlaylist`, and writes the
`source.hash` sidecar last (so a crash leaves the ladder stale, not partial) —
ffmpeg-integration-tested. The adapters (`getTopPlayed`→`PopularitySource`,
media-service→`SourceResolver`, restricted to movies/episodes) and a daily
scheduler cron (`static_abr_preencode`) are wired in `main.go`, gated behind
`STATIC_ABR_ENABLED` (off by default — a pass spawns ffmpeg encodes and is really
worthwhile only with object storage + a CDN).

**Serve-from-static landed.** `Transcode.Start` checks the ladder is present +
fresh (`StoreChecker`) and, when ABR is enabled, returns the static master URL
instead of starting a live session — no ffmpeg, no session. The static endpoints
([`transcode_static.go`](../internal/api/v1/transcode_static.go)) serve the
master + rung playlists from the store (tiny text) and rewrite each segment URI to
a **presigned object-storage URL** when the backend can presign for clients
(never a CDN base URL, which is unauthenticated; with a CDN base only when
`S3_CLIENT_PRESIGN=true`), else to a local segment endpoint. So a hot title's
heavy bytes go straight from the bucket; the app tier only hands out playlists.
This is where the concurrency win is realised.

**Still to do (smaller):** (1) **invalidation/cleanup** of stale ladders
(`Walk(Prefix)` + delete) on source change or cache pressure; (2) **admin
controls** (min-plays, per-run limit, cache budget) in the UI — today it's the
`STATIC_ABR_ENABLED` env gate + sensible defaults; (3) optionally distribute the
encode jobs across the **fleet** rather than encoding in-process.

### Multi-region (deferred)
True global low-latency needs read-local replicas per region + CDN edge +
geo-routing. Single-primary writes make active/active hard. Do read-replica +
CDN first; only chase multi-region for a real global customer.

---

## Two credible "higher sights"

"Take on Netflix" only resolves into a coherent target once you separate tech
from catalog:

- **(A) The best self-hosted HA platform** — for orgs running real deployments at
  scale: a university, a hotel chain, a creator with a large owned library, a
  community server. Pure engineering; the roadmap above gets there.
- **(B) A multi-tenant "streaming-platform engine"** — OnScreen as the backend a
  studio / creator / regional service runs to stream content *they* hold rights
  to. You sell infrastructure, not a licensed catalog, so you sidestep the DRM
  wall. Needs multi-tenancy + billing + (optional) DRM integration on top of the
  HA base. This is the legitimately-ambitious path.

---

## Multi-Site / Geo-Distribution

The tier *above* single-cluster HA: two (or more) physical locations, each with
an identical copy of the library, so a site can serve locally and survive the
loss of the *other* site. This is where OnScreen's foundations create a moat the
SQLite-based competitors structurally can't cross.

"Identical libraries at two locations" splits into two problems of very
different difficulty.

### The easy half — identical content at both sites
- **TrueNAS/ZFS snapshot replication** to a second box is a built-in, scheduled
  feature; artwork rides along because it lives next to the media (ADR-006).
- The **`MediaStore`** abstraction (HA step 3) is the cloud equivalent: content
  keyed in object storage with cross-region replication.

So the bytes being identical at both sites is essentially a storage-layer task.

### The hard half — shared state across sites
Postgres holds the metadata, users, auth, and watch state. Three models, by
ascending difficulty:

| Model | What it gives | Cost |
|---|---|---|
| **Active / passive (DR)** | One primary site; a warm standby with async Postgres streaming replication + ZFS-replicated content. Promote on site failure. | Low — it's "Postgres failover" (step 2) stretched across a WAN. **Do this first.** |
| **Active / active *reads*** | Both sites serve playback + browse locally (content + a read replica are local); writes (progress, scans, account edits) go to one primary site. Cross-site write latency is invisible on a progress beacon. | Medium — rides directly on the existing RW/RO pool split (`DATABASE_RO_URL` → a local replica per site). |
| **Active / active *writes*** | Either site accepts writes, no primary. | High — Postgres isn't multi-master. See the event-sourcing note below; the rest needs conflict handling or commercial multi-master (EDB BDR). Don't chase without a hard requirement. |

### Why OnScreen is unusually suited to this
- **PostgreSQL, not SQLite** — WAN streaming replication is first-class. Plex /
  Emby / Jellyfin have no consistent multi-site story; this is structural, not a
  feature gap they can patch.
- **Event-sourced watch state** — `watch_events` is append-only, so it *merges*
  across sites without conflict: each site appends its own events and they
  reconcile. The state that's normally hardest to distribute is the easiest here
  — the one piece that could even support active/active writes.
- **Stateless API + PASETO + signed asset/stream tokens** — a token minted at
  site A is valid at site B (shared `SECRET_KEY`); no sticky sessions.
- **TrueNAS/ZFS** — content replication out of the box.

### Gaps to close (beyond the HA tiers)
1. **Content addressing.** ✅ The scanner stores absolute `FilePath`s, which differ
   per site, but the `MediaStore` now resolves them locally at each site — S3 via a
   per-site `MediaRoot`, `Local` via a `Remap` (the primary's prefix → the
   standby's mount, set in Settings ▸ Storage). That's the linchpin that makes
   content portable across sites.
2. **Per-site Valkey.** Sessions/locks are per-site, so cross-site "play on this
   device" / live-supersede won't span sites without a federation layer. Minor —
   per-site is acceptable for almost everything.
3. **Geo-routing.** DNS/anycast or per-site hostnames so users land on the
   nearest site; session epoch (revocation) propagates with replication lag.

**Operability landed.** Each node exposes its identity + role for routing and
promotion decisions: `SITE_ID` config + [`internal/cluster`](../internal/cluster/cluster.go)
(`DetectRole` via `pg_is_in_recovery()`, `ReplicationLag`) surfaced at
**`/health/cluster`** as `{site_id, role: primary|standby, replication_lag_seconds}`.
A standby answers reads but a stray write hits SQLSTATE 25006; `respond.IsReadOnlyError`
+ `respond.ServiceUnavailable` map that to a 503 (retry the primary) so write
handlers can degrade gracefully during a failover rather than 500.

### Sequence
Finish within-site HA → **active/passive DR across two TrueNAS sites** (cheap,
high value, leans on ZFS + Postgres streaming replication) → **active/active
reads** if both sites should be live. Active/active writes only if forced.

The app side is now substantially ready: content addressing (per-site path
resolution), the streaming-replication substrate + multi-host failover DSN, the
RW/RO split (active/active reads ride directly on it), stateless cross-site
tokens, and the role/lag operability surface above. **What remains is ops**: the
second-site deployment (cross-WAN Postgres standby + ZFS content replication),
promotion (managed Multi-AZ / Patroni / operator `pg_ctl promote`), and
geo-routing — plus optionally adopting `IsReadOnlyError` in write handlers.

---

## Suggested sequencing

1. **Valkey Sentinel** — ✅ client support + deployable stack landed; failover for the lock/session/cache tier makes the existing leader-election guarantee real.
2. **Postgres failover** — ✅ app-side (multi-host failover DSN + lifetime tuning) + replication substrate (`docker-compose.postgres-ha.yml`) landed & validated. Remaining: the **automatic promotion** orchestrator (Patroni / CloudNativePG / managed Multi-AZ) behind a floating endpoint — pure ops.
3. **`MediaStore` abstraction + object-storage backend** — ✅ landed: abstraction, `Local` + S3 backends, hot-swap provider, admin UI, and every read path routed (direct play, download, transcode source, artwork, scanner discovery + music/photo/faststart reads), plus per-site content addressing. Remaining: a writable `Putter` for cover/folder-art write-back + static-ABR segments; object-storage live ingest (watcher).
4. **CDN + `SignedURL` offload** — ✅ object-storage bytes offload to presigned bucket URLs on every client serve path (streamed through the app for per-request-gated viewers, and by default while a CDN base is set — opt in with `S3_CLIENT_PRESIGN=true`); a CDN base serves only workers' source reads, since its URLs are unauthenticated — signed CDN URLs are still to do; app-served artwork is CDN-cacheable via `PUBLIC_ASSET_CACHE`. Static *segments* wait on step 5.
5. **Static-ABR pre-encode for popular titles** — the real concurrency unlock. ✅ end-to-end (gated by `STATIC_ABR_ENABLED`): plan + store-backed check + orchestration `Service` + real ffmpeg encoder (`internal/preencode`) + adapters + daily cron, **and serve-from-static** (`Start` returns the static master; segments rewritten to presigned bucket URLs, or served by the app where those aren't handed out). Remaining polish: invalidation/cleanup, admin UI controls, optional fleet distribution of encodes.
6. **Multi-site active/passive DR** — two TrueNAS sites, ZFS + Postgres streaming replication; the first step into [geo-distribution](#multi-site--geo-distribution). Then active/active reads.
7. *(deferred)* multi-region (many regions / global); *(separate track, only if pursuing path B)* multi-tenancy + billing + DRM.

Park multi-region and DRM until a concrete customer needs them — both are large
and shouldn't be built speculatively. Multi-site DR (step 6), by contrast, is a
natural payoff of the HA tiers + ZFS and worth doing once `MediaStore` lands.
