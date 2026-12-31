import { beforeEach, afterEach, describe, expect, it, vi } from 'vitest';

vi.mock('./api/capabilities', () => ({ clientCapabilitiesHeader: () => '', clearCodecDemotions: vi.fn() }));
vi.mock('./device', () => ({ clientName: () => 'Test TV' }));

import { activate, api, onSilent, servers, type TokenPair } from './api/client';
import { fromHex, hmacSha256, sha256, toHex } from './hmac';
import { choose, findBox, forgetServers, isHomeAddress, learn, proves, resetHome, signOut, storedBox } from './home';

const KEY = '0f'.repeat(32);
const MAIN = 'https://films.example.net';
const BOX = 'http://192.168.1.20:7070';
const pair = (user: string, n = 1): TokenPair => ({
  access_token: `access-${user}-${n}`, refresh_token: `refresh-${user}-${n}`, asset_token: 'asset', expires_at: '', user_id: user, username: user, is_admin: false,
});

function storage() {
  const m = new Map<string, string>();
  return { getItem: (k: string) => m.get(k) ?? null, setItem: (k: string, v: string) => void m.set(k, String(v)), removeItem: (k: string) => void m.delete(k), clear: () => m.clear() };
}

const ok = (data: unknown, status = 200) => ({ status, ok: status < 300, type: 'basic', redirected: false, url: '', statusText: '', json: async () => ({ data }) }) as unknown as Response;

/** The two servers, and what else may be at the box's address. */
let box: { up: boolean; key: string; user: string | null; polls: number };
let homes: unknown[] | number | Response;
let onMain: boolean;
let calls: string[];
let sent: Record<string, Record<string, unknown>>;

function serve(url: string, init: RequestInit = {}): Promise<Response> {
  const u = new URL(url);
  const auth = (init.headers as Record<string, string> | undefined)?.Authorization ?? '';
  calls.push(`${init.method ?? 'GET'} ${u.origin}${u.pathname}${auth ? ` ${auth}` : ''}`);
  if (init.body) sent[u.pathname] = JSON.parse(String(init.body)) as Record<string, unknown>;
  if (u.origin === MAIN) {
    if (u.pathname === '/api/v1/outposts/home') return Promise.resolve(typeof homes === 'number' ? ok(null, homes) : Array.isArray(homes) ? ok(homes) : homes);
    if (u.pathname === '/api/v1/auth/pair/claim') box.user = 'anna';
    return Promise.resolve(ok({}, u.pathname.endsWith('/tried') ? 204 : 200));
  }
  if (u.origin !== BOX || !box.up) return Promise.reject(new TypeError('Failed to fetch'));
  if (u.pathname === '/api/v1/outpost/hello') return Promise.resolve(ok({ proof: hmacSha256(fromHex(box.key), ['onscreen outpost at home', u.searchParams.get('person'), u.searchParams.get('at'), u.searchParams.get('nonce')].join('\n')) }));
  if (u.pathname === '/api/v1/auth/pair/code') return Promise.resolve(ok({ pin: '123456', device_token: 'device', on_main: onMain }, 201));
  if (u.pathname === '/api/v1/auth/pair/poll') return Promise.resolve(++box.polls < 2 || !box.user ? ok({ status: 'pending' }, 202) : ok(pair(box.user)));
  return Promise.resolve(ok({}));
}

const home = (over = {}) => ({ id: 'o1', name: 'Cabin', key: KEY, addresses: ['http://192.168.1.99:7070', BOX], near: true, ...over });

beforeEach(() => {
  vi.useFakeTimers({ shouldAdvanceTime: true, advanceTimeDelta: 200 });
  vi.stubGlobal('localStorage', storage());
  box = { up: true, key: KEY, user: null, polls: 0 };
  homes = [home()];
  onMain = true;
  calls = [];
  sent = {};
  vi.stubGlobal('fetch', vi.fn(serve));
  resetHome();
  activate('main');
  servers.main.setOrigin(MAIN);
  servers.main.setTokens(pair('anna'));
});
afterEach(() => { vi.useRealTimers(); vi.unstubAllGlobals(); });

describe('hmac', () => {
  it('is the same as everybody else\'s', () => {
    const text = (s: string) => Uint8Array.from(s, (c) => c.charCodeAt(0));
    expect(toHex(sha256(text('abc')))).toBe('ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad');
    expect(toHex(sha256(text('a'.repeat(200))))).toBe('c2a908d98f5df987ade41b5fce213067efbcc21ef2240212a41e54b5e7c28ae5');
    // The one that the server's test has (internal/linkshare/home_test.go).
    expect(hmacSha256(fromHex('481e4d02c933a41dd29ee51089dd6ea94ec5fba514b1d25687578cf74a4411e0'), ['onscreen outpost at home', '11111111-2222-4333-8444-555555555555', 'http://192.168.1.20:7070', 'a1'.repeat(16)].join('\n'))).toBe('e715a981f9acfbe238a8b5f30d237958b6b5e82be5ad38ee6385743018ca44f9');
  });
});

describe('the box at home', () => {
  it('goes only to addresses in a home', () => {
    for (const a of [BOX, 'http://10.0.0.1:80', 'http://172.16.0.1:7070', 'http://[fd00::7]:7070']) expect(isHomeAddress(a)).toBe(true);
    for (const a of ['http://203.0.113.7:7070', 'https://192.168.1.20:7070', 'http://172.32.0.1:7070', 'http://192.168.1.20:7070/x', 'http://nas:7070', 'http://127.0.0.1:7070', 'http://192.168.1.20.example.net:7070']) expect(isHomeAddress(a)).toBe(false);
  });

  it('hears of it, signs in there without anybody typing, and uses it from then on', async () => {
    expect(await choose()).toBe('main');
    expect(await learn()).toBe(true);
    expect(servers.box.getOrigin()).toBe(BOX);
    expect(servers.box.getUser()?.user_id).toBe('anna');
    expect(calls).toContain(`POST ${MAIN}/api/v1/auth/pair/claim Bearer access-anna-1`);
    expect(calls).toContain(`GET ${BOX}/api/v1/auth/pair/poll Bearer device`);
    // The code is approved only as one of this box's.
    expect(sent['/api/v1/auth/pair/claim']).toEqual({ pin: '123456', device_name: 'Test TV', outpost: 'o1' });
    // What the main server gave the app never goes to the box.
    expect(calls.filter((c) => c.includes(BOX) && c.includes('access-anna'))).toEqual([]);
    expect(await choose()).toBe('box');
    activate('box');
    expect(api.getOrigin()).toBe(BOX);
    expect(api.getToken()).toBe('access-anna-1');
    expect(servers.main.getOrigin()).toBe(MAIN);
    // Once is enough.
    calls = [];
    expect(await learn()).toBe(true);
    expect(calls.some((c) => c.includes('/auth/pair/'))).toBe(false);
  });

  it('uses the main server when the box does not answer, and finds it without internet', async () => {
    await learn();
    box.up = false;
    expect(await choose()).toBe('main');
    box.up = true;
    homes = 503;
    expect(await choose()).toBe('box');
  });

  it('says nothing to another server at the same address', async () => {
    box.key = 'ab'.repeat(32);
    expect(await proves(BOX, KEY)).toBe(false);
    expect(await learn()).toBe(false);
    expect(servers.box.getToken()).toBeNull();
    expect(calls.filter((c) => c.includes(BOX) && !c.includes('/outpost/hello'))).toEqual([]);
    expect(await findBox({ id: '', name: '', key: 'x', addresses: [BOX] })).toBeNull();
  });

  it('never as somebody else', async () => {
    await learn();
    servers.main.setTokens(pair('ben'));
    expect(await choose()).toBe('main');
    servers.main.setTokens(pair('anna'));
    servers.box.clearTokens();
    expect(await choose()).toBe('main');
  });

  it('tells the main server that this TV cannot reach the box, and when it can again', async () => {
    box.up = false;
    homes = [home({ near: null })]; // it never leaves the home, so it says so all the same
    expect(await learn()).toBe(false);
    await learn();
    expect(calls.filter((c) => c.includes('/outposts/o1/tried'))).toHaveLength(1);
    const { device_id: id, ...rest } = sent['/api/v1/outposts/o1/tried'];
    expect(rest).toEqual({ device: 'Test TV', address: 'http://192.168.1.99:7070', reached: false, stays: true });
    expect(id).toMatch(/^[0-9a-f]{32}$/);
    box.up = true;
    resetHome();
    expect(await learn()).toBe(true);
    expect(sent['/api/v1/outposts/o1/tried']).toMatchObject({ device_id: id, reached: true });
    calls = [];
    await learn();
    expect(calls.some((c) => c.includes('/tried'))).toBe(false);
  });

  it('approves nothing that the box says the main server does not know', async () => {
    onMain = false;
    expect(await learn()).toBe(false);
    expect(calls.some((c) => c.includes('/auth/pair/claim'))).toBe(false);
  });

  it('does not look for it away from home', async () => {
    homes = [home({ near: false })];
    expect(await learn()).toBe(false);
    expect(calls.some((c) => c.includes('192.168.'))).toBe(false);
    expect(storedBox()?.name).toBe('Cabin'); // for the next time at home
  });

  it('forgets it when the main server knows no boxes, not when something else answers', async () => {
    await learn();
    // A proxy in front of a main server that is stopped, or a hotel's sign-in page.
    const page = (status: number) => ({ ...ok(null, status), status, ok: status < 300, type: 'basic', json: async () => { throw new SyntaxError('Unexpected token <'); } }) as unknown as Response;
    for (const status of [404, 200, 502]) {
      homes = page(status);
      expect(await learn()).toBe(false);
      expect(await choose()).toBe('box');
    }
    homes = { ...page(404), json: async () => ({ error: 'not found' }) } as unknown as Response;
    expect(await learn()).toBe(false);
    expect(storedBox()).toBeNull();
  });

  it('forgets a box that is gone, or was set up again', async () => {
    await learn();
    activate('box');
    homes = [home({ key: 'cd'.repeat(32) })];
    expect(await learn()).toBe(false);
    expect(servers.box.getToken()).toBeNull();
    expect(api).toBe(servers.main);
    homes = [];
    await learn();
    expect(storedBox()).toBeNull();
  });

  it('signs out on both, and forgets both', async () => {
    await learn();
    activate('box');
    await signOut();
    expect([servers.main.getToken(), servers.box.getToken(), storedBox()]).toEqual([null, null, null]);
    expect(api).toBe(servers.main);
    expect(servers.main.getOrigin()).toBe(MAIN);
    await forgetServers();
    expect(servers.main.getOrigin()).toBeNull();
  });

  it('gives a box that is in use more time: it may only be busy', async () => {
    await learn();
    vi.useFakeTimers();
    vi.stubGlobal('fetch', vi.fn((url: string, init?: RequestInit) => new Promise<Response>((done, fail) => {
      init?.signal?.addEventListener('abort', () => fail(new DOMException('aborted', 'AbortError')));
      setTimeout(() => serve(url, init).then(done, fail), 2000);
    })));
    const answer = async (p: Promise<string>) => { await vi.advanceTimersByTimeAsync(4000); return p; };
    expect(await answer(choose())).toBe('main');
    expect(await answer(choose(true))).toBe('box');
  });

  it('is told when a server gives no answer', async () => {
    const silent = vi.fn();
    const off = onSilent(silent);
    box.up = false;
    servers.box.setOrigin(BOX);
    await expect(servers.box.get('/api/v1/hub')).rejects.toThrow();
    expect(silent).toHaveBeenCalledWith('box');
    off();
  });

  it('is told when the box takes long, and the request goes on', async () => {
    const silent = vi.fn();
    const off = onSilent(silent);
    vi.useFakeTimers();
    let answer!: () => void;
    vi.stubGlobal('fetch', vi.fn(() => new Promise<Response>((done) => { answer = () => done(ok({ here: true })); })));
    for (const slot of ['box', 'main'] as const) {
      servers[slot].setOrigin(slot === 'box' ? BOX : MAIN);
      const got = servers[slot].get('/api/v1/hub');
      await vi.advanceTimersByTimeAsync(2900);
      expect(silent).not.toHaveBeenCalled();
      await vi.advanceTimersByTimeAsync(3000);
      // A slow main server is no reason to look for another one.
      expect(silent.mock.calls).toEqual(slot === 'box' ? [['box']] : []);
      answer();
      expect(await got).toEqual({ here: true });
      silent.mockClear();
    }
    // Answered in time: nobody asks.
    const quick = servers.box.get('/api/v1/hub');
    await vi.advanceTimersByTimeAsync(1000);
    answer();
    await quick;
    await vi.advanceTimersByTimeAsync(10_000);
    expect(silent).not.toHaveBeenCalled();
    off();
  });
});
