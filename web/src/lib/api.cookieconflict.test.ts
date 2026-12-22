import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest';
import { ApiClient, setApiBase, setBearerToken, takeAuthNotice } from './api';

// A planted duplicate onscreen_at (another app on this host, or a sibling
// domain) makes the server answer every authenticated request 400
// AUTH_COOKIE_CONFLICT, the artwork included. Only the refresh path treated
// that as a verdict; every other request reacts to 401 alone, so the tab sat
// "signed in" with every page failing and the user was never told to clear
// the cookies. Any request answered that way now signs the tab out, as a
// refused refresh does.

const CONFLICT = {
  error: { code: 'AUTH_COOKIE_CONFLICT', message: "Clear this site's cookies, then sign in again.", request_id: 'r' },
};

function jsonResponse(status: number, body: unknown): Response {
  return new Response(JSON.stringify(body), { status, headers: { 'Content-Type': 'application/json' } });
}

function stubLocation() {
  const loc = { href: '/' };
  vi.spyOn(window, 'location', 'get').mockReturnValue(loc as unknown as Location);
  return loc;
}

function signedInTab() {
  const tab = new ApiClient();
  tab.setUser({ user_id: 'u1', username: 'alice', is_admin: false });
  return tab;
}

beforeEach(() => {
  localStorage.clear();
  sessionStorage.clear();
  setApiBase('/api/v1');
  setBearerToken(null, null, null);
});

afterEach(() => {
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
});

describe('a request refused for a duplicated sign-in cookie', () => {
  it('signs the tab out once, without a refresh, and leaves the sign-in page the reason', async () => {
    const fetch = vi.fn(async () => jsonResponse(400, CONFLICT));
    vi.stubGlobal('fetch', fetch);
    const loc = stubLocation();
    const tab = signedInTab();

    await expect(tab.get('/items/1')).resolves.toBeUndefined();

    expect(loc.href).toBe('/login');
    expect(tab.getUser()).toBeNull();
    // No refresh: it would only meet the same 400 (or, cookie-less, a 401).
    expect(fetch).toHaveBeenCalledTimes(1);
    expect(takeAuthNotice()).toBe('cookie_conflict');
    expect(takeAuthNotice()).toBeNull();
  });

  it('holds for every request shape, not just JSON calls', async () => {
    vi.stubGlobal('fetch', vi.fn(async () => jsonResponse(400, CONFLICT)));
    for (const call of [
      (t: ApiClient) => t.requestList('/libraries'),
      (t: ApiClient) => t.fetchFile('GET', '/export', 'export.json'),
      (t: ApiClient) => t.requestBare('GET', '/items/1/watch-status'),
      (t: ApiClient) => t.post('/items/1/rate', { rating: 5 }),
    ]) {
      const loc = stubLocation();
      const tab = signedInTab();
      await call(tab);
      expect(loc.href).toBe('/login');
      expect(tab.getUser()).toBeNull();
      expect(takeAuthNotice()).toBe('cookie_conflict');
    }
  });

  it('any other 400 is still the caller\'s error, with its body intact', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(async () => jsonResponse(400, { error: { code: 'VALIDATION', message: 'rating out of range', request_id: 'r' } })),
    );
    const loc = stubLocation();
    const tab = signedInTab();

    await expect(tab.post('/items/1/rate', { rating: 11 })).rejects.toMatchObject({
      status: 400,
      code: 'VALIDATION',
      message: 'rating out of range',
    });
    expect(loc.href).toBe('/');
    expect(tab.getUser()).not.toBeNull();
    expect(takeAuthNotice()).toBeNull();
  });

  it('reads a response that cannot be cloned too', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(async () => ({ ok: false, status: 400, json: () => Promise.resolve(CONFLICT) })),
    );
    const loc = stubLocation();
    const tab = signedInTab();
    await tab.get('/items/1');
    expect(loc.href).toBe('/login');
    expect(takeAuthNotice()).toBe('cookie_conflict');
  });
});
