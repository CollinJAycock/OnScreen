# Security & Operational Hardening

This document records OnScreen's server-side security posture: the network
surfaces an operator must control, the behaviors that differ from a naive
default, and the residual risks that are accepted by design. It reflects the
hardening pass tracked in the codebase as of v2.4, plus the additions listed
under [v2.5.0 additions](#v250-additions),
[v2.6.0 additions](#v260-additions), the
[2026-12 server scan](#2026-12-server-scan) (v3.2.0) and
[v3.3.0 additions](#v330-additions).

## Ports & network exposure

| Port (default) | Env | Purpose | Exposure guidance |
|---|---|---|---|
| `:7070` | `LISTEN_ADDR` | HTTP/S API + web UI | Public (front with TLS / reverse proxy) |
| `127.0.0.1:7071` | `METRICS_ADDR` | Prometheus `/metrics` **and unauthenticated `/debug/pprof`** | Loopback by default — keep private. pprof leaks heap/goroutine memory (live tokens), cmdline, and webhook URLs. Only widen behind a firewall. |
| `:1935` | `RTMP_LISTEN_ADDR` (only with `RTMP_ENABLED=true`; off by default) | RTMP "go live" ingest | Reachable by broadcasters; publishes require a valid stream key. Until a publish is authorized a peer may send at most 64 KiB, and at most 64 unauthorized connections are open at once (8 per source IP or IPv6 /64); more are hung up on. |
| `:7073` | `WORKER_ADDR` (standalone `cmd/worker`) | Transcode-fleet HLS segment server | **Now requires a `SECRET_KEY`-derived bearer** (see below). The embedded worker binds loopback. |
| `:7368/udp` | `DISCOVERY_PORT` | LAN auto-discovery | Unauthenticated; answers only loopback / private / link-local senders with server name / machine-id / version. Set `DISCOVERY_ENABLED=false` on untrusted L2 segments. |

## Behavior changes from the hardening pass

These differ from prior behavior; operators upgrading should be aware:

1. **Metrics/pprof bind to loopback.** `METRICS_ADDR` defaults to
   `127.0.0.1:7071`. Remote Prometheus scraping requires setting it explicitly
   (e.g. `:7071`) and firewalling the port.
2. **Worker segment server authentication.** Each transcode worker's
   `/segments` + `/seghead` endpoints require an `Authorization: Bearer` token
   derived from `SECRET_KEY` (`transcode.SegmentProxyToken`). The API attaches
   it automatically. **All fleet nodes must share the same `SECRET_KEY`** (they
   already need it). A worker started without `SECRET_KEY` leaves its segment
   server open (no breakage, but unprotected) — always set it.
3. **SMTP requires transport security to remote relays.** Port `465` uses
   implicit TLS; otherwise STARTTLS is used when offered. If a **non-loopback**
   relay does not offer STARTTLS, the send is **refused** rather than
   transmitting password-reset / invite tokens in cleartext. Use port 465 or a
   TLS-capable relay. A loopback relay (local MTA) is exempt.
4. **PIN-switch cannot enter admin accounts.** `POST /auth/pin-switch` now
   rejects a target whose account is an admin — a 4-digit PIN must not grant
   admin privileges. Admins authenticate with full credentials. Non-admin
   household-profile switching is unchanged.
5. **Subtitle language is allowlisted.** The external-subtitle download
   `language` field must match an ISO-639-style tag; it is interpolated into an
   on-disk filename and was previously a path-traversal vector.
6. **Static-ABR enforces the content-rating ceiling** and fails closed (requires
   authenticated claims), matching the live streaming path.
7. **Image decode is bounded.** Source images are rejected before decode when
   their declared dimensions exceed ~100 MP (and, for artwork, encoded size
   exceeds 64 MiB) — guards against decompression / pixel-flood OOM.
8. **First-run setup is Host-checked.** While no account exists, `POST
   /auth/register` additionally requires the browser to have addressed the
   server by IP, `localhost`, a single-label name or a local suffix (`.local`,
   `.lan`, `.home`, `.home.arpa`, `.internal`) — a DNS-rebinding page on a
   public domain is refused. Complete setup via the IP once, or set
   `ALLOW_PUBLIC_SETUP=true`.
9. **Credential endpoints refuse cross-origin form posts.** Login, LDAP login,
   TOTP verify, register and invite-accept reject a cross-origin request whose
   body is not `application/json` (login CSRF). Every first-party client sends
   JSON; native clients send no browser headers and are unaffected.
10. **TOTP codes are single-use.** A second action within the same 30 s
    window needs the next code. Step-up re-auth and TOTP disable have their own
    per-user failure cap (10 per 15 min), separate from the login second-factor
    cap, so a stolen session cannot lock the real user out of signing in.
11. **SAML sign-in is bound to the starting browser** by a short-lived
    `onscreen_saml_bind` cookie (`SameSite=None; Secure` over HTTPS). An
    assertion completed in a different browser is refused.
12. **Parental ceiling now covers photos, EXIF, lyrics, subtitles and
    watch-status.** Unrated items rank most restrictive, so a capped profile no
    longer sees unrated photos' titles/GPS or unrated tracks' lyrics.
13. **Library-scoped leaks closed.** The `/jobs` scan list, scan-complete
    notifications, server-owned collections and watch-status now respect
    library ACLs. The missing-art / unmatched backlog counts are server-wide,
    so non-admins get zero for both.
14. **Live TV quotas.** At most 6 concurrent live sessions (`HLSConfig`),
    8 concurrent DVR captures (3 per user), 100 schedules per user, bounded
    padding, 12 h max recording; non-admins cannot list or tune disabled
    channels. Media requests are capped at 25 pending per user. The DVR
    capture limits hold across every replica: they are checked inside the
    claim (an advisory lock plus a count in the claiming transaction).
15. **Unsafe library files are skipped.** A "media" file that is really an HLS
    / DASH / concat / SDP playlist is refused at scan and at playback (415
    `UNSUPPORTED_CONTAINER`), closing ffmpeg reference-following. The one
    concat list ffmpeg ever opens is the one the server writes itself for a
    multi-part movie (v2.6): it names only the parts' paths or per-part
    stream URLs taken from the database, is written outside every served
    directory, and `ffsafe` refuses any entry that isn't an absolute path or
    an http(s) URL, or a list that mixes the two.
16. **Operator-facing detail moved off the public port.** `/health/version`
    publicly returns only the version; build time and Go version are on the
    metrics port.
17. **Stored credentials don't follow a changed endpoint.** Changing an *arr
    service's `base_url`, the SMTP host, the LDAP host or the OIDC issuer URL
    now requires re-entering (or clearing) that integration's secret in the
    same save; otherwise the save is refused with 422 and nothing is written.
18. **First-run "local" peers** also include Tailscale/CGNAT (`100.64.0.0/10`)
    and addresses inside this host's own IPv6 /64s, so dual-stack LANs can
    complete setup over IPv6.
19. **Forgot-password only resets local passwords.** An account that signs in
    only through OIDC / SAML / LDAP, or a managed profile, gets no reset email
    (the response is the same as for any address), and a reset link minted
    before this change is refused for such an account (the generic "invalid
    or expired" answer). A reset used to give these accounts a password that
    signed in past the identity provider's MFA and deprovisioning. Admins can
    still set a password for any account from the user page.
20. **Password reset and admin "sign out everywhere" revoke API keys.** A
    forgot-password reset, an admin's password reset and an admin's "sign out
    everywhere" (`DELETE /users/{id}/sessions`) now also delete the user's
    personal API keys (one `api_key.delete` audit entry with `all: true`, the
    count and the reason). A key minted from a stolen session otherwise
    survived the recovery. A self-service password change, "sign out
    everywhere else" and signing one device out keep the keys: the user is
    signed in and manages them on the same page. Scripts using a revoked key
    need a new one.
21. **PIN-switched sessions can't create API keys** (`POST
    /users/me/api-keys`, 403 `PIN_SESSION_FORBIDDEN`): a key outlives the
    one-hour switch token and doesn't expire by default, so it would turn a
    4-digit PIN into permanent access to the profile.
22. **First-run setup refuses cross-origin requests.** While no account
    exists, `POST /auth/register` is refused (403 `SETUP_CROSS_ORIGIN`) when a
    browser marks it cross-origin — `Sec-Fetch-Site: same-site / cross-site`,
    or, without that header, an `Origin` other than the server's own,
    `Origin: null` (a sandboxed iframe) and `file://` included — whatever
    `ALLOW_PUBLIC_SETUP` says. CORS answers `null`'s preflight for the TV apps,
    so a hostile page opened on the LAN could otherwise create the first admin
    and read its tokens. The setup page the server serves is same-origin; the
    desktop app's webview origins (exact `http(s)://tauri.localhost`,
    `tauri://localhost`) are allowed, since it runs the web UI's setup page
    against a remote server; requests without browser headers (scripts) pass.
23. **Storage path mappings are folder-to-folder and tied to libraries.**
    Saving Settings ▸ Storage refuses (422 `PATH_MAPPING_INVALID`, shown under
    the mappings) a mapping whose sides aren't absolute, contain `..`, or name
    an existing file, whose From is the filesystem root, or whose From isn't a
    library root, a folder inside one or a folder above one (the primary
    site's mount, as in the DR runbook). Accepted mappings are stored
    normalised (no trailing separator; Windows paths with `\`). At read time
    a mapping rewrites only paths strictly inside From, on whole path
    elements (`/media/a` no longer captures `/media/ab/…`), including mappings
    saved before this change. A mapping was an unvalidated literal prefix:
    mapping one item's file onto the server's `.env` and streaming the item
    read `SECRET_KEY`. **upgrade:** an existing mapping that breaks these
    rules keeps the boundary rule at read time, but the storage page can't be
    saved again until it is fixed.
24. **Managed profiles share their owner's request and stream limits.** A
    profile can request only if both it and its owner may
    (`can_request`); a quota it has no value for is its owner's, and request
    quotas and the 25-pending cap count the household's requests (owner and
    all its profiles together). The concurrent-stream limit counts the
    household's streams together against the limit (a profile inherits its
    owner's). An account may own at most 20 profiles (409 `PROFILE_LIMIT`).
    Profiles used to start with requests on and to count only themselves, so
    a user an admin had limited could create profiles to get around it.
25. **Profile renames follow the username rule** (2–32 letters, digits,
    underscores; 400 otherwise), and a taken name is 409 `CONFLICT` on create
    and rename (create used to answer 500).
26. **Last-admin protection is atomic.** Demoting or deleting an admin is one
    guarded statement that locks the admin rows, so two admins demoting or
    deleting each other at the same moment can't leave none; the role change,
    the session-epoch bump and the deletion of the user's sign-ins commit
    together. Changing the role of an unknown user id is now 404 (was 204).
27. **Sign-in usernames are bounded.** `POST /auth/login` refuses a username
    over 256 bytes (400) before any lookup, and a failed sign-in's audit entry
    keeps at most 64 characters of the attempted name (trimmed). Operator logs
    still carry only its peppered hash.
28. **SAML metadata is rate-limited and a broken setup is not refetched per
    hit.** `GET /auth/saml/metadata` has its own per-IP bucket at the sign-in
    rate. A failed SAML middleware build (IdP metadata unreachable or invalid)
    is reused for 30 s, concurrent requests share one build, and the fetch
    runs outside the handler's lock on one shared client.
29. **LDAP StartTLS verifies the certificate.** The TLS configuration for
    StartTLS and LDAPS names the configured host (port stripped), so StartTLS
    works without `skip_tls_verify` — before, every StartTLS handshake failed
    unless verification was off.
30. **DVR honours disabled channels.** A non-admin can't create a schedule on
    a disabled channel, or for a programme on one (404, as for streaming it).
    A recording scheduled before its channel was disabled isn't captured for
    a non-admin owner; once its start time passes it is marked failed with
    the error `channel disabled`. Admins' recordings are unaffected. `GET
    /tv/recordings` clamps `offset` (a value past 2^31 used to 500) and caps
    `limit` at 500.
31. **EXIF is bounds-checked before goexif reads it.** `internal/exifsafe`
    locates the EXIF TIFF structure itself and walks every IFD goexif would
    follow with a visited set and caps (64 IFDs, 1024 entries per IFD, 8192
    in total, 32 MiB of values), refusing loops and goexif's size × count
    wrap. Two IFDs pointing at each other used to make goexif loop forever,
    allocating ~1 GB/s, on every scan and photo view of one 34-byte file.
32. **Resizes never upscale and size the target before allocating.** The
    100 MP guard checked only the source, so a 1×20000 PNG fetched with
    `?w=1920` asked for a 1920 × 38,400,000 bitmap — a fatal out-of-memory
    that the panic recovery can't catch. Every artwork, photo, cover and
    digest resize now fits within the source and checks W × H against the
    cap first.
33. **Manifest sniffing matches ffmpeg's.** `ffsafe.LooksLikeReferenceFile`
    reads what ffmpeg's probes see (to the first NUL byte, up to 2 MiB, past
    a leading ID3 tag), so a DASH / HLS / concat / IMF manifest behind a long
    comment is refused wherever it was before, and a local file that sniffs
    as one gets the protocol list `none` (ffmpeg can open nothing) from
    `Whitelist` / `InputProtocolArgs`. Live TV and DVR pipes allow only the
    `pipe` protocol and, with no format hint, only live-stream demuxers
    (`mpegts,flv,matroska,mov,mpeg,mp3,aac,ogg`), so a piped manifest fails
    with "Format not on whitelist".
34. **Scan-time parsers are bounded.** EPUB `container.xml` and OPF are read
    through 8 MiB and 100k-element caps; a CBR cover read keeps only the best
    candidate page; the MKV Cues reader allocates nothing per element, caps
    cue points at 1M, and is single-flighted per file.
35. **One item-visibility gate.** `loadVisibleItem` (fetch, library ACL,
    rating ceiling, labels) replaces about 25 hand-written copies. With no
    library checker wired it lets only admins through, and the server exits
    at startup if any handler is missing a security dependency
    (`Handlers.ValidateSecurityDeps`). A rating or label denial is 404 on
    every item sub-resource; `GET /items/{id}`, transcode Start and the
    playback decision keep 403 because the Android apps show it as "outside
    your content rating limit".
36. **The playback decision applies Start's gates** (watch limit, admin
    stop) through the same function, so it can't approve what Start refuses.
37. **Transcode session root.** Each directory under the temp root is
    created 0700, must be a real directory (not a symlink) owned by the
    server's user (Unix), and the startup sweep never follows links; a root
    that fails the check is left alone and a fresh private directory is used.
    The worker's "ffmpeg args" log line masks the query string of every
    http(s) argument (the storage-less source URL carries a stream token).
38. **ffmpeg's own messages are masked too.** ffmpeg names its input when it
    can't open it ("Error opening input file <url>."), and the input of a
    storage-less worker is a URL with a 24 h stream token, of an
    object-storage worker a presigned URL. The transcode worker passes
    ffmpeg's stderr through `ffsafe.RedactingWriter`, which masks the query
    of every http(s) URL line by line, and a pre-encode failure masks the
    ffmpeg output it quotes. Every other ffmpeg run reads local paths or a
    pipe.

Items 39–49 come from a review of every client on 2026-11-15 (five code
reviews, `npm audit`, OSV on `Cargo.lock` and the Android libraries,
gitleaks over the clients' history).

39. **The phone's exported playback service is narrowed.** `PlaybackService`
    is exported so Android Auto can bind it, and every non-browsing
    controller used to get Media3's full command set: any installed app
    could fill the queue with its own URLs and have progress reported under
    the user's account. A controller that is not this app, not trusted by
    Media3 (system, `MEDIA_CONTENT_CONTROL`, enabled notification listener)
    and not a verified car host now gets transport commands only (no
    `SET_MEDIA_ITEM`, `CHANGE_MEDIA_ITEMS`, `SET_PLAYLIST_METADATA`, library
    or artwork grant), and `onAddMediaItems` refuses items with a
    `localConfiguration` from anyone but this app. Car hosts (`CarHosts`)
    must be one of three package names, owned by the caller's uid
    (`isPackageNameVerified`), and signed by a known Android Auto
    certificate (Google's published allow-list), the platform key, or be a
    system install.
40. **Phone sign-out leaves nothing usable behind.** Signing out ends an
    active cast (session deleted, receiver stopped, no final progress), so
    the next account's bearer never reports the previous user's item. Every
    change of account clears Coil's memory and disk caches, the car
    artwork, cached EPUBs (now capped at 200 MB) and recent items (which
    hold 24 h stream tokens). Explicit sign-out and Forget server still
    erase downloads. A server-side revoke (refresh rejected) cancels all
    download work at once and locks completed files, hidden and unplayable,
    until the same user signs in to the same server; any other sign-in
    erases them (the manifest records its owner). Typed passwords, 2FA /
    recovery codes and the ListenBrainz token are no longer kept in the
    saved-instance-state Bundle.
41. **Android TV signs out locally first.** `logout()` captures the tokens
    and origin, clears local auth under `NonCancellable`, then revokes
    best-effort on an app-lifetime scope, to the captured origin, through
    the plain auth client (a 401 is never retried with another user's
    token). It used to call the server first on the activity's scope, so
    backing out while the server was unreachable left the TV signed in. On
    an involuntary sign-out the on-screen player stops before anything
    else and background parking is refused until the next sign-in, so the
    revoked account's audio can't keep playing behind Login. The
    authenticator's clears are compare-and-clear on the refresh token they
    acted on, in one DataStore edit, so a racing 401 can't wipe a fresh
    sign-in. Image caches are cleared on sign-out and on a server change.
42. **Both Android apps scope the bearer to scheme, host and port.**
    `AuthInterceptor` and `TokenAuthenticator` compared host and port only,
    so an `http://` URL on an https server's own host and explicit port (an
    M3U channel logo, say) got the access token in cleartext. A bare server
    address now defaults to http only for local-network hosts (the
    `isLocalNetworkHost` rule shared by every client) and to https
    otherwise.
43. **Xbox: the web view and the bridge belong to the server.** The UWP
    shell cancels top-level navigations off the configured server's origin
    (except `about:blank`; a same-host http→https redirect is adopted and
    saved), blocks pop-ups, ignores `WebMessageReceived` unless `args.Source`
    is on that origin, and resets its key-forwarding flags per navigation.
    The native player's `load` takes only http(s) URLs on the server, so a
    foreign page can't drive exit / change server / playback or make the
    console fetch LAN or `ms-appdata:` URLs.
44. **LG and Samsung builds drop `'unsafe-inline'` from `script-src`.** A
    post-build step (`scripts/csp-hashes.mjs`) lists the build's inline
    scripts by sha256 in webOS's `index.html` and in both of Tizen's
    policies (the `<meta>` in `index.html` and `config.xml`), so an
    injected inline script or event handler can't run and read the refresh
    token from storage (`style-src` still allows inline styles; the source
    files keep `'unsafe-inline'` for `vite dev`). Tizen's
    `<tizen:allow-navigation>*` is gone: nothing navigates top-level, and
    `access origin="*"` still lets the app reach the user's server.
    **Checked on the Samsung Q80B (Tizen 6.5) 2026-11-15:** its runtime
    enforces `config.xml`'s policy only for workers and plugin data. With
    that policy alone, an injected inline script, an inline handler and a
    remote `<script src>` all ran. That is why the page has its own
    `<meta>` copy, which blocks all three while the app boots, browses and
    plays through AVPlay. `eval` and `new Function` still run on that TV,
    because its runtime turns code generation back on after load; string
    timers are refused. `object-src 'none'` refuses AVPlay's `<object>`
    (it has since September), and AVPlay plays regardless.
45. **Kodi refuses cleartext to public servers.** The add-on now applies
    `isLocalNetworkHost`: a scheme-less address tries https first and http
    only for loopback, private, CGNAT, link-local, ULA and single-label
    hosts; an explicit or already-stored `http://` address for any other
    host is refused before anything is sent. Redirects keep `Authorization`
    only when scheme, host and port all match.
46. **Kodi's token file, lock and artwork proxy.** `auth.json` (the 30-day
    refresh token) is written through an O_EXCL temporary file, mode 0600,
    then atomically replaced. The cross-process refresh lock goes stale
    only after a waiter has watched an unchanged lock file for 30 s of
    monotonic time and takes over through a second O_EXCL guard, so a
    clock jump can't admit two refreshers (the loser would have signed the
    user out). The loopback artwork proxy refuses a path segment that
    decodes to `/` or `\` (behind a reverse proxy that decodes `%2F`,
    `..%2f…` made it an authenticated GET proxy for any API path), answers
    HEAD without fetching, closes idle connections after 30 s and serves at
    most 16 at once.
47. **Desktop audio validates the stream before sizing buffers.** The ring
    buffer was sized from the stream's declared sample rate × channels, so
    a crafted header (also reached through the automatic preload) could
    abort the app on the allocation. Rates outside 8–768 kHz and channel
    counts outside 1–8 are refused and the ring is capped. DSD headers are
    read from a bounded area (1 MiB) with a rate and channel whitelist and
    sizes checked before allocating. DoP words through the OS mixer, at any
    volume below 100 % or on a DAC without DoP come out as full-scale white
    noise, so DoP is off by default and, when the user turns it on, used
    only on WASAPI exclusive output at unity gain; anything else plays the
    DSD as PCM, and moving the volume mid-track switches the track to PCM.
48. **Third-party images load without a referrer (web).** TMDB posters and
    poster candidates and Live TV channel logos (M3U / XMLTV hosts) carry
    `referrerpolicy="no-referrer"`; under `strict-origin-when-cross-origin`
    each request otherwise told the third-party host this server's origin.
    `web/src/lib/thirdPartyImages.test.ts` fails if a third-party `src` is
    added without it.
49. **Client dependencies.** The desktop `Cargo.lock` moves to rustls
    0.23.46, rustls-webpki 0.103.16 (0.103.15 could accept distrusted
    intermediates), webpki-roots 1.0.10, tokio 1.53.3, rustix 1.1.6 and
    ringbuf 0.5.3. CI now runs `cargo audit` on the desktop app (pinned
    0.22.2) and `npm audit --omit=dev --audit-level=high` on the webOS,
    Tizen and Xbox apps, as it already did for `web/`. Left on purpose:
    glib 0.18.5 (an unsoundness notice, pinned by Tauri's GTK stack; fixed
    only in 0.20), Roku's dev-only `brs` → `decompress` (every `decompress`
    release is affected, brs 0.45.0 is the newest, and nothing in it ships
    to the device), and four low `deepmerge` advisories in the web and TV
    apps' build tooling (clearing them needs `npm audit fix --force`, which
    would install an ancient SvelteKit).

## v2.5.0 additions

**Notification agents** (Settings → Notifications; `/api/v1/admin/notification-agents`)

- Admin-only. Every create, update, delete and "Send test" is audit-logged
  with the kind, name, events and — for ntfy / Gotify — the destination
  host. The secret is never logged, and neither is a Discord webhook URL
  (the URL is the secret).
- The secret (Discord webhook URL, Telegram bot token, ntfy access token,
  Gotify app token) is AES-256-GCM encrypted with the settings key and bound
  to the agent's row id as associated data, so a ciphertext copied to
  another row won't decrypt. It is write-only: responses carry
  `secret_configured`, never the value. Non-secret config (Telegram chat id,
  ntfy / Gotify server URL and topic, email recipients) is returned as-is.
- Moving an ntfy / Gotify agent to a different server URL requires
  re-entering its token in the same save (the rule in item 17), so a
  hijacked admin session can't redirect a stored token to a host it
  controls. An agent's kind can't be changed.
- Agent secrets are bound to the agent's row id and are re-sealed by
  `cmd/rotate-key` along with every other at-rest secret; a ciphertext
  copied onto another agent's row fails to decrypt.
- Egress: see [SSRF posture](#ssrf-posture). Discord URLs must be `https`
  on `discord.com` / `discordapp.com` with the webhook path shape; Telegram
  always goes to `api.telegram.org`. Redirects are never followed (a 3xx
  would carry the POST, and for Discord / Telegram the secret-bearing path,
  to an unapproved host). The stored `last_error` has secret-bearing URLs
  stripped and is capped at 500 characters. Email agents send through the
  server's SMTP settings, so the STARTTLS rule in item 3 applies.
- Content: request events name the title and the requesting usernames;
  new-content messages cover public libraries only.

**Admin playback stop** (`POST /api/v1/sessions/{id}/stop`, admin only)

- A transcode is torn down. Every stop publishes a `playback.stop` event on
  the viewer's SSE stream; a cooperating player stops and shows the admin's
  message (at most 200 characters).
- Direct play, direct stream and remux have no server session to kill, so
  the stop is also enforced server-side: for 2 minutes, media-byte requests,
  transcode start and "playing" progress beacons for that exact user + item
  + client IP answer `403 PLAYBACK_STOPPED`. The same user's other titles,
  and other users, are unaffected. The block is stored in Valkey (with a
  per-process fallback when Valkey is unreachable). Each stop is audited
  with the admin, the owner, the item, the decision, the client IP and the
  message.

**Per-user limits added in v2.5**

- **Problem reports:** one open report per user, item and kind (a unique
  partial index, so concurrent submits can't both land); at most 10 open
  reports per non-admin; 20 submissions per minute per user. The handler
  applies the library ACL and rating ceiling to the item. Each report
  notifies every admin, which is why the caps exist.
- **Request quotas** are an approval gate, not a creation limit: an
  over-quota request is still created but waits for an admin. The existing
  cap of 25 pending requests per user (item 14) still bounds the queue, and
  `can_request=false` refuses creation (`403 REQUESTS_DISABLED`), and the
  TMDB catalogue behind it too: Discover search and the season list answer
  the same 403 to such an account before TMDB is called. Quota,
  can-request and auto-approve are read from the `users` row at request
  time, never from token claims, so an admin's change applies immediately.
  A profile with a rating ceiling is never auto-approved.
- **Watch marks:** mark watched / unwatched and "remove from Continue
  Watching" share one bucket of 60 requests per minute per user (a show-level
  mark writes one row per episode, which the general 1000/min session limit
  would otherwise allow at scale). Show / season marks only touch episodes
  within the caller's rating ceiling.

**Rating ceiling and ACL on the new surfaces:** Next Up, Plan to Watch, the
library watch filter and "Surprise me", franchise collections, the Upcoming
calendar and problem reports apply the library ACL and the content-rating
ceiling. Franchise films the server doesn't have (no rating to check) are
listed only for profiles without a ceiling. The Upcoming calendar fails
closed for non-admins: an entry is listed only when its Radarr/Sonarr folder,
after `arr_path_mappings`, lies in a library the user can see — an entry no
library claims is hidden, not shown. People search (`GET /people?q=`) only
finds, for a non-admin, people credited on an item they could open. Global
search and the home page's mixed Recently Added row apply the ACL in SQL,
before their row limit.

**Admin impersonation (`?view_as=`):** admin-only routes judge the viewed
user's identity, so they refuse as they would for that user; they used to
re-read the real admin's session.

**Native-app CORS allowance** (`isNativeAppOrigin` in
`internal/api/middleware/cors.go`)

- Besides the origins configured in Settings → General, CORS always allows
  the first-party apps' webview origins: the TV apps' `null` and `file://…`,
  and, new in v2.5, the desktop app's `http://tauri.localhost` (Windows),
  `https://tauri.localhost` (a build with `useHttpsScheme`) and
  `tauri://localhost` (macOS, Linux). The desktop origins match exactly: no
  port (Tauri never adds one), no prefix or suffix
  (`http://tauri.localhost.evil.com` is a public DNS name).
- The allowance is not a security boundary. `null` can come from a sandboxed
  iframe on any site. An ordinary website can't send the Tauri origins:
  `tauri:` is a custom scheme only a Tauri app registers, and `.localhost`
  is a reserved name (RFC 6761) that public DNS never delegates and the
  major browsers resolve to loopback. That is defence in depth only (an
  engine that asks a hostile resolver for the name could load a page
  there), and every Tauri app shares these origins.
- It is safe because CORS never sends `Access-Control-Allow-Credentials`:
  an allowed page can act only with a token it already holds, never with
  the user's cookie. The TV and desktop apps authenticate with Bearer tokens
  (the desktop fetches with `credentials: 'omit'`).
- The CSRF guard (item 9 and the cookie-write check) gives these origins no
  exemption; they count as foreign origins there. The apps send JSON bodies
  and Bearer tokens, so nothing they send is refused.
- A server without this change refuses the desktop app ("Failed to fetch";
  the preflight answers 405). Workaround until it is updated: add
  `http://tauri.localhost, tauri://localhost` under Settings → General →
  CORS allowed origins and restart the server (the list is read at
  startup). The entries can stay after updating.

**TV web app** (`/tvapp/`, the Xbox app's front end)

- Static files embedded in the server binary (`internal/tvui`), served
  without authentication like the main web app, outside the API's auth and
  rate-limit groups. Unknown paths under `/tvapp/` get the TV app's index,
  never the main web app; a build without the TV app serves a placeholder.
- The page signs in through the same API as every other client and gets the
  same nonce-based Content-Security-Policy as the main web app.

## v2.6.0 additions

**Refresh-token reuse grace** (`refreshReuseGrace` in
`cmd/server/auth_service.go`)

- A refresh token that comes back within 120 s of the rotation that retired
  it (measured from the session's `last_seen`, which the rotation stamps) is
  refused with 401 and no new tokens, but the token family is **not**
  revoked: the user's other devices stay signed in. It is audit-logged as
  `auth.refresh_reuse_tolerated` (`internal/api/v1/auth.go`). After 120 s a
  reused token ends every sign-in as before (`auth.sessions_revoked`, reason
  `refresh_token_reuse`).
- Rationale: on the QA server 4 of 5 reuse sign-outs came within 80 s of the
  token's use — the user's own client refreshing twice at once, or resending
  a refresh whose answer it lost — and each one signed the user out on every
  device. The trade-off is listed under
  [Accepted residual risks](#accepted-residual-risks-by-design).

**Signed-in devices** (`/api/v1/users/me/sessions`, admin
`/api/v1/users/{id}/sessions`; `internal/api/v1/user_sessions.go`)

- Access, asset and stream tokens now carry the id of the sign-in that minted
  them (`sid`). The auth middleware's per-request epoch read also checks that
  the sign-in still exists (same query, primary pool), so signing one device
  out deletes its `sessions` row and kills that device's refresh at once and
  its other tokens on their next request, without an epoch bump that would
  sign out — or stop the streams of — the user's other devices.
- "Sign out everywhere else" deletes every other sign-in; an admin's "sign out
  everywhere" also bumps the epoch, wipes the user's HLS segment tokens and
  deletes the user's personal API keys (item 20). "Sign out everywhere else"
  keeps the user's keys.
  Each sign-out is audit-logged (`auth.session_revoked`, bulk
  `auth.sessions_revoked`). The routes refuse personal API keys.
- The device list shows each sign-in's client address and the name a client
  sends in the optional `X-Device-Name` header (control characters stripped,
  length capped; `internal/api/v1/session_client.go`). Segment tokens and
  pre-`sid` tokens are the exceptions noted under residual risks.

**Self-service password change** (`PUT /api/v1/users/me/password`,
`ChangePassword` in `internal/api/v1/users.go`)

- Needs the current password. Five wrong ones in 15 minutes lock the change
  out for that user (429), separately from sign-in's limits. Refused for
  PIN-switched sessions and for accounts with no local password (SSO / LDAP
  accounts, managed profiles: 409 `NO_LOCAL_PASSWORD`), and to API keys.
- On success every **other** sign-in ends: their sessions are deleted, the
  epoch is bumped and segment tokens are wiped, so a session an attacker
  holds dies with the old password. A token too old to carry `sid` can't be
  told apart from the others, so then every sign-in ends, this one included
  (`signed_out: true`). Audit-logged as `user.password_change`.
- The account's personal API keys are kept: the change is made from a signed-in
  session, and the keys are listed and deleted on the same page. A
  forgot-password reset or an admin's password reset deletes them (item 20).
- The account's own PIN (`PUT` / `DELETE /users/me/pin`) is removed: PIN
  switching only ever reached managed profiles, so a PIN on the account itself
  was never checked. Managed profiles keep theirs.

**Label restrictions** (`PUT /api/v1/users/{id}/label-restrictions`,
`internal/api/v1/label_gate.go`)

- Admin labels live in `media_items.labels`, apart from the provider keywords
  in `tags`, so a metadata refresh can never lift or impose a restriction.
  Only the admin label API writes them, and only admins see them.
- A user's blocked / allowed labels travel in their token claims and cascade
  to their managed profiles. Saving a restriction revokes the tokens of the
  user and their profiles (`revokeAfterPolicyChange`), so it applies at once;
  API keys read it from the database on every request. Audit-logged as
  `user.label_restriction_change`; label edits as `item.labels_change`.
- Lists apply the restriction in SQL, before paging and counts. The
  single-item check (`labelsPermit`) sits next to the rating ceiling in every
  handler that has one and answers with the same status, so a hidden title is
  indistinguishable from one above the rating limit. It fails closed: a
  restricted caller is refused when the lookup errors.

**Rating ceiling, labels and library access on the new surfaces**

- Applied, in SQL where the surface is a list, on: the Watchlist
  (`GET /api/v1/watchlist`, `/watchlist/counts`; `internal/api/v1/watchlist.go`
  — the caller's own statuses only, a profile sees its own), studio and network
  pages and counts (`internal/api/v1/studios.go`), instant mix and similar
  artists (the seed and every suggestion), manual and smart collections (a
  collection is listed only to someone who can see a member; its count and
  cover come from those members), featured-artist "appears on", chapter
  thumbnails, converted downloads and optimized versions, the OPDS catalog,
  M3U import and export, My stats / Year in review / the digest email, and
  photo faces, people and memories.
- **Faces:** detection is a task that is off by default and runs on the
  server (nothing is sent anywhere). A person whose photos are all hidden
  from the caller is a 404, so a name can't leak through a restricted
  profile. Only admins and library users with no ceiling or label
  restriction can name faces (`internal/api/v1/photo_people.go`). "Delete
  all face data" is audit-logged (`photo.face_data_delete`).

**`/media/stream` follows the play decision** (`DirectPlayGate` in
`internal/api/v1/decision_enforce.go`)

- A direct stream of a video the server would convert for this viewer on any
  device — over the internet streaming limit from outside the home network,
  or over the viewer's quality profile — is refused with 409
  `TRANSCODE_REQUIRED`; a file the integrity probe marked damaged with 422
  `FILE_DAMAGED`. Every request is checked, Range continuations included
  (limits are memoised for 10 s). Transcode start likewise re-encodes video a
  client asked to copy when the decision for that client is a transcode.
- Rationale: a client that skipped the decision (an old build, a failed
  call) used to get the original file past every one of these limits. Audio,
  books and `/media/download` are not gated.
- The concurrent-stream limit now counts direct plays: the play decision,
  transcode start and the direct stream routes answer 429
  `TOO_MANY_SESSIONS` over the limit.

**Casting: CORS on token-in-URL media routes** (`TokenURLCORS` in
`internal/api/middleware/cors.go`, wired in `internal/api/router.go`)

- Google's Default Media Receiver plays a cast from a page on Google's origin
  and fetches the HLS playlist, segments and side-loaded WebVTT with XHR. Those
  routes now answer `Access-Control-Allow-Origin: *` — and never
  `Access-Control-Allow-Credentials` (removed if the global CORS middleware
  set it) — on exactly: the transcode session playlist and segments
  (including ABR rungs), the static ABR ladder (`/transcode/static/…`) and
  the subtitle routes (`/media/subtitles/{fileId}/{streamIndex}`,
  `/media/subtitles/{fileId}/external/{subId}`,
  `/media/external-subtitles/{subId}`). Never the API at large.
- Why `*` is safe there: `*` can't be combined with credentials, so a page on
  any origin can read only a response its own `?token=` authenticated — a
  token it could already replay with curl. The tokens those routes accept are
  purpose-scoped: a segment token bound to one transcode session (the HLS
  routes take nothing else), or a file-bound stream token / user-scoped asset
  token (`RequiredAllowQueryToken`). None works on the general API.
- The preflight (OPTIONS) is answered with 204 ahead of auth, because a
  preflight carries no credentials. The requested headers are echoed back,
  safe for the same reason.
- `/media/subtitles/{fileId}/external/{subId}` exists so the file-bound
  stream token a cast already holds for the video authenticates an external
  subtitle: the token's `file_id` must match `{fileId}`, and a subtitle that
  belongs to another file is a 404 (`ServeForFile` in
  `internal/api/v1/subtitles.go`), so the token reaches only that file's own
  subtitles. Library access, the rating ceiling and labels apply as on the
  other subtitle routes.
- The web sender hands the receiver only a segment token (HLS session) or the
  file's stream token (direct file, subtitles), plus, since v2.6.1, the
  user's purpose=asset token on the poster URL (`/artwork/…?token=`): the
  receiver has none of the sender's cookies and `/artwork` requires auth.
  An asset token reads only what its user already can (library access,
  rating ceiling and labels still apply per request) and works on no other
  route. The phone app sends the asset token it already keeps.
- To have that token, browser builds keep the purpose=asset token from their
  last login or refresh response in memory (`getRemoteAssetToken` in
  `web/src/lib/api.ts`), and only that one. The refresh and access tokens
  stay cookie-only, as the session-wipe fix requires. An asset token is
  read-only, lasts 24 h and is never rotated, so a copy left behind by another
  tab's refresh can't trigger refresh-token reuse detection. It never
  authenticates the tab's own requests, and signing out clears it.

**DVR post-processing programs are environment-only**
(`internal/config/config.go`)

- `ONSCREEN_DVR_POSTPROCESS_SCRIPT` and `ONSCREEN_COMSKIP_PATH` /
  `ONSCREEN_COMSKIP_INI` can only be set in the server's environment; the
  settings page shows them read-only. An executable path settable from the UI
  would be code execution for anyone holding an admin session. The script is
  run directly (no shell) with the recording's path as its only argument and
  a 30-minute timeout (`internal/livetv/dvr_postprocess.go`).

**New outbound fetches** (see [SSRF posture](#ssrf-posture))

- **Podcast feeds** (`internal/podcast`) use the default `safehttp` policy:
  feeds and episodes on private, loopback or link-local addresses are
  refused, at every redirect hop. Feeds are capped at 32 MiB, episodes at
  4 GiB. Admin-only, and subscribing, changing and unsubscribing are
  audit-logged.
- **Plex / Jellyfin / Emby import** (`internal/serverimport`) connects to an
  admin-entered URL with the Radarr / Sonarr policy (LAN and loopback
  allowed, link-local and cloud metadata not). The source's token is held
  in memory for the run only and never stored. Admin-only; start and cancel
  are audit-logged (`import.start`, `import.cancel`).
- **OMDb and fanart.tv** keys are encrypted at rest and returned masked, like
  the other provider keys.

**Personal API keys** (`/api/v1/users/me/api-keys`, `/api/v1/admin/api-keys`; [usage](api/api-keys.md))

- `osk_` + 256 random bits. Only the SHA-256 is stored (`api_keys.key_hash`,
  unique); the key is returned once, at creation. Lists carry an 8-character
  display prefix, never the key or its hash; audit records (`api_key.create`,
  `api_key.delete`) likewise.
- Accepted as `Authorization: Bearer osk_…` or `X-Api-Key`, never in a query
  string. A Bearer value that isn't key-shaped is still a PASETO token, so
  existing clients are unaffected.
- A key carries no policy. Every request resolves the hash on the primary
  pool to the key and its owner's current admin flag, rating ceiling, label
  restriction and session epoch — one indexed lookup, the same cost as the
  epoch check — so a deleted key, an expired key or a deleted user fails on
  the next request on every instance, and a restriction change applies at
  once. Unlike the epoch check, the key lookup fails closed on a DB error.
- Stream tokens minted by a key-authenticated request carry the key id
  (`akid`) and die with the key; long-lived SSE streams re-check it.
  `last_used_at` is written at most every five minutes per key (in-process
  throttle plus a guard in the UPDATE).
- `read_only` keys get 403 on anything but GET / HEAD / OPTIONS.
- Keys are refused (403 `API_KEY_NOT_ALLOWED`) wherever a key could be turned
  into an account takeover: sign-in, refresh, register, password reset,
  invite acceptance, TOTP verify / setup / activate / disable, the account
  PIN and self-delete, managed-profile writes, signed-in device and API key
  management, pairing claims, PIN switch, user administration, invites,
  server settings and backups. `Optional` auth (the sign-in group) never
  resolves keys, so an admin's key can't create users through
  `/auth/register`.
- Cookie / CSRF handling is unchanged: a key is a header credential and is
  never set as a cookie.
- A PIN-switched session can't create a key (item 21). A forgot-password
  reset, an admin's password reset and an admin's "sign out everywhere"
  delete every key the user holds (item 20); a self-service password change
  doesn't.

**OPDS catalog** (`/opds/`; [usage](opds.md))

- The only place HTTP Basic is read (`middleware.OPDSRequired`). The Basic
  password must be a personal API key; the username is ignored. The account
  password is **never** accepted over Basic — a reader app polling
  unattended would otherwise be a password-guessing surface with no second
  factor — and a non-key password fails before any hashing. Everywhere else
  `Authorization: Basic` is not a credential, so the `RefuseAPIKey` routes
  can't be reached with a key this way.
- Every route is a GET, so a `read_only` key suffices. A key used here acts
  exactly as in a header: the owner's current library access, rating
  ceiling and label restriction, revoked on the next request.
- Failed Basic attempts are counted per client address; ten within 15
  minutes (counted from the last failure) lock the address out with 429
  before its key is looked up. Successes aren't counted, so a reader
  fetching a page of covers at once is never throttled. The whole group also
  sits behind the per-address session-class limiter.
- Feeds list only book libraries the caller may open and, in SQL, only books
  under their rating ceiling and label restriction. Acquisition links point
  at the existing `/media/download/{fileId}` route (library, rating, label,
  watch-limit, playback-stop and downloads-toggle checks) with a stream
  token bound to that one file — the established `?token=` scheme, needed
  because reader apps don't reliably send credentials on links. Feed
  responses are `Cache-Control: private, no-store`, since they carry those
  tokens. The cover route takes the same file-bound token (its `{fileId}`
  makes the binding check apply); the feed routes take no `?token=` at all.
- The catalog is a download channel, so while downloads are disabled
  server-wide (Settings → General) every OPDS route answers 403
  `DOWNLOADS_DISABLED`.
- Covers are served only for `book` items, from the poster path the scanner
  recorded, restricted to image extensions and to the item's library roots.

**M3U playlist import / export** (`/api/v1/playlists/import`,
`/api/v1/playlists/{id}/export.m3u8`)

- An imported playlist's entries are strings matched against the paths the
  scanner recorded. The server never opens, stats or fetches them; an
  `http(s)://` entry is reported unmatched. Every lookup applies the
  caller's library access, rating ceiling and label restriction, so an
  import can't confirm the existence of (or add) an item the caller can't
  see.
- The upload is capped at 1 MB and 10,000 entries (exempt from the general
  1 MB body cap only so the multipart framing fits; the handler caps its
  own body). Imports have their own per-user limit of 5 a minute on top of
  SessionLimit. The suffix and tag lookups are index probes (expression
  indexes from migration 00073 repeating the queries' exact expressions and
  predicates), run in statements of at most 1,000 names with a 50,000-row
  candidate budget shared across them, so one import never regexp-scans
  every file.
- Export leaves out items the caller can't see. Its absolute-path option
  reveals server file paths, but only for the caller's own visible items.

**Personal data export** (`POST /api/v1/users/me/export`,
`POST /api/v1/users/{id}/export`)

- Account data, so API keys are refused (`RefuseAPIKey`, and again in the
  handler, which also refuses purpose-scoped tokens). The admin route is
  admin-only. Both are audit-logged as `user.data_export` and rate-limited
  to five a minute per user.
- The export queries name their columns, so password hashes, PINs, TOTP
  secrets and recovery codes, refresh-token hashes, API key hashes and
  scrobble tokens can't reach the archive by a later column addition.
- Item references are resolved under the exporting caller's visibility; an
  item they can't see is written as its id only.
- The archive streams as it is built (the watch history is keyset-paged and
  capped at 100,000 events). A failure part-way aborts the connection
  (`http.ErrAbortHandler`, which `middleware.Recover` now re-panics) rather
  than ending a truncated ZIP as if it were complete.

**My stats and the digest email** (`/api/v1/users/me/stats`,
`/api/v1/users/me/year-in-review`, `/api/v1/users/me/digest`,
`/api/v1/settings/digest`, `/api/v1/digest/unsubscribe`)

- Stats are only ever the caller's own (no user parameter). Every aggregate,
  and every title in a digest email, passes the viewer's library access,
  rating ceiling and label restriction. The digest builds that viewer from the
  recipient's stored user row and library grants, the same values their tokens
  carry.
- Digest posters are inline (CID) attachments resized on the server. The email
  carries no `/artwork` URL and no asset or stream token, so a forwarded or
  leaked digest grants nothing. Titles and every other stored string are
  HTML-escaped; links are built only from the admin's Base URL (http/https
  only) and item UUIDs.
- The unsubscribe link needs no sign-in. Its token is the user id plus an
  HMAC-SHA256 under a key derived from `SECRET_KEY` (domain-separated), so it
  can't be guessed or forged for another user and can only turn that user's
  digest off. `GET` shows a confirmation page and changes nothing (mail
  scanners prefetch links); `POST` unsubscribes and is the RFC 8058
  `List-Unsubscribe-Post` one-click target. The route is rate-limited per IP.
  Rotating `SECRET_KEY` invalidates links in digests already sent.
- Admin digest settings sit in the settings group (admin only, no API keys)
  and are audit-logged as `settings.update`.

**Automatic router port mapping** (Settings ▸ General ▸ Remote access,
`/api/v1/settings/remote-access`)

- Off by default. Turned on, the server asks the home router — UPnP IGD
  (v1/v2, WANIPConnection / WANPPPConnection), PCP or NAT-PMP — to forward a
  public TCP port to its API listen port, which exposes OnScreen to the whole
  internet. The settings page says so and recommends HTTPS (Settings ▸
  Security, or a TLS reverse proxy) and two-factor sign-in for every admin
  before it is enabled.
- Only the API listen port is ever mapped (the admin chooses only the public
  port), TCP only. Nothing is mapped when the server listens on loopback only
  (`127.0.0.0/8`, `::1`, `localhost`). The lease is 1 hour, renewed at half
  its granted lifetime; the mapping is removed when the setting is turned
  off, when the public port changes (the old one first), when the node stops
  being master and on shutdown. A crashed server's mapping ends when its
  lease does.
- In a cluster only the master instance (the Valkey master lock that runs
  the other singletons) maps, so one router port is opened; the status is
  shared through Valkey.
- Every add, renewal and removal is logged with the router, method, public
  port and internal address; changing the setting is audit-logged
  (`settings.update`). The endpoints are admin-only and refused to personal
  API keys.
- Discovery stays on the LAN: SSDP multicast for UPnP, and PCP / NAT-PMP only
  to a default gateway on a private network. The URLs an SSDP answer names
  (device description, SOAP control URL) are fetched with a client that only
  connects to private-network addresses — never the internet and never this
  host's loopback, where the unauthenticated metrics / pprof port lives —
  follows no redirects, times out after 5 s and reads at most 1 MiB.
- The server never checks its own reachability through an outside service;
  the status shows the router's public address and port and advises testing
  from outside the network, and flags a private "public" address (carrier-
  grade NAT or a second router), where the mapping can't help.

**Linked servers** (Settings ▸ General ▸ Linked servers, `internal/link`,
`/api/v1/admin/links`)

- Off by default. Two OnScreen servers in different homes connect to each
  other, without a VPN and with no service of ours in between. The link port
  (`LINK_LISTEN_ADDR`, `:7369`) opens only when an admin lets others connect
  here; a server that only connects out opens nothing.
- **Through the web address** (`GET /link/connect` on the ordinary port): a
  WebSocket that carries the same TLS connection, with the same keys and the
  same limits. It is there only while others may connect here and an `https://`
  address is among the ones they are given; taking that out closes the
  connections that came in this way. Otherwise it answers 404. A
  reverse proxy or Cloudflare in front sees two addresses, when they are
  connected and how much they send; the outer connection's own encryption and
  certificate aren't relied on. Requests from a browser (any `Origin`) are
  refused. The limits per address use the caller's address as for sign-ins. So
  set `TRUSTED_PROXIES` if your proxy isn't on a private network, and also if
  strangers can reach the server from a private address without a proxy (some
  Docker setups do that with IPv6): otherwise they choose their own. The connecting
  server follows no redirects, uses no proxy from its environment, checks the
  resolved IP like any other address, and takes only `https://` addresses from
  peers. In a cluster, the node that is reached passes the connection to the one
  that holds the links, in a request signed with a key made from `SECRET_KEY`.
- **A server is its key.** Each has an ML-DSA-65 key pair, made at first start
  and kept in `server_settings`, encrypted under `SECRET_KEY`. Peers pin the
  key's SHA-256. Certificates are self-signed and only carry the key; names,
  dates and addresses in them mean nothing. If the stored key can't be read
  the feature stays off and says so: the key is never silently replaced.
- **TLS 1.3 only, post-quantum only.** Key agreement is X25519MLKEM768 or
  SecP384r1MLKEM1024. A peer offering only classical key agreement, or another
  type of key, fails the handshake. There is no session resumption: every
  connection proves both keys again.
- **What a stranger can do on the port:** complete a handshake and be hung up
  on. Nothing is read from a key that isn't linked. The key is judged only
  after the handshake has proven it, so replaying a server's public
  certificate doesn't reveal whether two servers are linked. The one exception
  is while an invite is open (which a caller can therefore notice): an unknown
  key may then make one request, presenting an invite, and is hung up on.
  Guesses are checked in memory and never reach the database. At most two such
  connections per address and 64 in all are open, 10 seconds each.
- **Handshakes are limited** per address (per /64 for IPv6) to a burst of 20
  and then one every 2 seconds, with 8 under way at once, 10 seconds each; an
  IPv6 /48 has a limit of its own, and there are 256 in all. Addresses where
  linked servers were last seen have places of their own, so a flood from
  elsewhere can't keep a linked server out. One from the same address can.
- **Invites** carry a 256-bit one-time secret, work once and last 24 hours.
  The server that used one may present it again for 10 minutes, in case the
  answer was lost, but not after it was turned down or the link has ended.
  The database holds only the secret's SHA-256, and the code is shown once.
  The secret is sent only over a connection that has already proved the key
  named in the invite, so an impostor at the address learns nothing. Using an
  invite isn't enough: an admin of the inviting server must approve, and sees
  the other server's fingerprint. A reply code (used when the inviter can't be
  reached) needs no second approval, because an admin pastes it in.
- **Addresses from a peer** are taken only if they are public: at most eight,
  never private, loopback, link-local or 100.64.0.0/10, checked again on the
  resolved IP when dialling, and never on this machine's own IPv6 networks,
  whose devices have public addresses behind the router's firewall. (In a
  bridged container the server can't see the home's IPv6 network, so that last
  rule doesn't apply there.) An address typed by an admin may be on the local
  network. A peer can ask for a port test at most every 30 seconds, however
  often it reconnects, and learns only whether its own key answered there: a
  failed test always takes the same 6 seconds and gives no reason.
- **What one peer says isn't passed on.** This server's address as a peer
  reports it is used for others only once two peers agree. A peer gets a burst
  of 10 requests and then one every 5 seconds.
- **Text from a peer** (its name and version) has control and text-direction
  characters removed and its length cut before it is stored; a name that would
  show as nothing counts as no name.
- **Ending a link** removes the peer's key; its connections close within
  seconds, or 30 seconds when the request lands on another node of a cluster.
- The endpoints are admin-only and refused to personal API keys. Invites,
  approvals, changes and removals are audit-logged (`link.*`).

**Shared libraries** (`internal/linkshare`, `docs/federation-design.md`)

- **Nothing is shared by linking.** An admin picks each library, per link, and
  can hold back titles above a rating (an unrated title counts as above it) or
  with a label. Holding a show, season, artist or album back holds back what is
  in it. One query, `ListSharedItems`, decides what the other server may see,
  and lists, details and pictures all go through it on every request, so a
  change applies at once. A library that came over a link can't be shared on.
  The hashes in a list are keyed with a secret of this server (HMAC-SHA256), so
  they can't be used to test guesses about what isn't sent.
- **What leaves this server:** titles, descriptions, ratings, credits, pictures
  (decoded and encoded again) and technical details of the files. Never file or
  folder paths, labels, accounts, watch history, or anything about a title
  that is held back; one that can't be seen is a 404 like one that isn't there.
  One hint remains: "something changed" is also sent when that was a title that
  is held back. The other server then finds its list as it was, and knows that
  something it can't see is different, but not what.
- **A linked server can't use up this one.** Each has its own limits, and has
  to wait when it reaches them: 30 requests a second and four at a time;
  pictures, which cost the most, 20 a second and two at a time; one list at a
  time with a rest in between. In the other direction each server's libraries
  are copied separately, for ten minutes at a stretch and at most once a minute
  when it keeps announcing changes, so a slow or noisy one doesn't hold up the
  others or the clean-up after a link that ended.
- **What arrives is treated as hostile.** Replies are limited in size, in the
  values they contain, number of titles and time, a library's details to
  2 GB together, and what is fetched for it in a day to 6 GB, also when it can't
  be used; every text is cut to length and stripped of control and
  text-direction characters; numbers, dates and types are checked, and what
  isn't valid is dropped or stops the copy. A peer can only make a mess of its
  own library: ids are derived from its key, so it can't name, replace or join
  on to this server's titles or another peer's. IMDb and critics' scores are
  kept with the linked title and never change those of this server's own, and a
  person or studio this server already knows isn't changed. A studio it doesn't
  know gets only a name from the link; the id comes from this server's own
  source, and the spelling with it. Pictures are checked (size, format, and no
  more than one scan, which would cost minutes of decoding), decoded
  and encoded again before they are stored, only when somebody looks at one,
  and only at the path the title has now.
- **Who sees it here is decided here.** A linked library starts private, is
  never granted to new users automatically, and goes through the same library
  access, rating ceiling, label and profile checks as any other.
- **Playing** (`/link/v1/play`): the sharing server checks for every film, and
  again every 20 seconds while it is read, that its title is shared, and on an
  outpost that this person may see it now. Another admin's server says who is
  watching with an id made for that link, which means nothing elsewhere. How
  many watch at once and how fast is the sharing admin's to limit, and to stop.
- **What the other server sends is only ever played.** ffmpeg reads it through
  an address on the loopback interface behind a secret made at each start.
  Before anybody gets a file, its beginning is checked for playlists and other
  documents that would make ffmpeg fetch more, and those very bytes are what it
  then gets. An answer that stops early is an error, never the end of a short
  file, so that the check can't be made to look at nothing. A browser gets it as
  video or audio, never as something it would run. Subtitles are limited to 16
  MB and go through the same handlers as this server's own. Seek pictures are
  decoded and encoded again, only up to a size that costs little, and their
  index is written here. The pictures of one title take 300 MB at most, and are
  removed with it.
- **Converting for a linked server** (`/link/v1/convert`): it says which files,
  and with which numbers (size, bitrate, where to begin); every one is checked
  against a range or a list. What the film is like and where it is comes from
  this server's own database, so no path and no argument of ffmpeg's ever comes
  over a link. The same checks as for playing are made for every piece, and it
  has limits of its own: 2 viewers at a time unless the admin changes it, and 24
  conversions whatever it says about its viewers. One that nobody fetches from
  ends after three minutes.
- **What a linked server converts** is fetched through the same loopback
  address. Only files named like ffmpeg's pieces are asked for. A playlist is
  written anew from the few kinds of lines that ffmpeg writes, so an address of
  the other server's choosing never gets to somebody's player.
- **Workers without this server's disks** read a film for a linked server from
  `/media/source/{id}`, with an address that is signed (HMAC-SHA256 with
  `SECRET_KEY`) for that file and a day. Its viewers have no account here whose
  token they could use.
- **Between the nodes of one server** (`/internal/link/{id}`): each request to a
  linked server is signed with a key made from `SECRET_KEY`, with its method,
  path and body, and is good for a minute. Anything else gets a 404. A TLS
  certificate isn't checked there, since a node's is for the name that people
  use: the signature gives nothing away, and what comes back is a linked
  server's and not trusted either way.
- **Downloads** are allowed library by library by the admin who shares, and are
  off otherwise. That is a rule both servers keep to and no protection: whoever
  can watch a film could keep it.
- **The other server owns it.** Every route that would change a linked title
  or library is refused with 409 `LINKED_SERVER`; a test
  fails when a new library, item or file route is on neither the refused nor
  the allowed list. Background jobs skip linked titles, so none are looked up
  at a metadata service or written to. Nor are their lyrics or credits when
  somebody opens one.
- **Its files can't be mistaken for local ones.** Their path is
  `link://<link>/<file>`, made by this server from ids alone.
- Linked libraries don't show in the Fire TV app, which says what it is in
  `X-OnScreen-App`. That is a store rule, not protection: the same user sees
  them on any other device.
- When a link ends, its libraries, their titles and pictures are removed from
  the server that used them, also when a restart interrupts that. Names of
  people and studios that no title uses any more follow about an hour later.
  What the other home has already seen
  can't be taken back.

**Optimized versions** (admin "Optimize…", `/api/v1/optimize`,
`/media/optimized/{id}`)

- Admin-only to create, list and delete; each request and delete is
  audit-logged (`optimize.request`, `optimize.delete`). A request is capped
  at 500 item ids or 5000 expanded items.
- Encodes run through the converted-download runner, so every input passes
  the same checks: inactive, damaged, Dolby Vision profile 5 and
  playlist / reference-container sources are refused, ffmpeg opens inputs
  through `internal/ffsafe`, and a stacked movie is joined from a
  server-written concat list.
- Output goes to `CACHE_PATH/optimized`, never into a library folder.
- `/media/optimized/{id}` applies every gate `/media/stream` applies to the
  item — library ACL, rating ceiling, label restriction, parental watch
  limit and an admin's playback stop — on every request, Range continuations
  included. A stream token for it is bound to the version's id, like a file's.
- A version is never served for a source that was replaced in place (its
  content hash no longer matches), even before the cleanup task deletes it.
- The play decision offers a version only to clients that declare
  `optimized=1` and only within the viewer's bitrate cap and internet limit.

**Outposts** (`OUTPOST=true`, `/api/v1/admin/outposts`, `docs/outposts.md`)

- **An outpost is a link with a list of accounts**, and its key can ask only for what
  those accounts and their profiles may see. The main server works that out per title
  and person on every request, in the same query as for shared libraries. The household,
  sign-ins and pairing codes are answered only over a link of that kind; another
  admin's server gets a 404.
- **Setup codes** are invites that need no second approval, because the admin named the
  accounts when making them: whoever has one can connect a box for that household. They
  work once, and carry no password. The box takes one from its local network only, as
  the first-run setup of any server does, and only while it has no main server.
- **Password and PIN hashes never leave the main server.** The box passes on what
  somebody entered, over the link, and gets a yes or no. Wrong passwords and codes
  count towards the same limits as on the main server itself, each outpost as a
  network of its own, and one outpost can have about one sign-in a second checked.
  PINs have a limit of their own there (10 wrong ones in 15 minutes for each outpost), so
  a tampered box could find a four-digit PIN in days; it can't do more with it than
  show what it has anyway. All of it is in the main server's audit log, with the
  outpost's name.
- **After a yes the box keeps a bcrypt hash of its own,** for when there is no internet.
  That is dropped, with every sign-in and API key of that person there, when the
  password changes on the main server, two-factor sign-in is turned on or off, or the
  account is signed out everywhere. The box is told by a keyed tag, which can't be used
  to test guesses. Who took the box can try passwords against the hashes on it, and a
  tampered box can read what is typed on it: the page warns before an admin's account is
  put in a household.
- **Two-factor sign-in** is checked by the main server, both steps. Nothing is kept for
  offline: the password alone is never enough.
- **Pairing codes** of an outpost that are approved on the main server sign somebody in
  on that outpost only. The main server gives no session for one, refuses to approve it
  for anyone outside the household, and says on the approval page which outpost asks.
  A code counts for nothing once the sign-in that approved it has ended.
  An outpost can have about 20 open at a time.
- **Nobody is an admin on an outpost**, whoever they are on the main server. What the
  household may see is kept there as labels, which the existing checks go by; a title
  that says nothing about somebody is hidden from them.
- **What takes access away comes first.** The box saves removals, new passwords and lower
  limits by themselves, before names, libraries and titles, so that nothing else can hold
  them up. A title is stored with the hash that belongs to who may see it.
- **Files go only to an outpost, and only what its people may see.** Each request for a
  file, subtitle or seek picture goes through the same query as everything else, and
  leaves out the libraries that the admin doesn't let it keep. Paths stay on the main
  server, and a symbolic link in a library folder is followed only to the file that the
  scan found media in, as for streams. A copy that is cut short goes on only if the file is
  still the same one, and is compared with the original at the end.
- **The apps of a household learn where its outpost is** from the main server
  (`GET /api/v1/outposts/home`): addresses in private networks only, whatever the box says,
  and a key of their own with which the box proves that it is the one (HMAC-SHA256 over the
  person, the address and a number that the app made up). The box signs only for its own
  addresses: what it knows about itself, or, in a container with a network of its own, where
  its caretaker has reached it. An app says nothing about itself before that. In the home the
  apps speak plain HTTP, so somebody in the same network can read along or stand in between,
  as with any server that is used at its local address, and get what the app can do on the
  box. They get nothing on the main server: a code that an app approves by itself is taken
  only if it is one of that box's.
- **Only the person who looks after a box picks what it keeps.** The main server checks
  that for each change, whether it comes from the box or from its own pages, and that they
  may see the title. What somebody has watched isn't shown to them.
- **What is kept is checked like any library file:** the same limits, labels and tokens
  apply when it is played. When a title, a library or a person's access is taken away, it
  is deleted from the box as soon as that is known, and that person's streams end. After
  60 days without contact (set by the admin) nothing plays. All of this binds the
  program, not somebody who takes the disk out: the files are originals, not encrypted.
- **What people watch goes both ways** (`/link/v1/history`), only for the accounts of that
  household and their profiles, and only about titles in libraries that they can open: the
  ids of others are ignored, and the box isn't told about them. A playlist can be changed
  only by a box of its owner. Each change is checked, nothing is later than now, one box is
  answered one request at a time, and it can have about 43,000 changes a day stored, after
  the first 200,000. A box hears which of its changes weren't taken, but not whether a title
  is missing or only closed to them. So a tampered box can change the history, ratings and
  lists of its own household, and can say that a child watched less than they did; nothing
  of anybody else's.
- **Only the one who looks after the box** changes its limits and the main server's
  address, and disconnects it. The address can't lead to another server: the box goes by
  the key. Its page shows others only titles that they may see, and counts the rest.
- **Removing one reaches it later as well.** The main server keeps the keys of removed
  outposts and says so when one calls, after both keys are proven. Then the box deletes
  the household and its titles. One that never calls keeps what it has.
- **Known limits:** without internet, somebody at home can tell from the answer whether
  an account exists on the box. After its main server removed it, the box asks for a
  code again, and anybody on that network could enter one of their own; the setup and
  sign-in pages name the server it belonged or belongs to.
- **Its clock isn't trusted.** Tokens go by how long the program has been running, and
  stored sign-ins move along when the clock is put right.

## 2026-12 server scan

A whole-server security and performance scan (two rounds of reviewers by
area, each finding verified against the code before it was fixed).

### Untrusted input and resource bounds

- **RTMP ingest is off by default, and its decoders are bounded.**
  `RTMP_ENABLED` defaults to `false`. go-rtmp AMF0-decodes a peer's
  `connect` before the stream key is checked and does not enforce its own
  `MaxMessageSize`, so the connection handed to it (`livetv.rtmpConn`) caps
  pre-authorization input at 64 KiB, and `OnConnect` admits at most 64
  unauthorized connections (8 per source IP or IPv6 /64). The listener's
  backstop is 128. `github.com/yutopp/go-amf0` is replaced by
  `third_party/go-amf0`, which caps nesting at 64 levels and arrays and
  objects at 4096 entries and never sizes a strict array from its declared
  length. `github.com/dhowden/tag` is replaced by `third_party/tag`, which
  bounds the FLAC/Ogg embedded-picture read. Each folder's
  `README.onscreen.md` lists its patch; they are re-vendored by hand, and
  the formatters skip `third_party/`.
- **A file's declared duration is not trusted.** `scanner.ProbeFile`
  clamps it to the streams' own durations when the header claims more than
  twice as much, to what the file size allows at 1 kbit/s, and to one week.
  ABR predicted playlists and VOD-remux plans stop at 50,000 segments and
  are streamed. Trickplay skips items over a week or past 999 sprite
  sheets, and its ffmpeg runs under a timeout of 30 min plus half the
  duration.
- **Archive covers are bounded.** EPUB cover search opens each entry once,
  peeks 1 KiB before a full read, and stops at 16 entries or 200 MB. CBR
  cover search reads at most 8 entries in full, plus one in a second pass.
- **Embedded subtitle output is capped.** Extracting an embedded text
  subtitle to WebVTT is capped at 32 MiB on every path. A track past the
  cap is not cached: a `<stream>.vtt.toolarge` marker answers later requests
  with 422 `SUBTITLE_TOO_LARGE` without demuxing the source again (delete it
  to retry after replacing the file in place), and a cached file over the
  cap is replaced by the marker. Hits without an offset are streamed;
  shifting a track over 1 MiB waits for one of 4 slots.
- **Sidecar reads are bounded.** Scans, enrichment and the NFO-collections
  import read `.lrc` up to 1 MiB, folder/cover art up to 64 MiB (local and
  object storage) and NFO up to 8 MiB; local sidecars, NFO included, must
  be regular files. Anything larger is skipped with a warning.
- **Playback transfers are bounded.** `target_client_name` is limited to
  128 bytes (400 past it), and at most 16 transfers per user wait in process
  memory (oldest dropped). The Valkey copies keep their 2-minute TTL.
- **Media streams have a rolling idle deadline.** Direct play, downloads,
  offline-download files and optimized versions replace the 60 s
  WriteTimeout with a deadline that moves forward while the client takes
  data (per 1 MiB on the sendfile path). A connection idle for 10 minutes is
  closed.
- **Live TV upstreams must answer.** HDHomeRun and M3U stream opens get a
  30 s response-header timeout (the body stays untimed); a silent upstream
  fails the tune and releases its tuner slot.
- **DVR post-processing steps are time-limited.** ffprobe gets 10 minutes;
  remux and cut get 30 min plus 1x the recording length, detection 3x and
  transcode 8x. The length is taken as 12 h when unknown and capped at 48 h
  before the multiplier. Detection runs with `-nostats` and drains its
  stderr.

### Sign-in, sessions and two-factor

- **Client IP from every `X-Forwarded-For` line.** OnScreen reads every
  XFF header line, in order, as one list and takes the right-most address
  that is not a trusted proxy. Some proxies (HAProxy `option forwardfor`)
  add their own line instead of appending to the client's, and reading only
  the first line handed the choice back to the client. `X-Real-IP` is still
  the fallback when every XFF address is a trusted hop, so a proxy that
  doesn't set it must strip or overwrite it.
- **Rate limits per IPv6 /64.** Per-client limits key IPv4 on the address
  and IPv6 on its /64; the sign-in and pairing groups add a /48 tier at four
  times the limit. `POST /auth/pair/code` is capped at 20 outstanding codes
  per IPv4 address or /64 and 60 per /48 within the 10-minute code life;
  past a server-wide budget of 50,000 (5% of the PIN space) only prefixes
  already holding more than 3 codes are refused (503 `PAIR_BUSY`), because a
  plain global cap would let whoever fills it lock everyone out. The PIN is
  reserved with `SET NX`. `/auth/pair/pending` has its own bucket, and the
  web claim page shows the server-attested requester address and client
  before Authorise works.
- **Password lockout without locking the owner out.** Local and LDAP sign-in
  share one throttle: a hard cap of 10 failures in 15 minutes per
  (username, source IPv4 /24 or IPv6 /48), and an account-wide cap of 50
  failures in 15 minutes with a growing delay (250 ms per recent failure
  past the fifth, up to 4 s). Networks that signed in to the account in the
  last 30 days (a per-account set of hashed prefixes in Valkey, at most 32)
  skip the account-wide cap. Refusals look like a wrong password on the wire
  and are audited as `auth.login_throttled`. LDAP throttle keys and logs use
  a peppered hash of the attempted name.
- **Two-factor guess caps.** 10 misses per user in 15 minutes, and 30 per
  user with a counter that lasts 24 h after the last miss. Past the daily
  cap a TOTP code is refused unchecked with 401 `TOTP_LOCKED`; a recovery
  code is still accepted, and wrong recovery codes count against both caps.
  The daily counter is shared by `/auth/totp/verify` and the password
  step-ups (`VerifyReauth`), which count a code only after the password
  matched, so a session without the password can't spend it and lock the
  owner out; a step-up past the cap answers `REAUTH_FAILED`. Turning 2FA off
  (code only) stays on the 15-minute cap. Failed second factors are audited
  (`auth.totp_failed`), and so is a correct password waiting on 2FA
  (`auth.login_totp_pending`).
- **2FA enrolment takes the current password; admins can reset 2FA.**
  `POST /auth/totp/setup` requires `{"password"}` and runs the shared
  step-up (400 `PASSWORD_REQUIRED` without one, 403 `REAUTH_FAILED` and
  `auth.totp_setup_denied` for a wrong one). `POST /users/{id}/totp/reset`
  (admin, API keys refused) asks for the acting admin's password and code,
  clears the secret and recovery codes, deletes every sign-in, bumps the
  epoch and wipes segment tokens; it is audited as `auth.totp_reset`. An
  admin can't reset their own 2FA this way (400 `TOTP_RESET_SELF`), and the
  reset keeps the user's API keys ("sign out everywhere" removes them).
- **Refresh-token reuse revokes the keys the stolen sign-in minted.**
  `api_keys.created_session_id` and `created_session_paired_by` (migration
  00068) record which sign-in made each key and that sign-in's pairing
  chain (`sessions.paired_by_session_ids`), so both reuse branches of
  `Refresh` also delete keys minted by the burned session or by any device
  it paired, directly or through further pairings (chains deeper than 8 are
  refused). A pairing whose claiming session is gone no longer signs the
  device in (410 `PAIR_EXPIRED`). Keys from the owner's other sign-ins, and
  keys from before 00068, are kept, because most reuse wipes are the owner's
  own clients.
- **Backup download needs a step-up ticket.** `POST /admin/backup/ticket`
  runs the restore step-up and returns a one-time ticket (32 random bytes,
  valid 60 s, bound to that admin, stored under its SHA-256 and spent with
  `GETDEL`). Without a live ticket `GET /admin/backup` answers 403
  `BACKUP_TICKET_REQUIRED` before pg_dump runs.
- **Login CSRF on refresh.** `/api/v1/auth/refresh` is a credential path: a
  cross-origin refresh must carry a JSON body. It reads a refresh token from
  the body and sets the session cookies, and a cross-site POST carries
  neither auth cookie, so the cookie gate never applied.
- **Duplicate auth cookies are refused.** OnScreen sets `onscreen_at` and
  `onscreen_rt` once each (host-only, one Path), so a second copy was planted
  by another app on the host. Such requests get 400 `AUTH_COOKIE_CONFLICT`;
  sign-in routes treat them as anonymous, refresh refuses unless the token
  is in the body, logout revokes every copy, and the web app signs the tab
  out on this answer from any request. The cookies were not renamed to
  `__Host-`: that would sign every browser out, needs HTTPS, and doesn't
  stop another port on the same host.
- **Logout ends only that device.** Every token since v2.6.0 carries the
  session ID, so deleting the session ends the device's access, asset and
  stream tokens; the epoch is bumped only for a pre-sid token.
- **SSO usernames are sanitised.** `ssoUsername` keeps `[A-Za-z0-9_]`,
  trims underscores, caps at 32 characters and falls back to
  `user_<sha256(subject)>`; a taken name retries with that fallback, then
  `_2`… `_9`. SAML and OIDC share it.
- **onscreen-cli keeps the bearer out of argv**, passing the file-bound
  `stream_token` as `?token=` and refusing when the server issues none.
- **`rotate-key -revoke-sessions`** bumps every session epoch and deletes
  all sessions and API keys in the rotation transaction.

### Object storage, library files and data exposure

- **Clients are only redirected to URLs the bucket authenticates.** A CDN
  base is `cdnBase/objectKey` with no signature and no expiry, so it serves
  only transcode workers' source reads. With a CDN base set, client bytes
  (direct play, downloads, artwork, OPDS covers, static-ABR segments)
  stream through the server unless `S3_CLIENT_PRESIGN=true`; without one,
  clients get S3 presigned GETs (`mediastore.ClientURL`). A presigned URL is
  checked by the bucket, not OnScreen, so viewers with a rating ceiling,
  label restriction, watch limit or admin stream limit (or whose policy read
  fails) are proxied (`offloadTTL` = 0); others get a URL valid for the
  title's runtime plus 2 h (24 h cap). Redirects to presigned URLs, and
  static-ABR rung playlists holding them, are `Cache-Control: no-store`.
- **Object-storage sources are sniffed before ffmpeg.** An http(s) input
  gets the http stack without `file`. Before any ffprobe or ffmpeg run on a
  signed URL (scan probe, Dolby Vision heal, loudness, pre-encode, transcode
  start/decision), the object's first 2 MiB are read through the store and
  refused if they are playlist or reference text (`ffsafe.SniffReference`,
  `mediastore.SourceURL`, the same rule as `LooksLikeReferenceFile`). A read
  error is retried once, then refused (503); the verdict is cached per file
  and object size/mtime.
- **Library links.** Links that leave a library root are allowed, because
  debrid and rclone libraries depend on them. The scanner follows a link
  only to a regular file. `mediastore.Local` opens, streams and reads only
  regular files (a directory, device, FIFO or socket is `ErrNotRegular`, a
  404); its `Stat` still answers for a directory, and every caller that reads
  bytes stats through `mediastore.StatFile`. `/media/stream` and
  `/media/download` refuse a linked file unless its row records a successful
  probe and the file behind the link, checked on the handle being served,
  has the size and `file_hash` the scan recorded with that probe
  (`mediastore.ServeWithLinkCheck`; verdicts cached per file and inode
  identity). A book has no probe; the file itself has to be an EPUB with a
  chapter, or a ZIP or RAR archive with a page in it
  (`scanner.HasBookPages`). The page count of the library entry says nothing
  about one of its files. The scanner doesn't fast-skip a link whose ctime (Linux), or
  own timestamps elsewhere, is not before `scanned_at`. An `/artwork/*`
  original linked outside the library's folders and `LIBRARY_LINK_ROOTS` is
  served only decoded and re-encoded (a non-image is a 404, as is such an
  OPDS cover), and `.lrc`, `.nfo` and folder art, the NFO-collections sweep
  included, open through `mediastore.OpenInLibrary`, which applies that
  policy to the file actually opened.
- **Scheduled tasks refuse personal API keys** on create, change and run,
  and a `backup_database` task refuses an `output_dir` that is a UNC share or
  a `\\?\` / `\\.\` / `\??\` device path unless the env-only
  `BACKUP_ALLOWED_DIRS` lists it or a directory above it: a dump holds every
  credential hash, and on Windows writing to a share also sends the service
  account's NTLM sign-in to that host.
- **Legacy settings ciphertext.** An `encv1:` value (no associated data) is
  decrypted only under a key in the secret-bearing allow-list; elsewhere it
  reads as empty, and plain settings refuse values with an `encv1:`/`encv2:`
  prefix. `rotate-key` leaves such a value alone.
- **TOTP, webhook and ListenBrainz secrets are bound to their row.**
  `users.totp_secret`, `webhook_endpoints.secret` and
  `user_scrobble.listenbrainz_token` are sealed with associated data naming
  the column and the user or webhook (`internal/secretseal`, prefix
  `aad1:`), so a value copied into another row no longer opens. An
  unprefixed legacy value still opens; the server re-seals those at every
  start (compare-and-swap per row, so replicas can run it at once), and
  `rotate-key` writes every value in the bound form. A value that doesn't
  open with the current key is left as it is and logged.
- **`/media/optimized/{id}`** also applies the direct-play gate to the
  version itself (bitrate and picture size against the quality profile, and
  the internet limit for a remote client): 409 `TRANSCODE_REQUIRED`. Item
  detail lists, and mints tokens for, only versions that gate admits.
- **`GET /fs/browse`** refuses a cookie-authenticated request whose
  `Sec-Fetch-Site` is same-site or cross-site
  (`middleware.SameOriginCookieRead`); UNC paths stay browsable from the web
  UI.
- **Trending and labels.** Cached Trending rows are re-checked against the
  items' current labels for a label-restricted viewer on every hub fetch,
  and label edits drop the cache, so a newly blocked title leaves the row at
  once on every HA node.
- **Event folders** are listed or opened for a rating- or label-restricted
  viewer only when they hold a clip that viewer may see; the Events shelf
  fails closed if its visibility query isn't wired.
- **Live TV errors.** `recordings.error` holds a fixed reason, never the
  upstream error, and `livetv.RedactURLError` rebuilds `*url.Error` text from
  its parts with the URL cut to `scheme://host` (M3U stream and playlist
  errors, `Service.OpenChannelStream`), so Xtream-style credentials in a
  stream URL reach neither a recording's owner nor the log.
- **UPnP port mapping** stays LAN-only (RFC1918, ULA, link-local, CGNAT;
  never loopback) and refuses the cloud metadata addresses 169.254.169.254,
  169.254.170.2, 169.254.170.23, 169.254.0.23, 100.100.100.200,
  fd00:ec2::254 and fd00:ec2::23; the rest of 169.254/16 stays allowed for
  routers on an AutoIP address.

### Expensive read paths

- **`/items/position` reads, it doesn't sort.** It used to sort and number
  the caller's whole filtered listing on every call (and with `?watch=` run
  an episode rollup per show), so any signed-in user could loop it to hold
  read connections. It now reads the item's sort keys and counts the rows
  before it off the sort's index; the rows-before test is derived from the
  listing query's own ORDER BY at startup, never hand-copied, and the total
  comes from the listing's Count. An item the caller can't list is still a
  404.
- **The library watch filter** (list, count, letters, position, random
  pick) builds the caller's started-items set once per query
  (`media_watch_started`, a hashed subplan over the listed type's
  containers) instead of once per row.
- **Similar-artist statistics** (genres, median year, track count) are
  cached per library for 5 minutes. The cache holds only data that is the
  same for every caller; who may see which artist is still decided per
  request (`ListVisibleArtists` and the seed checks).
- **Anonymous status endpoints.** `/api/v1/system/capabilities`,
  `/auth/{oidc,saml,ldap}/enabled`, `/email/enabled`,
  `/auth/forgot-password/enabled`, `/setup/status` and the bare-mux
  `/health/ready` have no rate limit, so none may cost a database query per
  request: the settings keys they read come from a 2 s in-process cache
  (a write through the settings service invalidates it), `/setup/status`
  reuses a "users exist" answer for 2 s (an empty users table is never
  cached), and `/health/ready` reuses its result for 2 s with its checks
  detached from the caller.
- **The read-only pool cancels statements after 30 s** (`statement_timeout`
  set after connect, which pgBouncer accepts), so a few slow reads can't hold
  every read connection. Background reads with a longer budget of their own
  (Trending 2 min, static-ABR popularity 10 min) go through `db.LongReads`:
  one READ ONLY transaction per query with `SET LOCAL statement_timeout`.
  Every other read keeps the 30 s, and `cmd/server`'s read-replica test
  requires exactly those two sites to use it. A failed Trending fetch is
  cached for 30 s, so a failing query isn't re-run on every home load.
- **Live TV now/next** misses share one query, detached from the request
  and bounded at 30 s; each caller waits only as long as its own request.
- **Migration waits are logged.** While a `CONCURRENTLY` migration waits on
  another session, the server logs (WARN) that session's pid, user, client
  address, transaction age and the first 200 characters of its SQL, as
  `pg_stat_activity` shows them to the migrate role.

### Toolchain

- Go 1.27 everywhere. `go.mod` pins the toolchain to go1.27.5; CI, the
  release binaries and the Docker images build with the newest 1.27.x.
- No advisories are allow-listed any more: GO-2026-6909 (crewjam/saml) and
  GO-2026-6911 (mark3labs/mcp-go) now record fixed versions older than
  `go.mod`'s. The SAML response-shape guard (`auth_saml_guard.go`) and the
  plugin client's no-redirect `CheckRedirect` stay as defence in depth.

## v3.3.0 additions

- **New installs connect to Postgres as an ordinary role.** `onscreen` owns the
  OnScreen database and nothing else. It used to be the cluster's superuser, so
  an SQL injection or a crafted backup could have run commands on the database
  host (`COPY ... TO PROGRAM`). In the Docker installs the superuser `postgres`
  has no password, so it can't log in over the network; the Windows installer
  keeps its password in a file only administrators can read. Older installs stay
  as they are until converted: see
  [Deferred](#deferred-need-coordinated-operator-steps).
- **A failed restore no longer reopens first-run setup.** `POST /admin/restore`
  ran `pg_restore --clean` on the live database for as long as the request
  lasted. A damaged file, or a browser tab closed in the middle, could leave the
  database without accounts, and whoever reached the server from the home
  network first could then set it up as theirs. The restore is now one
  transaction: the file is read to its end first, a backup without an
  administrator is refused, and if anything fails, nothing has changed.
- **Uploaded backups are removed from the temp folder.** One of more than 32 MB
  stayed there, with every account's password hash in it. Files named
  `multipart-…` in the server's temp folder are left over from that and can be
  deleted. A server that is stopped in the middle of a restore can still leave
  an `onscreen-restore-….dump` behind.
- **Windows installer: the database runs as Network Service,** without that
  account's special privileges, and no longer as LocalSystem (with which it
  never started). Other Windows services that use this account can change the
  database's files; ordinary users can't even read them. The database reports to
  the Windows event log, which every user of the PC can read, so errors in
  queries and the text of queries are left out. Two rare messages can still
  quote something: after a crash, the query that was running, and when it is
  stopped in the middle of a restore, the row it was at.
- **The high-availability stack's database connections are unencrypted by
  default** (`DB_SSLMODE`, now `disable`). They stay on the stack's own network,
  and neither the Postgres nor the pgBouncer image has a certificate. Set
  `require` only after giving both one.
- **A TOTP secret that doesn't open with the current `SECRET_KEY`** (the key was
  changed without `rotate-key`, or the database comes from a server with another
  one) no longer locks its account out. Recovery codes are hashes that don't
  depend on the key, and are still accepted, each once. A code from an
  authenticator app can't be checked: sign-in, after the right password, and
  turning 2FA off refuse it with `TOTP_SECRET_UNREADABLE`. It isn't counted
  against the two-factor guess caps, because there is nothing to guess, and ten
  tries would lock out the recovery code as well. A step-up refuses it with the
  usual `REAUTH_FAILED` and counts and logs it like a wrong password, so that
  neither the answer nor the log confirms the password to a stolen session. The
  server logs the account's id each time, and the audit entry of a refused
  sign-in (`auth.totp_failed`) has `secret_unreadable`.
- **Failed attempts count even if the client hangs up.** A client that closes its
  side of the connection while its password is being checked ends the request's
  context, but still gets the answer, and failures were recorded on that context.
  So wrong passwords (sign-in, LDAP, step-ups, password change), two-factor codes
  and PINs weren't counted, and only the reservations of the attempts under way
  held a guesser back, which lapse after 60 seconds. Failures, spent two-factor
  codes and redeemed challenges are now recorded all the same. A request that has
  already ended isn't checked at all, and no longer audited as a lockout; only a
  restore goes on without the client once the file has arrived. At a step-up every
  refusal counts once, whatever the reason, and "daily TOTP cap hit" is no longer
  logged there: it only followed the right password. OPDS counts only keys that
  don't exist, not lookups that got no answer.

## Deployment, packaging & supply-chain hardening

Changes to the shipped compose files, reverse-proxy sample, installers and CI.
Items marked **upgrade** need operator action on existing installs.

**Reverse proxy (`docker/nginx.conf`, HA stack)**

- All `proxy_set_header` directives now live at server level. nginx only
  inherits them into a location that sets none of its own, so the old
  per-location `Upgrade`/`Range` headers silently dropped `Host`,
  `X-Forwarded-For/Proto` and `X-Real-IP` on `/api/`, `/media/` and `/`. The
  server then saw every client as nginx's private IP: the local-only first-run
  setup gate was reachable from the internet, all per-IP rate limits shared one
  bucket, and auth cookies lost `Secure`. **Do not add `proxy_set_header` or
  `add_header` inside a location**; a CI step in `ci.yml` fails if one does.
- nginx is the edge, so `X-Forwarded-For` is *replaced* with `$remote_addr`
  (not appended). If you put a CDN/proxy in front of nginx, configure
  `real_ip_header` / `set_real_ip_from` there.
- `/artwork/` no longer adds `Cache-Control: public, immutable`; the server's
  per-response `public`/`private` decision (rating ceiling, private libraries)
  passes through, so shared caches can't replay restricted art.
- The access log omits query strings and the Referer query (`?token=` stream
  credentials were being logged). The *error* log can still contain full
  request lines; treat it as sensitive.
- `server_tokens off`; HSTS without `includeSubDomains; preload` (opt in
  yourself); deprecated `X-XSS-Protection` removed; the restore upload gets its
  own 2 GiB body limit. **upgrade:** reload nginx.

**Compose files**

- `DB_PASS` is required (`${DB_PASS:?}`) everywhere; the public default
  `onscreen` is gone (`docker-compose.yml`, `.truenas.yml`, `.gpu.yml`,
  `.workers.yml`, installer `docker-compose.deps.yml`). **upgrade:** an existing
  Postgres volume keeps the password it was created with — set `DB_PASS` to it
  (almost certainly `onscreen`) or rotate first with
  `ALTER ROLE onscreen PASSWORD '...'`. The installer `start-deps` scripts
  generate a random `DB_PASS` for new stacks and keep `onscreen` (with a
  warning) when they find an existing volume.
- App containers (server, worker, migrate) run with
  `no-new-privileges` and `cap_drop: [ALL]` (they are already non-root);
  nginx gets `no-new-privileges` only.
- `docker-compose.yml` sets `METRICS_ADDR=0.0.0.0:7071` *inside* the server
  container: container loopback is unreachable through a port publish, and the
  host side stays `127.0.0.1`.
- `docker-compose.postgres-ha.yml`: the replication role can use its own
  `REPLICATION_PASSWORD` (falls back to `DB_PASS`), the password is passed to
  SQL as a quoted psql variable (it used to be spliced into the statement), and
  replication is accepted only from `REPLICATION_ALLOWED_CIDR` (default
  `samenet`, i.e. the compose network). **upgrade:** these apply at first
  init only; an existing cluster keeps its role/`pg_hba.conf` — rotate with
  `ALTER ROLE replicator PASSWORD ...` and edit `pg_hba.conf` by hand. Set the
  standby's IP/32 for a cross-host DR standby, and put that link on TLS.

**Windows installers**

- MSI: new clusters are initialised with `--auth=scram-sha-256` (initdb's
  default was `trust`: any local process could connect as the Postgres
  superuser, then run OS commands via `COPY ... TO PROGRAM`). Upgrades rewrite
  `trust` lines in `pg_hba.conf`, verify the `.env` password authenticates, and
  roll back with a logged warning if it doesn't.
- MSI: `%ProgramData%\OnScreen` (pgdata, logs) is no longer `Users: Modify`;
  it and the install directory are reset to SYSTEM + Administrators (Users
  read/execute on the install dir, Network Service, which runs Postgres, modify
  on pgdata), including on upgrade. `.env` (also a renamed one), its copy with
  the data, `server.env`, and the service XMLs (which carry `SECRET_KEY` and the
  DB DSN) are SYSTEM + Administrators only. Opening the logs folder from a
  non-elevated Explorer now prompts for admin.
- Portable zip: `install-service.ps1` applies the same ACLs to its folder (a
  folder under `C:\` inherits *Authenticated Users: Modify*, which let any user
  replace the LocalSystem service's binaries).
- `devtoken` (mints admin tokens from `SECRET_KEY`) is no longer shipped in
  any installer; MSI upgrades and `install-service.ps1` delete old copies.
- Build scripts verify a pinned SHA-256 for every bundled third-party download
  *and* cached copy, and fail on mismatch. goose's pin is vendor-verified; the
  WinSW, Gyan ffmpeg, EDB PostgreSQL and Redis pins were taken from the
  maintainer's existing caches (those vendors publish no checksums), so they
  pin "what we already ship" rather than attest it. The Linux build's optional
  johnvansickle ffmpeg is a moving URL and stays unpinned (warns).

**Linux tarball**

- `install-service.sh` makes `.env` `0600` owned by the run user and warns
  when that user is in `docker`/`lxd`/`sudo`/`wheel`/`admin`.
- The systemd unit adds `ProtectKernelTunables/Modules`,
  `ProtectControlGroups`, `ProtectHostname`, `ProtectProc=invisible`,
  `RestrictNamespaces/Realtime/SUIDSGID`, `LockPersonality`,
  `SystemCallArchitectures=native` and `RestrictAddressFamilies`. It leaves
  out options that break GPU transcoding or common layouts (see the unit's
  comments). **upgrade:** re-run `install-service.sh`.
- DB DSNs are passed to goose via `GOOSE_DBSTRING` (environment) instead of
  argv in `migrate.sh`, `docker/deploy-gpu.sh`, the Makefile and `deploy.ps1`.

**Images & CI**

- `Dockerfile.ffmpeg` verifies the FFmpeg tarball's PGP signature against the
  pinned release-key fingerprint and checks out nv-codec-headers, Vulkan-Headers
  and libplacebo at pinned commit SHAs; the build fails on any mismatch.
  Bumping a version means bumping its `*_COMMIT` too.
- Dockerfiles and CI use `npm ci` (lockfile-exact) instead of `npm install`.
- Every workflow defaults to `permissions: contents: read`; the release is
  split so only small publish jobs (no project/dependency code) hold
  `contents:write` / `packages:write`. Third-party and first-party actions are
  pinned to commit SHAs (Dependabot updates them), golangci-lint and
  govulncheck are pinned, and release binaries and the image carry signed
  build-provenance attestations
  (`gh attestation verify <file> --repo <owner>/<repo>`).
- Dependabot now also covers the Android Gradle projects, the client npm
  projects and the desktop client's Cargo crates.
- `make dev` no longer uses a published constant `SECRET_KEY`; it generates a
  random one into `.dev-secret-key` (gitignored). **upgrade:** to keep a dev
  DB's encrypted settings readable, put the old key in that file.

### Deferred (need coordinated operator steps)

- **Installs from before v3.3 connect to Postgres as a superuser** until the
  operator converts them. A crafted restore dump or any SQL injection can then
  reach the OS (`COPY ... TO PROGRAM`). New installs (compose files, installer
  bundles, MSI) connect as `onscreen`, a role that owns the database and has no
  other rights; migrations, backup and restore need no more, and the
  integration tests run as that role. The server logs a warning at startup
  while it has a superuser. Docker installs convert with
  [`docker/postgres/convert-app-role.sql`](../docker/postgres/convert-app-role.sql)
  ([how](deployment.md#run-as-an-ordinary-database-role)); existing Windows
  (MSI) installs have no conversion yet.
- **Windows services run as LocalSystem** (OnScreen, Redis) or as Network
  Service, which other Windows services use too (Postgres). Plan:
  `<serviceaccount>` = a virtual account (`NT SERVICE\OnScreen`), with modify
  on its data/log dirs and read on media; test NVENC/QSV probing and network
  share access under that account first. The worker scheduled task still runs
  with `RunLevel Highest` because it writes its log in Program Files and reads
  the admin-only `.env`; moving the log to `%ProgramData%` lets it drop to
  `Limited`.
- **Bundled Redis-for-Windows (tporadowski 5.0.14.1) is unmaintained** and
  has no `requirepass`; it is bound to 127.0.0.1, so any local process can use
  it. Replace it with a maintained store and add a password. PostgreSQL 17.5
  should move to the current 17.x minor (update the pinned hash with it).
- Installers and binaries are not Authenticode/minisign signed.
- Base images are tag-pinned, not digest-pinned (the Dockerfiles deliberately
  track Go/Alpine patch tags).

## SSRF posture

Outbound HTTP goes through `internal/safehttp`, which validates the
**post-DNS-resolution** IP at dial time (closing DNS-rebinding) and re-checks
every redirect hop. The default policy blocks loopback, RFC1918, RFC6598 CGNAT
(`100.64/10`), link-local (incl. cloud-metadata `169.254.169.254`),
unspecified, multicast, and IPv4 embedded in **NAT64 (`64:ff9b::/96`) / 6to4
(`2002::/16`)** wrappers. The plugin egress path shares this denylist, and so
do notification agents (v2.5), which also ignore any environment proxy (a
proxy would move the real dial outside the check).

**Accepted exceptions** (admin-configured destinations that legitimately live on
the LAN for a self-hosted deployment): OIDC/SAML metadata, LDAP, Sonarr/Radarr,
and S3/MinIO clients permit RFC1918 + loopback, and the HDHomeRun stream client
additionally permits link-local for tuner auto-config. In every case the
**cloud-metadata link-local range stays blocked** for the non-HDHomeRun paths,
so these cannot be used to reach `169.254.169.254`. The residual risk — a
compromised admin using the server to probe its own LAN, or a same-LAN attacker
spoofing an HDHomeRun — is accepted for the self-hosted threat model.

**Notification agents** follow the default policy unless an admin turns on
the per-agent **Allow private network** opt-in, which exists only for ntfy and
Gotify (a database CHECK refuses it for Discord and Telegram). With the
opt-in, delivery may also reach RFC1918, CGNAT and loopback addresses;
link-local stays blocked. Plain `http` is accepted only with the opt-in, and
then only to those private addresses — checked when the agent is saved and
again at every dial, so a token sent in cleartext never reaches a public
address, even if a LAN name later resolves to one. Without the opt-in, an
ntfy / Gotify server must use `https`.

## Post-quantum posture

What a large quantum computer would break, and where OnScreen stands
(2026-12). Operator-facing setup is in deployment.md ▸ Post-quantum TLS.

- **TLS key exchange: the "harvest now, decrypt later" risk.** Built-in
  HTTPS keeps Go's default key exchanges, which include the hybrid ML-KEM
  groups. `apiTLSConfig` (`cmd/server/system_settings.go`) must not set a
  classical-only `CurvePreferences`.
  `TestAPITLSConfig_NegotiatesPostQuantumKeyExchange` fails if it does, or if
  go.mod turns `tlsmlkem` off. Outbound connections (metadata providers,
  webhooks, SMTP, LDAP, OIDC, Postgres and Valkey over TLS) are Go clients
  with the same default, so they use it wherever the far end supports it.
  The desktop app's Rust HTTP client (ureq 3) uses rustls on aws-lc-rs
  (`clients/desktop/src-tauri/src/tls.rs`). ureq is built without a crypto
  provider of its own, so an agent that bypasses `tls::agent_builder()` has
  none and fails rather than going classical, and a test fails if one does.
  Reverse proxies and the TV and phone platforms' TLS are outside our
  control.
- **Symmetric cryptography: no change needed.** A quantum computer roughly
  halves symmetric strength (Grover), and every key here is 256-bit:
  - PASETO v4.local session tokens (XChaCha20 + BLAKE2b)
  - AES-256-GCM for secrets at rest
  - HMAC-SHA256 for segment tokens, webhook signatures and digest links
  - bcrypt for passwords

  Sessions use v4.local, not v4.public (Ed25519), so they carry no
  public-key signature to forge.
- **Signatures: waiting on the ecosystem.** TLS certificates (RSA, ECDSA),
  the SAML SP key (RSA-2048) and IdP-signed OIDC tokens can only be forged by
  a quantum computer that exists at the time, not after the fact. They move
  when CAs and identity providers support ML-DSA. Go 1.27 adds `crypto/mldsa`
  and ML-DSA in `crypto/x509` and `crypto/tls`; the server is on Go 1.26.
- **Linked servers: done.** Each server has a key that its peers pin in the TLS
  handshake: ML-DSA-65 for identity and hybrid ML-KEM for key agreement, with no
  classical fallback (docs/federation-design.md).

## Accepted residual risks (by design)

- **LAN discovery** (`:7368/udp`) answers any local-network prober with server
  name, machine-id, and version, unauthenticated. This is inherent to
  zero-config discovery; disable it (`DISCOVERY_ENABLED=false`) on untrusted
  networks.
- **LDAP `skip_tls_verify`** is an explicit admin opt-in for dev/self-signed
  directories. When enabled, the bind is exposed to a TLS MITM. Do not enable
  in production; documented in the Settings UI.
- **`SECRET_KEY` is returned to admins** by the worker-credentials reveal
  endpoint (needed to provision fleet workers). It is gated by step-up
  re-authentication (password + TOTP) and audit-logged, and its
  confidentiality then depends on transport security — **serve the API over
  TLS** anywhere this endpoint is reachable.
- **Session-epoch revocation fails open during a DB outage.** A just-revoked
  token can survive until the DB recovers or the token's ~1 h TTL elapses. This
  is deliberate — a transient DB blip must not log every user out. Deleted
  users still fail closed.
- **Refresh-token reuse has a 2-minute grace window.** A refresh token that
  comes back after it was already used normally ends every sign-in of the user
  (`auth.sessions_revoked`, reason `refresh_token_reuse`). Within 2 minutes of
  the use (`refreshReuseGrace`, measured from the session's `last_seen`, which
  the rotation stamps) it is only refused — 401, no tokens — and recorded as
  `auth.refresh_reuse_tolerated`, because there it is nearly always the user's
  own client racing itself or re-sending a refresh whose answer it lost. The
  cost: a thief presenting a stolen token within 2 minutes of the real
  client's refresh isn't punished with the wipe (but gets nothing), and if the
  thief refreshes first and the real client follows within 2 minutes, the
  real client is refused on that device while the thief's chain lives on
  until it expires or is revoked from the signed-in devices list. Auth0 and
  Okta offer the same refresh-token "reuse interval".
- **Live TV streaming is not gated by the content-rating ceiling** (channels
  carry no rating in the schema). Parental controls cover on-demand media only;
  a per-profile "no Live TV" switch is the planned follow-up.
- **An over-ceiling item answers 403 on its detail and stream routes** (item,
  children, direct stream, transcode start, playback decision, subtitle
  stream), while the newer ceiling checks (EXIF, lyrics, watch-status,
  subtitle search, artwork) answer 404 like an ACL miss. The 403 confirms that
  an item id exists to a capped profile; it is kept for client compatibility.
- **`TRUSTED_PROXIES` unset trusts private-range peers' forwarding headers.**
  This keeps the common LAN reverse-proxy setup working out of the box; on a
  network where untrusted hosts share the server's private range, set
  `TRUSTED_PROXIES` to the proxy's exact address.
- **With `TRUSTED_PROXIES` unset, private addresses in `X-Forwarded-For` are
  treated as proxy hops.** LAN clients behind a proxy that sends only
  `X-Forwarded-For` all resolve to the proxy's address and share its per-IP
  rate-limit bucket. Set `TRUSTED_PROXIES`, or have the proxy also send
  `X-Real-IP`.
- **The token pair is also returned in the JSON body** of login/refresh, not
  only as httpOnly cookies. Native and TV clients have no cookie jar and need
  it; the web client keeps it in memory only. CSP (nonce `script-src`) is the
  control against script running on the origin.
- **Download links carry a `?token=`**, because mobile download managers
  cannot send cookies. It is a file-bound stream token (`purpose=stream`,
  single `file_id`, session-epoch checked), never a general access token; the
  nginx sample strips query strings from access logs.
- **Single-device logout does not revoke HLS segment tokens**; segment tokens
  are revocable only per user, and revoking them would stop the user's other
  devices. Refresh-token theft, password change/reset, demotion and deletion do
  revoke them. Access, asset and stream tokens now carry their sign-in's id
  (`sid`), and the auth middleware's per-request epoch read also checks that
  the sign-in still exists (same query, primary pool), so signing one device
  out from the signed-in devices list kills that device's tokens on their next
  request without touching the others. A transcode already streaming to it runs
  on its segment token until the stream goes idle. Tokens minted before the
  `sid` claim existed, and PIN-switch tokens (no sign-in of their own), have
  only the epoch check and lapse at their own expiry.
- **The internet streaming limit trusts the same client address as the audit
  log.** Behind a trusted proxy that forwards no `X-Forwarded-For` /
  `X-Real-IP`, every client resolves to the proxy's private address and counts
  as local, so the limit doesn't apply. It is a bandwidth policy, not an access
  control: since v2.6 `/media/stream` refuses a video over it (409
  `TRANSCODE_REQUIRED`), but `/media/download` still serves the original file
  (see docs/capability-profiles.md §12).
- **The first-run setup gate trusts the peer address.** Behind Docker
  Desktop, rootless Podman, or docker-proxy on the IPv6 path, every client
  appears to come from the (private) bridge gateway, so an internet client can
  pass the local-peer check on a fresh, unconfigured install that is already
  published. Finish setup immediately after first start, and don't expose an
  unconfigured instance. A one-time setup token printed to the server log is
  the planned hardening.
- **`https://www.gstatic.com` is allowed on `script-src`/`frame-src`** for the
  Google Cast sender SDK. It is not narrowed to a path: the SDK loads further
  scripts from several gstatic paths, and a wrong path silently breaks Cast.
  The nonce-based `script-src` means an injected `<script>` still needs a
  gstatic-hosted gadget.
- **ABR rung children are not counted separately** against the per-user
  stream cap. Each parent session has a fixed ladder (`findRung` rejects
  unknown rungs) and forced restarts are rate-floored, so the worst case is
  cap × ladder size. ABR is off by default (`TRANSCODE_ABR=false`).
- **`/admin/debug/explain/{name}`** runs `EXPLAIN (ANALYZE)`, which *executes*
  the (allowlisted, parameterized) query. Admin-only.
- **Overlapping season requests can race.** The "no overlapping seasons"
  rule for TV requests is a pre-insert check in the request service; the
  unique index only covers movies and all-seasons show requests. Two
  concurrent requests from the same user for overlapping seasons can both be
  created. The cost is a duplicate row in the admin queue (or a redundant
  Sonarr monitor call), not an escalation.
- **Request quotas aren't atomic.** Usage is counted before the insert, so
  concurrent requests from one user can each see the same count and all be
  auto-approved past the limit. The 25-pending cap and the per-user request
  rate limit bound how far this can go.
- **The playback-stop block is keyed by client IP.** Devices of the same user
  behind one NAT that play the same item are blocked together for the
  2-minute window, and a client whose address changes (for example a phone
  switching networks) is not covered. Other items and other users are never
  affected.
- **SSE events cross instances only while Valkey is up.** The broker relays
  every event (including `playback.stop`) through the `notification:events`
  pub/sub channel, so a player connected to another API instance gets it.
  Pub/sub doesn't replay: an event published while Valkey is unreachable
  reaches only the publishing instance's viewers. The server-side stop block
  still applies on every instance through Valkey, and falls back to the
  instance that recorded it when Valkey is down.
- **First-run setup trusts the desktop app's webview origins.** While setup is
  open, `http(s)://tauri.localhost` and `tauri://localhost` pass the
  cross-origin refusal (item 22), because the desktop app runs setup from
  them. A website can't send those origins, but every Tauri app on the
  operator's machine shares them.
- **Without an admin-set stream limit, the transcode cap is per account.**
  Transcode start's built-in cap of 5 sessions counts the requesting account
  only, so each managed profile has its own 5. The admin-set concurrent-stream
  limit (item 24) is the household-wide control.
- **The per-account profile cap is counted, then inserted,** so two concurrent
  creates can end one over 20.
- **A storage path mapping's From may be a folder above a library root**
  (item 23), so it also rewrites other server-recorded paths under it. Only
  folder-to-folder rewrites are possible: a rewritten path keeps its relative
  part, so a mapping can reach only files whose path below To matches a path
  the database recorded below From.

- **RTMP pre-authorization slots can be held.** An attacker with 8 or more
  source addresses can fill all 64 unauthorized RTMP slots, refreshing them
  every 15 s, and keep broadcasters out while it does. Behind a TCP proxy
  every peer shares the proxy's address and so the 8-per-address cap
  (harmless in practice: publishers authenticate in under a second).
  Firewall 1935 to known broadcaster addresses if that matters. The
  4096-entry AMF0 cap also applies after authorization; ffmpeg and OBS stay
  well under it.
- **There is no per-user cap on concurrent media responses.** A client
  that opens many Range requests and stops reading holds each until the
  10-minute idle deadline closes it. A reverse proxy's own idle timeout
  closes them sooner.
- **Subtitle shift slots can be held.** Four slow clients can hold the 4
  slots for shifting a cached track over 1 MiB until the WriteTimeout. Only
  offset requests for such tracks wait.
- **The account-wide sign-in cap can still refuse an unknown network.**
  While an attacker holds it, the owner is refused from a network that never
  signed in to the account; an attacker on the owner's own /24 or /48 is
  exempt too, bounded only by the per-source cap.
- **`TOTP_LOCKED` tells someone who has the password that the daily cap is
  reached.** That is intended: they already passed the password. A step-up
  past the cap reads as `REAUTH_FAILED` ("incorrect password or code").
- **Turning 2FA off has only the 15-minute cap.** `POST /auth/totp/disable`
  needs a session and a code, and its cap re-arms, so a stolen session
  alone can try about 960 codes a day to turn 2FA off. It stays off the
  daily budget on purpose: otherwise a stolen session could spend that
  budget and lock the owner's authenticator sign-in.
- **A pair poll racing a reuse burn** within milliseconds can leave the new
  device session alive. `/auth/pair/pending` allows 10 lookups a minute on
  top of the claim's 10, so a session can probe about 20 PINs a minute.
- **The backup ticket appears in the request URL** and may reach access
  logs. It is single-use, valid 60 s and useless without that admin's
  session.
- **An unrestricted viewer's object-storage stream outlives an admin
  stop.** Their presigned URL stays valid for the runtime plus 2 h, so an
  admin stop, sign-out or demotion doesn't end a direct play already in
  progress until it expires (the web player honours the stop event).
  Restricted viewers are proxied and re-checked on every request.
- **Planted links to media are still served.** A link in a library folder
  to probe-able media elsewhere (any audio or video the server account can
  read) is indexed and served to that library's viewers, and a real image
  linked from outside is served re-encoded. In a book library, the same goes
  for an EPUB and for any ZIP or RAR archive with an image in it, which
  can't be told from a comic. Planting one needs write access
  to a library folder. Windows junctions aren't resolved by `EvalSymlinks`,
  so the link checks treat one as part of the library (creating one needs
  local access), and hard links look like ordinary files. A scan-time race
  can still pair one file's probe with another's hash (a link flipped
  between the scan's hash read and its ffprobe). Off Linux a link's own
  timestamps can be backdated, so a swapped link can stay fast-skipped; the
  serve check then refuses it (404, not exposure) until its row is processed
  again. Only the last path element is checked at serve time: a directory
  inside a library swapped for a link after the scan reaches a file only if
  it has the indexed file's name.
- **Legacy (unbound) TOTP, webhook and ListenBrainz values still open.**
  Rows written before binding are accepted until the next start re-seals
  them, so someone who can write the database can plant an old no-AAD
  ciphertext from a backup into one of those columns. None of the three
  echoes its plaintext, and the settings oracle is closed.
- **DVR job takeover trusts the recording's file path.** A server taking
  over a post-process job whose owner is gone checks that
  `recordings.file_path` exists on its disk; the path comes from the
  server's own `CACHE_PATH`, never from users. Replicas sharing one
  `NODE_ID` can claim each other's jobs and fail them with "file missing".

## Operator checklist

- [ ] Leave `RTMP_ENABLED` off (and port 1935 unpublished) unless you
      broadcast into Live TV.
- [ ] Serve the API over TLS (reverse proxy or built-in `TLS_CERT_FILE`/`TLS_KEY_FILE`).
- [ ] Rotate `SECRET_KEY` (`cmd/rotate-key`) if it was ever a placeholder or the
      old `make dev` default — the server now refuses to boot with either.
      If the old key may have leaked, pass `-revoke-sessions` (sign-ins and
      API keys are unkeyed hashes and otherwise survive the rotation), then
      review the audit log for accounts, admins, plugins, webhooks and
      invites made with it (`docs/key-rotation.md`).
- [ ] Behind HAProxy or another proxy that doesn't set `X-Real-IP`, overwrite
      it (`http-request set-header X-Real-IP %[src]`).
- [ ] Keep `METRICS_ADDR` on loopback or firewall `:7071`.
- [ ] Set the same `SECRET_KEY` on every fleet worker; never use a dev placeholder.
- [ ] Use a TLS SMTP relay (port 465 or STARTTLS); cleartext to a remote relay is refused.
- [ ] Disable LAN discovery on untrusted segments.
- [ ] Before turning on Remote access ▸ "Map a port on my router
      automatically": serve HTTPS, turn on two-factor sign-in for every admin,
      and test from outside your network. Prefer a VPN (Tailscale, WireGuard)
      when you don't need the server open to the internet.
- [ ] Send a linked-server invite only in a message the other admin alone can
      read, and compare fingerprints before approving.
- [ ] Share libraries only with an admin you trust: they decide who sees them
      on their server.
- [ ] Leave LDAP `skip_tls_verify` off in production.
- [ ] Turn on a notification agent's "Allow private network" only for a
      self-hosted ntfy / Gotify on your LAN.
- [ ] Set a strong `DB_PASS` (compose files refuse to start without one).
- [ ] Docker install from before v3.3: stop the database role being a superuser
      ([how](deployment.md#run-as-an-ordinary-database-role)); the server logs a
      warning at startup until you do.
- [ ] Behind a reverse proxy, confirm it forwards `X-Forwarded-For`/`-Proto` on
      every route (the first-run setup gate and rate limits depend on it); set
      `TRUSTED_PROXIES` to the proxy's address when you know it.
- [ ] Windows: install under `%ProgramFiles%` (or re-run `install-service.ps1`
      so the folder ACL is reset); keep `.env` admin-only.
