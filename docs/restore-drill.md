# Restore drill

A backup you have never restored is a guess. This page is a rehearsal you run
on a schedule: take a real backup, restore it into a **throwaway** OnScreen,
and check that the data came back. Nothing here touches the production server
except reading a backup from it.

What a backup covers: the whole Postgres database — accounts, libraries,
items, watch history, playlists, collections, settings (stored encrypted), the
audit log. What it does **not** cover: media files, the artwork resize cache,
transcode scratch space, and Valkey (playback sessions, rate limits and queues
are rebuilt at runtime). Those are either your source of truth already (media) or
regenerable.

## How often

| When | What |
|---|---|
| Every night | The scheduled `Database backup` task writes a dump (fresh installs get it by default: 03:11 server time, newest 7 kept, in `/var/backups/onscreen`). Check **Settings ▸ Tasks** for its last status, or let a `backup_failed` notification tell you. |
| Every week | Copy the newest dump **off the host** (another machine, a NAS, object storage). A dump next to the database it backs up dies with that disk. |
| Every quarter, and after every major upgrade | Run this whole drill. |

## Before you start

- **The `SECRET_KEY` of the production server.** Stored API keys, SMTP
  credentials, OIDC secrets and the like are encrypted with a key derived from
  it. Restore with a different `SECRET_KEY` and the data restores fine, but
  every encrypted setting comes back unreadable, and accounts with two-factor on
  can sign in only with a recovery code. Keep `SECRET_KEY` in your
  password manager alongside where the dumps go: the dump without it is a
  partial restore. If it is gone, see
  [what to do then](key-rotation.md#if-the-old-key-is-gone).
- An admin account on production with a **local password** (restore asks for
  it again). Single-sign-on admins can restore too; the step-up check is
  skipped for them. With two-factor on, the code is checked when the file has
  arrived: if sending it takes longer than half a minute, enter a recovery code
  instead, because a six-digit code may have expired by then. Either is used up
  even if the file then turns out to be damaged, so check the file first
  (step 2).
- A `pg_restore` at least as new as the `pg_dump` that wrote the dump, on the
  server too if you restore through it. The published OnScreen image ships
  PostgreSQL 17 client tools, so its dumps need `pg_restore` 17: the
  `pgvector/pgvector:pg16` database container's own `pg_restore` refuses them
  ("unsupported version in file header"), and so does the NVIDIA image you
  build yourself, which has version 16. The manual steps below run `pg_restore`
  from the published image for that reason.

## 1. Take a backup

Pick one of these:

- **Scheduled dump.** The newest `onscreen-backup-YYYYMMDD-HHMMSS.dump` in the
  backup task's output directory (`docker compose cp server:/var/backups/onscreen ./dumps`
  on the default Docker stack).
- **Web UI.** **Settings ▸ Backup ▸ Download backup** (it asks for your
  password, and 2FA code, first). The file name ends in `-vN.dump`, N being the
  schema version it was taken at.
- **API.** The backup endpoints refuse API keys (a dump holds every password
  hash), so sign in for a bearer token. An admin with 2FA gets a TOTP
  challenge from `/auth/login` instead of a token; use the web UI for that
  account, or a local admin without 2FA. The download itself takes a one-time
  ticket from the password step-up (`POST /api/v1/admin/backup/ticket`, valid
  for one minute and one download); a GET without one is refused with 403
  `BACKUP_TICKET_REQUIRED`.

  ```bash
  SRC=https://onscreen.example.com
  TOKEN=$(curl -s "$SRC/api/v1/auth/login" -H 'Content-Type: application/json' \
            -d '{"username":"admin","password":"…"}' | jq -r .data.access_token)
  TICKET=$(curl -s "$SRC/api/v1/admin/backup/ticket" -H "Authorization: Bearer $TOKEN" \
            -H 'Content-Type: application/json' -d '{"password":"…"}' | jq -r .data.ticket)
  curl -fsS -H "Authorization: Bearer $TOKEN" -OJ "$SRC/api/v1/admin/backup?ticket=$TICKET"
  # → onscreen-backup-20261019-031100-v60.dump
  ```

While you are on production, write down the numbers you will compare against:

```sql
SELECT (SELECT count(*) FROM users)                         AS users,
       (SELECT count(*) FROM libraries WHERE deleted_at IS NULL) AS libraries,
       (SELECT count(*) FROM media_items WHERE deleted_at IS NULL) AS items,
       (SELECT count(*) FROM watch_events)                  AS watch_events,
       (SELECT max(version_id) FROM goose_db_version)       AS schema_version;
```

## 2. Check the archive is readable

```bash
pg_restore --file=/dev/null onscreen-backup-….dump && echo readable
```

A truncated or corrupt dump fails here, without a database. Don't settle for
`pg_restore --list`: it reads only the table of contents at the start of the
file, so a download that broke off passes.

## 3. Bring up a throwaway server

**First look where your compose file keeps the database.** If it is a folder of
the host, as with `docker-compose.truenas.yml` and
`docker-compose.truenas-deps.yml` (`/mnt/apps/OnScreen/postgres`), name a new,
empty folder in the drill copy before you start it. A project name of its own
gives the drill its own network and its own named volumes, but a folder of the
host stays the same folder. A second PostgreSQL would run on production's files
and destroy the database. The same goes for a host folder at
`/var/backups/onscreen`: the drill's own nightly backup would push out
production's oldest there.

Use the same image tag as production (or newer, never older) and the
production `SECRET_KEY`, on a separate Compose project:

```bash
mkdir restore-drill && cd restore-drill
cp /path/to/production/docker-compose.yml .
# Compose files from v3.3 on also mount a script that creates the database
# role. Copy it to the path the file names: init-app-role.sql, or
# postgres/init-app-role.sql with the repository's docker-compose.yml.
cp /path/to/production/init-app-role.sql .
cat > .env <<EOF
DB_PASS=drill-only-password
SECRET_KEY=<production SECRET_KEY>
SERVER_PORT=7090
DEBUG_PORT=7091
PG_PORT=5433
VALKEY_PORT=6380
EOF
```

`SERVER_PORT`, `DEBUG_PORT`, `PG_PORT` and `VALKEY_PORT` are read by the
repository's `docker/docker-compose.yml`. If your compose file has the ports
written out, change the first number of each in the drill copy (`7070:7070` to
`7090:7070`, and the same for 7071, 5432 and 6379 where they are published), so
that it doesn't collide with production on the same host.

The repository's `docker-compose.yml` and `docker-compose.truenas.yml` build the
image from the folder above them, so make `restore-drill` in the repository's
root. The file from on-screen.tv needs a `MEDIA=` line in `.env` too (any
folder), and it has no `worker` and no `migrate` service: leave those out of the
commands below.

Then start it:

```bash
docker compose -p onscreen-drill up -d
```

Open `http://localhost:7090`, complete first-run setup with a throwaway admin
(this account is about to be replaced by the restore), and sign in.

Do not point the drill stack at the production media folders with write
access, and do not enable its scheduled tasks against them; a read-only mount
(`:ro`) or no media at all is fine for the drill.

## 4. Restore

### Through the API (the normal path)

**Settings ▸ Backup ▸ Restore database** on the drill server: pick the dump,
type `RESTORE`, enter the throwaway admin's password, restore. Or with curl:

```bash
DST=http://localhost:7090
TOKEN=$(curl -s "$DST/api/v1/auth/login" -H 'Content-Type: application/json' \
          -d '{"username":"drill","password":"…"}' | jq -r .data.access_token)
curl -sS -H "Authorization: Bearer $TOKEN" \
     -F file=@onscreen-backup-20261019-031100-v60.dump \
     -F password='…' \
     "$DST/api/v1/admin/restore" | jq
```

The response reports `dump_version`, `server_version`, `migrated` (true when
the server ran migrations to bring an older dump forward) and `migrate_error`,
which is empty unless one of them failed. The restore is all or nothing, and an
error answer says why. After any error but `RESTORE_UNKNOWN` (the connection to
the database broke at the very end: restore again), nothing was changed. A `409
DUMP_NEWER_THAN_SERVER` means the drill server is older than the dump: use the
production image tag, don't force it. If the error names a key that "is
duplicated", the new database takes two names for the same that the old one kept
apart (`Ciné+` and `CINÉ+`, say, when moving from Windows to Docker): rename one
on the old server and take a new backup.

The server answers nothing else while it restores, and the disk needs room for
a second copy of the database until it is done. Once the file has arrived, the
restore goes on even if the browser tab is closed or a proxy stops waiting; the
audit log (**Settings ▸ Audit Log**) then shows whether it went through.

The restore replaces the whole database, including the accounts, so the
throwaway admin is gone: sign in again with a **production** account. Then
restart (`docker compose -p onscreen-drill restart server worker`): the public
URL, the server name, HTTPS and some other settings are read only at startup.

### By hand with pg_restore (when the server won't start)

This is the path for a dead server, a new host, or a dump too large for the
2 GiB upload limit. Read the dump to its end first (step 2). Then stop the
server and worker so nothing writes mid-restore, and restore into an **empty**
database. The `&&` matter: if the old database couldn't be dropped, because
something is still connected, `pg_restore` would mix the dump into it.

```bash
docker compose -p onscreen-drill stop server worker
chmod a+r onscreen-backup-….dump   # dumps are written 0600; the container user must read this copy
# On an install from before v3.3 that wasn't converted, the superuser is
# onscreen, not postgres: write -U onscreen in the first two.
docker compose -p onscreen-drill exec postgres dropdb -U postgres onscreen &&
docker compose -p onscreen-drill exec postgres createdb -U postgres -O onscreen onscreen &&
docker compose -p onscreen-drill run --rm --no-deps \
  -v "$PWD:/dumps:ro" -e PGPASSWORD=drill-only-password \
  --entrypoint pg_restore server \
  -h postgres -U onscreen -d onscreen --no-owner --no-acl \
  /dumps/onscreen-backup-….dump
docker compose -p onscreen-drill run --rm migrate      # bring an older dump up to this build
docker compose -p onscreen-drill start server worker
```

Don't restore over the existing database with `pg_restore --clean` instead. It
replaces only what the dump has. What a newer version added stays, keeps some
tables from being replaced and makes the migrations fail: you get a mix of old
and current data, and a server that may not start.

On a bare-metal install the steps are the same: stop the service, drop and
create the database as the Postgres superuser
(`dropdb onscreen && createdb -O onscreen onscreen`), and if that worked, run
`pg_restore --no-owner --no-acl -d "$DATABASE_URL" <dump>`, then migrate (the
systemd unit's `ExecStartPre` does that on start). A Windows install from before
v3.3 that wasn't converted has no role `onscreen`: leave out `-O onscreen`. If
`DATABASE_URL` sizes the pools with `pool_*` parameters, give `pg_restore` and
`goose` a copy without them (libpq refuses them; see
[deployment](deployment.md#database)); `server migrate` drops them itself.

One error is expected where `pg_restore` 17 restores into Postgres 16, as in
the Docker images: `unrecognized configuration parameter
"transaction_timeout"`, with a non-zero exit. The data still lands. Any other
error is real. Without the `migrate` service, set `AUTO_MIGRATE=true` on the
server or run `goose -dir internal/db/migrations postgres "$DATABASE_URL" up`.

## 5. Verify

All of these should pass before you call the drill done:

1. `curl -fsS http://localhost:7090/health/ready` returns 200 (database and
   Valkey reachable, no pending migrations). If production's certificate was
   uploaded in Settings, the drill server speaks HTTPS after the restart too:
   `curl -kfsS https://localhost:7090/health/ready`, and `https://` in the
   browser.
2. The counts from step 1 match, run against the drill database
   (`docker compose -p onscreen-drill exec postgres psql -U onscreen onscreen`).
   Watch events and items taken after the dump are the only acceptable
   difference.
3. A production account signs in, sees its libraries, its Continue Watching
   row and its watch history. Take one with two-factor on if you have it: a
   code from its authenticator app is accepted only under the right `SECRET_KEY`.
4. The `SECRET_KEY` check: the server log has no `settings get: decrypt failed`
   lines, **Settings ▸ General** shows the TMDB key as set and names no entries
   that can't be read, and **Refresh metadata** on one title succeeds. A
   decryption failure means the key in your password manager is not the
   production one ([what to do](key-rotation.md#if-the-key-was-changed-without-rotate-key)).
   If only the HTTPS certificate is named (`tls_config` in the log), compare the
   key with production's `SECRET_KEY`. If they are the same, all is well: that is
   a certificate that was uploaded under an earlier key.
5. A title plays (with media mounted), or at least its detail page shows
   artwork and file info.
6. **Settings ▸ Tasks** lists production's tasks, including the backup task.

Write down the date, the dump's age and size, how long the restore took and
anything that failed. That time is your real recovery time.

## 6. Tear down

```bash
docker compose -p onscreen-drill down -v
```

`-v` deletes the drill's volumes, including its copy of the database. If you gave
the drill a folder of the host for its database, delete that yourself. The
drill server held production data (password hashes included), so don't leave
it running.

## Restoring for real

The same steps, against the real server: take a fresh backup if it still runs,
restore the newest good dump through **Settings ▸ Backup** (or the manual path
if the server can't start), then verify as in step 5. Sign-ins are part of the
database, so whoever has used OnScreen since the backup signs in again.
