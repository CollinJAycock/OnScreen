// The box at home (an outpost, docs/outposts.md): a small server in the household's own home
// that keeps part of what the main server has, and plays it without internet too. The app is
// signed in on the main server, and hears from it where the box is. In the home it uses the
// box, and otherwise the main server.
//
// Two sign-ins are kept, one for each (api/client's servers), and `api` is the one in use.
// Whatever has an id is only good on the server it came from, so changing between them starts
// over at Home, and never under a film.

import { ApiError, activate, api, fetchWithin, servers, type Slot, type TokenPair } from './api/client';
import { clientName } from './device';
import { fromHex, hmacSha256, toHex } from './hmac';

const BOX_KEY = 'onscreen.home_box';
// What this TV calls itself to the page of the box, and whether that lists it as one that
// couldn't reach it.
const DEVICE_KEY = 'onscreen.device_id';
const MISSED_KEY = 'onscreen.home_missed';
/** The longest the app waits for the box before it uses the main server. */
export const FIND_BOX_MS = 1500;
/** What the box signs, before who asks, where, and the number it was asked with
 *  (internal/linkshare/home.go). */
const PROOF = 'onscreen outpost at home\n';
const SIGN_IN_TRIES = 20;

/** The box as it was last heard of. */
export interface HomeBox {
  id: string;
  name: string;
  key: string;
  addresses: string[];
}

interface HomeAnswer extends HomeBox {
  /** In the same home as this TV; null when that can't be told. */
  near: boolean | null;
}

export function storedBox(): HomeBox | null {
  try {
    const b = JSON.parse(localStorage.getItem(BOX_KEY) ?? 'null') as HomeBox | null;
    return b && typeof b.key === 'string' && Array.isArray(b.addresses) ? b : null;
  } catch {
    return null;
  }
}

/** Forget the box and the sign-in there. */
export function forgetBox(): void {
  localStorage.removeItem(BOX_KEY);
  servers.box.clearTokens('signedOut');
  servers.box.clearOrigin();
  if (api === servers.box) activate('main');
}

/** Only addresses in a home: whatever the answer says, the app goes nowhere else by itself. */
export function isHomeAddress(a: string): boolean {
  const m = /^http:\/\/(\d{1,3})\.(\d{1,3})\.(\d{1,3})\.(\d{1,3}):\d{1,5}$/.exec(a);
  if (!m) return /^http:\/\/\[f[cd][0-9a-f:]+\]:\d{1,5}$/.test(a);
  const [p, q] = [Number(m[1]), Number(m[2])];
  return p === 10 || (p === 192 && q === 168) || (p === 172 && q >= 16 && q <= 31);
}

function nonce(): string {
  const b = new Uint8Array(16);
  crypto.getRandomValues(b);
  return toHex(b);
}

/** Whether the server at an address is the box: another one in some other network can have the
 *  same address, and is told nothing. */
export async function proves(address: string, key: string, ms = FIND_BOX_MS): Promise<boolean> {
  const n = nonce();
  const person = servers.main.getUser()?.user_id;
  if (!person) return false;
  try {
    const got = await fetchWithin(
      `${address}/api/v1/outpost/hello?person=${encodeURIComponent(person)}&at=${encodeURIComponent(address)}&nonce=${n}`,
      { credentials: 'omit', redirect: 'error', cache: 'no-store' },
      (r) => (r.ok ? (r.json() as Promise<{ data?: { proof?: string } }>) : null),
      ms,
    );
    const secret = fromHex(key);
    return secret.length === 32 && got?.data?.proof === hmacSha256(secret, `${PROOF}${person}\n${address}\n${n}`);
  } catch {
    return false;
  }
}

/** The first of its addresses at which the box answers, or null. */
export function findBox(box: HomeBox, ms = FIND_BOX_MS): Promise<string | null> {
  const at = box.addresses.filter(isHomeAddress);
  return new Promise((done) => {
    let left = at.length;
    if (!left) done(null);
    for (const a of at) {
      void proves(a, box.key, ms).then((ok) => {
        if (ok) done(a);
        else if (--left === 0) done(null);
      });
    }
  });
}

/** Never as somebody else: both sign-ins have to be the same person's. */
function samePerson(): boolean {
  const there = servers.box.getUser()?.user_id;
  return !!there && !!servers.box.getToken() && there === servers.main.getUser()?.user_id;
}

/** Which of the two to use now. Without a box nothing is asked, and it costs no time. A box that
 *  is in use gets twice the time: it may only be busy. */
export async function choose(inUse = false): Promise<Slot> {
  const box = storedBox();
  if (!box || !samePerson()) return 'main';
  const at = await findBox(box, inUse ? 2 * FIND_BOX_MS : FIND_BOX_MS);
  if (!at) return 'main';
  servers.box.setOrigin(at);
  return 'box';
}

let asking: Promise<boolean> | null = null;
let told = false;

/** Ask the main server about the box, and sign in there if it can be reached. True when the
 *  box can be used. Never rejects. */
export function learn(): Promise<boolean> {
  asking ??= learnNow()
    .catch(() => false)
    .finally(() => (asking = null));
  return asking;
}

async function learnNow(): Promise<boolean> {
  if (!servers.main.getOrigin() || !servers.main.getToken()) return false;
  let homes: HomeAnswer[];
  try {
    homes = (await servers.main.get<HomeAnswer[]>('/api/v1/outposts/home')) ?? [];
  } catch (e) {
    // An older main server, or the box itself, whose address was entered by hand. Only when
    // OnScreen says so ('ERROR': no JSON): a proxy in front of a main server that is stopped can
    // answer 404 too, and that is when the box is needed.
    if (e instanceof ApiError && e.status === 404 && e.code !== 'ERROR') forgetBox();
    return false;
  }
  const known = storedBox();
  const h = homes.find((x) => x.near) ?? homes.find((x) => x.id === known?.id) ?? homes[0];
  if (!h) {
    if (known) forgetBox();
    return false;
  }
  if (known && known.key !== h.key) forgetBox(); // another box, or one that was set up again
  const box: HomeBox = { id: h.id, name: h.name, key: h.key, addresses: h.addresses };
  localStorage.setItem(BOX_KEY, JSON.stringify(box));
  if (h.near === false) return false;
  const at = await findBox(box, 2 * FIND_BOX_MS);
  if (!at) {
    // Whoever looks after the box sees which TV can't reach it.
    if (!told && box.addresses.length) await tell(box, false);
    return false;
  }
  if (localStorage.getItem(MISSED_KEY)) await tell(box, true);
  servers.box.setOrigin(at);
  return samePerson() || (await signIn());
}

function deviceId(): string {
  let id = localStorage.getItem(DEVICE_KEY);
  if (!id) {
    id = nonce();
    localStorage.setItem(DEVICE_KEY, id);
  }
  return id;
}

/** Tell the main server whether this TV could reach the box. A TV never leaves the home, so
 *  that counts even where the server can't tell. */
async function tell(box: HomeBox, reached: boolean): Promise<void> {
  try {
    await servers.main.post(`/api/v1/outposts/${box.id}/tried`, { device_id: deviceId(), device: clientName(), address: box.addresses[0] ?? '', reached, stays: true });
    told = !reached;
    if (reached) localStorage.removeItem(MISSED_KEY);
    else localStorage.setItem(MISSED_KEY, '1');
  } catch {
    // the next time
  }
}

/** Sign in on the box as the one who is signed in on the main server: the box makes a code,
 *  and the app approves it there. It says which box the code is for: a fake one could pass on
 *  a code of the main server, and be signed in there. */
async function signIn(): Promise<boolean> {
  const code = await servers.box.postAs<{ pin: string; device_token: string; on_main: boolean }>(null, '/api/v1/auth/pair/code', {});
  const outpost = storedBox()?.id;
  if (!code.on_main || !outpost) return false;
  await servers.main.post('/api/v1/auth/pair/claim', { pin: code.pin, device_name: clientName(), outpost });
  for (let i = 0; i < SIGN_IN_TRIES; i++) {
    const got = await servers.box.getAs<Partial<TokenPair>>(code.device_token, '/api/v1/auth/pair/poll');
    if (got.access_token) {
      servers.box.setTokens(got as TokenPair);
      return samePerson();
    }
    await new Promise((r) => setTimeout(r, 1000)); // the account is still on its way there
  }
  return false;
}

/** Sign out on both. */
export async function signOut(): Promise<void> {
  const box = servers.box.getToken() ? servers.box.logout().catch(() => {}) : null;
  await servers.main.logout();
  await box;
  forgetBox();
}

/** Sign out, and forget the servers. */
export async function forgetServers(): Promise<void> {
  try {
    await signOut();
  } finally {
    servers.main.clearOrigin();
  }
}

/** Test hook. */
export function resetHome(): void {
  asking = null;
  told = false;
}
