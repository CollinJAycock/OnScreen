// The box at home (an outpost, docs/outposts.md): a small server in the
// household's own home that keeps part of what the main server has, and plays
// it without internet too. In the home the app uses the box, and otherwise the
// main server.
//
// This page comes from one of the two, so it can't ask the other: a page of
// https://main may not talk to http://192.168.1.20. The shell does the finding
// and the signing in, keeps both sign-ins, and loads the page of the server to
// use (shell/Home.cs on Xbox, tv_home.rs in the desktop app, where the
// messages are listed). Left for the page is what only it knows: what the main
// server says about the box, whether something plays, and its own sign-in,
// which it gets from the shell and reports back when it renews it.
//
// The page may be of another version than the shell, and than the other
// server's page. A shell that says nothing about a box (?home=1) is left alone.

import {
  answersSoFar, ApiError, api, NO_SUCH_PATH_CODE, noteAnswer, onSignOut, onSilent, onSlowAnswer, type SignOutReason, type TokenPair,
} from './api/client';
import { clientName } from './device';
import { fromHex, hmacSha256, toHex } from './hmac';
import { beforeRequest, holdPictures, onBeforeRequest, type ProofWanted } from './serverProof';
import { onHome, shellParams, tellHome, type HomeMessage } from './shell';

/** The main server is asked after the first screen's own requests. */
export const LOOK_AFTER_MS = 3_000;
/** And again, when there is a box and the main server is shown: it was
 *  restarted, say, or the network was gone for a moment. */
export const LOOK_BACK_MS = 5 * 60_000;
/** How long the box's proof is good for. */
export const PROOF_MS = 10_000;
/** How long it may take: a box that is only busy isn't given up, and for what
 *  mustn't be lost (ProofWanted) it has as long as the request itself. */
export const PROOF_WAIT_MS = 3_000;
export const PATIENT_WAIT_MS = 10_000;
/** What the box signs, before who asks, where, and the number it was asked
 *  with (internal/linkshare/home.go). */
const PROOF_TEXT = 'onscreen outpost at home\n';
/** The shell answers at once. Without its answer the page may only have a
 *  sign-in that was renewed meanwhile, so it isn't given up early. */
export const SIGN_IN_WAIT_MS = 8_000;
/** The shell loads the other page at once, or says that it can't. */
const MOVE_WAIT_MS = 20_000;
/** How long the main server has when it is asked once more. */
const MAIN_WAIT_MS = 3_000;
/** The shell asks the main server, which has as long, and answers. */
const SHELL_ASKS_MS = 5_000;
/** Several requests that get no answer at once are one reason to look for the box. */
const CHECK_AGAIN_MS = 2_500;
/** The shell's word that the box is there is good for this long. */
const FOUND_MS = 5_000;
/** Nobody is signed in on the server that is shown. On the box, that is only for
 *  when the main server can't be reached; and somebody may be signed in on the
 *  box alone, which gave no answer. The other is looked for this often. */
export const LOOK_FOR_OTHER_MS = 30_000;
/** A page that hasn't run for so long was asleep, and the device with it. */
const ASLEEP_MS = 30_000;
const TICK_MS = 2_000;

export interface HomeDeps {
  /** Something plays: the page isn't changed under it. */
  playing: () => boolean;
  /** The user is on Home, and not looking at something. */
  onHub: () => boolean;
  /** Which screen it is. */
  where: () => string;
  /** To the sign-in screen of the server that is shown. */
  login: () => void;
}

/** The shell keeps a copy of the sign-in, and wants to hear when it changes. */
let kept = false;
/** What waits for the end of what plays. */
let waiting: 'check' | 'move' | 'leave' | null = null;
/** The box can be used, and nothing is wrong with the main server: the app
 *  moves when the user is on Home. */
let homeward = false;
let foundAt = 0;
/** The screen on which the main server gave no answer: from there the app
 *  moves to the box even if it isn't Home. */
let silentOn: string | null = null;
let checkedAt = 0;
/** How often the server had answered by then. */
let answersThen = 0;
let networkChanged = false;
/** The box gives no answer: nothing is waited for. */
let gone = false;
/** What the box proved before this says nothing any more. */
let doubtedAt = 0;
let gotSignIn: ((m: HomeMessage) => void) | null = null;
let first: ReturnType<typeof setTimeout> | undefined;
let moving = false;
let release = () => {};
let quiet = false;
let deps: HomeDeps = { playing: () => false, onHub: () => false, where: () => '', login: () => {} };
/** The shell was asked to sign in on the box: it may have a sign-in there, even
 *  if it hasn't said so. */
let asked = false;
/** The user is signing out: the page doesn't move any more. */
let ending = false;
/** The shell was told that the page is ready to go. */
let told = false;
/** A channel is on (/livetv has a player of its own). */
let channel = false;
/** Whether a request got no answer since the shell was asked last. */
let silent = false;
/** Pictures that wait until the box has proven itself again. */
let giveBack: (() => void) | null = null;

/** Something plays, and the page isn't changed under it. */
const playing = () => channel || deps.playing();

/** Somebody has begun to type on the sign-in screen, which says so. */
let typing = false;
export function signInBegun(yes: boolean): void {
  typing = yes;
}

/** Live TV says when a channel starts and ends. */
export function channelPlays(yes: boolean): void {
  if (channel === yes) return;
  channel = yes;
  if (!yes) settle();
}

/** The name of the box when this is its page; null on the main server's. */
export function atHome(): string | null {
  return shellParams().box;
}

/** Before the page's first request: the shell may have a newer sign-in for it
 *  than the one it stored itself, or know that it is over. */
export async function takeSignIn(): Promise<void> {
  if (!shellParams().home) return;
  onHome(receive);
  if (!shellParams().signIn) return;
  let timer: ReturnType<typeof setTimeout> | undefined;
  const m = await new Promise<HomeMessage | null>((done) => {
    gotSignIn = done;
    timer = setTimeout(() => done(null), SIGN_IN_WAIT_MS);
    tellHome({ op: 'hello' });
  });
  clearTimeout(timer);
  gotSignIn = null;
  if (!m) return;
  // The shell hears of every sign-in on the box, also of the first one there.
  kept = m.keep === true || atHome() !== null;
  const p = m.prove as Partial<ProofOf> | null | undefined;
  if (atHome() !== null && p && typeof p.key === 'string' && typeof p.person === 'string' && typeof p.at === 'string') {
    onBeforeRequest(proveBox(p as ProofOf));
  }
  if (m.out === true) {
    quiet = true;
    api.clearTokens();
    quiet = false;
    return;
  }
  const at = Number(m.at) || 0;
  const own = api.getPair() ? (api.getAssetTokenIssuedAt() ?? 0) : -1;
  if (m.pair && at > own) api.setTokens(m.pair as TokenPair, at);
  else if (kept) tellTokens();
}

// ── Is it still the box? ─────────────────────────────────────────────────────

interface ProofOf {
  key: string;
  person: string;
  at: string;
}

/** Asks the box itself, which on its own page needs no shell. */
function proveBox(p: ProofOf): (wanted: ProofWanted) => Promise<void> {
  let provenAt = 0;
  /** Under way, by how long the box has. */
  const asking = new Map<number, Promise<void>>();
  const ask = async (wait: number) => {
    provenAt = (await proves(p, wait)) ? Date.now() : 0;
    if (provenAt) {
      giveBack?.();
      giveBack = null;
      return noteAnswer();
    }
    check();
    throw new Error("Network error: the box at home isn't at its address");
  };
  return ({ fresh, patient }) => {
    const age = Date.now() - provenAt;
    if (!fresh && age >= 0 && age < PROOF_MS && provenAt > doubtedAt) return Promise.resolve();
    const wait = patient ? PATIENT_WAIT_MS : PROOF_WAIT_MS;
    let answer = asking.get(wait);
    if (!answer) {
      answer = ask(wait).finally(() => asking.delete(wait));
      asking.set(wait, answer);
    }
    return answer;
  };
}

/** After a sleep or a change of network: nothing is loaded from the box before
 *  it has proven itself again, not even what the browser loads by itself, as
 *  far as the page can help it. */
function doubt(): void {
  doubtedAt = Date.now();
  const proof = beforeRequest({ fresh: true });
  if (!proof) return; // the main server's page
  const again = holdPictures();
  const before = giveBack;
  giveBack = () => {
    before?.();
    again();
  };
  proof.catch(() => {}); // check() takes it from there
}

async function proves({ key, person, at }: ProofOf, wait: number): Promise<boolean> {
  const secret = fromHex(key);
  const nonce = toHex(crypto.getRandomValues(new Uint8Array(16)));
  const stop = new AbortController();
  const timer = setTimeout(() => stop.abort(), wait);
  try {
    const r = await fetch(
      `${at}/api/v1/outpost/hello?person=${encodeURIComponent(person)}&at=${encodeURIComponent(at)}&nonce=${nonce}`,
      { credentials: 'omit', redirect: 'error', cache: 'no-store', signal: stop.signal },
    );
    const said = r.ok ? ((await r.json()) as { data?: { proof?: unknown } }) : null;
    return secret.length === 32 && said?.data?.proof === hmacSha256(secret, `${PROOF_TEXT}${person}\n${at}\n${nonce}`);
  } catch {
    return false;
  } finally {
    clearTimeout(timer);
  }
}

// ── Changing ─────────────────────────────────────────────────────────────────

function tellTokens(): void {
  const pair = api.getPair();
  if (pair) tellHome({ op: 'tokens', pair, at: api.getAssetTokenIssuedAt() ?? 0 });
}

function receive(m: HomeMessage): void {
  switch (m.op) {
    case 'signIn':
      gotSignIn?.(m);
      break;
    case 'ready':
      // Signed out meanwhile. Then only a main server that is gone is a reason
      // to go there.
      if (!api.getToken() && m.gone !== true) break;
      kept = m.keep === true;
      homeward = m.ready === true;
      foundAt = homeward ? Date.now() : 0;
      if (homeward && m.gone === true && silentOn !== null && deps.where() === silentOn) want('move');
      else settle();
      silentOn = null;
      if (kept && !moving) tellTokens(); // it may have been renewed since it was given
      break;
    case 'leave':
      // Somebody has begun to sign in here meanwhile.
      if (m.gone === true && !api.getToken() && typing) break;
      // Only busy: it has answered another request meanwhile.
      if (m.gone === true && api.getToken() && answersSoFar() > answersThen) break;
      gone = m.gone === true;
      want('leave');
      break;
    case 'stay':
      stay();
      break;
    case 'main':
      saidMain?.(m.there === true);
      break;
    case 'login':
      stay();
      deps.login();
      break;
  }
}

function want(what: 'check' | 'move' | 'leave'): void {
  if (what !== 'check' || !waiting) waiting = what; // those are decided already
  settle();
}

/** Something stopped playing, or the page changed. */
export function settle(): void {
  if (moving || ending || playing()) return;
  const what = waiting;
  waiting = null;
  if (what === 'check') {
    checkedAt = Date.now();
    answersThen = answersSoFar();
    const ask = { op: 'check', silent, look: networkChanged };
    networkChanged = silent = false;
    // The page is what uses the main server, so its word counts: the shell may
    // not get through where it does, and a router may answer for every server.
    if (ask.silent && atHome() === null) void hearsMain().then((heard) => !ending && tellHome({ ...ask, heard }));
    else tellHome(ask);
  } else if (what === 'leave') void leave();
  else if (what === 'move') void move(deps.where());
  else if (homeward && deps.onHub()) {
    homeward = false;
    if (Date.now() - foundAt < FOUND_MS) void move(null);
    else want('check'); // it was found a while ago: its answer moves the page
  }
}

/** Whether this page's own server, the main one, gives an answer that is its own. */
async function hearsMain(): Promise<boolean> {
  const stop = new AbortController();
  const timer = setTimeout(() => stop.abort(), MAIN_WAIT_MS);
  try {
    const r = await fetch(`${api.getOrigin()}/api/v1/system/capabilities`, { credentials: 'omit', cache: 'no-store', signal: stop.signal });
    const said = r.ok ? ((await r.json()) as { data?: { server?: unknown; features?: unknown } } | null)?.data : null;
    return !!said && typeof said.server === 'object' && typeof said.features === 'object';
  } catch {
    return false;
  } finally {
    clearTimeout(timer);
  }
}

let saidMain: ((there: boolean) => void) | null = null;
/** On the box, and the main server gives no answer: whoever signs out may not
 *  get in again until it does. The box alone can only check a password that was
 *  typed on it before. This page can't ask that server, so the shell does. */
export async function withoutMain(): Promise<boolean> {
  if (atHome() === null) return false;
  let timer: ReturnType<typeof setTimeout> | undefined;
  const there = await new Promise<boolean>((done) => {
    saidMain = done;
    timer = setTimeout(() => done(true), SHELL_ASKS_MS); // a shell that doesn't know the question
    tellHome({ op: 'main' });
  });
  clearTimeout(timer);
  saidMain = null;
  return !there;
}

/** To the box, from Home (null) or from the screen `from`. */
async function move(from: string | null): Promise<void> {
  moving = true;
  release = await api.holdRefresh();
  // A film may have been opened meanwhile, from a phone too: it isn't replaced.
  if (ending || playing() || (from === null ? !deps.onHub() : deps.where() !== from)) {
    homeward = !ending;
    stay();
    return;
  }
  told = true;
  tellTokens();
  tellHome({ op: 'move' });
  setTimeout(stay, MOVE_WAIT_MS);
}

/** Back to the main server. */
async function leave(): Promise<void> {
  moving = true;
  if (!gone) release = await api.holdRefresh();
  if (ending || playing()) {
    waiting = ending ? null : 'leave';
    stay();
    return;
  }
  told = true;
  tellHome({ op: 'idle' });
  setTimeout(stay, MOVE_WAIT_MS);
}

function stay(): void {
  release();
  moving = told = false;
}

/** Before the user is signed out: the page doesn't move to the other server any
 *  more. If it is just about to, the shell hears of the sign-out at once: this
 *  page may not be there to say so afterwards. */
async function stopForSignOut(reason: SignOutReason): Promise<void> {
  ending = true;
  waiting = null;
  homeward = false;
  if (told) tellSignedOut(reason);
  release(); // the sign-out renews the token once more
  while (moving && !told) await new Promise((r) => setTimeout(r, 20));
}

function tellSignedOut(reason: SignOutReason): void {
  tellHome({ op: 'signedOut', rejected: reason === 'rejected', leaving: reason === 'changeServer' });
}

/** The server gives no answer, or the network changed: is the box there? */
export function check(changed = false): void {
  if (!kept && (!shellParams().home || (atHome() === null && !shellParams().known))) return;
  doubtedAt = Date.now();
  if (changed) networkChanged = true;
  else if (Date.now() - checkedAt < CHECK_AGAIN_MS) return;
  // Under a film the main server may only be gone for a moment: afterwards its
  // page stays, and the app moves from Home.
  silentOn = changed || playing() ? null : deps.where();
  if (!changed) silent = true;
  want('check');
}

/** Somebody is signed in, on a screen: ask about the box soon, once. */
export function signedIn(): void {
  if (shellParams().home) first ??= setTimeout(() => void look(), LOOK_AFTER_MS);
}

/** Ask the main server about the box. On the box's own page the shell does that. */
export async function look(): Promise<void> {
  if (!shellParams().home || atHome() !== null || moving || ending || !api.getToken()) return;
  let homes: unknown;
  try {
    homes = await api.get<unknown>('/api/v1/outposts/home');
  } catch (e) {
    // An older server, or the box itself, whose address was entered by hand.
    // A proxy in front of a server that is down says 404 too, but not like that.
    if (!(e instanceof ApiError) || e.status !== 404 || e.code !== NO_SUCH_PATH_CODE) return;
    homes = [];
  }
  const pair = api.getPair();
  // Most households have none, and then there is nothing to say.
  if (pair && !ending && Array.isArray(homes) && (homes.length || kept || shellParams().known)) {
    asked = true;
    tellHome({ op: 'look', pair, at: api.getAssetTokenIssuedAt() ?? 0, homes, device: clientName() });
  }
}

/** The stored sign-in was cleared: by the user, or because the server refused
 *  it. True when the shell says what comes next. */
export function signedOut(reason: SignOutReason): boolean {
  clearTimeout(first);
  first = undefined;
  waiting = null;
  homeward = ending = false;
  if (quiet || (!kept && !asked && (!shellParams().home || atHome() === null))) return false;
  tellSignedOut(reason);
  asked = false;
  kept = atHome() !== null;
  return atHome() !== null && reason !== 'changeServer';
}

/** Nobody is signed in on the server that is shown, and nobody is about to be. */
const idleAtLogin = () =>
  !!shellParams().home && (atHome() !== null || shellParams().known) && !api.getToken() && deps.where().startsWith('#/login') && !typing;

/** Follow the box from now on. Returns what stops it. */
export function followHome(d: HomeDeps): () => void {
  deps = d;
  const offTokens = api.onTokens(() => {
    if (kept && !ending) tellTokens();
  });
  const offSilent = onSilent(() => check());
  onSignOut(stopForSignOut);
  const onNetwork = () => doubt();
  const onVisible = () => {
    if (!document.hidden) doubt();
  };
  window.addEventListener('offline', onNetwork);
  window.addEventListener('online', onNetwork);
  document.addEventListener('visibilitychange', onVisible);
  let tick = Date.now();
  const clock = setInterval(() => {
    const slept = Date.now() - tick > ASLEEP_MS;
    tick = Date.now();
    if (slept && !document.hidden) doubt();
  }, TICK_MS);
  const forOther = setInterval(() => {
    if (!idleAtLogin()) return;
    // The shell asks nobody when nobody is signed in on the box.
    if (atHome() === null) silentOn = deps.where();
    want('check');
  }, LOOK_FOR_OTHER_MS);
  // Only for the box: a slow main server is no reason to move.
  if (shellParams().home && atHome() !== null) onSlowAnswer(() => check());
  const back = setInterval(() => {
    if (kept) void look();
  }, LOOK_BACK_MS);
  return () => {
    offTokens();
    offSilent();
    onSlowAnswer(null);
    onBeforeRequest(null);
    onSignOut(null);
    window.removeEventListener('offline', onNetwork);
    window.removeEventListener('online', onNetwork);
    document.removeEventListener('visibilitychange', onVisible);
    clearInterval(clock);
    clearInterval(forOther);
    clearInterval(back);
    clearTimeout(first);
    first = undefined;
  };
}
