# Outposts

An outpost is a small OnScreen server in the home of people who have accounts on
your server. They sign in there with the same names and passwords and see the same
titles, also when the internet is down. How it works inside is in
[outposts-design.md](outposts-design.md).

| | Your server | The outpost |
|---|---|---|
| Runs | At your place | In their home |
| Has an admin | Yes, you | No |
| Accounts | All | Theirs, and their profiles |
| Picks what is copied to it | | One of them, who looks after it |
| Port to open in the router | None, if it has a web address (https://…) | None |

## On your server

1. Settings ▸ General ▸ Linked servers: turn it on, and "Let other servers connect
   here", and choose how they reach it: through your server's web address, which needs
   nothing more, or on port 7369. The page says whether it works, once a server has
   connected. See [Linked servers](deployment.md#linked-servers).
2. Under **Outposts** on the same page, pick the accounts of the household and who
   looks after the box, and make a setup code. It works once, for 24 hours.
3. Send them the code. Whoever has it can set up an outpost for those accounts, so
   send it as you would a password.

4. Optional, under "Change": the libraries it may keep files from (all of them at first),
   and after how many days without contact it stops playing (60). Below the list you can
   limit how fast files are copied to all outposts together, so that they don't fill your
   server's upload.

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
A minute later everybody of the household can sign in there.

**Check that your devices reach it,** now and not when the internet is down: open the same
address on a phone, on the same Wi-Fi. If nothing answers, it is most often the firewall of the
computer that the box runs on. Allow the port for your own network, for example with ufw on
Ubuntu: `sudo ufw allow from 192.168.1.0/24 to any port 7070 proto tcp`. Raspberry Pi OS and
Debian have none that is active unless you set one up. Guest Wi-Fi, and Wi-Fi with "client
isolation", keeps devices apart as well.

**In the apps there is nothing to enter.** An app that is signed in to your server hears from it
where the box is, and uses it by itself at home. Away from home, or when the box doesn't answer,
it uses your server. If a device is at home and can't reach the box, the page "At home" on the
box names it. (Not for a box with HTTPS of its own: the apps need to be told its address then. And
in Docker Desktop, where the box can't tell its own address, whoever looks after it has to open
it once at the address of the computer, http://192.168.… and its port.) This needs the version of the app that comes with v3.3; until then, choose "Change
server" in the app and enter the address of the box.

Don't turn an existing server into an outpost: use a new, empty one.

## What it keeps

**Only what is picked for it.** Nothing is copied by itself. The person who looks after the
box picks, with "Keep at home":

- on the box: on the page of a film, a show, a season, an episode or an album, which also
  says how big it is, or in the ⋯ menu of a library
- on your server, signed in with the same account: "Keep on" and the name of the box, on
  playlists too

What is picked is copied as original files, the newest pick first, and **stays until it's
removed**, also when it has been watched. A whole show includes the episodes that come
later, and a playlist what is added to it. To have only what is there now, pick seasons or
episodes. What is taken out of a playlist stays on the box, marked as "Not picked any more".

"Remove from this box" on the page "At home" deletes the files there as soon as nobody is
watching them, but for what another pick covers. Only that is ever deleted. If a pick gets
lost some other way, with a restored backup of your server for example, the copies stay, and
the page says which. When the disk is full, nothing is deleted for a new pick: it waits, and
the page says so. Only if whoever looks after the box allows it less space than the picks take,
some of them go. If a title has several versions, the box keeps the best one that the TVs in
that home can play from it. It gets to know them when they are used there, and then changes
versions where that helps.

Files that are missing on your server for a while, with an unplugged drive for example, stay
on the box until your server gives them up.

**The page "At home"** on the box shows what is kept and what is being copied, how long the
rest will take, and which titles won't play on which TV without internet. Whoever looks
after the box has the list of picks there, sets how much space it may use, at which hours it
copies and how fast, gives the TVs names, and can disconnect it. If somebody else looks after
it later, they take over the picks, but not playlists, which are somebody's own.

**Everything else plays from your server** while the box is online. The TV doesn't notice:
it talks to the box, and the box fetches the film. That takes your upload, as for anybody
who watches away from home. While somebody watches like that, the box doesn't copy
anything, so that it doesn't take the line from them. If the connection breaks for a
moment, the film goes on by itself; players have a buffer for that. You see what they watch
in Now Playing, and can stop it there.

**Without internet** lists and search show only what is kept, within a minute. Everything
returns when the connection does.

**Fill it at your place first.** Originals are big: 1 TB takes about 3 hours on your own
network and almost 5 days over an upload of 20 Mbit/s. Set the box up next to your server,
pick, let it copy, then carry it home.

### The disk

Files go into a Docker volume on the system's disk. For a disk of their own, make a folder
on it, name it in `.env`, and give it to the container once:

```sh
echo KEEP_DIR=/mnt/films/onscreen >> .env
docker run --rm --user root -v /mnt/films/onscreen:/kept --entrypoint chown ghcr.io/collinjaycock/onscreen onscreen /kept
docker compose -f docker-compose.outpost.yml up -d
```

If that disk isn't there after a restart, the box says so and waits; it doesn't start
copying to the wrong place. For a new disk, press "Start over with this disk" on the page.
Two outposts can't share a folder.

### What it can convert

Anything that a TV plays as it is, or that only needs another container or other sound,
plays from any box. Converting the picture (another codec, 4K or HDR for a TV that can't)
takes a graphics unit or a fast processor. At its first start the box converts two short
clips to find out how fast it is, and goes by that. What it can't convert fast enough, your
server converts, also when the box keeps the title. Without internet, such a title doesn't
play on that TV, and the page says so beforehand.

### When the line is slow

A film that is more than your upload can carry is converted by your server so that it fits.
The box measures how fast the line is while something plays, and once a day with a short
test (up to 16 MB). Kept titles play in full quality whatever the line does.

## What you watch

It's the same on the box and on your server: where everybody is in a film or a show, what
they marked as watched, their history, ratings, favorites, watchlist and playlists. Begin a
film at home, and go on with it on your phone somewhere else.

- **While online,** what happens at home is on your server within a few seconds, and the
  other way round within half a minute.
- **Without internet** everything goes on. When the connection is back, the two are put
  together: for each title the later one counts, whether that was at home or elsewhere.
  Titles added to the same playlist on both sides are all on it.
- **Trakt, Last.fm and ListenBrainz** hear of it from your server, with the time it was
  watched, also when that was days ago. (Last.fm takes nothing older than two weeks.)
  They are linked there, not on the box.
- **Children's viewing hours** apply at home too, by the time zone of the box (`TZ`), and
  time watched there and elsewhere counts together. Without internet, the box goes by what
  it knew last.

A new box, or somebody new in the household, gets what they did before as well: all of it,
and of the history the latest 2,000 plays.

## Signing in

| | While online | Without internet |
|---|---|---|
| Name and password | Yes | Yes, once it was entered there while online |
| With two-factor sign-in | Yes | No, but devices that are signed in stay so |
| Through Google, SAML and so on | With a code (below) | No, but devices that are signed in stay so |
| PIN of a profile | Yes | Yes, once it was entered there while online |

**The apps sign in on the box by themselves,** so nobody enters a password there. To be able
to sign in without internet as well, after signing out for example, enter it once in a browser
at the address of the box while it is online. The same goes for the PIN of a profile.

**With a code:** "Sign in with a code" on the outpost's sign-in page shows six digits.
Open `/pair` on the main server, where you are signed in, and enter them. A TV that
shows a code can be approved there as well, or on the outpost.

Passwords, profiles and two-factor sign-in are changed on the main server. A new
password signs the account out on the outpost, and so does "Sign out everywhere".

## Good to know

- **Lost or stolen:** remove the outpost on your server, and have the household change
  their passwords. The box holds hashes of the ones entered on it, and deletes them
  when it next gets online. If it never does, they stay on it. Until you remove it, whoever
  controls the box can also change what the household has watched, rated and listed.
- **Without contact for 60 days** the box stops playing until it's connected again. You
  can change the days on your server; 0 turns that off.
- **A wrong clock** is fine. Boxes without a battery often start with an old date and
  put it right once they are online; sign-ins survive that, and what was watched meanwhile
  gets the right time. If it's put right by more than four hours while a film is being
  converted, that film stops once; press Play again.
- **Downloads** to a phone come from your server, not from the box. The Download button is there
  at home too, and needs internet.
- **The files aren't encrypted.** Whoever has the box can copy them, which is why you can
  leave out libraries.
- **Backups** aren't needed. A new box gets everything again.
- **Updating:** `docker compose -f docker-compose.outpost.yml pull`, then `up -d`.
  Update your own server first.
