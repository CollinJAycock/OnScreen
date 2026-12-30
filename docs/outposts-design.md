# Outposts: design

Status: **draft 1, 2026-12-30, waiting for approval.** Nothing is built yet.
The [open questions](#open-questions) change what gets built, so they come
first.

An outpost is a small OnScreen server in someone's home. It belongs to one
person with an account on your server, and keeps part of what they can watch on
its own disk. When the connection drops, their TV goes on playing.

| Term | Meaning |
|---|---|
| **Main server** | Yours: all files, all accounts, one admin |
| **Outpost** | The small server in a person's home |
| **Person** | The account the outpost belongs to, with its profiles |
| **Kept** | On the outpost's disk, playable without internet |

## How it differs from what we have

| | Linked servers | Outpost | Phone downloads |
|---|---|---|---|
| Joins | Two servers with their own admins | One server and a small part of itself | A server and a phone |
| Accounts | Separate | The same person on both | The same person |
| Files | Stay where they are | Copied ahead of time | Copied by hand |
| Without the link | Titles are listed, but don't play | Kept titles play | Downloads play |
| Watch history | Stays with the viewer's server | The same on both | Sent back later |
| Devices | All apps | All apps in that home, TVs above all | That phone |

Outposts build on the link from [linked servers](federation-design.md): the
same encrypted connection, the same pairing by code, the same copy of the
catalog. Its rules stay: **no VPN**, and **post-quantum encryption with no
fallback**.

## Open questions

Each has a recommendation; the rest of this document assumes it.

| # | Question | Recommendation |
|---|---|---|
| 1 | **Who is one outpost for?** One person, or everyone in that home with an account? | One account and its profiles. A family already shares one account through profiles, and the box then holds one person's data only |
| 2 | **While online, can it also play what it doesn't keep?** | Yes, from the main server. Otherwise people have to switch servers to see the rest |
| 3 | **Who picks what's kept?** | OnScreen does, from what the person is watching. They can pin titles, and the admin sets the limits |
| 4 | **Which quality?** | The original if it isn't larger than a limit, otherwise a 1080p copy made by the main server. See [Quality](#quality) |
| 5 | **What if an outpost never comes back online?** | Its files lock after 60 days without contact. The admin can change that or turn it off |
| 6 | **Can people add their own films to it?** | No. It would need backups, scanning and an admin of its own. That's a normal OnScreen server, linked |

## 1. What it's like to use

- **Setting it up:** the person gets a small box, or installs the outpost on a
  computer they have. It shows a page that asks for a code. The admin makes one
  on the person's account page, and that's all.
- **At home, online:** the TV uses the outpost as its server. Everything the
  person can see on the main server is there. What's kept plays from the box;
  the rest comes through it from the main server.
- **At home, offline:** the lists show only what's kept. Playing, resuming,
  subtitles and profiles work as always.
- **Away:** the phone uses the main server directly, as today. A film started
  at home resumes there.
- **Back online:** what was watched is sent to the main server, and the box
  fetches what's next.

**The apps don't change.** They see an ordinary OnScreen server. That's why the
lists leave out what isn't kept while offline: today's apps couldn't mark it.

## 2. The connection

The outpost always calls the main server, so **nothing has to be opened in the
person's home**. The main server needs an open port, or IPv6 if the home has
that too. This is one row of the table in
[Who can link](federation-design.md#who-can-link).

An outpost is a link with an owner: `links` gets a kind and a user. That link
can do only what the person may do. The main server checks every request
against their access **at that moment**: libraries, rating limit, labels, and
whether the account is still active.

## 3. The person's account

**Signing in works offline without the main server handing out passwords.**
The first time, the outpost asks the main server whether the password is right.
If so, it keeps its own hash of it, for the next time without internet. The same
goes for the PINs of profiles. The hash stored on the main server never leaves
it.

- Only the outpost's own person and their profiles can sign in.
- Whoever signs in with two-factor or through a provider (Google, SAML) pairs
  the TV with a code while online. It stays signed in after that.
- TVs stay signed in for 30 days after last use, as today, offline too.
- A changed password, a new rating limit or a closed account reaches the
  outpost when it's next online.

There is no admin on an outpost. The person has one page: what's kept, how much
space it takes, pins, when it may download, and "disconnect".

## 4. What it keeps

The main server makes the list, since it knows the whole history. The outpost
works down it until its space is used up:

1. **Pinned** by the person: a film, a season, a playlist
2. **Continue Watching**
3. **The next 3 episodes** of each show they're watching (the existing Next Up
   rule)
4. **Their watchlist**, films first
5. Optional, off by default: **what's new** in the libraries they pick

**Making room:** first what has been watched, then what has dropped off the
list. Never something that's pinned or playing. The page says so when the pins
alone don't fit.

**Copying** resumes where it stopped and is checked at the end. A title counts
as kept once the film, its subtitles, artwork and markers (intro, credits,
chapters) are all there. The person sets hours and a speed limit; the admin sets
a limit for all outposts together, so they don't fill the main server's upload.

**The first fill takes long.** 500 GB over a 20 Mbit/s upload is more than two
days. An outpost can be filled on the main server's network first, and then
carried home.

### Quality

A small box can't convert video in real time, so what it keeps has to play as it
is. The main server can already make such copies ahead of time ("optimized
versions"):

| | Per hour | On 500 GB | What's lost |
|---|---|---|---|
| Original, 1080p Blu-ray at 30 Mbit/s | 13.5 GB | 37 h | Nothing, if the person's TV plays it |
| Copy, 1080p at 8 Mbit/s | 3.6 GB | 139 h | HDR, surround sound, all but one audio track, picture-based subtitles |
| Copy, 720p at 4 Mbit/s | 1.8 GB | 278 h | The same |

Losing surround sound would be noticed on a good TV. So copies for outposts need
one addition to today's: keep the surround track beside the stereo one, and all
languages the person uses.

## 5. When the connection drops

| Situation | What happens |
|---|---|
| A kept title is playing | Nothing. It never needed the connection |
| A title is coming from the main server | It plays on for as long as it's buffered, then says that the connection is gone |
| Browsing | Within a minute, lists show only what's kept. Titles return when the link does |
| Search | Finds kept titles |
| Play states, ratings, favorites, playlists | Changed on the outpost, sent later |
| Requests, Live TV, DVR, settings | Not available offline, and the page says why |

## 6. Watch history

Both sides record what's watched, and exchange it as soon as they can.

- **Every event has its own id,** so one that is sent twice counts once.
- **The latest position wins.** "Watched" and "not watched" go by when they were
  set.
- **The outpost's clock may be wrong.** Small boxes such as a Raspberry Pi often
  have no battery for it, and after a power cut without internet they start at
  an old date. So events are numbered as well, and the two clocks are compared
  before events are taken over.
- **Scrobbles** to Trakt, Last.fm and ListenBrainz go out from the main server
  only, with the original time.
- **Watch limits** for children apply offline with what the outpost knows. Time
  used is added up later.

## 7. Security

**The box stands in someone else's home.** It can be opened, stolen or sold, so
the design assumes that whoever has it can read everything on it.

- **It holds little:** the kept files, one person's account and history, and its
  own key. No other accounts, no API keys, no settings, no file paths of the main
  server.
- **It can do little:** its key can ask only for what that person may see. It
  isn't an admin, and can't reach other outposts.
- **Films on it can be copied,** as with downloads on a phone. So each account
  needs the admin's permission to have one, and it's off by default.
- **Taking one away:** the admin removes it, and its key stops working at once.
  When it next calls, it's told to delete its files. If it never calls again,
  they lock after 60 days. That stops ordinary use, not someone who takes the
  disk out.
- **Encrypting the disk** is left to the operating system at first, with a short
  guide.

## 8. The box

| | |
|---|---|
| **Hardware** | A small PC (Intel N100 or similar), or a Raspberry Pi 5 with an SSD |
| **Software** | The normal image with one setting. It's published for both processors already (`linux/amd64`, `linux/arm64`) |
| **Memory** | Server, worker, PostgreSQL and Valkey together: about 310 MB at rest, measured with three films and an album. To be measured with a large catalog |
| **Installing** | One compose file, `docker-compose.outpost.yml` |
| **Turned off** | Scanning, metadata lookups, requests, Live TV, DVR, plugins, user management |
| **Backup** | None needed. A new box fetches everything again; only history that wasn't sent yet is lost |
| **Updates** | The admin sees each outpost's version. The main server works with outposts one minor version behind, and says when one is too old |

TVs find it by themselves through the existing search on the local network,
which needs host networking in Docker.

## Phases

Each is its own pull request, off by default until the first three are in.

| Phase | Contents | Size |
|---|---|---|
| **0. Linked servers, phase 2** | The catalog copy. Work in progress on `claude/link-2-browse`: it compiles, but is neither tested nor reviewed | L |
| **1. Pair** | The outpost setting and its first page, a link with an owner, the catalog limited to what the person sees, signing in on- and offline | M |
| **2. Keep and play** | The list, copying, space, playing kept titles, lists while offline, quality | L |
| **3. History** | Both ways, clocks, scrobbles, limits | M |
| **4. The rest, while online** | Playing through the outpost. The same work as linked servers, phase 3 | M |
| **5. Later** | A phone that switches between outpost and main server by itself; several people on one box; filling it from a USB disk | L |

**Phases 0 to 3 are the first release.** Phase 4 can follow, because the main
server is still there for everything else.

## Testing

- **In CI:** a main server and an outpost in Docker, on separate networks. Cut
  the connection while browsing, copying, playing and signing in, then compare
  both histories.
- **Every scheduled task** runs on an outpost and must not touch kept or mirrored
  titles, as planned for linked libraries.
- **On hardware:** a Raspberry Pi 5 with a catalog of 50,000 titles: memory, time
  to open Home, and two films at once.
- **For real:** a week in another home, with the router switched off now and
  then. On each TV app: play, seek, pause and resume without internet.

## Not known yet

- Whether PostgreSQL stays small enough on a Raspberry Pi with a large catalog.
- Which TV apps need the internet for anything else when they start.
- Amazon's rules: the Fire TV app hides linked libraries, because they come from
  a third party. An outpost has the person's own server behind it, so this may
  not apply. To be checked before phase 1.
