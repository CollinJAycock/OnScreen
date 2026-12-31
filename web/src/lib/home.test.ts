// The page's side of the box at home (lib/home.ts). Finding it, signing in and
// what is kept is the shell's, with tests of its own (home.rs).
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { get, type Writable } from 'svelte/store';

const shell = vi.hoisted(() => ({
  homeStart: vi.fn(),
  homeLook: vi.fn(),
  homeCheck: vi.fn(),
  homeChange: vi.fn(),
  homeProven: vi.fn(),
  reloadApp: vi.fn(),
  reloadPage: vi.fn(),
  homeKnown: vi.fn(),
  audioSounds: vi.fn(),
  isTauri: vi.fn(() => true),
  setStoredTokens: vi.fn(),
  clearStoredTokens: vi.fn(),
  forgetSignIn: vi.fn(),
}));
vi.mock('#lib/native.ts', () => shell);
vi.mock('#lib/stores/page.svelte.ts', async () => {
  const { writable } = await import('svelte/store');
  return { page: writable({ url: new URL('http://tauri.localhost/') }) };
});

import { api, apiBeacon, authApi, setApiBase, setBearerToken, SLOW_ANSWER_MS, takeAuthNotice, userApi } from './api';
import {
  atHome, followHome, leaveBox, LOOK_AFTER_MS, LOOK_BACK_MS, PATIENT_WAIT_MS, PAUSED_MS, PROOF_MS, PROOF_WAIT_MS, resetHome,
  STALLED_MS, startServer, withoutMain,
} from './home';
import { fetchHere, hlsProof } from './serverProof';
import { audio, type AudioTrack } from './stores/audio';
import { page } from './stores/page.svelte';

const MAIN = 'https://films.example.net';
const BOX = 'http://192.168.1.20:7070';
const ANNA = { user_id: 'anna', username: 'anna', is_admin: true };
const HOMES = [{ id: 'o1', name: 'Cabin', key: '0f'.repeat(32), addresses: [BOX], near: true }];
/** What the shell finds: nothing new; the main server is there, and the box too; the box alone; the main server alone. */
const STAY = { to: null, later: false };
const BOTH = { to: null, later: true };
const TO_BOX = { to: 'box', later: false };
const TO_MAIN = { to: 'main', later: false };
const LOOK = { ready: true, leave: false, signed_out: false, usable: true };
const TRACK: AudioTrack = { id: 't', fileId: 'f', title: 'Song' };

/** What the box does when its plug is pulled: it takes the request, or not even that, and never answers. */
const NEVER = new Promise<{ status: number }>(() => {});
type Answer = { status: number; body?: unknown } | 'nothing' | Promise<{ status: number; body?: unknown }>;
/** What a proxy in front of a stopped server says, or a hotel's Wi-Fi. */
const PAGE = '<h1>Not here</h1>';
/** An OnScreen server's own answer about itself. */
const ITS_OWN = { status: 200, body: { server: { name: 'OnScreen' }, features: {} } };
/** What the main server says when the page asks whether it is there, and how often it did. */
let mainSays: Answer;
let asked: number;
let answers: Record<string, Answer>;
let calls: string[];
let stop = () => {};

async function serve(url: string, init: RequestInit = {}): Promise<Response> {
  const path = new URL(url).pathname.replace('/api/v1', '');
  const probe = url === `${MAIN}/api/v1/system/capabilities`;
  if (probe) {
    asked++;
    expect(init).toMatchObject({ credentials: 'omit', cache: 'no-store' });
    expect(new Headers(init.headers).has('Authorization')).toBe(false);
  } else calls.push(`${init.method ?? 'GET'} ${path}`);
  const cut = new Promise<never>((_, no) => init.signal?.addEventListener('abort', () => no(new DOMException('aborted', 'AbortError'))));
  const a = await (probe ? Promise.race([mainSays, cut]) : (answers[path] ?? { status: 200, body: {} }));
  if (a === 'nothing') throw new TypeError('Failed to fetch');
  const headers = new Headers({ 'Content-Type': a.body === PAGE ? 'text/html' : 'application/json' });
  return { ok: a.status < 300, status: a.status, headers, json: async () => {
    if (a.body === PAGE) throw new SyntaxError('Unexpected token <');
    if (a.status < 300) return { data: a.body };
    return { error: a.body ?? { code: 'X', message: 'x' } };
  } } as Response;
}

const goTo = (path: string) => (page as unknown as Writable<{ url: URL }>).set({ url: new URL(`http://tauri.localhost${path}`) });
/** The player is open. */
function film(tag = 'video'): void {
  const el = document.createElement(tag);
  if (tag === 'div') el.className = 'player-container';
  document.body.append(el);
}
const after = (ms: number) => vi.advanceTimersByTimeAsync(ms);

/** The app has started on one of the two. */
function onServer(box: string | null): void {
  setApiBase(`${box ? BOX : MAIN}/api/v1`);
  atHome.set(box);
  stop = followHome();
}

beforeEach(() => {
  vi.useFakeTimers();
  window.__TAURI_INTERNALS__ = {};
  localStorage.clear();
  sessionStorage.clear();
  for (const f of Object.values(shell)) f.mockReset();
  shell.isTauri.mockReturnValue(true);
  shell.homeLook.mockResolvedValue(LOOK);
  shell.homeCheck.mockResolvedValue(STAY);
  shell.homeProven.mockResolvedValue(true);
  shell.audioSounds.mockResolvedValue(false);
  mainSays = ITS_OWN;
  asked = 0;
  answers = { '/outposts/home': { status: 200, body: HOMES } };
  calls = [];
  vi.stubGlobal('fetch', vi.fn(serve));
  api.setUser(ANNA);
  setBearerToken('access', 'refresh', 'asset');
  audio.clear();
  document.body.replaceChildren();
  goTo('/');
  resetHome(MAIN);
});
afterEach(() => {
  stop();
  delete window.__TAURI_INTERNALS__;
  vi.useRealTimers();
  vi.unstubAllGlobals();
});

describe('the box at home: starting', () => {
  it('starts on the server that the shell says, as who is signed in there', async () => {
    api.setViewAs({ id: 'ben', username: 'ben' });
    shell.homeStart.mockResolvedValue({ server: BOX, main: MAIN, box: 'Cabin', changed: true, user: { ...ANNA, is_admin: false } });
    expect(await startServer()).toBe(BOX);
    expect(get(atHome)).toBe('Cabin');
    expect(api.getUser()).toEqual({ ...ANNA, is_admin: false });
    expect(api.getViewAs()).toBeNull();
  });

  it('changes nothing about who is signed in without a change of servers', async () => {
    shell.homeStart.mockResolvedValue({ server: MAIN, main: MAIN, box: null, changed: false, user: null });
    expect(await startServer()).toBe(MAIN);
    expect(api.getUser()).toEqual(ANNA);
    expect(get(atHome)).toBeNull();
  });
});

describe('the box at home: moving there', () => {
  beforeEach(() => void shell.homeCheck.mockResolvedValue(BOTH)); // it is there
  it('asks the main server after the first screen, and moves from Home', async () => {
    onServer(null);
    await after(LOOK_AFTER_MS - 1);
    expect(calls).toEqual([]);
    await after(1);
    expect(calls).toEqual(['GET /outposts/home']);
    expect(shell.homeLook).toHaveBeenCalledWith(HOMES);
    expect(shell.homeChange).toHaveBeenCalledWith(true, undefined);
    expect(shell.reloadApp).toHaveBeenCalledTimes(1);
  });

  it('waits for a sign-in, and looks again after the next one', async () => {
    api.setUser(null);
    onServer(null);
    await after(60_000);
    expect(calls).toEqual([]);
    api.setUser(ANNA);
    goTo('/');
    await after(LOOK_AFTER_MS);
    expect(calls).toEqual(['GET /outposts/home']);
  });

  it.each([
    ['another page', () => goTo('/settings')],
    ['a film', () => film()],
    ['a film that is starting', () => film('div')],
    ['music', () => audio.play([TRACK])],
  ])('not from %s', async (_what, arrange) => {
    onServer(null);
    arrange();
    await after(LOOK_AFTER_MS);
    expect(shell.homeLook).toHaveBeenCalled(); // it is known for the next start
    expect(shell.homeChange).not.toHaveBeenCalled();
  });

  it('stays, and signs out on both, when the user signs out while it is about to move', async () => {
    let decide = (_: object) => {};
    shell.homeCheck.mockReturnValue(new Promise((done) => (decide = done)));
    answers['/auth/refresh'] = { status: 200, body: { access_token: 'a2', refresh_token: 'r2', ...ANNA } };
    answers['/auth/logout'] = { status: 204 };
    onServer(null);
    await after(LOOK_AFTER_MS);
    const out = authApi.logout();
    decide(BOTH);
    await after(100);
    await out;
    expect(shell.homeChange).not.toHaveBeenCalled();
    expect(shell.forgetSignIn).toHaveBeenCalledWith(`${MAIN}/api/v1`);
    expect(shell.reloadApp).not.toHaveBeenCalled();
  });

  it('takes the move back when the shell was told already', async () => {
    let moved = () => {};
    shell.homeChange.mockImplementationOnce(() => new Promise<void>((done) => (moved = done)));
    answers['/auth/refresh'] = { status: 200, body: { access_token: 'a2', refresh_token: 'r2', ...ANNA } };
    answers['/auth/logout'] = { status: 204 };
    onServer(null);
    await after(LOOK_AFTER_MS);
    expect(shell.homeChange).toHaveBeenCalledWith(true, undefined);
    const out = authApi.logout();
    await after(100);
    expect(shell.forgetSignIn).not.toHaveBeenCalled(); // not before it is back
    moved();
    await after(100);
    await out;
    expect(shell.homeChange.mock.calls).toEqual([[true, undefined], [false]]);
    expect(shell.forgetSignIn).toHaveBeenCalledTimes(1);
    expect(shell.reloadApp).not.toHaveBeenCalled();
    // Whoever signs in next moves as before.
    api.setUser(null);
    goTo('/login');
    api.setUser(ANNA);
    setBearerToken('a3', 'r3');
    goTo('/');
    await after(LOOK_AFTER_MS + 1_000);
    expect(shell.reloadApp).toHaveBeenCalledTimes(1);
  });

  it('takes an older server for one without a box, and no answer for none', async () => {
    answers['/outposts/home'] = { status: 404, body: 'not found' };
    onServer(null);
    await after(LOOK_AFTER_MS);
    expect(shell.homeLook).toHaveBeenCalledWith([]);
  });

  // Just then the box is needed, and what is known about it with it.
  it.each([
    ['a proxy says 404 for a stopped server', { status: 404, body: PAGE }],
    ['another service says 404', { status: 404 }],
    ['the page of a Wi-Fi in a hotel comes', { status: 200, body: PAGE }],
    ['the answer is something else', { status: 200, body: { hello: 1 } }],
    ['the server is starting', { status: 503 }],
  ])('changes nothing when %s', async (_what, answer) => {
    answers['/outposts/home'] = answer;
    onServer(null);
    await after(LOOK_AFTER_MS);
    expect(calls).toEqual(['GET /outposts/home']);
    expect(shell.homeLook).not.toHaveBeenCalled();
  });

  it('asks again only after a while when it goes wrong', async () => {
    shell.homeLook.mockRejectedValue('no space left on device');
    onServer(null);
    await after(LOOK_BACK_MS - 1);
    expect(shell.homeLook).toHaveBeenCalledTimes(1);
    await after(LOOK_BACK_MS);
    expect(shell.homeLook).toHaveBeenCalledTimes(2);
  });

  it('finds its way back without a restart', async () => {
    shell.homeLook.mockResolvedValue({ ...LOOK, ready: false }); // the box is being restarted
    onServer(null);
    await after(LOOK_AFTER_MS);
    expect(shell.homeChange).not.toHaveBeenCalled();
    shell.homeLook.mockResolvedValue(LOOK);
    film(); // and a film plays when it is back
    await after(LOOK_BACK_MS);
    expect(shell.homeLook).toHaveBeenCalledTimes(2);
    document.body.replaceChildren();
    goTo('/watch/m1'); // its page: somebody is looking at something
    await after(60_000);
    expect(shell.homeChange).not.toHaveBeenCalled();
    goTo('/');
    await after(1_000);
    expect(shell.homeChange).toHaveBeenCalledWith(true, undefined);
    expect(shell.reloadApp).toHaveBeenCalledTimes(1);
  });

  it('asks no more often than before without a box', async () => {
    shell.homeLook.mockResolvedValue({ ready: false, leave: false, signed_out: false, usable: false });
    onServer(null);
    await after(60 * 60_000);
    expect(calls).toEqual(['GET /outposts/home']);
  });

  it('does not put Home in the place of a film that was opened while it was deciding', async () => {
    let decide = (_: object) => {};
    shell.homeCheck.mockReturnValue(new Promise((done) => (decide = done)));
    onServer(null);
    await after(LOOK_AFTER_MS);
    film(); // "Play on this device", from a phone
    decide(BOTH);
    await after(60_000);
    expect(shell.homeChange).not.toHaveBeenCalled();
    // Nor when it is opened at the last moment: the shell is told that it stays.
    document.body.replaceChildren();
    shell.homeCheck.mockResolvedValue(BOTH);
    shell.homeChange.mockImplementationOnce(async () => film());
    await after(15_000);
    expect(shell.homeChange.mock.calls).toEqual([[true, undefined], [false]]);
    expect(shell.reloadApp).not.toHaveBeenCalled();
  });

  it('stays when the shell will not change, and goes on renewing', async () => {
    shell.homeChange.mockRejectedValue('not the same person on both servers');
    onServer(null);
    await after(LOOK_AFTER_MS);
    expect(shell.homeChange).toHaveBeenCalled();
    expect(shell.reloadApp).not.toHaveBeenCalled();
    answers['/auth/refresh'] = { status: 200, body: { access_token: 'a2', refresh_token: 'r2', ...ANNA } };
    expect(await api.refreshSession()).toBe(true);
  });

  it('waits for a refresh that is under way, its tokens kept, and lets no other start', async () => {
    let answer = (_: { status: number; body?: unknown }) => {};
    answers['/auth/refresh'] = new Promise((done) => (answer = done));
    let kept = () => {};
    shell.setStoredTokens.mockReturnValue(new Promise<void>((done) => (kept = done)));
    onServer(null);
    await after(LOOK_AFTER_MS - 10);
    const refreshed = api.refreshSession();
    await after(100);
    expect(shell.homeChange).not.toHaveBeenCalled();
    answer({ status: 200, body: { access_token: 'a2', refresh_token: 'r2', asset_token: 'as2', ...ANNA } });
    expect(await refreshed).toBe(true);
    await after(10);
    // The shell has them under the server that they are from.
    expect(shell.setStoredTokens).toHaveBeenCalledWith('a2', 'r2', 'as2', ANNA, `${MAIN}/api/v1`);
    expect(shell.homeChange).not.toHaveBeenCalled();
    kept();
    await after(10);
    expect(shell.homeChange).toHaveBeenCalledWith(true, undefined);
    // The page is about to go: a renewal now would be lost with it.
    calls = [];
    void api.refreshSession().catch(() => {});
    await after(10);
    expect(calls).toEqual([]);
  });
});

describe('the box at home: leaving it, and coming back', () => {
  it('decides again when the server gives no answer, but not for an error', async () => {
    onServer('Cabin');
    answers['/hub'] = { status: 500 };
    await api.get('/hub').catch(() => {});
    await after(0);
    expect(shell.homeCheck).not.toHaveBeenCalled();
    answers['/hub'] = 'nothing';
    shell.homeCheck.mockResolvedValue(TO_MAIN);
    await expect(api.get('/hub')).rejects.toThrow();
    await after(0);
    expect(shell.homeChange).toHaveBeenCalledWith(false, undefined);
    expect(shell.reloadApp).toHaveBeenCalledTimes(1);
  });

  it('and when the network changed: from Home, or the next time there', async () => {
    onServer(null);
    goTo('/settings');
    shell.homeCheck.mockResolvedValue(BOTH);
    window.dispatchEvent(new Event('online'));
    await after(1_000);
    expect(shell.homeChange).not.toHaveBeenCalled();
    goTo('/');
    await after(1_000);
    expect(shell.homeChange).toHaveBeenCalledWith(true, undefined);
  });

  it('goes to the box from anywhere when the main server is gone, but not from what was opened since', async () => {
    onServer(null);
    goTo('/movies');
    answers['/hub'] = 'nothing';
    let decide = (_: object) => {};
    shell.homeCheck.mockReturnValue(new Promise((done) => (decide = done)));
    await api.get('/hub').catch(() => {});
    goTo('/watch/m1'); // it is there again: this page came from it
    decide(TO_BOX);
    await after(1_000);
    expect(shell.homeChange).not.toHaveBeenCalled();
    shell.homeCheck.mockResolvedValue(TO_BOX);
    await api.get('/hub').catch(() => {});
    await after(0);
    expect(shell.homeChange).toHaveBeenCalledWith(true, undefined);
  });

  it('looks for a box that says nothing any more, once for all who wait for it', async () => {
    onServer('Cabin');
    answers['/hub'] = answers['/libraries'] = answers['/history'] = NEVER;
    void api.get('/hub');
    await after(100);
    void api.get('/libraries');
    void api.get('/history');
    await after(SLOW_ANSWER_MS - 101);
    expect(shell.homeCheck).not.toHaveBeenCalled();
    // It is there after all: they go on waiting.
    await after(1 + 200);
    expect(shell.homeCheck).toHaveBeenCalledTimes(1);
    expect(shell.homeChange).not.toHaveBeenCalled();
    // Its plug is pulled now.
    let gone = (_: object) => {};
    shell.homeCheck.mockReturnValue(new Promise((done) => (gone = done)));
    await after(SLOW_ANSWER_MS);
    expect(shell.homeCheck).toHaveBeenCalledTimes(2);
    gone(TO_MAIN);
    await after(300);
    expect(shell.homeChange).toHaveBeenCalledWith(false, undefined);
    expect(shell.reloadApp).toHaveBeenCalledTimes(1);
  });

  it('stays when the box was only busy, and has answered meanwhile', async () => {
    onServer('Cabin');
    let answer = (_: { status: number }) => {};
    answers['/hub'] = new Promise((done) => (answer = done));
    let decide = (_: object) => {};
    shell.homeCheck.mockReturnValue(new Promise((done) => (decide = done)));
    const asked = api.get('/hub');
    await after(SLOW_ANSWER_MS + 1_000);
    expect(shell.homeCheck).toHaveBeenCalledTimes(1);
    answer({ status: 200 });
    await asked;
    await after(2_000);
    decide(TO_MAIN); // it took too long for its proof
    await after(60_000);
    expect(shell.homeChange).not.toHaveBeenCalled();
  });

  it('and does not wait for a refresh that the box does not answer either', async () => {
    onServer('Cabin');
    answers['/hub'] = { status: 401 };
    let answer = (_: { status: number }) => {};
    answers['/auth/refresh'] = new Promise((done) => (answer = done));
    shell.homeCheck.mockResolvedValue(TO_MAIN);
    const asked = api.get('/hub').catch(() => {});
    await after(SLOW_ANSWER_MS + 300);
    expect(shell.reloadApp).toHaveBeenCalledTimes(1);
    answer({ status: 500 });
    await asked;
  });

  it('has no such doubts about a box that answers in time, nor about a slow main server', async () => {
    onServer('Cabin');
    await api.get('/hub');
    await after(60_000);
    expect(shell.homeCheck).not.toHaveBeenCalled();
    stop();
    shell.homeLook.mockResolvedValue({ ready: false, leave: false, signed_out: false, usable: false });
    onServer(null);
    answers['/libraries'] = NEVER;
    void api.get('/libraries');
    await after(60_000);
    expect(shell.homeCheck).not.toHaveBeenCalled();
  });

  it('nor under a film, until it is over', async () => {
    onServer('Cabin');
    film();
    answers['/hub'] = NEVER;
    shell.homeCheck.mockResolvedValue(TO_MAIN);
    void api.get('/hub');
    await after(30_000);
    expect(shell.homeCheck).not.toHaveBeenCalled();
    document.body.replaceChildren();
    goTo('/');
    await after(1_000);
    expect(shell.homeChange).toHaveBeenCalledWith(false, undefined);
  });

  it('never under a film: it waits, and then decides anew', async () => {
    onServer('Cabin');
    film();
    answers['/hub'] = 'nothing';
    shell.homeCheck.mockResolvedValue(TO_MAIN);
    await api.get('/hub').catch(() => {});
    await after(60_000);
    expect(shell.homeCheck).not.toHaveBeenCalled();
    document.body.replaceChildren();
    goTo('/watch/m1'); // its page
    await after(1_000);
    expect(shell.homeCheck).toHaveBeenCalledTimes(1);
    expect(shell.homeChange).toHaveBeenCalledWith(false, undefined);
  });

  it('goes on with the box after a change of network under a film', async () => {
    onServer('Cabin');
    film();
    window.dispatchEvent(new Event('offline'));
    window.dispatchEvent(new Event('online'));
    await after(60_000);
    expect(shell.homeCheck).not.toHaveBeenCalled();
    document.body.replaceChildren();
    goTo('/watch/m1');
    await after(1_000);
    expect(shell.homeCheck).toHaveBeenCalledTimes(1); // null: it is there
    expect(shell.homeChange).not.toHaveBeenCalled();
  });

  it('and leaves the page as it is when the box only has another address', async () => {
    onServer('Cabin');
    goTo('/watch/m1');
    shell.homeCheck.mockResolvedValue(TO_BOX);
    shell.homeProven.mockResolvedValue(false); // not where it was
    window.dispatchEvent(new Event('online'));
    await after(1_000);
    expect(shell.homeChange).toHaveBeenCalledWith(true, undefined);
    expect(shell.reloadPage).toHaveBeenCalledTimes(1);
    expect(shell.reloadApp).not.toHaveBeenCalled();
  });

  it('keeps a page of the main server when that was only gone for a moment under a film', async () => {
    onServer(null);
    goTo('/watch/m1');
    film();
    shell.homeCheck.mockResolvedValue(BOTH);
    answers['/items/m1/progress'] = 'nothing';
    await api.post('/items/m1/progress', {}).catch(() => {});
    document.body.replaceChildren();
    await after(60_000);
    expect(shell.homeChange).not.toHaveBeenCalled(); // from its page
    goTo('/');
    await after(1_000);
    expect(shell.homeChange).toHaveBeenCalledWith(true, undefined);
  });

  /** Music gets on, second by second. */
  async function sounds(ms: number) {
    for (let t = 0; t < ms; t += 1_000) {
      audio.setPosition(t);
      await after(1_000);
    }
  }

  it('nor under music, but paused music does not hold it with a box that is gone', async () => {
    onServer('Cabin');
    audio.play([TRACK]);
    shell.homeCheck.mockResolvedValue(TO_MAIN);
    window.dispatchEvent(new Event('online'));
    await sounds(60_000);
    expect(shell.homeCheck).not.toHaveBeenCalled();
    audio.pause();
    await after(20_000);
    expect(shell.homeChange).toHaveBeenCalledWith(false, undefined);
  });

  it('nor does music that only says that it plays', async () => {
    onServer('Cabin');
    audio.play([TRACK]);
    await sounds(5_000);
    shell.homeCheck.mockResolvedValue(TO_MAIN);
    window.dispatchEvent(new Event('online'));
    await after(10_000);
    expect(shell.homeCheck).not.toHaveBeenCalled();
    await after(STALLED_MS + 15_000); // the box's plug is pulled: nothing comes any more
    expect(shell.homeChange).toHaveBeenCalledWith(false, undefined);
  });

  it('but music that was paused just now holds it while its server answers', async () => {
    onServer(null);
    audio.play([TRACK]);
    await sounds(2_000);
    audio.pause();
    shell.homeCheck.mockResolvedValue(BOTH);
    await after(PAUSED_MS - 60_000);
    expect(shell.homeChange).not.toHaveBeenCalled();
    await after(2 * 60_000);
    expect(shell.homeChange).toHaveBeenCalledWith(true, undefined);
  });

  it('nor under music in a minimised window when the box gives no answer, as long as the engine gets on', async () => {
    onServer('Cabin');
    audio.play([TRACK]);
    await sounds(5_000);
    shell.homeCheck.mockResolvedValue(TO_MAIN);
    shell.audioSounds.mockResolvedValue(true);
    answers['/hub'] = 'nothing';
    // Its position comes about once a minute, and every request fails.
    for (let i = 1; i <= 10; i++) {
      await api.get('/hub').catch(() => {});
      await after(60_000);
      audio.setPosition(i * 60_000);
    }
    expect(shell.audioSounds).toHaveBeenCalled();
    expect(shell.homeCheck).not.toHaveBeenCalled();
    // The track runs out of what had come before the box was gone.
    shell.audioSounds.mockResolvedValue(false);
    await after(60_000);
    expect(shell.homeChange).toHaveBeenCalledWith(false, undefined);
  });

  it('nor does it move under music in a minimised window, which hears of it once a minute', async () => {
    onServer(null);
    audio.play([TRACK]);
    shell.homeCheck.mockResolvedValue(BOTH);
    await after(10 * 60_000);
    expect(shell.homeLook).toHaveBeenCalled();
    expect(shell.homeChange).not.toHaveBeenCalled();
  });

  it.each([
    ['a book', () => goTo('/books/b1')],
    ['a form that is filled in', () => {
      goTo('/settings');
      const input = document.createElement('input');
      document.body.append(input);
      input.dispatchEvent(new Event('input', { bubbles: true }));
    }],
  ])('%s holds it while its server answers, and not when that is gone', async (_what, arrange) => {
    onServer('Cabin');
    arrange();
    shell.homeLook.mockResolvedValue({ ready: false, leave: true, signed_out: false, usable: false });
    await after(60_000); // the box isn't this household's any more, but it is there
    expect(shell.homeChange).not.toHaveBeenCalled();
    stop();
    resetHome(MAIN);
    onServer('Cabin');
    arrange();
    answers['/hub'] = 'nothing';
    shell.homeCheck.mockResolvedValue(TO_MAIN);
    await api.get('/hub').catch(() => {});
    await after(1_000);
    expect(shell.homeChange).toHaveBeenCalledWith(false, undefined);
  });

  it.each([
    ['the volume', '<main></main><input type="range">', true],
    ['the volume of a player on the page', '<main><input type="range"></main>', true],
    ['the search in the sidebar', '<aside><input type="search"></aside><main></main>', true],
    ['a form of the page', '<main><input></main>', false],
    ['the sign-in page, which has no sidebar', '<form><input></form>', false],
  ])('%s: moves to the box from Home = %s', async (_what, html, moves) => {
    document.body.innerHTML = html;
    onServer(null);
    shell.homeCheck.mockResolvedValue(BOTH);
    document.querySelector('input')!.dispatchEvent(new Event('input', { bubbles: true }));
    await after(60_000);
    expect(shell.homeChange).toHaveBeenCalledTimes(moves ? 1 : 0);
  });

  it('stays on a page of the main server after one request that failed', async () => {
    onServer(null);
    goTo('/movies');
    answers['/hub'] = 'nothing';
    shell.homeCheck.mockResolvedValue(BOTH); // it answers when the shell asks
    await api.get('/hub').catch(() => {});
    await after(60_000);
    expect(shell.homeCheck).toHaveBeenCalledWith(true, true); // but it did when the page asked again
    expect(shell.homeChange).not.toHaveBeenCalled();
  });

  it('asks the shell while it plays from the box, and leaves a box that is not this household\'s any more', async () => {
    shell.homeLook.mockResolvedValue({ ready: false, leave: true, signed_out: false, usable: false });
    onServer('Cabin');
    goTo('/movies/m1');
    await after(LOOK_AFTER_MS);
    expect(calls).toEqual([]); // the page has no sign-in for the main server
    expect(shell.homeLook).toHaveBeenCalledWith(null);
    expect(shell.homeChange).toHaveBeenCalledWith(false, undefined);
  });

  it('goes back to the main server when the box refuses the sign-in, still signed in there', async () => {
    onServer('Cabin');
    answers['/hub'] = { status: 401 };
    answers['/auth/refresh'] = { status: 401 };
    await expect(api.get('/hub')).rejects.toMatchObject({ status: 401 });
    await after(0);
    expect(shell.homeChange).toHaveBeenCalledWith(false, 'refused');
    expect(shell.clearStoredTokens).not.toHaveBeenCalled();
    expect(api.getUser()).toEqual(ANNA);
  });

  it('signs out as before when the main server refuses it', async () => {
    onServer(null);
    answers['/hub'] = { status: 401 };
    answers['/auth/refresh'] = { status: 401 };
    await api.get('/hub');
    await vi.waitFor(() => expect(shell.clearStoredTokens).toHaveBeenCalled());
    expect(api.getUser()).toBeNull();
    expect(shell.homeChange).not.toHaveBeenCalled();
  });

  it('leaves the box alone when only the page cannot reach it', async () => {
    onServer('Cabin');
    expect(await leaveBox()).toBe(true);
    expect(shell.homeChange).toHaveBeenCalledWith(false, 'unusable');
  });
});

describe('the box at home: proving itself again', () => {
  beforeEach(() => onServer('Cabin'));

  it('comes before the first request, and then every few seconds of use', async () => {
    await Promise.all([api.get('/hub'), api.get('/libraries')]);
    expect(shell.homeProven).toHaveBeenCalledTimes(1);
    await after(PROOF_MS - 1);
    await api.get('/hub');
    expect(shell.homeProven).toHaveBeenCalledTimes(1);
    await after(1);
    await api.get('/hub');
    expect(shell.homeProven).toHaveBeenCalledTimes(2);
    await after(60_000);
    expect(shell.homeProven).toHaveBeenCalledTimes(2); // nobody is asked for nothing
  });

  // The laptop wakes up in another network, where somebody else's device has the address.
  it('tells a stranger nothing', async () => {
    await api.get('/hub');
    calls = [];
    await after(60 * 60_000);
    shell.homeProven.mockResolvedValue(false);
    answers['/hub'] = { status: 401 };
    await expect(api.get('/hub')).rejects.toThrow();
    await expect(api.refreshSession()).rejects.toThrow();
    apiBeacon('PUT', '/items/m1/progress', { view_offset_ms: 1 });
    apiBeacon('DELETE', '/transcode/sessions/s1');
    await expect(fetchHere(`${BOX}/media/subtitles/1?token=asset`)).rejects.toThrow();
    await after(1_000);
    expect(calls).toEqual([]);
    expect(api.getUser()).toEqual(ANNA); // and that is no reason to sign out
    expect(shell.homeCheck).toHaveBeenCalled();
  });

  it('has more time for what must not be lost', async () => {
    // The end of a film, on a box that is busy with something else.
    shell.homeProven.mockImplementation((ms: number) => new Promise((done) => setTimeout(() => done(ms > 8_000), Math.min(ms, 8_000))));
    const hub = api.get('/hub').catch(() => 'given up');
    apiBeacon('DELETE', '/transcode/sessions/s1');
    const stopped = api.post('/items/m1/progress', { state: 'stopped' });
    await after(PROOF_WAIT_MS);
    expect(await hub).toBe('given up');
    expect(calls).toEqual([]);
    await after(PATIENT_WAIT_MS - PROOF_WAIT_MS);
    await stopped;
    expect(calls.sort()).toEqual(['DELETE /transcode/sessions/s1', 'POST /items/m1/progress']);
    expect(shell.homeProven.mock.calls.map(([ms]) => ms)).toEqual([PROOF_WAIT_MS, PATIENT_WAIT_MS]);
  });

  it('at once when the network changed, and always for the refresh token', async () => {
    await api.get('/hub');
    window.dispatchEvent(new Event('offline'));
    await api.get('/hub');
    expect(shell.homeProven).toHaveBeenCalledTimes(2);
    answers['/auth/refresh'] = { status: 200, body: { access_token: 'a2', refresh_token: 'r2', ...ANNA } };
    await api.refreshSession();
    expect(shell.homeProven).toHaveBeenCalledTimes(3);
  });

  it('comes before the pictures and segments that the page loads by itself, after a sleep', async () => {
    const seen = document.createElement('img');
    const below = document.createElement('img');
    for (const i of [seen, below]) i.setAttribute('src', `${BOX}/artwork/p.jpg?token=asset`);
    Object.defineProperty(seen, 'complete', { value: true });
    Object.defineProperty(below, 'complete', { get: () => !below.hasAttribute('src') });
    document.body.append(seen, below);
    let prove = (_: boolean) => {};
    shell.homeProven.mockReturnValue(new Promise((done) => (prove = done)));
    // The page didn't run for an hour.
    vi.setSystemTime(Date.now() + 60 * 60_000);
    await after(2_000);
    expect(shell.homeProven).toHaveBeenCalledTimes(1);
    expect([seen.hasAttribute('src'), below.hasAttribute('src')]).toEqual([true, false]);
    let sent = false;
    void hlsProof().xhrSetup?.()?.then(() => (sent = true));
    await after(1_000);
    expect(sent).toBe(false);
    prove(true);
    await after(0);
    expect([sent, below.getAttribute('src')]).toEqual([true, `${BOX}/artwork/p.jpg?token=asset`]);
  });

  it('is not asked of the main server', async () => {
    stop();
    expect(hlsProof()).toEqual({});
    onServer(null);
    await api.get('/hub');
    await api.refreshSession().catch(() => {});
    expect(shell.homeProven).not.toHaveBeenCalled();
  });
});

// The shell may not reach a main server that the page does, and a router may
// answer for every server. So the page asks itself.
describe('the box at home: is the main server there?', () => {
  const NOT_ITS_OWN: [string, Answer][] = [
    ['nothing answers', 'nothing'],
    ['it takes the request and says nothing', NEVER],
    ['a router answers with a page', { status: 200, body: PAGE }],
    ['another service answers', { status: 200, body: { hello: 1 } }],
    ['a proxy says that it is down', { status: 502, body: PAGE }],
    ['something turns it away', { status: 403, body: PAGE }],
  ];

  it.each(NOT_ITS_OWN)('no, when %s, asked twice', async (_what, says) => {
    onServer(null);
    goTo('/login');
    api.setUser(null);
    mainSays = says;
    answers['/auth/oidc/enabled'] = 'nothing';
    shell.homeCheck.mockImplementation(async (_silent, heard) => (heard ? BOTH : TO_BOX));
    await authApi.oidcEnabled().catch(() => {});
    await after(3_000);
    expect(shell.homeCheck.mock.calls).toEqual([[true, false]]);
    expect(shell.homeChange).toHaveBeenCalledWith(true, undefined);
    expect(await Promise.race([withoutMain(), after(3_000).then(() => 'late')])).toBe(false); // that is about the box's page
  });

  it('no, at the start: the page goes on to the sign-in page by itself meanwhile, and then to the box', async () => {
    api.setUser(null);
    onServer(null);
    mainSays = 'nothing';
    answers['/setup/status'] = 'nothing';
    let found = (_: object) => {};
    shell.homeCheck.mockReturnValue(new Promise((done) => (found = done)));
    await authApi.setupStatus().catch(() => {});
    await after(0);
    goTo('/login');
    found(TO_BOX);
    await after(0);
    expect(shell.homeChange).toHaveBeenCalledWith(true, undefined);
  });

  it('no, and the box is only starting: it is found later, though nothing is asked any more', async () => {
    onServer(null);
    mainSays = 'nothing';
    answers['/hub'] = 'nothing';
    await api.get('/hub').catch(() => {});
    await after(20_000);
    expect(shell.homeChange).not.toHaveBeenCalled();
    shell.homeCheck.mockResolvedValue(TO_BOX);
    await after(15_000);
    expect(shell.homeChange).toHaveBeenCalledWith(true, undefined);
  });

  it.each([
    ['a proxy', { status: 503, body: PAGE }],
    ['a router', { status: 200, body: PAGE }],
  ] as [string, Answer][])('is asked when %s answers in its place', async (_what, answer) => {
    onServer(null);
    answers['/hub'] = answer;
    await api.get('/hub').catch(() => {});
    await after(0);
    expect(shell.homeCheck).toHaveBeenCalledWith(true, true);
  });

  it('is asked at once and again and again on the sign-in page of the box', async () => {
    api.setUser(null);
    goTo('/login');
    mainSays = 'nothing';
    onServer('Cabin');
    shell.homeCheck.mockImplementation(async (_silent, heard) => (heard ? TO_MAIN : STAY));
    await after(0);
    expect(asked).toBe(1);
    await after(60_000);
    expect(shell.homeChange).not.toHaveBeenCalled();
    mainSays = ITS_OWN;
    await after(15_000);
    expect(shell.homeChange).toHaveBeenCalledWith(false, undefined);
  });

  it("isn't the place to go to from a box that the page can't use, when it is silent too", async () => {
    onServer('Cabin');
    mainSays = 'nothing';
    expect(await leaveBox()).toBe(false);
    expect(shell.homeChange).not.toHaveBeenCalled();
    mainSays = ITS_OWN;
    expect(await leaveBox()).toBe(true);
    expect(shell.homeChange).toHaveBeenCalledWith(false, 'unusable');
  });

  it('decides whether somebody is asked before signing out on the box', async () => {
    onServer('Cabin');
    expect(await withoutMain()).toBe(false);
    mainSays = 'nothing';
    expect(await withoutMain()).toBe(true);
    atHome.set(null); // the main server's page, which knows by itself
    expect(await withoutMain()).toBe(false);
  });
});

describe('the box at home: nobody is signed in there', () => {
  beforeEach(() => {
    api.setUser(null);
    goTo('/login');
  });

  it('starts there, and not as whoever was signed in before', async () => {
    api.setUser(ANNA);
    shell.homeStart.mockResolvedValue({ server: BOX, main: MAIN, box: 'Cabin', changed: false, user: null });
    await startServer();
    expect(api.getUser()).toBeNull();
  });

  it('goes back when the main server is there again, but not while somebody types', async () => {
    onServer('Cabin');
    const input = document.createElement('input');
    document.body.append(input);
    input.dispatchEvent(new Event('input', { bubbles: true }));
    shell.homeCheck.mockResolvedValue(TO_MAIN);
    await after(60_000);
    expect(shell.homeChange).not.toHaveBeenCalled();
    input.remove();
    await after(60_000);
    expect(shell.homeChange).toHaveBeenCalledWith(false, undefined);
  });

  it('goes back to who is signed in on the box alone as soon as that answers, but not while somebody types', async () => {
    onServer(null);
    await after(60_000);
    expect(shell.homeCheck).toHaveBeenCalledWith(false);
    expect(shell.homeChange).not.toHaveBeenCalled(); // it is only starting, or nobody is signed in there
    expect(calls).toEqual([]);
    const input = document.createElement('input');
    document.body.append(input);
    input.dispatchEvent(new Event('input', { bubbles: true }));
    shell.homeCheck.mockResolvedValue(TO_BOX);
    await after(60_000);
    expect(shell.homeChange).not.toHaveBeenCalled();
    input.remove();
    await after(15_000);
    expect(shell.homeChange).toHaveBeenCalledWith(true, undefined);
    expect(shell.reloadApp).toHaveBeenCalledTimes(1);
  });

  it('asks for nothing on other pages, nor when somebody is signed in', async () => {
    goTo('/setup');
    onServer(null);
    shell.homeCheck.mockResolvedValue(TO_BOX);
    await after(60_000);
    expect(shell.homeCheck).not.toHaveBeenCalled();
    api.setUser(ANNA);
    goTo('/login');
    await after(LOOK_AFTER_MS - 1);
    expect(shell.homeCheck).not.toHaveBeenCalled();
  });

  it('opens the box from the main server\'s sign-in page when that is gone', async () => {
    onServer(null);
    answers['/auth/oidc/enabled'] = 'nothing';
    shell.homeCheck.mockResolvedValue(TO_BOX);
    await authApi.oidcEnabled().catch(() => {});
    await after(0);
    expect(shell.homeChange).toHaveBeenCalledWith(true, undefined);
  });
});

describe('the box at home: who is signed in', () => {
  it('signs out on both: the shell ends the other session', async () => {
    onServer('Cabin');
    answers['/auth/refresh'] = { status: 200, body: { access_token: 'a2', refresh_token: 'r2', ...ANNA } };
    answers['/auth/logout'] = { status: 204 };
    await authApi.logout();
    expect(calls).toEqual(['POST /auth/refresh', 'POST /auth/logout']);
    expect(shell.forgetSignIn).toHaveBeenCalledTimes(1);
    expect(takeAuthNotice()).toBeNull();
  });

  it('says so when the sign-in is still stored on the computer', async () => {
    vi.spyOn(console, 'error').mockImplementation(() => {});
    onServer(null);
    shell.forgetSignIn.mockRejectedValue("The system's keychain didn't let go of the sign-in.");
    answers['/auth/refresh'] = 'nothing';
    await authApi.logout().catch(() => {});
    expect(takeAuthNotice()).toBe('sign_in_kept');
  });

  it("tells the shell about a child's profile that was opened with its PIN", async () => {
    onServer('Cabin');
    answers['/auth/pin-switch'] = { status: 200, body: { access_token: 'child', refresh_token: '', user_id: 'kid', username: 'kid', is_admin: false } };
    await userApi.pinSwitch('kid', '1234');
    expect(shell.setStoredTokens).toHaveBeenCalledWith('child', '', '', { user_id: 'kid', username: 'kid', is_admin: false }, `${BOX}/api/v1`);
  });
});

describe('without the shell', () => {
  it('a browser never asks for a box', async () => {
    // The layout follows only in the desktop app; the hooks in api.ts are then unset.
    answers['/hub'] = 'nothing';
    await expect(api.get('/hub')).rejects.toThrow();
    await after(LOOK_AFTER_MS);
    expect(calls).toEqual(['GET /hub']);
    expect(shell.homeCheck).not.toHaveBeenCalled();
  });
});
