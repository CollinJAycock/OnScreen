# Outposts: design

Status: **draft 7, 2026-12-31.** All questions are [decided](#decisions), and phases 0
to 4 are built.
[outposts.md](outposts.md) is the guide.

An outpost is a small OnScreen server in someone's home. It belongs to one
**household** with accounts on your server, and keeps part of what they can
watch on its own disk, in original quality. When the connection drops, their
TVs go on playing.

| Term | Meaning |
|---|---|
| **Main server** | Yours: all files, all accounts, one admin |
| **Outpost** | The small server in a household's home |
| **Household** | The accounts the admin put on that outpost, with their profiles |
| **Kept** | On the outpost's disk |

## How it differs from what we have

| | Linked servers | Outpost | Phone downloads |
|---|---|---|---|
| Joins | Two servers with their own admins | One server and a small part of itself | A server and a phone |
| Accounts | Separate | The same people on both | The same person |
| Files | Stay where they are | Copied when picked | Copied by hand |
| Without the link | Titles are listed, but don't play | Kept titles play | Downloads play |
| Watch history | Stays with the viewer's server | The same on both | Sent back later |
| Devices | All apps | All apps in that home, TVs above all | That phone |

Outposts build on the link from [linked servers](federation-design.md): the
same encrypted connection, the same pairing by code, the same copy of the
catalog. Its rules stay: **no VPN**, and **post-quantum encryption with no
fallback**.

## Decisions

Settled 2026-12-30:

1. **An outpost is for a household,** not for one person.
2. **A title plays from the outpost if it has it and can stream it to that
   device.** Otherwise it comes from the main server.
3. **Kept files are the originals.** No smaller copies.
4. **The person who looks after the box picks what's kept.** Nothing is copied by
   itself. (Changed 2026-12-31, after the first real use. Until then OnScreen picked
   it, from what each person was watching, and everyone could pin titles.)
5. **One account looks after the box in the home.** The admin names it. It picks
   what is kept, sets space, hours and speed, and can disconnect the box.
6. **An outpost that never comes back online locks its files after 60 days**
   without contact. The admin can change that or turn it off.
7. **No films of the household's own on it.** That would need backups, scanning
   and an admin of its own, which is a normal OnScreen server, linked.
8. **The next release has outposts complete,** and isn't made before. So nothing
   of this needs a branch of its own: every phase goes into main.

## 1. What it's like to use

- **Setting it up:** the household gets a small box, or installs the outpost on a
  computer they have. It shows a page that asks for a code. The admin picks the
  accounts, makes the code, and that's all.
- **At home, online:** the TVs use the outpost as their server. Each person signs
  in as always and sees everything they can see on the main server.
- **At home, offline:** the lists show only what's kept. Playing, resuming,
  subtitles and profiles work as always.
- **Away:** the phone uses the main server directly, as today. A film started at
  home resumes there.
- **Back online:** what was watched is sent to the main server, and the box
  copies what was picked meanwhile.

**The apps don't change.** They see an ordinary OnScreen server. That's why the
lists leave out what isn't kept while offline: today's apps couldn't mark it.

## 2. Where a title plays from

For each title and device, in this order:

| | The title | While online | While offline |
|---|---|---|---|
| 1 | Is kept, and the device plays the file as it is | **Outpost** | **Outpost** |
| 2 | Is kept, and the outpost can convert it fast enough for that device | **Outpost** | **Outpost** |
| 3 | Is kept, but the outpost can't convert it fast enough | Main server | Doesn't play, with the reason |
| 4 | Isn't kept | Main server | Isn't listed |

"From the main server" still goes through the outpost, because the TV knows only
one server. It uses the main server's upload, as for anyone away from home.

**What a small box can convert:**

| Needed | How hard |
|---|---|
| Another container (MKV to what the TV takes) | Copies the streams. Any box can |
| Sound the TV can't play (often DTS or TrueHD) | Light. Any box can |
| The picture: another codec, HDR to SDR, drawing picture-based subtitles | Heavy. Needs a graphics unit that can do it, so not a Raspberry Pi |

At its first start, an outpost measures with a short test how fast it converts,
and goes by that instead of guessing.

**The price of originals is row 3.** Someone could find on the evening the
internet is out that a film doesn't play on their TV. The outpost can tell
beforehand: every app already sends what its device can play
([capability profiles](capability-profiles.md)), and one function decides what
that means for a file. So the outpost remembers the TVs in the home and checks
each title when it's kept. The page then says, for example, "3 titles won't play
on the bedroom TV without internet".

If the main server has a title in **several versions**, the outpost keeps the best
one that the TVs in that home play from the box.

## 3. The connection

The outpost always calls the main server, so **nothing has to be opened in the
home**. It connects through the main server's web address, or to its link port.
This is one row of the table in
[Who can link](federation-design.md#who-can-link).

An outpost is a link with a list of accounts. It can do only what they may do
together, and says for whom it asks. The main server checks each request against
that account's access **at that moment**, and refuses any account that isn't on
the list.

## 4. The household's accounts

**The catalog on the outpost** has every title that at least one of them may see,
and for each title who that is. The main server works that out from libraries,
rating limits and labels, so the outpost never needs the rules themselves, and a
child's profile stays limited offline too.

**Signing in works offline without the main server handing out passwords.** The
first time, the outpost asks the main server whether the password is right. If
so, it keeps its own hash of it, for the next time without internet. The same
goes for the PINs of profiles. The hash stored on the main server never leaves
it.

- Only accounts on the list can sign in, and their profiles.
- Two-factor sign-in works while online: the main server checks both steps. Whoever
  signs in through a provider (Google, SAML) uses a code, on the TV or in the browser,
  and approves it on the main server. Both stay signed in after that, offline too.
- TVs stay signed in for 30 days after last use, as today, offline too.
- History, favorites and ratings stay private to each account, as on the main
  server.
- **Sign-ins must survive a wrong clock.** A sign-in is valid from the moment it is
  made, for 30 days. A small box often starts with an old date and puts it right
  once it has internet, which can be a jump of weeks: a step back makes a sign-in
  "not valid yet", and a big step forward ends it. So on an outpost they go by how
  long the box has been running as well. Seen on 2026-12-30: a step back of one
  second was enough for a refusal. (Not covered: a box that was off for more than 30
  days, starts without internet, and is restarted before it gets the right time.)
- A changed password, a new rating limit or a closed account reaches the
  outpost when it's next online. When someone moves out, the admin takes their
  account off, and their data on the box is deleted.
- An account can be on several outposts, for a child with two homes, say. The
  main server keeps the history together.

There is no admin on an outpost, only the page for whoever looks after it.

## 5. What it keeps

Only what the person who looks after it picks: a film, a show, a season, an episode, an
album, or on the main server a playlist. The main server remembers the picks, since it
knows what is in them and who may see it, and tells the outpost which titles that makes.

**Making room:** nothing is removed for a new pick. One that doesn't fit waits, and leaves
the room to smaller ones. The page says so. Watched titles stay until they're removed; the
page marks what the viewer has watched.

**Taken off** means deleted, as soon as nobody is watching it. The main server writes down
what was taken off and says so for each title that the outpost has. So nothing is deleted
because it's missing from a list: after a merge of two entries, a restored backup or with an
unplugged drive there, the copies stay. The page shows those that aren't picked any more.

**Copying** resumes where it stopped and is checked at the end. A title counts
as kept once the file, its subtitles, artwork and markers (intro, credits,
chapters) are all there. The household sets hours and a speed limit; the admin
sets a limit for all outposts together, so they don't fill the main server's
upload.

### How much fits

| Original file | Per hour | On 1 TB | On 2 TB |
|---|---|---|---|
| 1080p web release, 8 Mbit/s | 3.6 GB | 278 h | 556 h |
| 4K web release, 20 Mbit/s | 9 GB | 111 h | 222 h |
| 1080p Blu-ray, 30 Mbit/s | 13.5 GB | 74 h | 148 h |
| 4K Blu-ray, 70 Mbit/s | 31.5 GB | 32 h | 63 h |

**Copying originals takes long.** 1 TB over a 20 Mbit/s upload is almost 5 days,
in which nobody else can use that upload. On the main server's own network it's
about 3 hours. So the setup suggests filling the box there first, before it's
carried home. The page shows how far it is and how long the rest will take.

## 6. When the connection drops

| Situation | What happens |
|---|---|
| A kept title plays from the outpost | Nothing. It never needed the connection |
| A title is coming from the main server | It plays on for as long as it's buffered, then says that the connection is gone |
| Browsing | Within a minute, lists show only what's kept. Titles return when the link does |
| Search | Finds kept titles |
| Play states, ratings, favorites, playlists | Changed on the outpost, sent later |
| Requests, Live TV, DVR, settings | Not available offline, and the page says why |

## 7. Watch history

Both sides record what's watched, and exchange it as soon as they can.

- **Every event has its own id,** so one that is sent twice counts once.
- **The latest position wins.** "Watched" and "not watched" go by when they were
  set, and so do ratings, favorites, the watchlist, and each title of a playlist: also
  that something was taken away.
- **The outpost's clock may be wrong.** Small boxes such as a Raspberry Pi often
  have no battery for it, and after a power cut without internet they start at
  an old date. So the box's time goes on evenly from the last one it knew, however the
  clock is set. The two clocks are compared before anything is sent, and what was
  noted since they last were is moved by the difference.
- **Changes are numbered** on each side, and each asks for what comes after the last
  number it has. A main server that was restored from a backup is asked for a number that it
  never gave out. Then both say everything again; the main server does so once a week as well.
- **What the main server can't take now,** because the title is away or closed to that
  person, the outpost keeps. It tries again when the title is back, and every hour.
- **A deleted playlist stays deleted,** also when somebody goes on with it elsewhere. What
  was on it isn't there any more to be brought back.
- **Scrobbles** to Trakt, Last.fm and ListenBrainz go out from the main server
  only, with the original time.
- **Watch limits** for children apply offline with what the outpost knows. Time
  used is added up later.

## 8. Security

**The box stands in someone else's home.** It can be opened, stolen or sold, so
the design assumes that whoever has it can read everything on it.

- **It holds one household:** the kept files, those accounts with their history,
  and its own key. No other accounts, no API keys, no settings, no file paths of
  the main server.
- **It can do little:** its key can ask only for what those accounts may see. It
  isn't an admin, and can't reach other outposts.
- **The password hashes on it are its own,** but a thief could still try out weak
  passwords against them. So when the admin reports a box as stolen, OnScreen
  signs its accounts out everywhere and asks each of them for a new password.
- **Films on it can be copied,** and they are originals. So only the admin can
  set one up, and picks the libraries it may keep files from.
- **Taking one away:** the admin removes it, and its key stops working at once.
  When it next calls, it's told to delete its files. If it never calls again,
  they lock after 60 days. That stops ordinary use, not someone who takes the
  disk out.
- **Encrypting the disk** is left to the operating system at first, with a short
  guide.

## 9. The box

| | |
|---|---|
| **Hardware** | A small PC (Intel N100 or similar) or a Raspberry Pi 5, with an SSD of 1 TB or more. The PC is the better choice: its graphics unit can convert video (to be tested) |
| **Software** | The normal image with one setting. It's published for both processors already (`linux/amd64`, `linux/arm64`) |
| **Memory** | Server, worker, PostgreSQL and Valkey together: about 310 MB at rest, measured with three films and an album. To be measured with a large catalog |
| **Installing** | One compose file, `docker-compose.outpost.yml` |
| **Turned off** | Scanning, metadata lookups, requests, Live TV, DVR, plugins, user management |
| **Backup** | None needed. A new box fetches everything again; only history that wasn't sent yet is lost |
| **Updates** | The admin sees each outpost's version. The main server works with outposts one minor version behind, and says when one is too old |

### Finding it

Settled 2026-12-31. (Until then this said that the apps find it through a search on the local
network. The server answers one, but no app ever sent it, and the apps for LG and Samsung TVs
can't.)

**The main server tells the apps.** An app is signed in there. It asks for the outposts of its
household (`GET /api/v1/outposts/home`) and hears where each is in the home: the addresses at
which devices have reached it, and the box's own if it knows it.

1. **Is it the right one?** Somebody else's device can have that address on another network. So
   the app makes up a number, and the box proves with a key that it is the one, for this
   address (`internal/linkshare/home.go`). Until then the app says nothing about itself. Each
   person has a key of their own: with one for everybody, a member of the household could pose
   as the box to the others. This doesn't protect against somebody in the same network who
   reads along or stands in between: in the home the apps speak plain HTTP, as with any address
   that is typed in.
2. **Signing in** takes a code that the box makes and the app approves on the main server,
   where it is signed in. Nobody types anything, and nobody looks at it. So the app says for
   which box the code is, and the main server approves no other: a fake box could pass on a
   code of the main server itself, and be signed in there.
3. **From then on** the app tries the box first, for a second or two, and otherwise uses the
   main server. It remembers the box, so it finds it without internet too.
4. **Never another person:** the app changes between the two only as the same person. Somebody
   who switched to a child's profile on the box doesn't end up in the parent's account. A
   session that was opened with a profile's PIN can't approve codes. So the app signs in on the
   box with the account that it was signed in with, and the PIN is asked for there again.

**The desktop app and the Xbox app** have a native part around a web page, and that part does
the finding: it asks for the proof, signs in on the box, keeps both sign-ins and says which
server the page shows. The page says when it can change, since only the page knows whether
something plays.

- Only one of the two ever renews a sign-in, because two uses of one refresh token end all of
  somebody's sessions: the page renews the one of the server that it shows, and the native part
  the main server's while the box is shown. When the answer to a renewal is lost, the native
  part tries again for up to 90 seconds: for two minutes the server only refuses a token that was
  used already, and later that ends all of somebody's sessions. After that the sign-in isn't used
  again, also not after a restart, and people sign in on the main server anew. A proxy's 502, 503
  or 504 is no answer either. The app doesn't start a renewal while it closes, or while the Xbox
  suspends it. That a computer is going to sleep, the desktop app doesn't know.
- **In the desktop app** the page is part of the app and talks to a server by its address. So a
  change is a reload with another address and the other sign-in, both of which stay in the
  system's keychain (`clients/desktop/src-tauri/src/home.rs`, `web/src/lib/home.ts`).
- **On the Xbox, and in the desktop app's TV mode,** the page comes from the server. A page of
  `https://main` can't ask `http://192.168.1.20` anything, and each has a storage of its own. So
  a change loads the other server's page, which gets its sign-in from the native part, in a
  message and never in an address, and says when it has renewed it
  (`clients/xbox/shell/Home.cs`, `clients/desktop/src-tauri/src/tv_home.rs`, and
  `clients/xbox/src/lib/home.ts` for the page). The two pages may be of different versions. The
  shell offers what it can do, and to a page or a shell that doesn't know it nothing changes.
- **One person at a time:** when somebody else signs in on one of the two servers, or opens a
  child's profile with its PIN, the sign-in on the other is dropped. So there is no parent's
  account left to end up in.
- **Without a sign-in** the app still knows the box: its id, its key and its addresses, but no
  token. A PIN's session ends after an hour, and people sign out, and either can happen without
  internet. When the main server gives no answer then and the box proves itself, the app opens
  the box's sign-in page. There one can sign in if the password was entered on that box before,
  while it was online: it can't check another one alone. As the app signs in by itself, that is
  often not so. So before somebody signs out on the box, or switches to a profile with its PIN,
  while the main server gives no answer, the app says what that means, and Cancel is chosen. As
  long as nobody has signed in there, the app goes back once the main server answers. Only
  "Change server" makes it forget the box, or the main server saying that there is none.
- **Is the main server there?** Its own answer says yes, and no answer or a proxy's 502 to 504 says
  no. Anything else is unclear to the native part, which knows neither a home's own certificates
  nor how to pass for a browser: a TLS error or somebody else's page may be a server that the web
  view reaches, or a router that answers for everybody while the internet is down. Then the app
  starts on the main server and believes the page, which asks a second time before it leaves for
  the box. The way back is the same: the desktop app's page asks the main server itself, every 15
  seconds; the TV app's page can't, so now and then the app opens the main server's page (in TV
  mode the desktop UI) to find out, after half a minute and then less and less often, at least
  every 10 minutes. With such a certificate the native part can't sign in on the box by itself
  either, so there the app stays on the main server.
- **A box that says nothing any more** (its plug was pulled) is left when a request has had no
  answer for 3 seconds and it doesn't prove itself within 3 more, but only if the main server is
  there. The main server is left when a request got no answer and it doesn't say within 3 seconds
  that it is there; if it does, the app moves to the box the next time that the user is on Home. It
  looks for the box again every 5 minutes. A film, a channel or music isn't interrupted as long as
  it goes on; music that has had nothing to play for 20 seconds doesn't count any more. A paused
  queue, an open book or a form that somebody has typed into keep the app where it is only as long
  as that server answers. Who is signed in on the box alone, with a child's profile for
  example, comes to the main server's sign-in page then, and is back on the box within half a
  minute after it answers again.
- **The box proves itself again** before the app sends it a token, at most 10 seconds after the
  last time: a laptop wakes up in another network, where somebody else's device has the address.
  That goes for the requests of the page and of the native part, for the event stream, for every
  request of the desktop app's own music player, and for the playlists and segments of a film
  that comes in pieces (HLS). What the web view loads by itself can't be asked first. When the
  page notices that it slept or that the network changed, it takes the pictures that aren't
  there yet out of the page until the box has proven itself. What remains, and can reach another
  device at that address:
  - a film, an audiobook, or music outside the desktop app's own player, that the web view plays
    from the file itself: it goes on asking for the next part of the file;
  - pictures that the page adds just then, and those that are a background (the large picture
    behind a title, the previews in the seek bar);
  - whatever the web view asks for before the page has noticed: up to 2 seconds after waking up.

  These requests have a token in their address. It is good for a day at most, for the pictures,
  the streams and the notifications of this person on this box, and changes nothing there. The
  sign-in itself is never in them.

**When a device can't reach the box** it isn't worse off than without one, but has nothing when
the internet is down. So it isn't kept quiet: a device that is in the same home and gets no
answer says so, and the page of the box names it. Whether it is in the same home shows by the
public address of both. Where that can't be told, a TV counts and a phone doesn't. The page has
the usual reasons: the firewall of the computer it runs on, or Wi-Fi that keeps devices apart. There is no
way around those. A TV app can only open connections, so the box has to accept one.

## Phases

Each is its own pull request, off by default until all of them are in.

| Phase | Contents | Size |
|---|---|---|
| **0. Linked servers, phase 2** | The catalog copy. In main since 2026-12-30 (#447) | L |
| **1. Pair** | The outpost setting and its first page, a link with a list of accounts, the catalog with who may see what, signing in on- and offline. In main since 2026-12-30 (#448) | L |
| **2. Keep and play** | The lists, taking turns, copying, space, playing from the box, the check for each TV, lists while offline. In main since 2026-12-31 (#449) | L |
| **3. History** | Both ways, clocks, scrobbles, limits. In main since 2026-12-31 (#450) | M |
| **4. From the main server** | Playing what the box doesn't have or can't convert. The same work as phases 3 and 4 of linked servers: reading through the link, and converting on the other side. Playing in main since 2026-12-31 (#451) | L |
| **5. Later** | A phone that switches between outpost and main server by itself; filling the box from a USB disk | M |

**Phases 0 to 4 come in the next release, v3.3.0,** which waits for them.
Decision 2 needs phase 4: the TVs know
only the outpost, so without it they'd lose everything that isn't kept.

Phases 0 and 4 are also what linked servers still need, so that feature would be
finished along the way.

## Testing

- **In CI:** a main server and an outpost in Docker, on separate networks. Cut
  the connection while browsing, copying, playing and signing in, then compare
  both histories.
- **Access:** two accounts and a child's profile with different libraries, rating
  limits and labels. What each one sees must be the same on both servers, and
  offline a subset of it.
- **Every row of [Where a title plays from](#2-where-a-title-plays-from),** with
  devices that differ in what they play.
- **Every scheduled task** runs on an outpost and must not touch kept or mirrored
  titles, as planned for linked libraries.
- **On hardware:** a Raspberry Pi 5 and an N100 with a catalog of 50,000 titles:
  memory, time to open Home, two films at once, and what they can convert.
- **For real:** a week in another home, with the router switched off now and
  then. On each TV app: play, seek, pause and resume without internet.

## Not known yet

- Whether PostgreSQL stays small enough on a Raspberry Pi with a large catalog. On a
  PC, 64,000 titles labelled for a household of four open a library in 78 ms (12 ms
  without labels) and page 1,000 of it in 152 ms.
- Whether converting on Intel's graphics works in our image. The drivers are in
  it since v3.1, but haven't been tried on hardware.
- Which TV apps need the internet for anything else when they start.
- Amazon's rules: the Fire TV app hides linked libraries, because they come from
  a third party. On an outpost it shows them, as it shows the same titles when it is
  connected to the main server directly: they come from the household's own server.
  Amazon hasn't been asked.

## Found while building phase 4

- **The main server is one more worker** to the box. A conversion there has an address like
  one on a worker of the transcode fleet, so quality steps, jumping and Now Playing needed no
  code of their own. The box still decides everything; the main server gets numbers and file
  ids, checks them, and looks up by itself what the film is like and where it is.
- **How fast a line is** shows only while somebody waits for it. A player that has enough
  takes less than it could, and what came meanwhile is then there at once.
- **What is on its way keeps everything else waiting.** At 3 Mbit/s, somebody who jumped
  waited ten seconds for what they no longer wanted. Over a slow line a film is now asked for
  in pieces of a second and a half.
- **A film on the main server is a path** like any other, `link://<link>/<file>`. What opens
  files asks the media store, which reads those over the link. So direct play, repackaging,
  converting, seeking and stacked films needed no code of their own.
- **ffmpeg gets an address on the box itself,** on the loopback interface and behind a secret
  that is another one after each start. The beginning of every file is looked at before
  anybody gets it: a playlist under a film's name would have ffmpeg fetch what that lists,
  from the home's network.
- **A connection that is dead doesn't say so.** Noticing it took up to 40 seconds. While
  somebody waits for their film, it is asked after 8, and replaced.
- **What was cut out of a film** (text subtitles) is asked for as such. Reading it here would
  take all of the film.

## Found while building phase 3

- **Triggers note the changes,** not the code that makes them. So a new page, an import or a
  merge of two titles can't forget to. For people without an outpost they do nothing. A
  progress report of somebody who has one takes 0.1 ms longer.
- **A title that goes takes nothing along.** When a library is taken from an outpost, its
  rows go there, and with them favorites and ratings. That isn't something anybody did, so
  the main server isn't told, and it sends them again when the title is back.
- **The clocks of a database and its server** differ by a little, and so do those of any two
  computers. The box's time follows the main server's to a quarter of a second, and nobody's
  times are changed because they are a few seconds ahead: the same thing would then have two.
- **Trakt takes one request a second,** so what somebody did goes there in one. It leaves out
  a second stop of the same film by itself only when a player tells it, so the main server
  does that for what comes from outposts.
- **PostgreSQL's compiler** (JIT) made the question "everything about this person" 30 times
  slower than it is without, so it's off for the exchange.
- **Restarted several times without internet, with a wrong clock:** only the time since the
  last start can be put right exactly. What was watched before keeps its order.
- **A box that was away for long** needs up to a minute to connect again, since it tries less
  and less often. Then it has sent everything within a second or two.

## Found while building phase 2

- **A title that is kept has its place on the outpost's disk as its file's path.** So
  playing, converting, subtitles and seek pictures needed no code of their own. Every
  scheduled task goes by the library and not the path, so none of them touches it.
- **"Kept" is a label too:** everything else has the label `away`, which is hidden from
  everybody while the main server can't be reached. One flag in the program does that, so
  going offline and back changes nothing in the database.
- **A clock that jumps** ends what Valkey keeps for a limited time. Tried with a film
  playing: up to about four hours nothing is noticed. Beyond that, a film that is being
  converted stops with an error, and goes on after pressing Play. Boxes save their clock,
  so that takes a power cut of hours, followed by internet that returns in mid-film.
- **An empty folder isn't an empty disk.** A USB disk that isn't there after a restart
  leaves one. The disk has a mark, and without it nothing is copied or forgotten.
- **Subtitle files next to a film** aren't kept, because the main server doesn't list them
  either. The ones it lists, downloaded or read from pictures, are.
