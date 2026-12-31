# OnScreen Roku Client

Roku channel for OnScreen. Targets RokuOS 11+ (the floor for SceneGraph
features we use plus modern HTTPS + HLS support). Written in BrightScript
+ SceneGraph; sideloaded for development, packaged as a `.zip` for Roku
Channel Store submission.

## Why a separate Roku client (instead of reusing web)

Roku doesn't ship a web browser embedding API. Channels are first-class
BrightScript apps that talk to the Roku firmware via SceneGraph (a
declarative XML UI framework) and the BrightScript runtime. The
trade-off vs. our web/Tauri/Android-TV path:

- **Pros:** native to the platform — built-in remote-control focus,
  HLS playback through the firmware Video node (zero work to plumb),
  tiny memory footprint, fast launch, runs on the cheapest TVs and
  sticks. Roku is the largest streaming OS in North America.
- **Cons:** BrightScript is its own language. No code reuse with
  web/Android. We re-implement the API client and view layer in
  BrightScript, the way Plex / Jellyfin / Emby all do.

## Prereqs

| Tool | Notes |
|---|---|
| Roku device | Stick, box, or built-in TV. Developer Mode enabled (see below). |
| Node.js 26+ | For the package + sideload scripts. |
| VS Code + BrightScript extension (optional) | Syntax highlighting, breakpoints. |

### Enable Developer Mode on the Roku

On the Roku remote: **Home × 3, Up × 2, Right, Left, Right, Left, Right**.
A "Developer Settings" screen appears — set a webserver password (you'll
need it for sideloading) and note the device's IP from
**Settings → Network → About**. Reboot when prompted.

The Roku now exposes a sideload web UI at `http://<ip>` and a developer
remote API at `http://<ip>:8060`.

## Project layout

```
roku/
├── manifest                         # channel metadata (no extension)
├── source/
│   ├── main.brs                     # entry point — instantiates MainScene
│   ├── api/
│   │   ├── Client.brs               # roUrlTransfer wrapper w/ Bearer auth
│   │   ├── Home.brs                 # the box at home: finding it, signing in there
│   │   └── Endpoints.brs            # path constants matching the Go server
│   └── util/
│       ├── Prefs.brs                # roRegistrySection-backed prefs (URL, tokens)
│       └── Json.brs                 # ParseJson / FormatJson helpers
├── components/
│   ├── MainScene.xml + .brs         # root scene; swaps Setup → Login → Home
│   ├── setup/                       # first-run server URL + login
│   ├── common/                      # ApiCallTask, HomeTask, menu dialog, card fields
│   ├── browse/                      # hub rows + RowList item presenters
│   └── playback/                    # Video-node-backed player scene
├── images/                          # channel art (icons, splash) — see images/README.md
├── i18n/                            # translation catalogs: en.json, es.json
└── scripts/
    ├── package.mjs                  # zip the project for sideload / store submit
    └── sideload.mjs                 # POST the zip to a developer-mode Roku
```

## Dev loop

```bash
cd clients/roku
npm install                          # one-time

# Static analysis (BrighterScript compiler — type-checks .brs +
# validates SceneGraph XML referenced scripts):
npm run check

# Unit tests for the pure helpers (URL encoding, JSON envelope
# unwrap, string utils, asset URL builders) via the brs Node-side
# interpreter. brs has no SceneGraph or roUrlTransfer support so
# this only covers source/util/* + source/api/Endpoints.brs —
# scene controllers and HTTP-touching code need real hardware.
npm test

# Package the zip (no upload — useful before store submission):
npm run package
# Output lands at dist/onscreen-roku-<version>.zip

# Sideload to a Roku on your LAN:
ROKU_HOST=192.168.1.42 ROKU_DEV_PASSWORD=mypass npm run sideload
```

**Local-only test coverage** (593 cases as of v2.7): `UrlEncodePath`,
`AssetStream`/`AssetArtwork` and API path contracts, `Json_Parse`/
`UnwrapData`/`UnwrapList` envelope handling, string utils, the playback
decision, the trickplay BIF URL and when it applies, next-sibling order, and the v2.5 watch
logic — `ApiResult_From` (status + error envelope), admin-stop message
parsing, up-next labels, card badges, home rows and "Report a problem" —
plus the v2.6 additions: multi-episode ranges, version grouping, the
server play decision plan, the too-many-streams mapping, the capability
header, the detail meta line, the music queue, the transcode request
body (relative audio index, subtitle burn-in) and the subtitle pick plan.
Anything that depends on `roUrlTransfer`, `roRegistrySection`, or
SceneGraph nodes can only be exercised on real Roku hardware, so keep
logic in `source/` and scenes thin. The suites about signing in and the box
at home (Refresh, HomeBox, MainScene) come close: `tests/support` gives brs
stand-ins for the registry, `roHMAC`, `roUrlTransfer` and Task nodes, and two
servers to talk to. They show that the code does what is meant, not that a
Roku does what the stand-ins do.

**Translations (v3):** the channel ships English and Spanish (no Chinese:
Roku's system fonts have no CJK, and the package limit is 4 MB). Every
string on screen comes from `i18n/en.json` / `i18n/es.json` — flat
`"key": "text"` JSON with `{placeholder}`s and `_one` / `_other` plurals, the
format the web and TV apps use — through `I18n_T` / `I18n_TP` / `I18n_TN` in
`source/util/I18n.brs`, never a literal in the code or a `text=` in the XML.
The language is the account's `ui_language` when it's `en` / `es`, else the
choice in Settings › Language on this Roku, else the device's (`es_*` is
Spanish), else English; MainScene puts the catalog on `m.global` and each
component copies it once. Requests send `Accept-Language`, so the server's
own messages match. To add a string, add the key to both files and use it;
`npm run i18n` (also the first step of `npm test`) checks that the files
agree, that every key the code names exists and is used, that the
placeholders match, and that no English is left in `components/` or
`source/`. Kept as they are: titles and anything else the server sends,
episode codes ("S2 · E5"), language codes in the track pickers, codec /
format / service names and OnScreen. The Spanish is a machine draft that
needs a fluent reviewer (docs/i18n.md, stage 6).

**HTTP threading:** `roUrlTransfer` only works off the render thread.
Scenes should not call `Client_*` themselves: they run a fetch Task, a
one-shot `ApiCallTask` (components/common — keeps the status code and
error envelope), or, for a request fired on the way out of a scene,
MainScene's `runDetachedCall`. LoginScene (sign-in, TOTP, sign-out) and
ServerSetupScene (the connection probe) still call the client on the
render thread and are due the same move. POST / PUT responses are read
through `Client_RequestSync` — `PostFromString` discards the body.

When the sideload succeeds the Roku launches the dev channel
automatically. Subsequent reloads replace the running channel in
place. Logs stream over telnet:

```bash
telnet <roku-ip> 8085         # BrightScript console (warnings, runtime errors)
telnet <roku-ip> 8089         # BrightScript debugger (interactive)
telnet <roku-ip> 8087         # Compile log (on first install of a new bundle)
```

VS Code's BrightScript extension wires breakpoints + variable inspection
to those ports automatically; preferred over raw telnet for non-trivial
debugging.

## Server URL — what to enter on first launch

On the device, the setup screen takes the OnScreen server URL. Enter
the LAN URL the Roku can reach:

- **Local server on same LAN:** `http://192.168.1.50:7070` (whatever
  IP serves OnScreen — *not* `localhost` or `127.0.0.1`; the Roku
  isn't on your dev machine).
- **Public server via Cloudflare Tunnel / reverse proxy:**
  `https://onscreen.example.com`.

Bearer-token auth is the only path here; cookies don't work cleanly
across BrightScript's HTTP stack and the Go server's bearer route is
universal anyway.

## What's done

- **Project skeleton** — manifest, MainScene, Setup → Login → Home flow
  scaffolded so the channel installs and renders on a Roku.
- **API client** — `Client.brs` wraps `roUrlTransfer` with the Bearer
  header injection + JSON parse used by every endpoint.
- **Persistent prefs** — server URL + tokens land in
  `roRegistrySection("OnScreen")` so they survive channel reloads.
- **Hub render** — HomeScene fetches `/api/v1/hub` and renders the
  rows in a SceneGraph `RowList`. PosterCard is the per-item
  presenter (focusable, async-loaded poster art).
- **Playback** — PlayerScene wraps the firmware Video node;
  `ContentNode` is built from the item's stream URL with the bearer
  appended as `?token=` for the asset-route middleware.
- **Watch state (v2.5)** — Next Up / Plan to Watch home rows, remove
  from Continue Watching (✱ on a card), up-next Play on show / season
  pages, mark watched / unwatched, watched / unwatched-count / progress
  badges, Report a problem, and Admin Stop via the server's 403
  PLAYBACK_STOPPED (no event stream on Roku). Not here: the library
  Watch filter (no filter UI to hang it on), audiobook speed (no
  playback-rate control on the Video / Audio node), Trakt / Last.fm
  linking (done on the web).
- **v2.6** — multi-episode files labelled as ranges ("E1–E2") with
  auto-advance past the range; a Version picker (editions) with
  multi-part movies played as one; the server play decision before every
  video, final as on the other clients — its directPlay / directStream /
  transcode verdict replaces the local one in either direction, and
  unsupported (Dolby Vision) or damaged files get a message instead of
  playing (too-many-streams dialog, optimized versions via `optimized=1`;
  the local decision only when the call fails or the verdict is unknown).
  The capability header declares only mp4 / mov / m4v (no mkv or ts) and
  aac / mp3 / ac3 / eac3 audio — ac3 / eac3 on purpose, for passthrough
  on a remux, so an mp4 + ac3 may direct-play though the local fallback
  decision stays conservative. Clear logos and
  studios on the detail
  page; Similar artists / Appears on rows and Instant mix. Not here:
  chapter thumbnails (no chapter list on Roku) and the Playback quality
  setting (no settings screen).
- **Seek thumbnails (v2.7)** — the firmware's own trick-play bar shows
  the item's thumbnails: the content node's `HDBifUrl` / `SDBifUrl` /
  `FHDBifUrl` point at the server's `GET /trickplay/{id}/index.bif`
  (a BIF cut from the trickplay sprites, asset token in `?token=`).
  Set only when they line up with what plays — the version holding the
  item's first file, on a clock that starts at 0 (not a re-issued
  session that starts mid-item) — and never for audio. Items with no
  generated thumbnails answer 404 and the bar shows none.
- **Ratings (v3.3)** — a movie's or show's IMDb, Rotten Tomatoes and
  Metacritic scores on the detail page's meta line, after the title's own
  rating (`external_ratings` on `GET /items/{id}`): "IMDb 9.3 · RT 91% ·
  Metacritic 82", only the ones the server has.
- **The box at home (v3.3)** — when the household has an outpost
  ([docs/outposts.md](../../docs/outposts.md)), a small server at home that
  keeps part of the main server's titles, the channel finds it by itself and
  uses it there, without internet too. Nobody types anything: the main server
  says where it is, it proves that it is the one, and the channel signs in
  there as the same person (`source/api/Home.brs`, on a `HomeTask`).
  MainScene decides which server is in use: at launch it waits for the box
  for a second and a half at most, and only when one is known; later it
  looks again when a server gives no answer, or the box takes three seconds,
  and every five minutes for a box that wasn't there. A change starts over at
  Home, never under the player. There are two sign-ins in the registry
  (`Prefs_Slot`), and a Task keeps the server it was made for. Settings says
  "Playing from …, the box at home". A deep link opens on the main server.
- **Night mode (v3.3)** — quieter loud scenes, clearer speech: a row under
  Settings › Playback and an Off / On page in the player's picker (Down,
  then Right past the tracks), for any video with sound. Kept on the Roku,
  off by default. The server filters the sound of a session and sends
  stereo AAC (`night_mode` on the play decision and the session start), so
  a direct play becomes a remux with the picture untouched, and Dolby isn't
  passed through while it's on. The picker shows it on only when the
  session said so; on a server that can't, the title plays as usual and
  switching it on in the player says it isn't available.

## What's not done

- Live TV, online subtitle search and requests: left out to keep the channel
  store-safe ([comparison-matrix.md](../../docs/comparison-matrix.md)). There
  are no recordings and no book reader either.
- A speed for video: the Video node has no control for it.
- Following another device's progress while playing: a Roku can't hold the
  server's event stream open. A paused player asks the server instead.

## Distribution

Roku channels reach users through one of two paths:

1. **Roku Channel Store (public)** — submit the `.zip` for review at
   the Roku Developer Dashboard. ~1-2 week review cycle. App appears
   in the device's channel store; users add it from their TV.
2. **Sideload (developer mode)** — power users enable developer mode
   on their Roku and upload the zip directly. Same path we use for
   dev. Plex's "Plex for Roku Beta" channel works this way.

Plex / Jellyfin / Emby all ship through the official store. Worth
following the same path once the channel is feature-complete.
