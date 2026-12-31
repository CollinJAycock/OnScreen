# Outposts

An outpost is a small OnScreen server in the home of people who have accounts on
your server. They sign in there with the same names and passwords and see the same
titles, also when the internet is down. How it works inside is in
[outposts-design.md](outposts-design.md).

> **Being built for v3.3.0.** Setting one up, signing in and browsing work. Keeping
> films on it and playing them come next, so it isn't of use yet.

| | Your server | The outpost |
|---|---|---|
| Runs | At your place | In their home |
| Has an admin | Yes, you | No |
| Accounts | All | Theirs, and their profiles |
| Port to open in the router | One (7369), or IPv6 on both sides | None |

## On your server

1. Settings ▸ General ▸ Linked servers: turn it on, and "Let other servers connect
   here". Your server has to be reachable from outside on port 7369; the page tests
   that. See [Linked servers](deployment.md#linked-servers).
2. Under **Outposts** on the same page, pick the accounts of the household and who
   looks after the box, and make a setup code. It works once, for 24 hours.
3. Send them the code. Whoever has it can set up an outpost for those accounts, so
   send it as you would a password.

They see what each of them may see on your server, no more: libraries, rating limits
and labels apply there as here, and changes arrive within seconds. Add or remove
people at any time. "Remove" ends the outpost; it then deletes the accounts and titles
that are on it, at the latest when it's online again.

Better not put an admin's account in a household: passwords are typed on a box in
somebody else's home, and whoever controls it could read them.

## In their home

You need a small PC or a Raspberry Pi 5 with 64-bit Linux and Docker Compose 2.23.1
or later. Put [docker-compose.outpost.yml](../docker/docker-compose.outpost.yml) in an
empty folder, next to a file named `.env`:

```
DB_PASS=alongrandompasswordoflettersanddigits
SECRET_KEY=another-one-with-at-least-32-characters
TZ=Europe/Berlin
```

```sh
docker compose -f docker-compose.outpost.yml up -d
```

Then open `http://<address of the box>:7070` on the same network and paste the code.
A minute later everybody of the household can sign in, and the apps find the box by
themselves on that network.

Don't turn an existing server into an outpost: use a new, empty one.

## Signing in

| | While online | Without internet |
|---|---|---|
| Name and password | Yes | Yes, once it was entered there while online |
| With two-factor sign-in | Yes | No, but devices that are signed in stay so |
| Through Google, SAML and so on | With a code (below) | No, but devices that are signed in stay so |
| PIN of a profile | Yes | Yes, once it was entered there while online |

**With a code:** "Sign in with a code" on the outpost's sign-in page shows six digits.
Open `/pair` on the main server, where you are signed in, and enter them. A TV that
shows a code can be approved there as well, or on the outpost.

Passwords, profiles and two-factor sign-in are changed on the main server. A new
password signs the account out on the outpost, and so does "Sign out everywhere".

## Good to know

- **Lost or stolen:** remove the outpost on your server, and have the household change
  their passwords. The box holds hashes of the ones entered on it, and deletes them
  when it next gets online. If it never does, they stay on it.
- **A wrong clock** is fine. Boxes without a battery often start with an old date and
  put it right once they are online; sign-ins survive that.
- **Backups** aren't needed. A new box gets everything again.
- **Updating:** `docker compose -f docker-compose.outpost.yml pull`, then `up -d`.
  Update your own server first.
