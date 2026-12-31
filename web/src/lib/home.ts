// The box at home (an outpost, docs/outposts.md), in the desktop app: a small
// server in the household's own home that keeps part of what the main server
// has, and plays it without internet too. The app uses it when it is there,
// and otherwise the main server.
//
// The shell does the finding and keeps the two sign-ins (home.rs in
// clients/desktop/src-tauri/src). This page shows one server at a time and
// decides when it can start over on the other: whatever has an id is only
// good on the server that it came from, so changing is a reload at Home, and
// never under something that plays.
//
// In a browser nothing here does anything: a page belongs to the server that
// it came from.
import { get, writable } from 'svelte/store';
import {
  answersSoFar, api, ApiRequestError, NO_SUCH_PATH_CODE, noteAnswer, onNoAnswer, onRefused, onSignOut, onSlowAnswer, waitForTokensKept,
} from '#lib/api.ts';
import {
  audioSounds, homeChange, homeCheck, homeLook, homeProven, homeStart, reloadApp, reloadPage, type HomeAnswer,
} from '#lib/native.ts';
import { isOnScreenCapabilities } from '#lib/serverConnect.ts';
import { holdPictures, onBeforeRequest, type ProofWanted } from '#lib/serverProof.ts';
import { audio } from '#lib/stores/audio.ts';
import { page } from '#lib/stores/page.svelte.ts';

/** The main server is asked about the box after the first screen's own requests. */
export const LOOK_AFTER_MS = 3_000;
/** And again now and then: the app can be open for weeks, and the sign-in on
 *  the main server is renewed on the way. */
export const LOOK_AGAIN_MS = 6 * 60 * 60_000;
/** Sooner when there is a box and the main server is shown: it was restarted,
 *  say, or the Wi-Fi was gone for a moment. */
export const LOOK_BACK_MS = 5 * 60_000;
/** Music that is paused may go on, so its queue isn't dropped at once. */
export const PAUSED_MS = 10 * 60_000;
/** Music that says it plays, and doesn't get on for so long, doesn't. */
export const STALLED_MS = 20_000;
/** A page that hasn't run for so long was asleep, and the computer with it. */
const ASLEEP_MS = 30_000;
const TICK_MS = 2_000;
/** How long the box's proof is good for. */
export const PROOF_MS = 10_000;
/** How long it may take: a box that is only busy isn't given up, and for what
 *  mustn't be lost (ProofWanted) it has as long as the request itself. */
export const PROOF_WAIT_MS = 3_000;
export const PATIENT_WAIT_MS = 10_000;
/** What waited goes ahead soon after a page is left, or music stops for good. */
const SETTLE_SOON_MS = 500;
const SETTLE_MS = 15_000;
/** Several requests that wait for the box at once are one reason to look for it. */
const CHECK_AGAIN_MS = 2_500;
/** How long the main server has when it is asked once more. */
const MAIN_WAIT_MS = 3_000;
/** A refresh isn't waited for when the box is gone: its answer doesn't come. */
const GONE_WAIT_MS = 250;

/** The name of the box while the app plays from it. */
export const atHome = writable<string | null>(null);

/** The main server's address, whichever is shown. */
let mainServer: string | null = null;

/** What the page starts on: the address of the box or of the main server, or
 *  null before one was picked. */
export async function startServer(): Promise<string | null> {
  const s = await homeStart();
  // The same person as on the other, but maybe not an admin on both; or nobody.
  if (s.changed || s.box !== null) api.setUser(s.user);
  if (s.changed) {
    api.setViewAs(null);
    sessionStorage.removeItem('onscreen_post_login_redirect'); // it may have an id
  }
  atHome.set(s.box);
  mainServer = s.main;
  return s.server;
}

/** Whether the main server gives this page an answer that is its own. The page
 *  is what uses that server, so its word counts and not the shell's: the shell
 *  may not trust a certificate that this computer does, or be turned away for
 *  not being a browser. And a router that answers for every server while the
 *  internet is down doesn't say this. */
async function hearsMain(): Promise<boolean> {
  if (!mainServer) return false;
  const stop = new AbortController();
  const timer = setTimeout(() => stop.abort(), MAIN_WAIT_MS);
  try {
    const r = await fetch(`${mainServer.replace(/\/$/, '')}/api/v1/system/capabilities`, { credentials: 'omit', cache: 'no-store', signal: stop.signal });
    return r.ok && isOnScreenCapabilities(await r.json());
  } catch {
    return false;
  } finally {
    clearTimeout(timer);
  }
}

/** On the box, and the main server gives no answer: whoever isn't signed in any
 *  more may not get in again until it does. The box alone can only check a
 *  password that was typed on it before. */
export async function withoutMain(): Promise<boolean> {
  return get(atHome) !== null && !(await hearsMain());
}

const where = () => get(page).url.pathname;

/** Something plays: never changed under it. Only a player has a <video> on the
 *  page; that of a film has its frame while it is still starting. */
let quietSince = 0;
let movedAt = 0;
function playing(): boolean {
  if (document.querySelector('video, .player-container')) return true;
  return get(audio).playing && Date.now() - movedAt < STALLED_MS;
}

/** The same before anything is done about it. In a minimised window this page
 *  hears of the music about once a minute, so whatever plays it is asked. */
async function reallyPlaying(): Promise<boolean> {
  if (playing()) return true;
  if (!get(audio).playing) return false;
  // Enough of it is there to go on; without its server that runs out.
  const here = Array.from(document.querySelectorAll('audio')).some((a) => !a.paused && a.readyState > 2);
  if (!here && !(await audioSounds().catch(() => false))) return false;
  movedAt = Date.now();
  return true;
}

/** What the user has typed into a form on this page. */
let typed: Element | null = null;
const typing = () => typed instanceof HTMLElement && typed.isConnected;
/** Changing now would interrupt something else: music that may go on, a book, a
 *  form, or what an admin looks at as somebody else. All of it is from the
 *  server that is shown, so it holds the app only while that answers. */
function occupied(): boolean {
  return (
    playing() ||
    get(audio).playing || // in a minimised window the page hears of it once a minute
    api.getViewAs() !== null ||
    (get(audio).queue.length > 0 && Date.now() - quietSince < PAUSED_MS) ||
    where().startsWith('/books/') ||
    typing()
  );
}

type Why = 'refused' | 'unusable';
let changing = false;
let looking = false;
let checking = false;
/** What waits for the end of what plays: deciding anew, or going back to the main server. */
let waiting: 'check' | 'leave' | null = null;
let leaveWhy: Why | undefined;
/** The box can be used, and nothing is wrong with the main server: the app
 *  moves when the user is on Home. Elsewhere somebody is looking at something. */
let homeward = false;
/** There is a box with a sign-in; undefined until the main server has said. */
let usable: boolean | undefined;
let checkedAt = 0;
/** The user is signing out: the page doesn't move any more. */
let ending = false;
/** The main server is shown, and gives no answer. The page may ask nothing more
 *  then, on the screen that says so, and the box may only be starting. */
let mainSilent = false;
/** Lets the page renew its sign-in again, when it stays after all. */
let release = () => {};

/** Start over on the other server, or go on with the box at another address
 *  (`samePage`: the ids are the same there). `still` is asked once more when
 *  nothing is left to wait for: a film may have been opened meanwhile, from
 *  another device too, and isn't replaced by Home then. False: nothing changed. */
async function change(toBox: boolean, still: () => boolean, why?: Why, holdMs?: number, samePage = false): Promise<boolean> {
  if (changing) return true;
  changing = true;
  const go = () => !ending && still();
  release = await api.holdRefresh(holdMs);
  try {
    if (go()) {
      await homeChange(toBox, why);
      if (!ending && (!toBox || go())) {
        if (samePage) reloadPage();
        else reloadApp();
        return true;
      }
      if (toBox) await homeChange(false);
    }
  } catch {
    // Somebody else is signed in now, or the box was forgotten meanwhile.
  }
  release();
  changing = false;
  return false;
}

/** The server that is shown gave no answer, or isn't the one any more. */
async function reconsider(): Promise<void> {
  provenAt = 0;
  if (checking || changing || ending || waiting === 'leave') return;
  const shown = get(atHome) !== null;
  checking = true;
  if (await reallyPlaying()) {
    checking = false;
    // The box proves itself when nothing plays any more, and is the one in use
    // until then. The main server may answer again by then, and its page stays.
    if (shown) waiting ??= 'check';
    else homeward = usable !== false;
    return;
  }
  const from = where();
  checkedAt = Date.now();
  const answers = answersSoFar();
  // Whatever else is on the page came from a server that is gone, but not what
  // the user has opened since. With nobody signed in the page changes by itself.
  const still = () => !playing() && (api.getUser() === null ? !typing() : shown || where() === from || where() === '/');
  try {
    const heard = await hearsMain();
    mainSilent = !shown && !heard;
    const found = await homeCheck(true, heard);
    // Only busy, or gone for a moment: it has answered another request.
    const back = answersSoFar() > answers;
    if (found.to === null || back) homeward = !shown && (found.later || found.to === 'box');
    else if (!still() || !(await change(found.to === 'box', still, undefined, shown ? GONE_WAIT_MS : undefined, shown && found.to === 'box'))) {
      if (shown) waiting = 'check';
      else homeward = true; // if the main server is really gone, the next request says so again
    }
  } catch {
    // the shell can't say: stay
  } finally {
    checking = false;
  }
}

/** The box was found, and the user is on Home. */
async function goHomeward(): Promise<void> {
  if (checking || changing || ending) return;
  homeward = false;
  checking = true;
  const still = () => where() === '/' && !occupied();
  try {
    // It may be a while since it was found.
    const found = await homeCheck(false);
    if ((found.to === 'box' || found.later) && !(still() && (await change(true, still)))) homeward = true;
  } catch {
    // the next time
  } finally {
    checking = false;
  }
}

/** Somebody may be signed in on the box alone: a child's profile, or who signed
 *  in there without internet. The app left it because it gave no answer, and it
 *  was only restarted, say. On the main server's sign-in page nothing else asks. */
async function backToBox(): Promise<void> {
  if (checking || changing || ending) return;
  checking = true;
  const still = () => api.getUser() === null && where() === '/login' && !occupied();
  try {
    // The shell asks nobody when there is no such sign-in.
    if (still() && (await homeCheck(false)).to === 'box' && still()) await change(true, still);
  } catch {
    // the next time
  } finally {
    checking = false;
  }
}

function leave(why?: Why): void {
  waiting = 'leave';
  leaveWhy = why;
  settle();
}

function settle(): void {
  if (changing || ending || playing()) return;
  if (waiting === 'check') {
    waiting = null;
    void reconsider();
  } else if (occupied()) {
    return;
  } else if (waiting === 'leave') {
    void change(false, () => !occupied(), leaveWhy).then((gone) => {
      if (gone) waiting = null;
    });
  } else if (homeward && where() === '/') void goHomeward();
}

/** The main server's answer; undefined when it gives none now. A proxy in front
 *  of a server that is down answers too, but not like this. */
async function homes(): Promise<HomeAnswer[] | undefined> {
  try {
    const answer = await api.get<unknown>('/outposts/home');
    return Array.isArray(answer) ? answer : undefined;
  } catch (e) {
    // An older server, or the box itself, whose address was entered by hand.
    return e instanceof ApiRequestError && e.status === 404 && e.code === NO_SUCH_PATH_CODE ? [] : undefined;
  }
}

/** Ask the main server about the box. */
async function look(): Promise<void> {
  const who = api.getUser()?.user_id;
  if (looking || changing || ending || !who || api.getViewAs()) return;
  looking = true;
  try {
    const shown = get(atHome) !== null;
    const answer = shown ? null : await homes();
    if (answer === undefined) return;
    await waitForTokensKept(); // the shell signs in on the box with them
    const r = await homeLook(answer);
    if (ending || api.getUser()?.user_id !== who) return; // signed out meanwhile
    usable = r.usable;
    if (r.leave) leave();
    else if (!shown) {
      homeward = r.ready;
      settle();
    }
  } catch {
    // the next time
  } finally {
    looking = false;
  }
}

/** The box proved itself to the shell, but the page can't use it. */
export async function leaveBox(): Promise<boolean> {
  return (await hearsMain()) && (await change(false, () => true, 'unusable'));
}

/** Before the user is signed out: the page doesn't move to the other server any
 *  more, and if it is about to, that is taken back first. */
async function stopForSignOut(): Promise<void> {
  ending = true;
  waiting = null;
  homeward = false;
  release(); // the sign-out renews the token once more
  while (changing) await new Promise((r) => setTimeout(r, 20));
}

let provenAt = 0;
/** Pictures that wait until the box has proven itself again. */
let giveBack: (() => void) | null = null;
/** After a sleep or a change of network: nothing is loaded from the box, not
 *  even what the browser loads by itself, as far as the page can help it. */
function doubt(): void {
  provenAt = 0;
  const again = holdPictures();
  const before = giveBack;
  giveBack = () => {
    before?.();
    again();
  };
  proveBox({ fresh: true }).catch(() => {}); // reconsider() takes it from there
}
/** Under way, by how long the box has. */
const proving = new Map<number, Promise<void>>();
/** Before a request to the box: is it still the box? */
function proveBox({ fresh, patient }: ProofWanted): Promise<void> {
  const age = Date.now() - provenAt;
  if (!fresh && age >= 0 && age < PROOF_MS) return Promise.resolve();
  const wait = patient ? PATIENT_WAIT_MS : PROOF_WAIT_MS;
  let asked = proving.get(wait);
  if (!asked) {
    asked = homeProven(wait)
      .then((yes) => {
        provenAt = yes ? Date.now() : 0;
        if (yes) {
          giveBack?.();
          giveBack = null;
          return noteAnswer();
        }
        void reconsider();
        throw new TypeError("the box at home isn't at its address");
      })
      .finally(() => proving.delete(wait));
    proving.set(wait, asked);
  }
  return asked;
}

/** Follow the box from now on. Returns what stops it. */
export function followHome(): () => void {
  let first: ReturnType<typeof setTimeout> | undefined;
  let sounded = false;
  let at = '';
  let path = '';
  const shown = get(atHome) !== null;
  const offAudio = audio.subscribe((a) => {
    if (sounded && !a.playing) quietSince = Date.now();
    const now = `${a.index} ${a.positionMS}`;
    if (now !== at || (a.playing && !sounded)) movedAt = Date.now();
    at = now;
    sounded = a.playing;
  });
  const onInput = (e: Event) => {
    const field = e.target as Element;
    // The volume, or the search in the sidebar, isn't a form that is lost. The
    // pages without the sidebar, to sign in say, have no <main>.
    const main = document.querySelector('main');
    if ((field as HTMLInputElement).type !== 'range' && (!main || main.contains(field))) typed = field;
  };
  const onSubmit = () => (typed = null);
  document.addEventListener('input', onInput);
  document.addEventListener('submit', onSubmit);
  const offPage = page.subscribe(() => {
    if (where() !== path) typed = null;
    path = where();
    if (waiting || homeward) setTimeout(settle, SETTLE_SOON_MS);
    // Once somebody is signed in, and again after the next sign-in.
    if (!api.getUser()) {
      clearTimeout(first);
      first = undefined;
      usable = undefined;
      homeward = ending = false;
    } else first ??= setTimeout(() => void look(), LOOK_AFTER_MS);
  });
  // Nobody is signed in on the box: that is only for when the main server can't
  // be reached. The shell may have been wrong about that, so at once as well.
  const lookAgain = () => {
    if (mainSilent || (shown && !api.getUser() && !occupied())) void reconsider();
    else if (!shown) void backToBox();
  };
  const soon = setTimeout(lookAgain, 0);
  let tick = Date.now();
  const timers = [
    setInterval(() => {
      const slept = Date.now() - tick > ASLEEP_MS;
      tick = Date.now();
      if (slept && shown && !document.hidden) doubt();
    }, TICK_MS),
    setInterval(() => void look(), LOOK_AGAIN_MS),
    setInterval(settle, SETTLE_MS),
    setInterval(lookAgain, SETTLE_MS),
    setInterval(() => {
      if (!shown && first !== undefined && usable !== false) void look();
    }, LOOK_BACK_MS),
  ];
  // The network changed.
  const onOnline = () => {
    if (shown) {
      doubt();
      void reconsider().then(look);
    } else {
      homeward = usable !== false;
      settle();
      void look();
    }
  };
  const onOffline = () => {
    if (shown) doubt();
  };
  const onVisible = () => {
    if (shown && !document.hidden) doubt();
  };
  window.addEventListener('online', onOnline);
  window.addEventListener('offline', onOffline);
  document.addEventListener('visibilitychange', onVisible);
  onSignOut(stopForSignOut);
  const offNoAnswer = onNoAnswer(() => void reconsider());
  if (shown) {
    onBeforeRequest(proveBox);
    // Only for the box: a slow main server is no reason to move.
    onSlowAnswer(() => {
      if (Date.now() - checkedAt >= CHECK_AGAIN_MS) void reconsider();
    });
  }
  onRefused(() => {
    if (!shown) return false;
    if (waiting !== 'leave') leave('refused');
    return true;
  });
  return () => {
    offAudio();
    offPage();
    offNoAnswer();
    onRefused(null);
    onSlowAnswer(null);
    onBeforeRequest(null);
    onSignOut(null);
    document.removeEventListener('input', onInput);
    document.removeEventListener('submit', onSubmit);
    document.removeEventListener('visibilitychange', onVisible);
    clearTimeout(first);
    clearTimeout(soon);
    timers.forEach(clearInterval);
    window.removeEventListener('online', onOnline);
    window.removeEventListener('offline', onOffline);
  };
}

/** Test hook. */
export function resetHome(main: string | null = null): void {
  changing = looking = checking = homeward = ending = mainSilent = false;
  waiting = typed = giveBack = null;
  leaveWhy = usable = undefined;
  quietSince = movedAt = checkedAt = provenAt = 0;
  mainServer = main;
  proving.clear();
  release();
  atHome.set(null);
}
