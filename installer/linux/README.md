# OnScreen — Linux portable build

Version: `<VERSION>`
Built: `<BUILD_TIME>`

This tarball is a **portable test deployment** of OnScreen for Linux x86_64.
It is not a polished installer — it's the smallest viable bundle that
gets the server running on a fresh box so you can validate transcode
behavior on real hardware (NVIDIA NVENC, Intel VAAPI/QSV, AMD VAAPI).

## What's in the tarball

| File | Purpose |
| ---- | ------- |
| `server` | Main HTTP API + embedded web UI (static, CGO-disabled binary — runs on glibc 2.17+ and musl) |
| `worker` | Transcode worker (runs in-process by default; this binary is for the multi-host fan-out path) |
| `goose` | Migration runner (pressly/goose) — applied automatically by `start.sh` + `migrate.sh` |
| `migrations/` | SQL migrations consumed by `goose` |
| `migrate.sh` | Wrapper that applies pending migrations (called by `start.sh` and `onscreen.service`) |
| `onscreen.service` | systemd unit template (rendered into `/etc/systemd/system/` by `install-service.sh`) |
| `start.sh` | Foreground launch (interactive use, Ctrl+C to stop) |
| `install-service.sh` | Register systemd unit + enable at boot |
| `uninstall-service.sh` | Remove the unit (leaves files in place) |
| `docker-compose.deps.yml` + `start-deps.sh` | Postgres + Valkey via Docker Compose |
| `postgres/` | `init-app-role.sql`, which `docker-compose.deps.yml` mounts (leave it there), and `convert-app-role.sql` for databases from before v3.3 |
| `.env.example` | Config template — copy to `.env` and edit |

## Quickstart

### 1. Prereqs

- **Linux x86_64**, glibc 2.17+ or musl — no other system libs required
  for the server itself.
- **ffmpeg + ffprobe on `PATH`** — this build does **not** bundle ffmpeg
  on Linux; it uses the distro's, which already wires up the right VAAPI
  driver for your GPU. Install via your package manager:
  - Debian/Ubuntu: `sudo apt install ffmpeg`
  - Fedora/RHEL: `sudo dnf install ffmpeg` (RPM Fusion) or `ffmpeg-free`
  - Arch: `sudo pacman -S ffmpeg`
  Confirm with `ffmpeg -hide_banner -encoders | grep -E 'nvenc|vaapi|qsv'`.
  The server shells out to bare `ffmpeg`, so as long as it's on `PATH`
  the encoder probe finds it.
- **Docker Engine 20.10+** with the `compose` v2 plugin (or legacy
  `docker-compose`) for the dependencies (Postgres + Valkey).
  *Alternative:* install Postgres 16 + Valkey/Redis natively if you
  prefer — the server only cares about `DATABASE_URL` and `VALKEY_URL`.
- **GPU drivers** (only if you want hardware transcoding):
  - NVIDIA: proprietary driver + `cuda-runtime`; a distro ffmpeg built
    with `--enable-nvenc` (most are). Verify NVENC shows in the encoder
    list above.
  - Intel/AMD VAAPI: `libva2` + vendor driver (`intel-media-driver` for
    Arc/iGPU, `mesa-va-drivers` for AMD radeonsi). Verify with `vainfo`.

### 2. Extract and configure

```bash
tar -xzf onscreen-linux-amd64-<VERSION>.tar.gz
cd onscreen-linux-amd64-<VERSION>
chmod +x *.sh server worker goose    # Unix exec bits aren't carried from Windows-built archives
cp .env.example .env
${EDITOR:-nano} .env       # SECRET_KEY at minimum
```

If `./start.sh` reports something like `bash: ./start.sh: bad
interpreter: No such file or directory`, the build host didn't
normalise line endings before tarring. Quick fix:

```bash
sed -i 's/\r$//' *.sh
```

(The build script normalises CRLF before tarring, so a freshly built
tarball shouldn't hit this — only matters if you grabbed an older
artifact.)

The location matters for the systemd unit: `install-service.sh` bakes
the absolute path of the install dir into the unit file at install
time, so don't extract under `/tmp/` if you intend to register the
service.

### 3. Bring up Postgres + Valkey

```bash
./start-deps.sh
```

This runs `docker compose -f docker-compose.deps.yml up -d`. Postgres
listens on 5432, Valkey on 6379, and the credentials match what
`.env.example` ships with — no further wiring needed.

**Upgrading from before v3.3 (optional).** New installs connect to
Postgres as an ordinary role. A database created by an older bundle keeps
its superuser role and works as before. To convert it, take a backup, update
this folder first (see [Updating](#updating)), stop OnScreen (and any workers),
and run this here, where your `.env` is. The role's name and password stay the
same, so `.env` doesn't change:

```bash
sudo systemctl stop onscreen
docker compose -f docker-compose.deps.yml exec -T postgres \
  psql -X -U onscreen -d onscreen < postgres/convert-app-role.sql
sudo systemctl start onscreen
```

### 4. Run

**Foreground (smoke / dev / interactive):**

```bash
./start.sh
# Ctrl+C to stop. Open http://localhost:7070 in a browser.
```

**Background (systemd service, auto-start on boot):**

```bash
sudo ./install-service.sh
# Service runs as your normal user (the SUDO_USER), not root.
# Verify:
systemctl status onscreen
journalctl -u onscreen -f
```

To remove the service later:

```bash
sudo ./uninstall-service.sh
```

The uninstall step only removes the systemd registration. Your install
directory, `.env`, media, and Postgres/Valkey state are untouched.

## Updating

1. Stop the service: `sudo systemctl stop onscreen`.
2. Copy everything from the new tarball's folder over this one (your `.env`
   isn't in it, so it stays), and run `chmod +x *.sh server worker goose`
   again. Delete any `devtoken` left by an older tarball: it can mint admin
   tokens.
3. Start the service: `sudo systemctl start onscreen`. It applies the
   migrations in `migrations/` before the server starts.

The Postgres database holds all the state. Replacing only `server` and
`worker` isn't enough when a release has migrations, because those come from
`migrations/`.

## Hardware transcoding — quick check

After the server is running, hit the encoder-detection log line. With
`LOG_LEVEL=info` (the default) it shows up at startup:

```
{"level":"INFO","msg":"transcode encoders","active":["h264_nvenc","hevc_nvenc","libx264"],"detected":[...]}
```

If your GPU isn't in the `active` list:

- NVIDIA: confirm `nvidia-smi` works under your user. If it does but
  ffmpeg still doesn't see NVENC, check `ffmpeg -hide_banner -encoders | grep nvenc`
  — if it's empty, your distro ffmpeg was built without NVENC; install a
  build that has it (e.g. RPM Fusion's `ffmpeg`, or a static johnvansickle
  build placed on `PATH`).
- VAAPI: `vainfo` must show `VAEntrypointEncSlice` for H.264 / HEVC.
  Add the run user to the `video` (and on some distros `render`) group:
  `sudo usermod -aG video,render $USER`, then re-login.

## Troubleshooting

- **"Operation not permitted" on systemd start with VAAPI**:
  `onscreen.service` ships with `NoNewPrivileges=true` + `PrivateTmp=true`
  + `ProtectSystem=full`. If your VAAPI driver needs broader access,
  loosen those after `install-service.sh` writes the unit file (edit
  `/etc/systemd/system/onscreen.service` and `systemctl daemon-reload`).

- **Cannot read `/srv/media`**: the unit runs as your invoking user.
  Either move media under their `$HOME`, or `chmod`/`chown` the media
  tree so they can read it. The default unit has `ProtectHome=read-only`
  which lets the user read their own home but blocks writes there —
  fine for media browsing.

- **ffmpeg not found / encoder probe empty**: this Linux build relies
  on the distro's ffmpeg (see Prereqs). If `start.sh` logs no encoders
  or the server can't transcode, confirm `which ffmpeg` resolves under
  the run user and that the systemd unit's `PATH` includes its
  directory (`/usr/bin` is on the default unit `PATH`). To pin a
  specific ffmpeg, set `TOOLS_PATH` in `.env` to its directory — the
  server prepends `TOOLS_PATH` to `PATH` at startup.
