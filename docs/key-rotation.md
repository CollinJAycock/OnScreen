# Rotating `SECRET_KEY`

`SECRET_KEY` does double duty: it signs PASETO access tokens / HLS segment
tokens **and** it's the AES-256-GCM key for the secrets OnScreen stores at rest:

- secret-bearing **server settings** — TMDB / TVDB / arr / OpenSubtitles API
  keys, OIDC / SAML / LDAP / SMTP configs, object-storage credentials, and the
  uploaded TLS private key (stored with an `encv2:` prefix in `server_settings`;
  legacy `encv1:` rows are still read and are upgraded on rotation);
- **webhook signing secrets** (`webhook_endpoints.secret`), per-user **TOTP
  secrets** (`users.totp_secret`) and per-user **ListenBrainz scrobble
  tokens** (`user_scrobble.listenbrainz_token`), stored with an `aad1:`
  prefix and bound to their column and row. Unprefixed rows from older
  versions (no associated data) still open; the server re-seals them at
  startup, and `rotate-key` writes every row it touches in the bound form;
- per-user **Last.fm and Trakt scrobble credentials**
  (`user_scrobble.lastfm_session_key`, `trakt_access_token`,
  `trakt_refresh_token`), each bound to its column and user, so a ciphertext
  moved to another row fails to decrypt. The operator's Last.fm / Trakt API
  credentials live in `server_settings` with the other secrets;
- per-service **Radarr / Sonarr API keys** (`arr_services.api_key`, stored with
  an `arrenc1:` prefix and bound to the row id, so a ciphertext moved between
  service rows fails to decrypt rather than silently working).

  Rows written before this column was encrypted are plain text with no prefix.
  They keep working — the read path passes an unprefixed value straight
  through — and a `rotate-key` run seals them, so rotation doubles as the
  one-time migration. There is no separate schema change to apply.
- **notification agent credentials** (`notification_agents.secret` — Discord
  webhook URLs, Telegram bot tokens, ntfy / Gotify tokens), also bound to the
  row id.

So you can't just swap `SECRET_KEY` and restart — the new key can't decrypt the
old ciphertext, webhook delivery refuses to send unsigned, and 2FA logins break.
Use the `rotate-key` tool to re-encrypt everything old-key → new-key first.

## Procedure

1. **Generate the new key:**

   ```sh
   openssl rand -hex 32
   ```

2. **Dry run** (reads only — reports what it would change, commits nothing):

   ```sh
   OLD_SECRET_KEY=<current> SECRET_KEY=<new> DATABASE_URL=<dsn> \
     go run ./cmd/rotate-key
   ```

   Expect a per-table summary like `rotated=3 skipped=0`. If everything shows
   `rotated=0 skipped=N`, `OLD_SECRET_KEY` isn't the key currently in use —
   stop and fix it before applying.

3. **Apply** (single transaction; rolls back on any error):

   ```sh
   OLD_SECRET_KEY=<current> SECRET_KEY=<new> DATABASE_URL=<dsn> \
     go run ./cmd/rotate-key -apply
   ```

   If the old key **leaked** (a placeholder or default key, an exposed `.env`,
   a compromised host), add `-revoke-sessions`; see
   [If the old key leaked](#if-the-old-key-leaked):

   ```sh
   OLD_SECRET_KEY=<current> SECRET_KEY=<new> DATABASE_URL=<dsn> \
     go run ./cmd/rotate-key -apply -revoke-sessions
   ```

4. **Restart** every server and worker with the **new** `SECRET_KEY`.

Run steps 3–4 in a maintenance window with the server stopped (or briefly
after) — it avoids a race where the running server re-encrypts a setting with
the old key between the dry run and the apply.

## After rotation

- **Access, asset and stream tokens signed by the old key stop validating.**
  Apps refresh them silently; a player holding a 24-hour stream token may need
  to restart playback.
- **Sign-ins and API keys survive a plain rotation.** Refresh tokens and
  personal API keys are stored as SHA-256 hashes and don't depend on
  `SECRET_KEY`, so every device stays signed in (its next refresh mints tokens
  under the new key) and every API key keeps working. Users are **not** signed
  out unless you pass `-revoke-sessions`.
- **In-flight HLS streams reconnect** — segment tokens were signed by the old
  key.
- Values the old key can't decrypt are **left untouched and reported as
  skipped** — the tool never clobbers data, so a wrong `OLD_SECRET_KEY` is safe
  (it just rotates nothing).

## If the old key leaked

Whoever holds `SECRET_KEY` can forge an access token for any user, admins
included, and use it to mint credentials that a new key does not touch: a
personal API key, a refresh session (for example by claiming a device pairing
code), an invite. A plain rotation leaves all of those working.

`-revoke-sessions` ends the two that are credentials in their own right, in the
same transaction as the re-encryption: it **deletes every sign-in (refresh
session) and every personal API key, and bumps every user's session epoch**.
Everyone signs in again on every device, and every integration (Home
Assistant, Kometa, scripts) needs a new API key. That is why it is opt-in, not
the default. A dry run with the flag reports how many it would remove.

Rotation can't undo what was done with the key. Before reopening the server,
review the audit log (Settings ▸ Audit Log) back to when the key could have
leaked, and check by hand:

- the user list: unknown accounts, unexpected admins, changed emails;
- plugins, webhooks and notification agents (where data could be sent out);
- pending invites, and server settings such as SSO, storage and the public
  URL;
- library paths and scheduled tasks.

## Encryption envelope (`encv1:` vs `encv2:`)

`server_settings` values carry a version prefix:

- **`encv2:`** — current. AES-256-GCM with the **settings key name as associated
  data**, so a ciphertext only decrypts in the row it was written for. Moving
  one to another row makes it undecryptable instead of a working copy of the
  secret.
- **`encv1:`** — legacy, sealed with no associated data. Still read normally, so
  upgrading the binary never strands an existing row.

A `v1` row upgrades to `v2` the next time it is written — either by re-saving
the setting in the admin UI, or by running `rotate-key`, which rewrites every
row it touches in the current format. Rotating to the *same* key is therefore a
safe way to upgrade the whole table:

```sh
OLD_SECRET_KEY=<current> SECRET_KEY=<current> DATABASE_URL=<dsn>   go run ./cmd/rotate-key -apply
```

## What it does NOT touch

Node/site-local config (`node_settings`), connection strings, and other
non-credential operational data are plaintext by design and unaffected.
Password hashes aren't `SECRET_KEY`-encrypted and survive rotation. Refresh
tokens (sign-ins) and API keys survive it too, unless you pass
`-revoke-sessions`.
