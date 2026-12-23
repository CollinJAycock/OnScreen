# Unraid template

`onscreen.xml` is an Unraid Docker template for the OnScreen server
(`ghcr.io/collinjaycock/onscreen:3`).

## Before using it

OnScreen needs two other containers, both available in Community Applications:

1. **PostgreSQL 16+**: the stock `postgres:16` image is enough. OnScreen only
   uses the `pg_trgm`, `pgcrypto` and `unaccent` extensions, which ship with it.
   Create a user named `onscreen` and a database named `onscreen` that it owns.
   Don't use the image's `POSTGRES_USER` for it: that one is a superuser.
   In the Postgres container's console (with your own password):

   ```bash
   psql -U postgres -c "CREATE USER onscreen PASSWORD 'your-password'" -c "CREATE DATABASE onscreen OWNER onscreen"
   ```
2. **Valkey or Redis 7+**.

Then fill in `DATABASE_URL`, `VALKEY_URL` and a `SECRET_KEY`
(`openssl rand -hex 32`).

The template runs the container as `--user 99:100` (Unraid's `nobody:users`),
so it can write the appdata cache and backup folders on Unraid's shares.

## Installing it by hand

Docker tab › Add Container › Template: paste the raw URL
`https://raw.githubusercontent.com/CollinJAycock/OnScreen/main/docker/unraid/onscreen.xml`
into Template repositories (Docker › Template repositories), or copy the file
to `/boot/config/plugins/dockerMan/templates-user/my-OnScreen.xml`.

## Getting it into Community Applications

CA lists templates from a GitHub repository registered with it, plus a support
thread on the Unraid forums:

1. Test the template on a real Unraid server: install, sign in, add a library,
   play something. **It has not been run on Unraid yet.** (On
   2026-12-23 the image ran in plain Docker with the template's user, folders
   and settings: it started, scanned, played a converted film and wrote a
   backup.)
2. Open a support thread in the Unraid forums (Docker Containers board) for
   OnScreen, and put its URL in `<Support>` if you'd rather use it than
   GitHub Discussions.
3. Make a separate public repository for the templates, which is what CA
   recommends, with this XML file, an open-source `LICENSE` and a
   `ca_profile.xml` that says who you are. Their
   [starter repository](https://ca.unraid.net/submit/help) has both.
4. Submit it at <https://ca.unraid.net/submit/new>, and run *Validate* and
   *Scan* there. CA's policies ask maintainers to have two-factor sign-in on
   GitHub.
