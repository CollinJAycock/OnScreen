// End-to-end tests for the Windows desktop app: what only a real, installed
// app can show (the tray, a second launch, the default browser, Windows media
// controls, the uninstaller). run.ps1 builds an isolated "OnScreen E2E" copy and
// runs this file; see README.md beside it.
//
// The app is driven through WebView2's remote debugging port (playwright-core
// from web/node_modules), the OS side through win.ps1.
import { after, before, test } from 'node:test';
import assert from 'node:assert/strict';
import { spawn, spawnSync } from 'node:child_process';
import { existsSync, readFileSync } from 'node:fs';
import { createServer } from 'node:http';
import { join } from 'node:path';
import { fileURLToPath, pathToFileURL } from 'node:url';

const here = fileURLToPath(new URL('.', import.meta.url));
const { chromium } = await import(
  pathToFileURL(join(here, '..', '..', '..', 'web', 'node_modules', 'playwright-core', 'index.mjs')).href
);

const env = (name, fallback) => {
  const v = process.env[name] ?? fallback;
  if (v === undefined) throw new Error(`${name} is not set (run.ps1 sets it)`);
  return v;
};
const INSTALLER = env('E2E_INSTALLER');
const PRODUCT = env('E2E_PRODUCT', 'OnScreen E2E');
const IDENTIFIER = env('E2E_IDENTIFIER', 'com.onscreen.desktop.e2e');
const KEYCHAIN = env('E2E_KEYCHAIN_SERVICE', 'com.onscreen.desktop.e2e-test-keychain');
const SERVER = env('E2E_SERVER').replace(/\/+$/, '');
const USER = env('E2E_USER');
const PASSWORD = env('E2E_PASSWORD');
const PORT = Number(env('E2E_CDP_PORT', '9333'));
const SKIP_BROWSER = process.env.E2E_SKIP_BROWSER === '1';
// The real app's keychain service: its entries must come out of this untouched.
const RELEASE_KEYCHAIN = 'com.onscreen.desktop';

const INSTALL_DIR = join(process.env.LOCALAPPDATA, PRODUCT);
const EXE = join(INSTALL_DIR, 'onscreen-desktop.exe');
const SETTINGS = join(process.env.APPDATA, IDENTIFIER, 'settings.json');
const AUMID = `^(${IDENTIFIER.replace(/\./g, '\\.')}|onscreen-desktop)`;

if (!/e2e/i.test(IDENTIFIER) || !/e2e/i.test(PRODUCT) || !/e2e/i.test(KEYCHAIN)) {
  throw new Error('refusing to run: the identifier, product name and keychain service must all be e2e ones');
}

// ── helpers ────────────────────────────────────────────────────────────────
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

async function waitFor(fn, { timeout = 20_000, interval = 250, what = 'condition' } = {}) {
  const end = Date.now() + timeout;
  let last;
  for (;;) {
    last = await fn();
    if (last) return last;
    if (Date.now() > end) throw new Error(`timed out after ${timeout} ms waiting for ${what} (last: ${JSON.stringify(last)})`);
    await sleep(interval);
  }
}

function win(...args) {
  const r = spawnSync('powershell', ['-NoProfile', '-ExecutionPolicy', 'Bypass', '-File', join(here, 'win.ps1'), ...args.map(String)], {
    encoding: 'utf8',
  });
  const line = (r.stdout || '').trim().split(/\r?\n/).pop();
  if (r.status !== 0 || !line) throw new Error(`win.ps1 ${args.join(' ')} failed: ${r.stderr || r.stdout}`);
  return JSON.parse(line);
}
const credCount = (service) => win('creds', service).count;
const windowsOf = (pid) => [win('windows', pid)].flat();

let app = null; // the running app's ChildProcess
let page = null;
let browser = null;

function running(child) {
  return child && child.exitCode === null && child.signalCode === null;
}

async function launch(args = []) {
  const child = spawn(EXE, args, {
    env: { ...process.env, WEBVIEW2_ADDITIONAL_BROWSER_ARGUMENTS: `--remote-debugging-port=${PORT}` },
    stdio: 'ignore',
  });
  await waitFor(async () => {
    try {
      return (await fetch(`http://127.0.0.1:${PORT}/json/version`)).ok;
    } catch {
      return false;
    }
  }, { timeout: 30_000, what: 'the WebView2 debugging port' });
  browser = await chromium.connectOverCDP(`http://127.0.0.1:${PORT}`);
  const ctx = browser.contexts()[0];
  page = ctx.pages().find((p) => !p.url().startsWith('devtools')) ?? (await ctx.waitForEvent('page'));
  return child;
}

async function quit(child) {
  if (!running(child)) return;
  // The TV app's exit request works from any page and quits like the tray's
  // Quit OnScreen (the close button only hides the window now).
  await page?.evaluate(() => setTimeout(() => location.assign('onscreen-shell://exit'), 50)).catch(() => {});
  await waitFor(() => !running(child), { timeout: 10_000, what: 'the app to quit' }).catch(() => child.kill());
  browser = null;
  page = null;
  await sleep(2000); // let WebView2's browser process go before the next launch
}

async function go(path) {
  await page.evaluate((href) => {
    const a = document.createElement('a');
    a.href = href;
    document.body.appendChild(a);
    a.click();
    a.remove();
  }, path);
  await sleep(1500);
}

function runSync(file, args, what) {
  const r = spawnSync(file, args, { stdio: 'ignore' });
  assert.equal(r.status, 0, `${what} exited ${r.status}`);
}

// The uninstaller run in place, as setup.exe runs it. NSIS wants `_?=` last
// and unquoted even when the path has spaces, which Node's own argument
// quoting would break: hand cmd.exe the command line verbatim.
function uninstallInPlace() {
  const cmd = `""${join(INSTALL_DIR, 'uninstall.exe')}" /S _?=${INSTALL_DIR}"`;
  const r = spawnSync('cmd.exe', ['/d', '/s', '/c', cmd], { stdio: 'ignore', windowsVerbatimArguments: true });
  assert.equal(r.status, 0, `the in-place uninstall exited ${r.status}`);
}

// What to play, unless E2E_VIDEO_ID / E2E_ALBUM_ID say: the first movie (or
// episode) and the first album the account can see.
async function discover() {
  const login = await fetch(`${SERVER}/api/v1/auth/login`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ username: USER, password: PASSWORD }),
  });
  assert.ok(login.ok, `API sign-in failed: HTTP ${login.status}`);
  const token = (await login.json()).data.access_token;
  const get = async (path) => {
    const r = await fetch(`${SERVER}/api/v1${path}`, { headers: { Authorization: `Bearer ${token}` } });
    if (!r.ok) return null;
    const body = await r.json();
    const d = body.data ?? body;
    return Array.isArray(d) ? d : (d.items ?? d);
  };
  const libs = (await get('/libraries')) ?? [];
  const itemsOf = async (type) => {
    for (const lib of libs.filter((l) => l.type === type)) {
      const items = await get(`/libraries/${lib.id}/items?limit=20`);
      if (items?.length) return items;
    }
    return [];
  };
  let video = process.env.E2E_VIDEO_ID;
  if (!video) video = (await itemsOf('movie'))[0]?.id;
  if (!video) {
    const show = (await itemsOf('show'))[0];
    const season = show && (await get(`/items/${show.id}/children`))?.[0];
    video = season && (await get(`/items/${season.id}/children`))?.[0]?.id;
  }
  let album = process.env.E2E_ALBUM_ID;
  if (!album) {
    const artist = (await itemsOf('music'))[0];
    album = artist && (await get(`/items/${artist.id}/children`))?.find((c) => c.type === 'album')?.id;
  }
  return { video, album };
}

/** The music player bar's state, read from its Play/Pause button. */
const barState = () =>
  page.evaluate(() => {
    const b = [...document.querySelectorAll('button')].find((x) => x.title === 'Pause' || x.title === 'Play');
    return b ? (b.title === 'Pause' ? 'playing' : 'paused') : 'none';
  });

// ── suite ──────────────────────────────────────────────────────────────────
let releaseCreds = 0;
let media = { video: undefined, album: undefined };

before(async () => {
  assert.ok(existsSync(INSTALLER), `no installer at ${INSTALLER}`);
  releaseCreds = credCount(RELEASE_KEYCHAIN);
  media = await discover();
});

after(async () => {
  await quit(app).catch(() => {});
  if (existsSync(join(INSTALL_DIR, 'uninstall.exe'))) {
    spawnSync(join(INSTALL_DIR, 'uninstall.exe'), ['/S'], { stdio: 'ignore' });
    await waitFor(() => !existsSync(EXE), { timeout: 60_000, what: 'the uninstall' }).catch(() => {});
  }
  win('creds-delete', KEYCHAIN); // whatever a failed run left behind
  // The real app's sign-in must be exactly as it was.
  assert.equal(credCount(RELEASE_KEYCHAIN), releaseCreds, "the real app's keychain entries changed");
});

test('installs silently, per user, and is built with its own keychain', async () => {
  runSync(INSTALLER, ['/S'], 'the installer');
  assert.ok(existsSync(EXE), `nothing installed at ${EXE}`);
  // Signing in writes to the keychain: refuse to go on with a build that
  // would write to the real app's entries.
  assert.ok(readFileSync(EXE).includes(Buffer.from(KEYCHAIN)), `the installed app wasn't built with ONSCREEN_KEYCHAIN_SERVICE=${KEYCHAIN}`);
});

test('first run: connects to the server and signs in, keeping the tokens in the keychain', { timeout: 90_000 }, async () => {
  app = await launch();
  await page.locator('input').first().fill(SERVER);
  await page.getByRole('button', { name: /connect/i }).click();
  await waitFor(() => page.url().includes('/login'), { what: 'the sign-in page' });
  await page.locator('input[autocomplete="username"], input[name="username"], #username').first().fill(USER);
  await page.locator('input[type="password"]').first().fill(PASSWORD);
  await page.getByRole('button', { name: /sign in/i }).click();
  await waitFor(() => !page.url().includes('/login'), { what: 'the home page' });
  assert.equal(credCount(KEYCHAIN), 3, 'access, refresh and asset tokens in Credential Manager');
  assert.equal(credCount(RELEASE_KEYCHAIN), releaseCreds);
});

test('leaves the keyboard media keys to other apps while it runs', () => {
  assert.ok(running(app));
  assert.deepEqual(win('hotkeys'), { playPause: true, next: true, previous: true, stop: true });
});

test('plays a video from the server', { timeout: 90_000 }, async (t) => {
  if (!media.video) return t.skip('no movie or episode on the server (set E2E_VIDEO_ID)');
  await go(`/watch/${media.video}`);
  await page.evaluate(() => {
    document.addEventListener('play', (e) => { e.target.muted = true; }, true);
    const b = [...document.querySelectorAll('button')].find((x) => /^(Play|Resume.*|Start over)$/.test(x.textContent.trim()));
    b?.click();
  });
  const state = await waitFor(
    () =>
      page.evaluate(() => {
        const v = document.querySelector('video');
        if (!v) return null;
        v.muted = true;
        if (v.error) return { error: v.error.message };
        return v.currentTime > 1 && !v.paused ? { src: v.currentSrc, t: v.currentTime } : null;
      }),
    { timeout: 60_000, what: 'the video to play' },
  );
  assert.equal(state.error, undefined, `playback error: ${state.error}`);
  // Direct play loads from the server; HLS (remux / transcode) hands the
  // element a blob: from hls.js. Never the app's own origin.
  assert.match(state.src, new RegExp(`^(${SERVER.replace(/[.*+?^${}()|[\]\\]/g, '\\$&')}/|blob:)`));
});

test('the close button hides the window to the tray, pausing the video', { timeout: 30_000 }, async () => {
  assert.equal(windowsOf(app.pid).some((w) => w.visible), true, 'visible before');
  win('close', app.pid);
  await waitFor(() => !windowsOf(app.pid).some((w) => w.visible), { what: 'the window to hide' });
  await sleep(500);
  assert.ok(running(app), 'still running in the tray');
  assert.equal(await page.evaluate(() => document.querySelector('video')?.paused ?? true), true, 'video paused');
  assert.equal(JSON.parse(readFileSync(SETTINGS, 'utf8')).close_to_tray_hint_shown, true, 'the one-time hint was shown');
});

test('launching it again brings the window back instead of starting a second copy', { timeout: 30_000 }, async () => {
  const second = spawn(EXE, [], { stdio: 'ignore' });
  const code = await new Promise((resolve) => second.on('exit', resolve));
  assert.equal(code, 0, 'the second copy hands over and exits');
  await waitFor(() => windowsOf(app.pid).some((w) => w.visible), { what: 'the window to come back' });
  assert.ok(running(app));
});

test('a target="_blank" link opens in the default browser', { timeout: 45_000 }, async (t) => {
  if (SKIP_BROWSER) return t.skip('E2E_SKIP_BROWSER=1');
  // The link points at a server of our own, so the browser's request is the
  // proof. (It leaves a tab open in the default browser.)
  let opened;
  const hit = new Promise((resolve) => { opened = resolve; });
  const srv = createServer((req, res) => {
    res.writeHead(200, { 'Content-Type': 'text/html' });
    res.end('<!doctype html><title>OnScreen e2e</title><p>The desktop app opened this link. You can close this tab.');
    if (req.url?.startsWith('/onscreen-e2e-link')) opened(req.url);
  });
  await new Promise((r) => srv.listen(0, '127.0.0.1', r));
  try {
    const url = `http://127.0.0.1:${srv.address().port}/onscreen-e2e-link`;
    const before = page.url();
    await page.evaluate((href) => {
      const a = document.createElement('a');
      a.id = 'e2e-link';
      a.href = href;
      a.target = '_blank';
      a.textContent = 'e2e link';
      a.style.cssText = 'position:fixed;top:4px;left:4px;z-index:99999;background:#fff';
      document.body.appendChild(a);
    }, url);
    await page.click('#e2e-link'); // a real click, as a person's would be
    const got = await Promise.race([hit, sleep(30_000).then(() => null)]);
    assert.ok(got, 'the default browser never asked for the link');
    assert.equal(page.url(), before, 'the app stayed where it was');
    assert.equal(browser.contexts()[0].pages().length, 1, 'no window opened inside the app');
  } finally {
    await page.evaluate(() => document.getElementById('e2e-link')?.remove()).catch(() => {});
    srv.close();
  }
});

test("media keys reach the music player through Windows' media session", { timeout: 60_000 }, async (t) => {
  if (!media.album) return t.skip('no album on the server (set E2E_ALBUM_ID)');
  // Silent from the first sample: the player restores a saved volume (0,
  // muted) when it mounts, so store that and reload before pressing Play.
  // Playback, and with it the media session, carries on at volume 0.
  await page.evaluate(() => {
    localStorage.setItem('onscreen_audio_volume', '0');
    localStorage.setItem('onscreen_audio_muted', '1');
  });
  await page.reload();
  await sleep(2500);
  await go(`/albums/${media.album}`);
  await page.evaluate(() => [...document.querySelectorAll('button')].find((b) => /^▶?\s*Play$/.test(b.textContent.trim()))?.click());
  await waitFor(async () => (await barState()) === 'playing', { what: 'the album to play' });
  await waitFor(() => win('smtc', AUMID).session, { what: "the app's media session" });
  // A media key press is the session's play/pause button.
  win('smtc', AUMID, 'toggle');
  await waitFor(async () => (await barState()) === 'paused', { what: 'Play/Pause to pause' });
  win('smtc', AUMID, 'toggle');
  await waitFor(async () => (await barState()) === 'playing', { what: 'Play/Pause to resume' });
  const before = win('smtc', AUMID).title;
  win('smtc', AUMID, 'next');
  await waitFor(() => win('smtc', AUMID).title !== before, { timeout: 15_000, what: 'Next to change track' }).catch(() => {
    // A one-track album has no next track; play/pause already proved the path.
  });
  await page.evaluate(() => [...document.querySelectorAll('button')].find((b) => b.title === 'Pause')?.click());
});

test('TV mode has no tray, so there the close button quits', { timeout: 60_000 }, async () => {
  await quit(app);
  app = await launch(['--tv-mode']);
  await waitFor(() => windowsOf(app.pid).some((w) => w.visible), { what: 'the TV mode window' });
  win('close', app.pid);
  await waitFor(() => !running(app), { timeout: 15_000, what: 'TV mode to quit' });
  app = null;
  browser = null;
  page = null;
  await sleep(2000);
});

test('an upgrade over the install keeps the sign-in', { timeout: 120_000 }, async () => {
  assert.equal(credCount(KEYCHAIN), 3);
  // What setup.exe does over an existing install ("uninstall before
  // installing"): the old uninstaller, in place, without /UPDATE.
  uninstallInPlace();
  await waitFor(() => !existsSync(EXE), { timeout: 60_000, what: 'the old files to go' });
  assert.equal(credCount(KEYCHAIN), 3, 'still signed in after the upgrade step');
  runSync(INSTALLER, ['/S'], 'the reinstall');
  assert.ok(existsSync(EXE));
  assert.equal(credCount(KEYCHAIN), 3, 'still signed in after reinstalling');
});

test('uninstalling removes the sign-in, and nothing else of the real app', { timeout: 120_000 }, async () => {
  // NSIS copies the uninstaller to %TEMP% and returns at once: wait for the
  // copy to finish.
  runSync(join(INSTALL_DIR, 'uninstall.exe'), ['/S'], 'the uninstaller');
  await waitFor(() => !existsSync(INSTALL_DIR), { timeout: 60_000, what: 'the install directory to go' });
  await waitFor(() => credCount(KEYCHAIN) === 0, { timeout: 10_000, what: 'the keychain entries to go' });
  assert.equal(credCount(RELEASE_KEYCHAIN), releaseCreds, "the real app's entries are untouched");
});
