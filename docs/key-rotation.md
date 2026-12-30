# Rotating `SECRET_KEY`

`SECRET_KEY` does double duty: it protects the PASETO access, asset and stream
tokens **and** it's the AES-256-GCM key for the secrets OnScreen stores at rest:

- secret-bearing **server settings** — TMDB / TVDB / OMDb / fanart.tv / arr /
  OpenSubtitles API keys, OIDC / SAML / LDAP / SMTP configs, object-storage
  credentials, and the uploaded TLS private key (stored with an `encv2:` prefix in `server_settings`;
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
old ciphertext, webhook delivery refuses to send unsigned, and two-factor
sign-in takes only recovery codes, no codes from an authenticator app.
Use the `rotate-key` tool to re-encrypt everything old-key → new-key first. If
the key has already been swapped, or a backup was restored on a server with
another key, see
[If the key was changed without `rotate-key`](#if-the-key-was-changed-without-rotate-key).

## Procedure

`rotate-key` isn't in the images and installers. Get the source of the version
your server runs, and run the commands below in it, with Go installed:

```sh
git clone --branch v3.3.0 https://github.com/CollinJAycock/OnScreen
cd OnScreen
```

`<address>` is the server's `DATABASE_URL`. With Docker Compose the `postgres` in
it is a name that only the containers know. If your Compose file publishes port
5432, write `localhost` instead. If it doesn't, put this in front of the
commands, on the same line. It needs no Go:

```sh
docker run --rm --network onscreen_default -v "${PWD}:/src" -w /src golang:1.26
```

On Windows, use PowerShell for that, because Git Bash rewrites `/src`.
`onscreen_default` is the network of our Compose files; `docker network ls`
shows yours.

1. **Generate the new key:**

   ```sh
   openssl rand -hex 32
   ```

2. **Dry run** (reads only — reports what it would change, commits nothing):

   ```sh
   go run ./cmd/rotate-key -old-key '<current>' -new-key '<new>' -database-url '<address>'
   ```

   Expect a per-table summary like `rotated=3 skipped=0`. If everything shows
   `rotated=0 skipped=N`, `-old-key` isn't the key currently in use —
   stop and fix it before applying.

3. **Apply** (single transaction; rolls back on any error):

   ```sh
   go run ./cmd/rotate-key -old-key '<current>' -new-key '<new>' -database-url '<address>' -apply
   ```

   If the old key **leaked** (a placeholder or default key, an exposed `.env`,
   a compromised host), add `-revoke-sessions`; see
   [If the old key leaked](#if-the-old-key-leaked).

4. **Restart** every server and worker with the **new** `SECRET_KEY`. A restart
   alone doesn't give it to them everywhere: see
   [Giving a server another key](#giving-a-server-another-key).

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
- **Videos that the server is converting break off** at the restart, as at any
  other restart.
- Values the old key can't decrypt are **left untouched and reported as
  skipped** — the tool never clobbers data, so a wrong `-old-key` is safe
  (it just rotates nothing).

## Giving a server another key

| Install | What to do |
|---|---|
| Docker Compose | Change it in `.env`, then run the `docker compose … up -d` you always start it with, including its `-f` options. `restart` keeps the key from before. |
| `docker run` | Remove the container and create it again with the other key. In a file for `--env-file`, write it without quotation marks. |
| Unraid, TrueNAS app | Change it in the settings of the container or app, without quotation marks, and save them. |
| Windows installer, full server | Change it in `.env` in the install folder, then run the installer again: the service has a copy of its own. |
| Windows installer, worker only | Change it in `.env` in the install folder, then restart the PC and sign in. |
| Windows zip | Change it in `.env`, then run `install-service.ps1` again: the service has a copy of its own. |
| Linux | Change it in `.env`, or in the file that the service names as `EnvironmentFile`, then restart the service. |

Separate workers need the same key as the server.

With Docker, Unraid and TrueNAS this replaces the container. If nothing is
mounted at `/var/backups/onscreen`, copy the nightly backups out first
([how](deployment.md#database-backups)).

## If the key was changed without `rotate-key`

The server has another key than before: it was changed or lost, or a backup was
restored on a server with a key of its own. What was stored under the old key is
still there, but the server can't read it. That is everything in the list at the
top of this page, two-factor secrets and the keys and passwords entered in
Settings among it. Accounts, their passwords and the watch history aren't
affected.

### If you have the old key

Look for it before you give it up. It is the value of `SECRET_KEY`, without the
quotation marks around it:

- in the old server's `.env` file, or in a backup of it. Uninstalling OnScreen on
  Windows leaves the file behind; open it as administrator.
- in the settings of the old container, a stopped one too:
  `docker inspect CONTAINER`.
- in the `.env` file of a separate worker.
- under **Settings ▸ Transcode**, if the old server still runs.

[Give it back to the server](#giving-a-server-another-key). Everything stored
under it can be read again then, and codes from authenticator apps work. What was
stored under the new key can't be read any more, and that includes two-factor
sign-in that somebody has set up again meanwhile. If Settings is still open in a
browser or in the desktop app, open it anew before you save anything there: a page
from before v3.3 would store the empty fields that it shows.

Until then nothing is lost: OnScreen keeps what it can't read, unless somebody
enters another value. Servers before v3.3 don't. There, opening Settings replaces
the key for the notifications from Radarr, Sonarr and Lidarr, and saving a page
empties what is entered on it: **General**, **SSO**, **Email** or **Storage**.
What was replaced has to be entered again.

Keep the new key and run `rotate-key` instead if something under it is worth
keeping, if the old key has leaked, or if the server refuses the old key as a
placeholder. Stop the server first:

```sh
go run ./cmd/rotate-key -old-key '<the old key>' -new-key '<the key the server has now>' -database-url '<address>' -apply
```

It skips what is already under the new key, so a few skipped values are normal
here. If the old key leaked or is a placeholder, add `-revoke-sessions`: everyone
signs in again, and API keys have to be made again
([why](#if-the-old-key-leaked)).

### If the old key is gone

[Look for it](#if-you-have-the-old-key) first, because what was stored under it
has to be set up again, and for that an admin has to sign in. If none can,
because they only had single sign-on or LDAP, or have no recovery code left,
start with [If no admin can get in](#if-no-admin-can-get-in). This order is best:

1. **HTTPS, if you uploaded the certificate in Settings.** The server answers
   with plain HTTP now. Open it in a private window, with `http://` instead of
   `https://` and on the same port (add `:443` if the address had none), on the
   server itself or in your home network, because nothing is encrypted. Don't use
   a normal window: a browser that has used the server over HTTPS may refuse to
   open it, or it takes your sign-in, shows the sign-in page again and has used
   up a recovery code. Do step 2 in the private window, then upload the
   certificate again under **Settings ▸ Security** and restart the server. Or
   bring HTTPS back without signing in, with
   [certificate files](deployment.md#built-in-https).
2. **Two-factor sign-in.** The server can't check codes from an authenticator app
   any more. Recovery codes still work, each of them once. (Servers before v3.3
   refuse them too: update first.) Sign in with one, turn two-factor off with a
   second one under **Settings ▸ Security** or **Account**, and set it up again.
   If you are the only admin and have a single code left, sign in with it and
   create a second admin under **Settings ▸ Users**: that one can reset yours.

   Then turn two-factor off for the others with **Settings ▸ Users ▸ Reset
   two-factor…**. Do your own first: while it is on, that dialog wants a recovery
   code each time, and answers a code from the app with "password (or 2FA code)
   incorrect". **Settings ▸ Audit Log** shows who was refused, with
   `secret_unreadable: true`.
3. **Single sign-on, LDAP and e-mail** are off until an admin enters their
   settings again. Until then there are no password-reset mails either. With
   SAML, also give OnScreen's metadata to the identity provider again: it has a
   new certificate.
4. **The other secrets** in the list at the top of this page. **Settings ▸
   General** names the settings that can't be read, also those of steps 1 and 3.
   They stay on that list until you enter new values; **Remove them** drops what
   you don't need any more. Two things aren't on it:
   - Webhooks, notification agents and the services for Radarr and Sonarr. Enter
     their secrets and API keys again under **Settings ▸ Integrations**.
   - The key for the notifications from Radarr, Sonarr and Lidarr, if somebody
     opened Settings with the new key before the update to v3.3. The field shows
     `****`, but that is a key nobody knows, so enter yours again.
5. **Scrobbling.** Last.fm, Trakt and ListenBrainz show as not linked. Each user
   links their own accounts again under **Account ▸ Scrobbling**; for Last.fm and
   Trakt that works once their credentials are back in **Settings ▸ General**.

### If no admin can get in

Change one admin's account [in the database](#getting-to-the-database). The
answer has to be `UPDATE 1`. This turns two-factor off, for admins who have no
recovery code left:

```sql
UPDATE users SET totp_secret = NULL, totp_enabled = false WHERE username = 'NAME';
```

This sets a password, for admins who only had single sign-on or LDAP:

```sql
UPDATE users SET password_hash = crypt('NEW PASSWORD', gen_salt('bf', 12)) WHERE username = 'NAME';
```

### Getting to the database

- **Docker Compose:** `docker compose exec postgres psql -U postgres -d onscreen`,
  with the `-f` options you always use. For the Linux bundle and the Windows zip
  that is `docker compose -f docker-compose.deps.yml exec …`.
- **`docker run`, Unraid, TrueNAS app:** `psql -U postgres -d onscreen` in the
  console of the PostgreSQL container.
- **Windows installer:** in PowerShell as administrator, with the address from
  `.env`: `& "C:\Program Files\OnScreen\pgsql\bin\psql.exe" -d "<DATABASE_URL>"`.
- **A PostgreSQL of your own:** `psql -d "<DATABASE_URL>"`, without `pool_…`
  parameters in the address.

In a Docker install from before v3.3 that wasn't converted, write `-U onscreen`.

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
row it touches in the current format.

## What it does NOT touch

Node/site-local config (`node_settings`), connection strings, and other
non-credential operational data are plaintext by design and unaffected.
Password hashes aren't `SECRET_KEY`-encrypted and survive rotation. Refresh
tokens (sign-ins) and API keys survive it too, unless you pass
`-revoke-sessions`.
