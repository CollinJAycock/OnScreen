# Desktop end-to-end tests (Windows)

What only an installed app can show, tested on the real thing: `run.ps1`
builds an isolated copy of the desktop app, installs it, drives it and
uninstalls it. The unit tests (`cargo test`, the web suite) cover the logic;
these cover the plumbing between the app, Windows and the installers.

| Test | Checks |
|---|---|
| installs silently | the NSIS installer (`/S`) installs per user; the build uses its own keychain entries |
| first run | connects to the server, signs in, keeps the tokens in Credential Manager |
| media keys | while the app runs, Play/Pause/Next/Previous/Stop are free for other apps (not held as global hotkeys) |
| plays a video | a movie (or episode) plays from the server, muted |
| close button | hides the window to the tray: still running, video paused, the one-time hint recorded |
| second launch | exits and brings the hidden window back (single instance) |
| `target="_blank"` link | opens in the default browser (a local test server sees the browser's request) |
| media session | Play/Pause and Next through Windows' media session (what media keys and the volume flyout use) drive the music player, at volume 0 |
| TV mode | no tray there, so the close button quits |
| upgrade | setup.exe's "uninstall before installing" step (the old uninstaller in place, `_?=`, no `/UPDATE`) and a reinstall keep the sign-in |
| uninstall | removes the sign-in from Credential Manager; the real app's entries are untouched |

## Running

You need a running OnScreen server with an account that can see at least
one movie or episode and, for the media-session test, one album (a test
without media to play is skipped). Any server works; a throwaway one is the
compose stack `make test-e2e` uses (`docker/docker-compose.yml`, project
`onscreen-e2e`, port 7090), whose server tests register the fixture admin
`e2e_bootstrap_admin` (`test/e2e/e2e_test.go`). Give it a movie library and a
music library with a few files in them.

Prerequisites: Rust 1.94+ and tauri-cli 2.13.1 (see the desktop README), and
`npm ci` in `web/` (the suite uses its `playwright-core`).

```powershell
cd clients\desktop\e2e
$env:E2E_PASSWORD = 'TestPassword123!'
.\run.ps1 -Server http://localhost:7090 -User e2e_bootstrap_admin
```

- `-NoBuild` reuses the last build (`src-tauri\target\e2e`).
- `-SkipBrowser` leaves out the link test, which opens a tab in your default
  browser.
- `-VideoId` / `-AlbumId` pick what to play instead of the first movie and
  album the account sees.

It shows its windows briefly, plays a video muted and an album at volume 0,
and removes what it installed and stored when it's done.

## Isolation

The test copy is **OnScreen E2E** (`com.onscreen.desktop.e2e`): its own
install folder, app data, Start-menu entry, MSI upgrade code and, through
`ONSCREEN_KEYCHAIN_SERVICE` at build time, its own Credential Manager
entries. A real OnScreen install and its sign-in are never touched: the suite
refuses to sign in with a build that lacks the e2e keychain service, and
fails if the real app's entries changed.

## Not covered

- The tray menu's items (they need a click on the notification area).
- The MSI: installing one needs elevation. Its uninstall cleanup is checked
  by `cargo test` (the WiX fragment's action and condition), not live.
- macOS and Linux.
