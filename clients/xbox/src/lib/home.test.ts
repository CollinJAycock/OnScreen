// The page's side of the box at home (lib/home). The shell's is tested where it
// is: shell/tests, and home_test.rs in the desktop app.
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

vi.mock('./api/capabilities', () => ({ clientCapabilitiesHeader: () => '', clearCodecDemotions: vi.fn() }));

import type { TokenPair } from './api/client';
import { fromHex, hmacSha256, sha256, toHex } from './hmac';

const HOMES = [{ id: 'o1', name: 'Cabin', key: '0f'.repeat(32), addresses: ['http://192.168.1.20:7070'], near: true }];
const pair = (n: number, user = 'anna'): TokenPair => ({
  access_token: `access-${n}`, refresh_token: `refresh-${n}`, asset_token: `asset-${n}`, expires_at: '', user_id: user, username: user, is_admin: false,
});

function storage() {
  const m = new Map<string, string>();
  return { getItem: (k: string) => m.get(k) ?? null, setItem: (k: string, v: string) => void m.set(k, String(v)), removeItem: (k: string) => void m.delete(k), clear: () => m.clear() };
}

const KEY = '0f'.repeat(32);
const BOX = 'http://192.168.1.20:7070';
const LOOK_BACK_MS = 5 * 60_000;
/** What a proxy in front of a stopped server says, or a hotel's Wi-Fi. */
const PAGE = '<h1>Not here</h1>';
/** What a box does when its plug is pulled. */
const NEVER = new Promise<{ status: number }>(() => {});
/** An OnScreen server's own answer about itself. */
const ITS_OWN = { status: 200, data: { server: { name: 'OnScreen' }, features: {} } };

type Message = Record<string, unknown> & { op?: string };
/** What the page said to the shell about the box. */
let said: Message[];
let hear: (data: unknown) => void;
let answers: Record<string, { status: number; data?: unknown } | 'nothing' | Promise<{ status: number; data?: unknown }>>;
let calls: string[];
/** What the main server says when its page asks whether it is there, and how often it did. */
let mainSays: { status: number; data?: unknown } | 'nothing' | Promise<{ status: number; data?: unknown }>;
let asked: number;
let proofs: number;
/** How long the server takes for everything (ms). */
let busy: number;
let playing: boolean;
let onHub: boolean;
let screen: string;
const login = vi.fn();
/** What the browser and the page itself hang on to. */
let win: EventTarget;
let doc: EventTarget & { hidden: boolean; images: unknown[] };
/** The key of whoever has the box's address. */
let boxKey: string;
let stop = () => {};

/** This page, as the shell opened it: `query` after ?shell=xbox. */
async function open(query: string, signIn?: TokenPair) {
  vi.resetModules();
  const page = { protocol: 'https:', origin: 'https://films.example.net', search: `?shell=xbox${query}`, assign: vi.fn() };
  vi.stubGlobal('location', page);
  vi.stubGlobal('sessionStorage', storage());
  vi.stubGlobal('window', (win = new EventTarget()));
  doc = Object.assign(new EventTarget(), { hidden: false, images: [] });
  vi.stubGlobal('document', Object.assign(doc, { querySelectorAll: () => doc.images }));
  vi.stubGlobal('chrome', {
    webview: {
      postMessage: (m: Message) => void (m.type === 'home' && said.push(m)),
      addEventListener: (_: string, f: (e: { data: unknown }) => void) => (hear = (data) => f({ data })),
    },
  });
  const { api } = await import('./api/client');
  // vitest runs as vite dev does, where the page isn't the server's.
  api.setOrigin(page.origin);
  if (signIn) api.setTokens(signIn, 1000);
  (await import('./shell')).listenToShell();
  const home = await import('./home');
  return { api, home, follow: () => (stop = home.followHome({ playing: () => playing, onHub: () => onHub, where: () => screen, login })) };
}

const tell = (m: Message) => hear({ type: 'home', ...m });
const ops = () => said.map((m) => m.op);
const last = (n = 1) => said[said.length - n];
const after = (ms: number) => vi.advanceTimersByTimeAsync(ms);

beforeEach(() => {
  vi.useFakeTimers({ now: 5_000_000 });
  vi.stubGlobal('localStorage', storage());
  vi.stubGlobal('fetch', vi.fn(async (url: string, init: RequestInit = {}) => {
    const { pathname: path, searchParams: q } = new URL(url);
    if (path === '/api/v1/outpost/hello') {
      proofs++;
      await new Promise<void>((done, reject) => {
        if (busy) setTimeout(done, busy);
        else done();
        init.signal?.addEventListener('abort', () => reject(new DOMException('aborted', 'AbortError')));
      });
      expect(init).toMatchObject({ credentials: 'omit', redirect: 'error' });
      const proof = hmacSha256(fromHex(boxKey), ['onscreen outpost at home', q.get('person'), q.get('at'), q.get('nonce')].join('\n'));
      return { ok: true, json: async () => ({ data: { proof } }) };
    }
    const probe = path === '/api/v1/system/capabilities';
    if (probe) {
      asked++;
      expect(init).toMatchObject({ credentials: 'omit', cache: 'no-store' });
      expect(init.headers).toBeUndefined();
    } else calls.push(`${init.method ?? 'GET'} ${path}`);
    if (busy) await new Promise((r) => setTimeout(r, busy));
    const aborted = new Promise<never>((_, reject) => init.signal?.addEventListener('abort', () => reject(new DOMException('aborted', 'AbortError'))));
    const a = await Promise.race([aborted, probe ? mainSays : (answers[path] ?? { status: 200, data: {} })]);
    if (a === 'nothing') throw new TypeError('Failed to fetch');
    const json = async () => {
      if (a.data === PAGE) throw new SyntaxError('Unexpected token <');
      return a.status < 300 ? { data: a.data } : { error: a.data ?? { code: 'X', message: 'x' } };
    };
    const headers = new Headers({ 'Content-Type': a.data === PAGE ? 'text/html' : 'application/json' });
    return { status: a.status, ok: a.status < 300, headers, type: 'basic', redirected: false, url: '', json };
  }));
  said = [];
  calls = [];
  mainSays = ITS_OWN;
  asked = 0;
  answers = { '/api/v1/outposts/home': { status: 200, data: HOMES } };
  playing = false;
  onHub = true;
  screen = '#/hub';
  boxKey = KEY;
  proofs = busy = 0;
  login.mockClear();
});
afterEach(() => {
  stop();
  stop = () => {};
  vi.useRealTimers();
  vi.unstubAllGlobals();
});

describe('a page without a box', () => {
  it('says nothing to a shell that does not look for one, and asks nobody', async () => {
    const { home, follow } = await open('', pair(1));
    await home.takeSignIn();
    follow();
    home.signedIn();
    home.check();
    await home.look();
    await after(60_000);
    expect([said, calls]).toEqual([[], []]);
    expect(home.signedOut('signedOut')).toBe(false);
    expect(said).toEqual([]);
  });

  it('asks the main server once, and has nothing to say when there is none', async () => {
    const { home, follow } = await open('&home=1', pair(1));
    const from = Date.now();
    await home.takeSignIn();
    expect(Date.now()).toBe(from);
    answers['/api/v1/outposts/home'] = { status: 200, data: [] };
    follow();
    home.signedIn();
    home.signedIn();
    await after(60_000);
    expect(calls).toEqual(['GET /api/v1/outposts/home']);
    answers['/api/v1/outposts/home'] = { status: 404, data: 'not found' };
    await home.look();
    expect(said).toEqual([]);
  });

  it('is what the HMAC of everybody else says', () => {
    const text = (s: string) => Uint8Array.from(s, (c) => c.charCodeAt(0));
    expect(toHex(sha256(text('abc')))).toBe('ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad');
    // internal/linkshare/home_test.go
    expect(hmacSha256(fromHex('481e4d02c933a41dd29ee51089dd6ea94ec5fba514b1d25687578cf74a4411e0'), ['onscreen outpost at home', '11111111-2222-4333-8444-555555555555', 'http://192.168.1.20:7070', 'a1'.repeat(16)].join('\n'))).toBe('e715a981f9acfbe238a8b5f30d237958b6b5e82be5ad38ee6385743018ca44f9');
  });
});

describe('the sign-in that the shell has for the page', () => {
  it('comes before anything else, and not in the address', async () => {
    const { api, home } = await open('&home=1&signin=1&box=Cabin');
    const ready = home.takeSignIn();
    expect(said).toEqual([{ type: 'home', op: 'hello' }]);
    tell({ op: 'signIn', pair: pair(2), at: 4000, out: false, keep: true });
    await ready;
    expect([api.getToken(), api.getAssetTokenIssuedAt(), api.getUser()?.user_id]).toEqual(['access-2', 4000, 'anna']);
    expect(home.atHome()).toBe('Cabin');
  });

  it('is taken only when it is the later one', async () => {
    const { api, home } = await open('&home=1&signin=1', pair(3));
    const ready = home.takeSignIn();
    tell({ op: 'signIn', pair: pair(2), at: 900, out: false, keep: true });
    await ready;
    expect(api.getToken()).toBe('access-3');
    // And the shell hears of the page's own.
    expect(last()).toMatchObject({ op: 'tokens', at: 1000, pair: { refresh_token: 'refresh-3' } });
  });

  it('may be over: signed out while the page was not there', async () => {
    const { api, home } = await open('&home=1&signin=1', pair(1));
    const ready = home.takeSignIn();
    tell({ op: 'signIn', out: true, keep: false, pair: null });
    await ready;
    expect(api.getToken()).toBeNull();
    expect(ops()).toEqual(['hello']);
  });

  it('is not waited for for ever', async () => {
    const { api, home } = await open('&home=1&signin=1', pair(1));
    const ready = home.takeSignIn();
    await after(home.SIGN_IN_WAIT_MS);
    await ready;
    expect(api.getToken()).toBe('access-1');
  });

  it('is reported whenever it is renewed', async () => {
    const { api, home, follow } = await open('&home=1&signin=1&box=Cabin');
    const ready = home.takeSignIn();
    tell({ op: 'signIn', pair: pair(2), at: 4000, out: false, keep: true });
    await ready;
    follow();
    answers['/api/v1/auth/refresh'] = { status: 200, data: pair(3) };
    expect(await api.refreshTokens()).toBe(true);
    expect(last()).toMatchObject({ op: 'tokens', at: Date.now(), pair: { access_token: 'access-3', refresh_token: 'refresh-3', user_id: 'anna' } });
  });
});

describe('moving to the box', () => {
  it('hands the shell what the main server says, and moves from Home', async () => {
    const { home, follow } = await open('&home=1', pair(1));
    await home.takeSignIn();
    follow();
    home.signedIn();
    await after(home.LOOK_AFTER_MS);
    expect(said).toEqual([{ type: 'home', op: 'look', at: 1000, homes: HOMES, device: expect.stringMatching(/^Xbox #/), pair: expect.objectContaining({ access_token: 'access-1' }) }]);
    tell({ op: 'ready', ready: true, keep: true });
    await after(0);
    expect(ops()).toEqual(['look', 'tokens', 'move']);
  });

  /** The box is known, and the main server's page is shown. */
  async function onMain() {
    const got = await open('&home=1', pair(1));
    await got.home.takeSignIn();
    got.follow();
    tell({ op: 'ready', ready: false, keep: true });
    said = [];
    return got;
  }

  it('from another screen the next time on Home, once it is sure that the box is there', async () => {
    const { home } = await onMain();
    onHub = false;
    tell({ op: 'ready', ready: true, keep: true });
    await after(60_000);
    expect(ops()).toEqual(['tokens']);
    onHub = true;
    home.settle();
    expect(ops()).toEqual(['tokens', 'check']);
    tell({ op: 'ready', ready: true, keep: true });
    await after(0);
    expect(last().op).toBe('move');
  });

  it('or from there when the main server gives no answer, but not from what was opened since', async () => {
    const { api } = await onMain();
    onHub = false;
    screen = '#/library/1';
    answers['/api/v1/hub'] = 'nothing';
    await api.get('/api/v1/hub').catch(() => {});
    await after(0);
    expect(ops()).toEqual(['check']);
    screen = '#/item/2'; // it is there again: this screen came from it
    tell({ op: 'ready', ready: true, keep: true, gone: true });
    await after(0);
    expect(ops()).not.toContain('move');
    await after(3_000);
    await api.get('/api/v1/hub').catch(() => {});
    await after(0);
    expect(last()).toMatchObject({ op: 'check', silent: true, heard: true });
    // One request that failed: the main server answers when the shell asks.
    tell({ op: 'ready', ready: true, keep: true, gone: false });
    await after(0);
    expect(ops()).not.toContain('move');
    await after(3_000);
    await api.get('/api/v1/hub').catch(() => {});
    tell({ op: 'ready', ready: true, keep: true, gone: true });
    await after(0);
    expect(last().op).toBe('move');
  });

  // The shell may not reach a main server that the page does, and a router may
  // answer for every server while the internet is down.
  it.each([
    ['its own', ITS_OWN, true],
    ['nothing', 'nothing', false],
    ['silence', NEVER, false],
    ["a router's page", { status: 200, data: PAGE }, false],
    ["a proxy's error", { status: 502, data: PAGE }, false],
    ['a refusal', { status: 403, data: PAGE }, false],
  ] as [string, typeof mainSays, boolean][])('asks the main server once more itself, and says what it heard: %s', async (_what, says, heard) => {
    const { api } = await onMain();
    mainSays = says;
    answers['/api/v1/hub'] = 'nothing';
    await api.get('/api/v1/hub').catch(() => {});
    await after(3_000);
    expect(asked).toBe(1);
    expect(said).toEqual([{ type: 'home', op: 'check', silent: true, look: false, heard }]);
  });

  it.each([
    ['a proxy', { status: 503, data: PAGE }],
    ['a router', { status: 200, data: PAGE }],
  ])('and does so when %s answers in its place', async (_what, answer) => {
    const { api } = await onMain();
    answers['/api/v1/hub'] = answer;
    await api.get('/api/v1/hub').catch(() => {});
    await after(0);
    expect(said).toMatchObject([{ op: 'check', heard: true }]);
  });

  it('does not put Home in the place of a film that was opened while it was deciding', async () => {
    const { api } = await onMain();
    let answer = (_: { status: number; data?: unknown }) => {};
    answers['/api/v1/auth/refresh'] = new Promise((done) => (answer = done));
    const refreshed = api.refreshTokens();
    tell({ op: 'ready', ready: true, keep: true });
    playing = true; // "Play on this TV", from a phone
    onHub = false;
    answer({ status: 200, data: pair(2) });
    await refreshed;
    await after(60_000);
    expect(ops()).not.toContain('move');
  });

  it('finds its way back without a restart', async () => {
    await onMain();
    calls = [];
    await after(LOOK_BACK_MS);
    expect(calls).toEqual(['GET /api/v1/outposts/home']);
    expect(last().op).toBe('look');
    tell({ op: 'ready', ready: true, keep: true });
    await after(0);
    expect(last().op).toBe('move');
  });

  // Just then the box is needed, and what is known about it with it.
  it.each([
    ['a proxy says 404 for a stopped server', { status: 404, data: PAGE }],
    ['another service says 404', { status: 404 }],
    ['the page of a Wi-Fi in a hotel comes', { status: 200, data: PAGE }],
    ['the answer is something else', { status: 200, data: { hello: 1 } }],
    ['the server is starting', { status: 503 }],
  ])('changes nothing when %s', async (_what, answer) => {
    const { home } = await onMain();
    answers['/api/v1/outposts/home'] = answer;
    await home.look();
    expect(ops()).not.toContain('look');
    answers['/api/v1/outposts/home'] = { status: 404, data: 'not found' };
    await home.look();
    expect(last()).toMatchObject({ op: 'look', homes: [] });
  });

  it('waits for a refresh that is under way, and lets no other start', async () => {
    const { api, home, follow } = await open('&home=1', pair(1));
    await home.takeSignIn();
    follow();
    let answer = (_: { status: number; data?: unknown }) => {};
    answers['/api/v1/auth/refresh'] = new Promise((done) => (answer = done));
    const refreshed = api.refreshTokens();
    tell({ op: 'ready', ready: true, keep: true });
    await after(1_000);
    expect(ops()).not.toContain('move');
    answer({ status: 200, data: pair(2) });
    expect(await refreshed).toBe(true);
    await after(0);
    // What the shell gets last is what works.
    expect(last().op).toBe('move');
    expect(last(2)).toMatchObject({ op: 'tokens', pair: { refresh_token: 'refresh-2' } });
    calls = [];
    const held = api.refreshTokens();
    await after(1_000);
    expect(calls).toEqual([]);
    // The shell can't after all: the page goes on.
    tell({ op: 'stay' });
    expect(await held).toBe(false);
    answers['/api/v1/auth/refresh'] = { status: 200, data: pair(3) };
    expect(await api.refreshTokens()).toBe(true);
  });
});

describe('leaving it', () => {
  async function onBox() {
    const got = await open('&home=1&signin=1&box=Cabin');
    const ready = got.home.takeSignIn();
    tell({ op: 'signIn', pair: pair(2), at: 4000, out: false, keep: true, prove: { key: KEY, person: 'anna', at: BOX } });
    await ready;
    got.follow();
    said = [];
    return got;
  }

  it('asks the shell when the box gives no answer, and goes when it says so', async () => {
    const { api } = await onBox();
    answers['/api/v1/hub'] = { status: 500 };
    await expect(api.get('/api/v1/hub')).rejects.toThrow();
    expect(said).toEqual([]);
    answers['/api/v1/hub'] = 'nothing';
    await expect(api.get('/api/v1/hub')).rejects.toThrow();
    expect(ops()).toEqual(['check']);
    tell({ op: 'leave', gone: true });
    await after(0);
    expect(ops()).toEqual(['check', 'idle']);
  });

  it('looks for a box that says nothing any more, once for all who wait for it', async () => {
    const { api } = await onBox();
    answers['/api/v1/hub'] = answers['/api/v1/libraries'] = answers['/artwork/p.jpg'] = NEVER;
    void api.get('/api/v1/hub').catch(() => {});
    await after(100);
    void api.get('/api/v1/libraries').catch(() => {});
    void api.authedFetch('/artwork/p.jpg').catch(() => {});
    await after(2_899);
    expect(said).toEqual([]);
    await after(201);
    expect(said).toEqual([{ type: 'home', op: 'check', silent: true, look: false }]);
    // It is there after all, and nothing changes. Still no answer: again.
    await after(2_800);
    expect(ops()).toEqual(['check', 'check']);
    tell({ op: 'leave', gone: true });
    await after(0); // not after the requests that it doesn't answer
    expect(ops()).toEqual(['check', 'check', 'idle']);
  });

  it('stays when the box was only busy, and has answered meanwhile', async () => {
    const { api } = await onBox();
    let answer = (_: { status: number }) => {};
    answers['/api/v1/hub'] = new Promise((done) => (answer = done));
    const asked = api.get('/api/v1/hub');
    await after(4_000);
    expect(ops()).toEqual(['check']);
    answer({ status: 200 });
    await asked;
    await after(2_000);
    tell({ op: 'leave', gone: true }); // it took too long for its proof
    expect(ops()).toEqual(['check']);
    tell({ op: 'leave' }); // the main server says that it isn't this household's
    await after(0);
    expect(ops()).toEqual(['check', 'idle']);
  });

  it('has no such doubts about a box that answers in time, nor about a slow main server', async () => {
    const { api } = await onBox();
    await api.get('/api/v1/hub');
    await after(60_000);
    expect(said).toEqual([]);
    stop();
    const main = await open('&home=1&signin=1', pair(1));
    const ready = main.home.takeSignIn();
    tell({ op: 'signIn', pair: pair(2), at: 4000, out: false, keep: true });
    await ready;
    main.follow();
    said = [];
    answers['/api/v1/hub'] = NEVER;
    void main.api.get('/api/v1/hub').catch(() => {});
    await after(15_000);
    expect(said).toEqual([]);
  });

  it('after the last report of a film', async () => {
    const { api, home } = await onBox();
    playing = true;
    tell({ op: 'leave' });
    let answer = (_: { status: number; data?: unknown }) => {};
    answers['/api/v1/items/m1/progress'] = new Promise((done) => (answer = done));
    const stopped = api.post('/api/v1/items/m1/progress', { state: 'stopped' });
    playing = false;
    home.settle();
    await after(1_000);
    expect(ops()).toEqual([]);
    answer({ status: 200, data: {} });
    await stopped;
    await after(50);
    expect(ops()).toEqual(['idle']);
  });

  it('nor under a channel, which has a player of its own', async () => {
    const { home } = await onBox();
    home.channelPlays(true);
    tell({ op: 'leave' });
    home.settle();
    await after(1_000);
    expect(ops()).toEqual([]);
    home.channelPlays(false);
    await after(0);
    expect(ops()).toEqual(['idle']);
  });

  it('never under a film', async () => {
    const { home } = await onBox();
    playing = true;
    home.check();
    expect(ops()).toEqual([]);
    tell({ op: 'leave' });
    home.check(); // doesn't take back what is decided
    home.settle();
    expect(ops()).toEqual([]);
    playing = false;
    home.settle();
    await after(0);
    expect(ops()).toEqual(['idle']);
  });

  it('leaves asking about it to the shell', async () => {
    const { home } = await onBox();
    home.signedIn();
    await after(60_000);
    expect([ops(), calls]).toEqual([[], []]);
  });

  it('when the box refuses the sign-in, or the user signs out, the shell takes over', async () => {
    const { api, home } = await onBox();
    const over = vi.fn(home.signedOut);
    api.onSignedOut(over);
    answers['/api/v1/auth/refresh'] = { status: 401 };
    expect(await api.refreshTokens()).toBe(false);
    expect(over).toHaveReturnedWith(true);
    expect(said).toEqual([{ type: 'home', op: 'signedOut', rejected: true, leaving: false }]);
  });

  it('and hears of a sign-out on the main server too, whose page stays', async () => {
    const { home, follow } = await open('&home=1', pair(1));
    await home.takeSignIn();
    follow();
    tell({ op: 'ready', ready: false, keep: true });
    expect(home.signedOut('signedOut')).toBe(false);
    expect(last()).toEqual({ type: 'home', op: 'signedOut', rejected: false, leaving: false });
  });

  // The shell signs in on the box while it looks for it, which takes a while.
  it('even when it has not said yet that there is one', async () => {
    const { api, home, follow } = await open('&home=1', pair(1));
    api.onSignedOut(home.signedOut);
    await home.takeSignIn();
    follow();
    home.signedIn();
    await after(home.LOOK_AFTER_MS);
    expect(ops()).toEqual(['look']);
    await api.logout();
    expect(last()).toEqual({ type: 'home', op: 'signedOut', rejected: false, leaving: false });
    tell({ op: 'ready', ready: true, keep: true }); // it was too late to stop this
    await after(60_000);
    expect(ops()).toEqual(['look', 'signedOut']);
  });

  it('is not replaced when the user changes the server, and says so before it asks for that', async () => {
    const { api, home } = await onBox();
    const over = vi.fn(home.signedOut);
    api.onSignedOut(over);
    answers['/api/v1/auth/refresh'] = { status: 200, data: pair(3) };
    await api.forgetServer();
    expect(over).toHaveReturnedWith(false);
    expect(last()).toEqual({ type: 'home', op: 'signedOut', rejected: false, leaving: true });
    expect(calls).toContain('POST /api/v1/auth/logout');
  });

  it('nor does it move any more once the user signs out', async () => {
    const { api, home, follow } = await open('&home=1', pair(1));
    api.onSignedOut(home.signedOut);
    await home.takeSignIn();
    follow();
    let answer = (_: { status: number; data?: unknown }) => {};
    answers['/api/v1/auth/refresh'] = new Promise((done) => (answer = done));
    const refreshed = api.refreshTokens(); // holds the move up
    tell({ op: 'ready', ready: true, keep: true });
    const out = api.logout();
    answer({ status: 200, data: pair(2) });
    await refreshed;
    answers['/api/v1/auth/refresh'] = { status: 200, data: pair(3) };
    await after(1_000);
    await out;
    expect(ops()).not.toContain('move');
    expect(last().op).toBe('signedOut');
    expect(calls).toContain('POST /api/v1/auth/logout');
    expect(api.getToken()).toBeNull();
  });

  it('and the shell hears of it at once when it is loading the other page', async () => {
    const { api, home, follow } = await open('&home=1', pair(1));
    await home.takeSignIn();
    follow();
    tell({ op: 'ready', ready: true, keep: true });
    await after(0);
    expect(last().op).toBe('move');
    void api.logout();
    await after(0);
    expect(last().op).toBe('signedOut');
  });
});

describe('nobody is signed in on it', () => {
  async function toSignIn() {
    const got = await open('&home=1&known=1&signin=1&box=Cabin', pair(1));
    const ready = got.home.takeSignIn();
    tell({ op: 'signIn', out: true, keep: false, pair: null, prove: { key: KEY, person: 'anna', at: BOX } });
    await ready;
    got.follow();
    screen = '#/login';
    said = [];
    return got;
  }

  it('starts signed out, and says who signs in there', async () => {
    const { api } = await toSignIn();
    expect(api.getToken()).toBeNull();
    answers['/api/v1/auth/login'] = { status: 200, data: pair(1, 'ben') };
    await api.login('ben', 'x');
    expect(last()).toMatchObject({ op: 'tokens', pair: { user_id: 'ben' } });
  });

  it('goes back when the main server is there again, but not while somebody types', async () => {
    const { home } = await toSignIn();
    home.signInBegun(true);
    await after(60_000);
    expect(ops()).toEqual([]);
    // The shell found the main server just when somebody began.
    home.check();
    home.signInBegun(true);
    tell({ op: 'leave', gone: true });
    await after(0);
    expect(ops()).toEqual(['check']);
    said = [];
    home.signInBegun(false);
    await after(30_000);
    expect(said).toEqual([{ type: 'home', op: 'check', silent: false, look: false }]);
    tell({ op: 'leave', gone: true });
    await after(0);
    expect(last().op).toBe('idle');
  });

  it('knows before a sign-out whether the main server is there', async () => {
    const { home } = await toSignIn();
    let without = home.withoutMain();
    expect(last()).toEqual({ type: 'home', op: 'main' });
    tell({ op: 'main', there: false });
    expect(await without).toBe(true);
    without = home.withoutMain();
    tell({ op: 'main', there: true });
    expect(await without).toBe(false);
    without = home.withoutMain();
    await after(5_000); // a shell that doesn't know the question
    expect(await without).toBe(false);
    stop();
    const main = await open('&home=1', pair(1));
    said = [];
    expect(await main.home.withoutMain()).toBe(false);
    expect(said).toEqual([]);
  });

  it('shows where to sign in after a sign-out without internet', async () => {
    const { api, home } = await toSignIn();
    api.onSignedOut(home.signedOut);
    api.setTokens(pair(2, 'ben'));
    screen = '#/settings';
    await api.logout();
    expect(last().op).toBe('signedOut');
    tell({ op: 'login' });
    expect(login).toHaveBeenCalledTimes(1);
  });

  it('is opened again for who is signed in there alone, as soon as it answers, but not while somebody types', async () => {
    const { home, follow } = await open('&home=1&known=1');
    await home.takeSignIn();
    follow();
    onHub = false;
    screen = '#/login';
    home.signInBegun(true);
    await after(60_000);
    expect(ops()).toEqual([]);
    home.signInBegun(false);
    await after(30_000);
    expect(said).toEqual([{ type: 'home', op: 'check', silent: false, look: false }]);
    expect(calls).toEqual([]);
    tell({ op: 'ready', ready: true, keep: false, gone: true });
    await after(0);
    expect(last().op).toBe('move');
  });

  it('is not asked for where there is none', async () => {
    const { home, follow } = await open('&home=1');
    await home.takeSignIn();
    follow();
    onHub = false;
    screen = '#/login';
    await after(120_000);
    expect(said).toEqual([]);
  });

  it('is opened from the main server\'s sign-in screen when that is gone', async () => {
    const { api, home, follow } = await open('&home=1&known=1');
    await home.takeSignIn();
    follow();
    onHub = false;
    screen = '#/login';
    answers['/api/v1/auth/login'] = 'nothing';
    mainSays = 'nothing';
    await api.login('anna', 'x').catch(() => {});
    await after(0);
    expect(last()).toMatchObject({ op: 'check', silent: true, heard: false });
    tell({ op: 'ready', ready: true, keep: false, gone: true });
    await after(0);
    expect(last().op).toBe('move');
  });
});

describe('proving itself again', () => {
  async function onBox() {
    const got = await open('&home=1&signin=1&box=Cabin');
    const ready = got.home.takeSignIn();
    tell({ op: 'signIn', pair: pair(2), at: 4000, out: false, keep: true, prove: { key: KEY, person: 'anna', at: BOX } });
    await ready;
    got.follow();
    said = [];
    return got;
  }

  it('comes before the first request, and then every few seconds of use', async () => {
    const { api } = await onBox();
    await Promise.all([api.get('/api/v1/hub'), api.get('/api/v1/libraries')]);
    expect(proofs).toBe(1);
    await after(9_999);
    await api.get('/api/v1/hub');
    expect(proofs).toBe(1);
    await after(1);
    await api.get('/api/v1/hub');
    expect(proofs).toBe(2);
    await after(60_000);
    expect(proofs).toBe(2);
  });

  // The console was asleep, or the Steam Deck is in another network by now.
  it('tells a stranger nothing', async () => {
    const { api } = await onBox();
    const { EventStream } = await import('./events');
    const { beforeRequest, fetchHere } = await import('./serverProof');
    const connect = vi.fn(() => ({ onmessage: null, onopen: null, onerror: null, close: vi.fn() }));
    await api.get('/api/v1/hub');
    calls = [];
    await after(60 * 60_000);
    boxKey = 'ab'.repeat(32);
    answers['/api/v1/hub'] = { status: 401 };
    await expect(api.get('/api/v1/hub')).rejects.toThrow('address');
    expect(await api.refreshTokensOutcome()).toBe('failed');
    await expect(api.post('/api/v1/items/m1/progress', {})).rejects.toThrow('address');
    await expect(api.authedFetch('/artwork/p.jpg')).rejects.toThrow();
    await expect(fetchHere(`${BOX}/media/subtitles/1?token=asset`)).rejects.toThrow();
    const stream = new EventStream({
      origin: () => BOX, assetToken: () => 'asset', assetTokenIssuedAt: () => Date.now(), refresh: async () => 'failed',
      online: () => true, now: () => Date.now(), proof: () => beforeRequest(), connect, setTimer: setTimeout, clearTimer: vi.fn(),
    });
    stream.start();
    await after(5_000);
    stream.stop();
    expect(connect).not.toHaveBeenCalled();
    expect(calls).toEqual([]);
    expect(api.getToken()).toBe('access-2'); // and that is no reason to sign out
    expect(ops()).toContain('check');
    // It is the box again.
    boxKey = KEY;
    stream.start();
    await after(0);
    expect(connect).toHaveBeenCalledTimes(1);
    stream.stop();
  });

  it('has more time for what must not be lost', async () => {
    const { api } = await onBox();
    busy = 8_000; // the end of a film, on a box that is busy with something else
    const hub = api.get('/api/v1/hub').catch(() => 'given up');
    const stopped = api.post('/api/v1/items/m1/progress', { state: 'stopped' });
    const ended = api.del('/api/v1/transcode/sessions/s1');
    await after(3_000);
    expect(await hub).toBe('given up');
    await after(20_000);
    await Promise.all([stopped, ended]);
    expect(calls).toEqual(['POST /api/v1/items/m1/progress', 'DELETE /api/v1/transcode/sessions/s1']);
  });

  it('at once when the network changed, and always for the refresh token', async () => {
    const { api, home } = await onBox();
    await api.get('/api/v1/hub');
    home.check(true);
    await api.get('/api/v1/hub');
    expect(proofs).toBe(2);
    answers['/api/v1/auth/refresh'] = { status: 200, data: pair(3) };
    await api.refreshTokens();
    expect(proofs).toBe(3);
  });

  it('comes before the pictures and segments that the page loads by itself, after a sleep', async () => {
    const { api } = await onBox();
    const { hlsProof } = await import('./serverProof');
    await api.get('/api/v1/hub');
    const img = (complete: boolean) => {
      const has = new Map([['src', `${BOX}/artwork/p.jpg?token=asset`]]);
      return {
        complete, getAttribute: (k: string) => has.get(k) ?? null, hasAttribute: (k: string) => has.has(k),
        setAttribute: (k: string, v: string) => void has.set(k, v), removeAttribute: (k: string) => void has.delete(k),
      };
    };
    const [seen, below] = (doc.images = [img(true), img(false)]) as ReturnType<typeof img>[];
    busy = 1_000;
    vi.setSystemTime(Date.now() + 60 * 60_000); // the page didn't run for an hour
    await after(2_000);
    expect(proofs).toBe(2);
    expect([seen.hasAttribute('src'), below.hasAttribute('src')]).toEqual([true, false]);
    let sent = false;
    void hlsProof().xhrSetup?.()?.then(() => (sent = true));
    await after(500);
    expect(sent).toBe(false);
    await after(500);
    expect([sent, below.getAttribute('src')]).toEqual([true, `${BOX}/artwork/p.jpg?token=asset`]);
    win.dispatchEvent(new Event('offline'));
    expect(below.hasAttribute('src')).toBe(false);
  });

  it('is not asked of the main server', async () => {
    expect((await import('./serverProof')).hlsProof()).toEqual({});
    const { api, home, follow } = await open('&home=1&signin=1', pair(1));
    const ready = home.takeSignIn();
    tell({ op: 'signIn', pair: pair(2), at: 4000, out: false, keep: true, prove: null });
    await ready;
    follow();
    await api.get('/api/v1/hub');
    expect(proofs).toBe(0);
  });
});

describe("in the desktop app's TV mode", () => {
  it('keeps what it has to say until the app collects it, out of every address', async () => {
    const { home } = await open('&home=1&signin=1');
    vi.resetModules();
    const assign = vi.fn();
    vi.stubGlobal('location', { protocol: 'https:', origin: 'https://films.example.net', search: '?shell=desktop&home=1&signin=1', assign });
    vi.stubGlobal('sessionStorage', storage());
    const { api } = await import('./api/client');
    const fresh = await import('./home');
    void home;
    const ready = fresh.takeSignIn();
    expect(assign.mock.calls).toEqual([['onscreen-shell://home']]);
    const shell = (globalThis as unknown as { __onscreenHome: { take(): Message[]; receive(m: unknown): void } }).__onscreenHome;
    expect(shell.take()).toEqual([{ op: 'hello' }]);
    expect(shell.take()).toEqual([]);
    shell.receive({ op: 'signIn', pair: pair(2), at: 4000, out: false, keep: true });
    await ready;
    expect(api.getToken()).toBe('access-2');
  });
});
