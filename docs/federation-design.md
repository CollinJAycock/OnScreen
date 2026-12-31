# Linked servers: design (federation)

Status: **draft 2, approved 2026-12-24.** Phases 1 to 4 are built and come in
v3.3.0, together with [outposts](outposts-design.md) ([decision 9](#decisions)).
Draft 1 (2026-11-05) is in this file's history. Its five decisions still
stand, one of them refined ([Decisions](#decisions)); what's new is how two
homes reach each other, and that has made the rest simpler.

Linked servers lets two independent OnScreen servers, each with its own admin,
accounts and database, share libraries. Someone who signs in to server A sees
the libraries server B shares with A next to A's own, in every app, and plays
them. There is no OnScreen account, relay or other central service.

This isn't the transcode fleet (extra machines converting for one server) or
HA ([ha-roadmap.md](ha-roadmap.md)), which assume one admin and one database.

| Term | Meaning |
|---|---|
| **Home server** (A) | The one the viewer signs in to. Owns accounts, permissions and watch history. |
| **Sharing server** (B) | The one that has the files. |
| **Link** | The connection between two paired servers. Either side can share, or both. |

## What changed since draft 1

| Draft 1 | Now | Why |
|---|---|---|
| The app fetches video straight from B | **A fetches it from B and serves the app** | See the next section |
| B needs a public address, a domain and a trusted certificate | **One open port, at either home.** No domain or certificate | The servers check each other's key, not a name |
| Remote titles in their own table, joined into every query | Ordinary libraries and items, marked as linked | Search, Home, playlists, limits and history work unchanged |
| Every app needs changes | **No app changes** | Apps only ever talk to A |
| Slips, pseudonymous tokens, cross-origin rules, clock leeway | Not needed for the first version | They return with the direct path ([phase 5](#phases)) |

## Why video goes through the home server

Draft 1 sent the app directly to B to save bandwidth. That holds only for a
viewer who is away from home:

| Viewer | Path | B's upload | A's download | A's upload |
|---|---|---|---|---|
| At home, on A's network | Direct | 1× | 1× | 0 |
| | Through A | 1× | 1× | **0** |
| Away | Direct | 1× | 0 | 0 |
| | Through A | 1× | 1× | **1×** |

At home, the film comes down the same internet connection either way. Away, it
costs A one upload, exactly as A's own films do.

Going direct has costs of its own, all of them networking:

- The web app is on HTTPS, so browsers refuse video from B unless B has HTTPS
  too. The Android and Roku apps trust only public certificate authorities. So
  B would need a domain and a certificate that renews itself.
- B's address would have to work from every TV and phone, so a home that can't
  open a port couldn't share at all.
- B would have to expose its whole web server to the internet, not one port
  that answers only paired servers.
- Every app would need to handle two servers and two sign-ins.

## 1. Reaching the other home

### Who can link

The link needs **one** of the two homes to accept a connection. It doesn't
matter which, or which one has the films: whoever can connect does, and
requests then flow both ways over that connection.

| The two homes | Works | How |
|---|---|---|
| One has a web address (a reverse proxy, a Cloudflare Tunnel) | Yes | The other connects through it |
| Both can open a port | Yes | Either connects |
| One can; the other can't (provider's shared address, strict router) | Yes | The closed one connects to the open one and stays connected |
| Neither, but one accepts IPv6 connections | Yes, if the other has IPv6 | An IPv6 firewall rule counts as an open port |
| None of these | **No** | Say so while linking, and explain what either home could change: a web address, a port rule, IPv6, or asking the provider for a public address |

**No VPN.** The link is one ordinary encrypted connection between the two
servers, like a browser's to a website. Neither home installs anything else or
joins the other's network, and the design never relies on one.

OnScreen can open the port itself: the link gets the same automatic port
mapping as Remote access (UPnP, PCP or NAT-PMP, `internal/portmap`), as a
second mapping for its own port. As there, it works with host networking or
outside Docker.

Some providers put many homes behind one public address (CGNAT), so there is
no port to open. The router gives this away by reporting a private "public"
address, and the page then says that the other home has to be the open one. Starlink's default is like this, though it does give every
customer IPv6; T-Mobile Home Internet customers report the same, with incoming
IPv6 blocked as well. Dynamic DNS doesn't help there: the name would point at
the provider, not the home.

### Addresses that change

**A server is identified by its key, not its address.** An address is only a
hint about where to try, so a wrong one fails harmlessly: if a home's old
address now belongs to a stranger, the handshake fails before anything is
sent.

Each side keeps a short list of addresses for the other, and tries the last
one that worked, then names, then the rest:

- **Names** the admin entered (dynamic DNS or their own domain), looked up
  again on every attempt.
- **What the other side sees.** On connecting, each server tells the other the
  address it came from. That's how a server learns its own public address
  without asking an outside service.
- **A local address** the admin entered by hand, for two servers on the same
  network.

What happens when an address changes:

| Change | Result |
|---|---|
| The home that connects out moves | It reconnects. Nothing to do |
| The home with the open port moves, and has a name | The other side finds it through the name, once dynamic DNS updates |
| The home with the open port moves, no name, but the other home has an open port too | It connects to the other home and passes on its new address |
| The home with the open port moves, no name, and the other home is closed | The link stays down until an admin enters the new address. **No need to pair again** |

So **dynamic DNS is needed only where one home has the only open port and its
address changes**. The link page says so when it applies. OnScreen won't update
dynamic DNS itself in the first version: most routers do, and so do small
containers such as ddclient.

### The connection

- **Its own TCP port**, `LINK_LISTEN_ADDR`, `:7369` by default. Closed until an
  admin turns linking on, and not needed at a home that only connects out.
- **TLS 1.3 with both servers' keys pinned.** Certificates are self-signed and
  only carry the key; names, dates and authorities are ignored, so nothing
  expires and wrong clocks don't matter. A caller without a paired key is
  refused in the handshake and never reaches any OnScreen code. **One
  exception:** while an invite is open, an unknown key may make one kind of
  request, presenting that invite. With no invite open it is refused like
  anyone else.
- **Post-quantum, with no fallback:**
  - *Agreeing on the secret:* X25519MLKEM768 or SecP384r1MLKEM1024, and nothing
    else. Both combine a classical and a post-quantum method, so an attacker
    must break both. Traffic recorded today stays private.
  - *Proving identity:* ML-DSA-65 keys, so nobody can later forge a server's
    key and pose as it.
  - *Encrypting the data:* TLS 1.3's own ciphers (AES-128-GCM on most
    machines). Quantum computers don't threaten these in the same way, and Go
    doesn't let a program choose between them.

  Both ends are OnScreen, so there is no older software to stay compatible
  with. A server that offers only classical methods is refused.
- **HTTP/2 inside.** Either server can make requests, whichever one connected.
  When both connect at once, one connection is kept by a fixed rule.
- **Kept alive** by a ping every 30 seconds, 10 while something is playing.
  Retries start at 1 second and slow to 1 minute.
- **Two ways in.** The link port must reach OnScreen untouched: forward it, or
  proxy it as plain TCP. A web proxy (nginx's `http` block, Cloudflare's proxy
  or Tunnel) ends the TLS connection itself. For those there is the server's web
  address: the other server opens a WebSocket at `/link/connect`, and the same
  TLS connection, with the same keys on both ends, runs inside it
  (`internal/link/web.go`). What is in between sees who is connected, when, and
  how much they send, but not what. Added 2026-12-31.
- **Direct first.** Where a server has both, others are told the direct
  addresses first: a way around costs time, and Cloudflare restricts video on
  its CDN to paid services.
- **HA:** the node holding the master lock runs the links; the others go
  through it (`internal/link/relay.go`). It says in Valkey where it is, and
  their requests are signed with a key made from `SECRET_KEY`.

### Testing the port

Nobody can test their own open port from inside their network, and we don't run
a service that could. The **other server** does it: after linking it connects
back to the address it saw and completes the handshake. The result ("Your port
is open" or "Your friend's server can't reach you: check the port rule, or your
provider may share addresses") appears on the link page, and is checked again
when an address changes.

### What was tested

A throwaway program ran both ends on one machine, through a simulated
connection with delay (2026-12-24, Go 1.26.12):

| Test | Result |
|---|---|
| B, with no open port, connects to A; A reads a film from B over it | Works |
| A stranger connects to A's port; B reaches a stranger at A's old address | Both refused in the handshake |
| One stream over 20 / 80 / 160 ms round trips | 1,494 / 410 / 207 Mbit/s: far above a home's upload |
| ffmpeg reads the film through A while the link drops twice for 5 s and returns on a new address | Output identical to reading the file directly |

A second program tested the handshake on Go 1.27.5:

| Test | Result |
|---|---|
| Paired servers | TLS 1.3, X25519MLKEM768, ML-DSA-65 |
| A stranger with its own ML-DSA key | Refused |
| The paired server offering only classical key agreement | Refused |
| A caller with an Ed25519 key | Refused |
| Cost of each connection | 20 KB and about half a millisecond, against 4 KB with Ed25519. Links stay open, so it's paid rarely |

Phase 1 was then tested as two complete servers in containers, on a made-up
internet with public-style addresses:

| Test | Result |
|---|---|
| Invite, then approve; and invite from the closed home, then reply code | Linked within a second |
| Neither home open | Says so, and what to do |
| The closed home gets a new address | Linked again after 38 s |
| The open home gets a new address, and its name follows | Linked again after 28 s |
| One side unlinks, or turns the feature off | The other side knows at once |

Most of those 28 to 38 seconds is noticing that the old connection is dead (a
ping every 30 s, given 10 s to answer).

Not tested yet: real routers, a real shared address, packet loss, IPv6, and
players' behaviour during a drop.

## 2. Linking two servers

1. One admin opens Settings › Linked servers › **Invite** and sends the code to
   their friend by any messenger. It holds the server's name, its key's
   SHA-256 fingerprint, its addresses and a one-time 256-bit secret. (The key
   itself is 1,952 bytes, too long to paste; it arrives in the handshake and
   must match the fingerprint.) The code lasts 24 hours and works once.
2. The friend pastes it. Their server connects and proves it holds the secret.
3. If it can't connect, it shows a **reply code** to send back, with its own
   key and addresses, and the first server connects instead. That covers an
   invite sent from the home with no open port.
4. The first admin sees the other server's name and key fingerprint, and
   approves.

Nothing is shared until an admin picks libraries. Each server makes its key on
first use and stores it encrypted in `server_settings`, with the key's type
(ML-DSA-65), so the type can change later without pairing again: the new key is
sent over the existing link.

A server restored from a backup keeps its key and its links. If the original is
still running, both would claim the same identity: each run announces a random
id, and the other side reports "two copies of this server are running" instead
of switching between them.

## 3. Sharing and access

**On the sharing server**, for each link and library:

- a **rating ceiling**: titles above it are never sent;
- **stream cap** and **conversion cap**, 2 each by default (both for the
  whole link);
- a **speed limit** for the link in Mbit/s, so a friend's film can't fill the
  home's upload;
- **Direct play only** (off by default): this server never converts for the
  link. The home server still can, on its own hardware;
- **Allow downloads** (off by default). It's the home server that goes by it:
  what plays there can't be told from a download here;
- **labels** to exclude.

**On the home server**, the link page lists what the other server shares, and
the admin adds the libraries they want. Each becomes a private library: no one
else sees it until the admin grants it. Each viewer's own rating ceiling,
labels and watch limits apply on top. The admin can rename a linked library,
put labels on its titles and add them to collections; everything else about it
is changed on the server it comes from.

**No passing on:** a linked library can't be shared again.

**Privacy.** The sharing server's admin sees which titles are playing and how
many viewers there are, not who they are: viewers appear under an id that means
nothing elsewhere. File paths, accounts and history never cross the link.

## 4. The catalog

A copies the details of what B shares into its own database, so browsing is
fast and still works while B is off. Linked libraries are ordinary rows:

| Change | Purpose |
|---|---|
| `links` (new) | The peer: name, key, addresses, status, limits, last seen |
| `link_shares` (new, on B) | Which libraries, with which limits |
| `libraries.link_id` (new column) | Marks a library as linked |
| `link_items` (new) | Local id ↔ B's id, the hash it was copied at, and what's hidden as a duplicate |
| `media_files.file_path` | `link://<link>/<file id>` in place of a path |

- **Sync compares, then fetches.** For each library B sends a list of what A
  may see: 25 bytes for each title, with a hash of everything that would be
  sent for it. A fetches only the titles whose hash differs, 100 at a time, and
  removes those not in the list. There is no cursor and no log of changes to
  get out of step: a missed message, a new rating limit, a restored backup and
  a first copy are all the same operation. When nothing changed, B answers
  "same as before" without sending the list. The hashes are keyed with a secret
  of B's, so A can't use them to test guesses about what B doesn't send.
- **It runs** when the link comes up, when B says something changed, and every 15
  minutes. B says so at once when its admin changes what is shared, and within 20
  seconds when a title in a shared library was added, removed or changed; A looks
  at most once a minute if that goes on. B's message says no more than that, but
  it also comes for titles that are held back.
  Each server is copied separately, so a slow one doesn't hold up the others.
- **Ids are worked out, not assigned.** A title's id on A is a hash of B's key
  and B's id. So the same title always has the same id, watch history survives
  a library being withdrawn and shared again, and B can't choose an id that
  belongs to one of A's own titles or another server's.
- **Copied with each title:** details, external ids, ratings, streams,
  chapters, intro and credits markers, and loudness. Not B's labels, which may
  be private. A never analyses B's files. (Whether an MP4 can start before it
  has fully loaded comes with playing.)
- **Fetched when needed, then cached by A:** artwork, seek previews and
  subtitles. Artwork is kept for a month, and removed as soon as its title is.
  B extracts subtitles held inside a film, because doing it from A would pull
  the whole film over the link.
- **Shared types at first:** films, shows, anime, cartoons and music.
  Audiobooks, books and photos come later.

**The main risk is a background job treating a linked library as local files.**
These must skip linked libraries: scanning, metadata refresh, missing-file
clean-up, integrity checks, seek previews, intro detection, loudness, subtitle
OCR and downloads, NFO files, pre-encoding, art refresh, and duplicate
detection by hash. So must editing, matching and deleting from the item page.
Each gets the check in its query, and one test runs the query of every such job
against a library and its linked copy: it must find work in the first and none
in the second. Another fails when a new library, title or file route hasn't
been sorted into those that work on a linked title and those that refuse it.

**Duplicates:** a film or album A already has is hidden, by external id. A show
is hidden only if A has every episode B has; otherwise both appear, B's marked
with its server's name, so no episode gets lost. A copy counts only if everyone
who can see the linked library can see that copy too; otherwise someone could
lose both.

**Measured** on one PC: a first copy of 64,000 titles takes 20 s, a check that
finds nothing new 1 s, and looking for duplicates among as many of A's own
titles half a second.

## 5. Playing

A decides how to play a linked title just as it does its own, and reads the
file through the media store, where S3 storage plugs in today:

| The app can play the file | Link fast enough | What happens |
|---|---|---|
| Yes | Yes | A passes the file's bytes through, untouched |
| No | Yes | A converts it on its own hardware, reading from B |
| Either | **No** | B converts it to fit the link, and A passes that on |
| Either | No, and B is direct play only | Not played, with the reason |

- **Upload speed is the real limit.** Roughly, a 1080p web release needs 5–10
  Mbit/s, a 1080p Blu-ray 20–40, and a 4K Blu-ray 50–100. Many cable
  connections upload at 10–40. "Fast enough" is the lower of the link's speed
  limit and what recent streams really reached, less a fifth for scenes that
  need more, and less what others are watching over it. A short test once a day
  tells before anybody watches. As long as nobody knows, the original is tried.
- **B converts like a worker of A's.** A sends numbers and file ids, and fetches
  the pieces as it does from its own transcode fleet. It never sends paths or
  arguments, and B checks every number. Playlists are written anew at A, so that
  no address of B's gets to a player.
- **Short drops don't stop playback.** A asks again from the byte it had
  reached. The player notices only if its buffer runs out first.
- **Converting reads the film from A's own `/media/stream`**, as remote workers
  do now, so ffmpeg and the workers need no link code. `buildSourceURL` returns
  nothing when the server finds no LAN address; the built-in worker will need a
  loopback one.
- **Night mode, video speed, subtitles, Chromecast and downloads** work as they
  do for A's own titles, since A does the work.
- **Now Playing** shows the stream on both servers, and either admin can stop
  it.

## 6. When something goes wrong

| Situation | What happens |
|---|---|
| B is off | Its titles stay listed, marked offline. Play says which server can't be reached |
| Either admin unlinks | The key is removed, the connection closes, streams stop. A removes the library, as when a library is deleted |
| B stops sharing a library | New requests are refused at once, and A hides its titles and pictures within seconds. The empty library stays, marked, until A's admin removes it, so who may see it and their history are still there if B shares it again |
| The servers run different versions | They agree on a protocol version when connecting; unknown fields and types are skipped. Too far apart: the link says which one to update |
| A's connection is slow for a viewer who is away | A converts for them, as with its own films |

## 7. Security

- **What's exposed:** one port that answers only paired keys, with a limit on
  half-open handshakes. The web app and API needn't be reachable from outside.
- **What a linked server can do:** list and read what's shared with it, within
  its limits. Requests are checked against the shares each time, not only at
  sync.
- **What to trust it with:** treat a linked server like someone who can put
  files in your library, because A's ffmpeg and image code will read what B
  sends. All of it goes through the existing protections (`internal/ffsafe`,
  `mediastore.SourceURL`), and details get the plugin host's checks plus
  stripping of control and text-direction characters.
- **Addresses learned from a peer** must be public, number at most 8, and are
  tried at a limited rate, so a peer can't use A to probe A's own network or to
  flood someone else. A private address works only when an admin typed it in,
  and shared provider addresses (100.64.0.0/10) never do.
- **Admin actions** (invite, approve, share, unlink) go in the audit log.

## 8. App stores

Apps don't change, but policies still apply. Amazon has rejected builds over
media from third-party sources, so the server hides linked libraries from the
Fire TV app. The Android apps say which one they are from v3.3.0 on
(`X-OnScreen-App`). Older ones can't be told apart, so the server hides linked
libraries from all of them until they are updated.

## Phases

| Phase | Contents | Size |
|---|---|---|
| **1. The link** | Go 1.27 for CI and the release binaries (ML-DSA needs it; the Docker images already build with it). Keys, port, invites, connecting from either side, address list, port test, status page | M |
| **2. Browse** | Catalog copy, grants, keeping background jobs away, artwork, duplicates | L |
| **3. Play** | Reading through the link, subtitles and seek previews from B, caps and speed limit, Now Playing on both | M |
| **4. Slow links** | B converts to fit. Built, with downloads, "direct play only" and all nodes of a cluster | M |
| **5. Later** | Direct path for viewers who are away (its tokens need post-quantum signatures too, so not draft 1's PASETO v4); two closed homes introduced by a third server they're both linked to (won't work with every router); audiobooks, books, photos; search and tools for many links | L |

**Phases 1–4 are the first release.** Without 4, 4K films fail for many homes.
Each phase is its own pull request, off by default until all four are in.

## Testing

- **On one machine, in CI:** two servers in Docker on separate networks behind
  simulated routers. Every row of [Who can link](#who-can-link) and
  [Addresses that change](#addresses-that-change), with added delay, loss and a
  10 Mbit/s upload.
- **For real:** a laptop running a second server on a phone's hotspot (phone
  networks usually share addresses) linked to a server at home; then two actual
  homes.
- **On devices:** play, seek, pause for 10 minutes, and drop the link mid-film
  on each app.

## Decisions

Settled 2026-11-06:

1. **No LAN discovery** of other servers.
2. **Default caps:** 2 streams and 2 conversions for each link.
3. **Direct play only** is a switch for each share.
4. **Allow downloads** is a switch for each share, off by default.
5. **Duplicates:** the home server's copy wins. This draft refines it for shows
   the home server has only part of (section 4).

Settled 2026-12-24:

6. **No VPN**, not even as a fallback for homes that can't open a port.
7. **Post-quantum encryption** for the link: key agreement and identity, with no
   classical fallback.
8. **Video goes through the home server.** The direct path may come later, for
   viewers who are away.
9. **It comes in v3.3.0,** which waits until phases 1 to 4 and outposts are
   complete. Settled 2026-12-30. (From 2026-12-26 until then, v3.3.0 was to come
   out first.)

## Sources

- Cloudflare: [terms for video on its CDN](https://www.cloudflare.com/service-specific-terms-application-services)
- Starlink: [IP addresses and incoming ports](https://starlink.com/support/article/ac09301b-cef6-a125-c251-856196a77f92)
- T-Mobile Home Internet: [customer reports on incoming IPv6](https://www.t-mobile.com/community/discussions/plans-features/home-internet-service-ipv6-traffic-is-all-filtered-even-when-using-a-netgear-lte/51552)
