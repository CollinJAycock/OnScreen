# OnScreen API error codes

All error responses use the same envelope:

```json
{ "error": { "code": "...", "message": "...", "request_id": "..." } }
```

Clients should branch on `code`, not HTTP status — the same HTTP status may
carry multiple codes, and `message` is human text that may change across
releases.

## Generic (any endpoint may emit)

| Code | HTTP | Meaning |
|---|---|---|
| `BAD_REQUEST` | 400 | Malformed input. `message` carries specifics. |
| `VALIDATION` | 422 | Parsed OK, failed domain validation. |
| `UNAUTHORIZED` | 401 | No or invalid credentials. |
| `FORBIDDEN` | 403 | Authenticated but not permitted. |
| `NOT_FOUND` | 404 | Resource doesn't exist (or obfuscated: not owned). |
| `RATE_LIMITED` | 429 | Exceeded per-key rate limit. `Retry-After` header set. |
| `INTERNAL` | 500 | Unexpected server-side failure. |
| `RATE_LIMITER_UNAVAILABLE` | 503 | Rate limiter backend (Valkey) unreachable. |
| `AUTH_COOKIE_CONFLICT` | 400 | The request carried an OnScreen sign-in cookie (`onscreen_at`, or `onscreen_rt` on `POST /auth/refresh`) twice: another app on the same host (another port) or a sibling domain set one. Neither is read. Every authenticated request (and `POST /auth/refresh`) gets this answer until the user clears the site's cookies; routes that don't need a sign-in ignore the cookie instead. Clients must not retry: the web client signs the tab out on this answer from any request, and its sign-in page says to clear the cookies. `POST /auth/logout` still revokes every copy it was sent. |

## Setup + CSRF

| Code | HTTP | Meaning |
|---|---|---|
| `SETUP_LOCAL_HOST_ONLY` | 403 | `POST /auth/register` on a server with no users yet, from a local client but through a `Host` that isn't an IP address, `localhost`, a single-label name or a local-only suffix (`.local`, `.localhost`, `.home.arpa`, `.internal`, `.lan`, `.home`). Guards first-run setup against DNS rebinding. Open setup via the server's IP once, or set `ALLOW_PUBLIC_SETUP=true`. |
| `SETUP_CROSS_ORIGIN` | 403 | `POST /auth/register` on a server with no users yet, from a page on another origin: the browser sent `Sec-Fetch-Site: same-site` / `cross-site`, or an `Origin` other than the server's own (`null` and `file://` included). Applies with `ALLOW_PUBLIC_SETUP` too. Complete setup from the server's own setup page (or the desktop app). |
| `CSRF_BLOCKED` | 403 | A state-changing request authenticated by the browser cookie (no `Authorization: Bearer`) came from another origin (`Sec-Fetch-Site: same-site` / `cross-site`, or a foreign `Origin` not in the CORS allow-list). Also returned for a cross-origin, non-JSON body posted to a sign-in path (login, LDAP login, TOTP verify, token refresh, register, invite accept), and for `GET /fs/browse` (the admin folder picker) authenticated by the cookie when the browser marks it `Sec-Fetch-Site: same-site` / `cross-site`, a link or navigation from another site: browsing opens the path, and on Windows a network path makes the server sign in to that host. A `GET /fs/browse` with `Authorization: Bearer` or an API key, or with `Sec-Fetch-Site` `same-origin`, `none` or absent, is not affected. Written by middleware before the handler runs, so this envelope has no `request_id`. |

## API keys

| Code | HTTP | Meaning |
|---|---|---|
| `API_KEY_NOT_ALLOWED` | 403 | The request was made with a personal API key on an endpoint keys can't use, even an admin's: signing in and session refresh, 2FA, PINs and profiles, device and key management, pairing, user administration, invites, data export, server settings, backups, and creating, changing or running a scheduled task (`POST /admin/tasks`, `PATCH /admin/tasks/{id}`, `POST /admin/tasks/{id}/run`; a `backup_database` task writes the same dump `/admin/backup` refuses a key). Listing tasks and their runs still works. Use a signed-in session. Full list: [api-keys.md](api-keys.md). |
| `API_KEY_READ_ONLY` | 403 | A `read_only` key made a request other than `GET` or `HEAD`. |

## Your account

| Code | HTTP | Meaning |
|---|---|---|
| `INVALID_CREDENTIALS` | 403 | `PUT /users/me/password`: the current password is wrong. Five wrong tries in 15 minutes lock the change out (`RATE_LIMITED`, 429). `POST /auth/pin-switch`: the PIN is wrong, with the same limit for each caller and profile. |
| `NO_LOCAL_PASSWORD` | 409 | `PUT /users/me/password` on an account with no OnScreen password: it signs in through single sign-on or LDAP, or it's a managed profile. Change the password with the identity provider. |
| `PIN_SESSION_FORBIDDEN` | 403 | A session reached by switching profile with a PIN tried to change a PIN or password, create a profile or an API key, set up two-factor auth or delete the account. Sign in with the account password first. |
| `PASSWORD_REQUIRED` | 400 | `POST /auth/totp/setup` without `{"password"}`: two-factor enrolment takes the account's current password. Not counted as a failed attempt. |
| `REAUTH_FAILED` | 403 | A step-up check failed: the current password (or, where 2FA is on, the code) was wrong; or the per-user step-up limit (10 misses per 15 minutes, shared with 2FA disable) was hit; or, after the right password, the account's daily 2FA budget is spent (see `TOTP_LOCKED`) and the code was an authenticator code (a recovery code still passes); or, after the right password, the server can't check authenticator codes for the account (see `TOTP_SECRET_UNREADABLE`; a recovery code still passes). Returned by `POST /auth/totp/setup`, `POST /users/{id}/totp/reset`, `POST /admin/backup/ticket`, `POST /settings/worker-credentials` and backup restore. |
| `TOTP_LOCKED` | 401 | `POST /auth/totp/verify` (the second step of a password sign-in) after 30 wrong codes for the account with no day-long pause between them, counting authenticator and recovery codes, at sign-in and in step-up checks (after the right password; see `REAUTH_FAILED`), but not 2FA disable: authenticator codes, the right one included, are refused until a day passes without a miss. A recovery code still signs in, and an admin can reset the account's two-factor sign-in (`POST /users/{id}/totp/reset`). Returned only with a valid sign-in challenge, i.e. after the right password; any other refusal of the second step is `UNAUTHORIZED` or `TOTP_SECRET_UNREADABLE`. |
| `TOTP_SECRET_UNREADABLE` | 401, 400 | The code was an authenticator code (six digits), and the server can't check any for this account, the right one included: the stored secret doesn't open with its `SECRET_KEY`, because the key was changed without `rotate-key` or the database came from a server with another one ([key-rotation.md](../key-rotation.md#if-the-key-was-changed-without-rotate-key)). A recovery code still works, and an admin can reset the account's two-factor sign-in (`POST /users/{id}/totp/reset`). 401 from `POST /auth/totp/verify`, only with a valid sign-in challenge; 400 from `POST /auth/totp/disable`. Not counted as a wrong code. Anything else is taken for a recovery code, and a wrong one gets `UNAUTHORIZED` or `TOTP_BAD_CODE` as usual. |
| `TOTP_RESET_SELF` | 400 | `POST /users/{id}/totp/reset` on the caller's own account. Turn your own 2FA off with a code (`POST /auth/totp/disable`). |
| `PROFILE_LIMIT` | 409 | `POST /profiles`: the account already owns 20 managed profiles. |
| `PATH_MAPPING_INVALID` | 422 | `PUT /settings/storage`: a multi-site path mapping isn't folder-to-folder, isn't absolute, contains `..`, maps from the filesystem root, or maps from a path that isn't a library folder (or a folder inside or above one). The message names the mapping; nothing is saved. |
| `SETTINGS_CHANGED` | 409 | `PATCH /settings`, `PUT /settings/storage`: the request was made from something else than what is stored now, because the server got another `SECRET_KEY` (or its old one back) since the settings were read, or somebody else entered or removed one. Or it brings `****` for a secret that can't be read. Saving would overwrite what is stored. Nothing was written: get the settings again first. |

## Device pairing

| Code | HTTP | Meaning |
|---|---|---|
| `PAIR_BUSY` | 503 | `POST /auth/pair/code`: no PIN could be reserved (the 10⁶-PIN space is nearly full), or the server-wide budget of outstanding codes is spent and this would be the 4th or later code in 10 minutes for the caller's network (IPv4 address or IPv6 /64); a network asking for one of its first 3 still gets one. Past the per-network caps (20 codes per address or /64 and 60 per IPv6 /48, per 10 minutes) the answer is `RATE_LIMITED` (429, `Retry-After` set). Try again in a few minutes. |
| `PAIR_EXPIRED` | 410 | `GET /auth/pair/poll`: the code expired or its tokens were already collected, or the sign-in that claimed it has since been signed out or revoked (the refresh-token theft response included), so the device gets no session. `POST /auth/pair/claim`: the code expired. The device requests a new code. |
| `PAIR_INVALID` | 404 | `POST /auth/pair/claim`: no live code has that PIN. |
| `PAIR_USED` | 409 | `POST /auth/pair/claim`: the code was already claimed. |
| `PAIR_SWITCHED` | 403 | `POST /auth/pair/claim` from a session reached by switching profile with a PIN: such a session can't authorise a device. |

## Live TV / DVR

| Code | HTTP | Meaning |
|---|---|---|
| `LIVE_TV_NOT_CONFIGURED` | 503 | Server has Live TV subsystem disabled. |
| `ALL_TUNERS_BUSY` | 503 | No tune slots free on any configured tuner. |
| `STREAM_NOT_READY` | 504 | Tuner didn't produce a playlist in time. |
| `EPG_REFRESH_FAILED` | 503 | Upstream XMLTV/Schedules Direct fetch or parse failed. |
| `DVR_NOT_CONFIGURED` | 503 | DVR service not wired or disabled. |
| `POSTPROCESS_BUSY` | 409 | A post-processing or commercial-detection job for this recording is already queued or running. |

## Photos + media

| Code | HTTP | Meaning |
|---|---|---|
| `IMAGE_SERVER_UNAVAILABLE` | 503 | On-demand image resizer not configured. |
| `SUBTITLE_PREPARING` | 500 | `GET /media/subtitles/{fileId}/{streamIndex}`: extracting the embedded track failed (the name predates this meaning); a retry runs the extraction again. Servers up to v3.0.0 answered 504. |
| `SUBTITLE_TOO_LARGE` | 422 | `GET /media/subtitles/{fileId}/{streamIndex}`: the embedded track converts to more than 32 MiB of WebVTT, so the server won't extract, cache or serve it. Real tracks are far smaller; the file is malformed or hostile. Don't retry: with the subtitle cache in use the refusal is remembered and answered at once. (With no cache directory and no offset the track is streamed as it converts and is cut off at the limit instead.) |
| `SUBTITLE_PROVIDER_ERROR` | 503 | Subtitle search or download: OpenSubtitles couldn't be reached or failed. |

## Backup / restore

| Code | HTTP | Meaning |
|---|---|---|
| `DUMP_NEWER_THAN_SERVER` | 409 | Dump file's schema is newer than the running binary. Client can retry with `?force=true`. |
| `BACKUP_UNREADABLE` | 422 | `POST /admin/restore`: the file can't be read to its end, isn't an OnScreen backup, or was written by a newer `pg_dump` than the server's `pg_restore` can read (`message` says so). As with every error of a restore except `RESTORE_UNKNOWN`, nothing was changed. |
| `BACKUP_NO_ADMIN` | 422 | `POST /admin/restore`: the backup has no administrator account, so nobody could manage the server afterwards. |
| `RESTORE_RUNNING` | 409 | `POST /admin/restore` while another restore of the same database, or its migrations, isn't done. The server answers nothing during a restore, so a second one may have to wait for this answer, and goes ahead if the first is done by then. |
| `DATABASE_BUSY` | 503 | `POST /admin/restore`: something kept using the tables for about two minutes (a long backup, for example). Try again later. |
| `RESTORE_FAILED` | 500 | `POST /admin/restore`: the database refused the backup. `message` says why, or that the server's log does. |
| `RESTORE_UNKNOWN` | 500 | `POST /admin/restore`: the connection to the database broke while the restore was being committed, so it may or may not have taken effect. Restoring again is safe. |
| `PG_RESTORE_UNAVAILABLE` | 503 | `POST /admin/restore`: `pg_restore` isn't installed on the server. |
| `BACKUP_TICKET_REQUIRED` | 403 | `GET /admin/backup` without a live ticket from `POST /admin/backup/ticket` (the password step-up). Tickets last one minute, work once, and only for the admin who earned them. |
| `NOT_CONFIGURED` | 501 | `POST /admin/backup/ticket` (and `POST /settings/worker-credentials`) on a server wired without the password step-up check. A production build refuses to start that way, so this is a test or embedding setup: the action is refused rather than allowed with no step-up. |
| `VALIDATION` | 422 | `POST /admin/tasks` or `PATCH /admin/tasks/{id}` (when it changes the config or type) for a `backup_database` task whose `output_dir` is refused: not absolute, or a network share (`\\nas\backups`, `//nas/backups`) or `\\?\` / `\\.\` / `\??\` device path that the server's `BACKUP_ALLOWED_DIRS` doesn't list. `message` says which; nothing is saved. A task saved before this check fails its runs with the same reason until its directory is changed or allowed. |

## Transcode

| Code | HTTP | Meaning |
|---|---|---|
| `SOURCE_MISSING` | 422 | The source file's path doesn't resolve on disk. Typical causes: media drive unmounted, file deleted/moved since the last scan, network share offline. Re-scan the library to clear stale rows. With object storage, `POST /items/{id}/transcode` and `POST /items/{id}/playback-decision` also give it when the source object (or any part of a stacked movie) is gone from the bucket: both read the object first to check it isn't a playlist. |
| `SOURCE_UNREADABLE` | 422 | ffprobe pre-flight failed within the 5 s budget — the container is corrupt, the file is zero-length, or the header references streams the demuxer can't parse. Re-encode or replace the file. Surfaces a friendly error in the player instead of the historical 60 s "spinner forever" while ffmpeg hung on the bad input. |
| `TOO_MANY_SESSIONS` | 429 | Per-user concurrent session cap reached (default 5). Stop one of the user's existing sessions before starting another. |
| `FILE_DAMAGED` | 422 | `POST /items/{id}/transcode` on a file the opt-in `integrity_probe` task marked damaged (its stream fails software decode partway through even though the header parses), and a direct play of it (`GET /media/stream/{id}`). The playback-decision endpoint gives the same file a "damaged" verdict. Replace the file and re-scan. An optimized version (`GET /media/optimized/{id}`) has no integrity verdict of its own and never gets this code. |
| `TRANSCODE_REQUIRED` | 409 | A direct play the play decision would convert for this viewer on any device: over the internet streaming limit from outside the home network, or over the viewer's quality profile (video bitrate or resolution). Returned by `GET /media/stream/{id}` and, judged on the version's own bitrate and picture size, `GET /media/optimized/{id}` (the item's `optimized_versions` list only the versions the viewer may play from that address, so a client normally never meets it there). Play through `POST /items/{id}/transcode` instead. Audio-only files and books are never refused. |
| `UNSUPPORTED_CONTAINER` | 415 | The file isn't a playable media container — typically an HLS/M3U playlist or other reference file in place of real media. Returned by `POST /items/{id}/transcode` and `POST /items/{id}/playback-decision`, before ffprobe or ffmpeg ever opens the file. |
| `service_unavailable` | 503 | With object storage, `POST /items/{id}/transcode` and `POST /items/{id}/playback-decision` could not read the source object (two tries) to check it isn't a playlist before a worker opens its URL, so they refuse rather than play an unchecked source. Transient (bucket unreachable, connection reset): retry. A source object that is gone gives `SOURCE_MISSING`, a playlist `UNSUPPORTED_CONTAINER`. The code is lower-case for historical reasons (`respond.ServiceUnavailable`, which other endpoints use for their own outages too). |
| `INVALID_SUBTITLE_STREAM` | 400 | `burn_subtitle_stream_index` on `POST /items/{id}/transcode` isn't one of the file's `subtitle_streams[].index`. |
| `SUBTITLE_NOT_IMAGE` | 400 | `burn_subtitle_stream_index` names a text subtitle track. Only picture tracks (PGS, VobSub, DVB, XSUB) are burned in; the player renders text tracks itself. |
| `BURN_IN_UNSUPPORTED` | 400 | A burn-in was asked for on a movie stored in several parts (cd1 + cd2), which has no single subtitle stream to paint. |
| `BURN_IN_UNAVAILABLE` | 503 | A burn-in was asked for, but no transcode worker advertises the `burn_in_subtitles` feature (every worker is an older build). Update the workers. |

All four burn-in refusals are given before the caller's current session for
the item is replaced, so the stream they're watching keeps playing.

Generic codes (`INTERNAL` / `NOT_FOUND` / `FORBIDDEN`) still cover the rest of
the transcode surface; when adding new specific failure modes (codec rejection,
encoder unavailable, supersede chain), introduce a new stable code rather than
reusing a generic one.

## Now Playing (admin stop)

| Code | HTTP | Meaning |
|---|---|---|
| `PLAYBACK_STOPPED` | 403 | An admin stopped this stream from Now Playing. For 2 minutes the same user, item and client IP get this on direct-play byte requests (`/media/stream/{id}`, `/media/download/{id}`), `POST /items/{id}/transcode` and `playing` progress reports. `message` carries the admin's note when one was given. The user's other devices and other titles aren't affected. |
| `STOP_UNSUPPORTED` | 409 | `POST /sessions/{id}/stop` on a Now Playing card the server can't tie to one viewer (`can_stop: false`: a direct play recorded without a user or item). The card drops out of Now Playing within a minute. |

## Problem reports + re-grab

| Code | HTTP | Meaning |
|---|---|---|
| `ALREADY_REPORTED` | 409 | `POST /items/{id}/issues`: the caller already has an open report of this kind for this item. |
| `TOO_MANY_OPEN_ISSUES` | 429 | `POST /items/{id}/issues`: a non-admin caller already has 10 open reports. |
| `NOT_OPEN` | 409 | `PATCH /admin/issues/{id}` closing a report that is already closed. |
| `NOT_MANAGED` | 409 | `POST /admin/items/{id}/regrab`: no enabled Radarr / Sonarr instance is configured, or none of them manages this title. |
| `ARR_UNAVAILABLE` | 503 | `POST /admin/items/{id}/regrab`: the instance that manages the title failed the re-grab, or an instance couldn't be reached while looking for the title. Details go to the server log. |

## Requests

| Code | HTTP | Meaning |
|---|---|---|
| `REQUESTS_DISABLED` | 403 | An admin turned off requesting for this account (`can_request = false`). Returned by `POST /requests` and `GET /discover/search`; never for an admin. |
| `TMDB_LOOKUP_FAILED` | 503 | `GET /discover/tv/{tmdb_id}/seasons`: TMDB couldn't be reached or failed. |
| `TOO_MANY_PENDING_REQUESTS` | 429 | `POST /requests`: the caller already has 25 pending requests. Separate from the per-user quota. |

## Collections

| Code | HTTP | Meaning |
|---|---|---|
| `MANAGED_COLLECTION` | 409 | Update, delete, add-item or remove-item on a franchise collection. Its name and members are rebuilt from TMDB on every sync, so edits are refused. |

## Scrobbling

| Code | HTTP | Meaning |
|---|---|---|
| `SCROBBLE_NOT_CONFIGURED` | 409 | Last.fm / Trakt link attempted, but the admin hasn't entered that service's API credentials. |
| `SCROBBLE_APP_REJECTED` | 503 | Last.fm / Trakt turned down the server's API credentials (wrong key or secret, unknown client); an admin fixes them in Settings. |
| `SCROBBLE_UPSTREAM` | 503 | Last.fm / Trakt couldn't be reached, or answered unexpectedly, during a link. |

## Audiobooks

| Code | HTTP | Meaning |
|---|---|---|
| `BOOKMARK_LIMIT` | 409 | The caller already has 1000 bookmarks in this book. |

## Contract guarantees

1. **Codes are stable.** Once shipped, a code never changes meaning. Renames
   require a parallel introduction period with both codes returned.
2. **Codes are uppercase snake_case.** Never kebab-case, never spaces.
3. **`message` is mutable.** It's aimed at humans debugging; don't parse it.
4. **`request_id` is present on every error.** Copy it into bug reports —
   it maps to a server log line via the `request_id` slog field.

## Adding a new code

When introducing a new stable error code:

1. Use `respond.Error(w, r, STATUS, "YOUR_CODE", message)` at the emission site.
2. Add a row to this doc in the appropriate section.
3. Don't reuse a generic code — be specific even for low-volume paths.
4. An outside service failing (TMDB, a feed, an *arr, LDAP…) answers **503**,
   the server's own failure 500 — never 502 or 504, whose body Cloudflare
   replaces with its HTML page ([cloudflare-5xx.md](../cloudflare-5xx.md)).
   `TestNoGatewayStatusesOnJSONErrors` enforces it.

## Outposts

| Code | HTTP | Meaning |
|---|---|---|
| `NOT_KEPT` | 409 | On an outpost that can't reach its main server: the title or file isn't on its disk. |
| `LINK_OFFLINE` | 503 | The title is on a linked server, or on the outpost's main server, which can't be reached right now. |
| `LINK_BUSY` | 429 | As many are watching from that server as its admin allows (2 at a time unless changed), or as many conversions are running there as it allows or can run. |
| `LINK_TOO_SLOW` | 409 | The connection to the linked server is too slow for the original, and its admin doesn't let this library be converted for others. |
| `TOO_SLOW` | 409 | On an outpost: the video would have to be converted for this device, the box measured that it can't do that fast enough, and its main server can't be reached. |
| `OUTPOST_LOCKED` | 409 | It hasn't reached its main server for longer than the admin allows (60 days unless changed). It opens again once it's connected. |
| `OUTPOST_OFFLINE` | 409 / 503 | The main server is needed for this, and can't be reached. 409 for pins, 503 for signing in. |
| `ON_MAIN_SERVER` | 409 | Accounts, passwords and the like are changed on the main server. |
| `NOT_CARETAKER` | 403 | Only the account that looks after the outpost can change its settings. |
| `TOO_MANY_PINS` | 409 | At most 500 for each person and outpost. |

## Podcast subscriptions (admin)

| Code | HTTP | Meaning |
|---|---|---|
| `ALREADY_SUBSCRIBED` | 409 | `POST /admin/podcast-feeds` for a feed URL the library already follows. |
| `FEED_UNAVAILABLE` | 503 | The feed couldn't be fetched or read. `message` says why: the HTTP status the feed answered, a timeout, an address on a private or local network (feeds are fetched through the SSRF guard), or a document that isn't an RSS podcast feed. A failed refresh also records it as the feed's `last_error`. |
| `EPISODE_STATE` | 409 | `POST /admin/podcast-episodes/{id}/download` on an episode already downloading or downloaded, or `DELETE` on one that isn't downloaded. |

## Imports from Plex / Jellyfin / Emby (admin)

| Code | HTTP | Meaning |
|---|---|---|
| `IMPORT_SOURCE_UNAUTHORIZED` | 422 | The source server refused the token: a wrong or revoked key, or (Plex) a token that isn't the server owner's. |
| `IMPORT_SOURCE_UNAVAILABLE` | 503 | The source server couldn't be reached or didn't answer as expected. `message` says why: a refused or timed-out connection, a link-local address (refused, like the cloud metadata range), an HTTP status, or a reply that isn't the chosen server type's API. |
| `IMPORT_RUNNING` | 409 | `POST /admin/imports` while another import is running. One runs at a time. |
| `IMPORT_NOT_RUNNING` | 409 | `POST /admin/imports/{id}/cancel` for an import that has finished, or that runs on another server node. |
