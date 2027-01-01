/**
 * OnScreen API client — wraps fetch with httpOnly cookie auth and
 * standard error handling. Tokens live in httpOnly cookies (set by the
 * server); localStorage holds only non-secret user metadata for UI routing.
 *
 * Same-origin (`/api/v1`) when served from the Go binary's embedded
 * webui (browser, default). When running inside the Tauri desktop
 * client the user picks their server URL at first launch via the
 * setup gate; that URL is read once on module load and cached.
 * `setApiBase()` is exposed so the startup flow can refresh BASE
 * after a URL change without a full reload.
 */

// Value import is safe: playback-decision only type-imports from api (erased at
// compile), so there's no runtime import cycle.
import { clientCapabilitiesHeader } from './playback-decision';
import { locale } from './i18n/index.svelte';
import { beforeRequest, fetchHere, type ProofWanted } from './serverProof';

let apiBase = '/api/v1';

/** Override the API base — Tauri startup flow calls this with the
 *  user's configured `<serverUrl>/api/v1` once the URL is known. */
export function setApiBase(url: string) {
  apiBase = url;
}

// In-memory bearer cache for the native client. Cookie-based auth
// doesn't survive cross-origin (Tauri webview → remote OnScreen) on
// plain-http servers because cookies need SameSite=None;Secure.
// Bearer over Authorization is the universal path.
//
// Mutated by setBearerToken on login/refresh + on startup hydration.
// Browser builds never set this; the same-origin cookie path keeps
// working unchanged.
let bearerToken: string | null = null;
let refreshTokenStore: string | null = null;
// The purpose=asset token. Cross-origin clients put THIS (never the
// general bearer) in `?token=` on asset routes — the server rejects a
// general token in a URL. Browser builds leave it null and use cookies.
let assetTokenStore: string | null = null;

/** Set or clear the in-memory tokens. The Tauri shell also persists
 *  them to its store, but this in-memory copy is what the fetch
 *  wrapper / assetUrl read on every call so the persistence layer
 *  isn't on the hot path. `asset` is the purpose=asset token used by
 *  assetUrl for cross-origin `?token=`. */
export function setBearerToken(
  access: string | null,
  refresh: string | null = null,
  asset: string | null = null,
) {
  bearerToken = access;
  refreshTokenStore = refresh;
  assetTokenStore = asset;
  // Signing out (all null) drops the browser's remote-asset copy too.
  if (access === null) browserAssetToken = null;
}

// Browser builds: the purpose=asset token from this tab's last login or
// refresh response, kept ONLY for URLs another device fetches — a cast
// receiver has none of this browser's cookies. Unlike the refresh token it
// can't trip reuse detection (it is read-only, 24 h, never rotated), so a
// copy another tab's refresh leaves behind is harmless, and it never
// authenticates this tab's own requests.
let browserAssetToken: string | null = null;

/** The purpose=asset token for a URL another device loads (a Chromecast's
 *  poster): the cached one in Tauri / cross-origin builds, else the
 *  browser's copy. Null before this tab's first login or refresh. */
export function getRemoteAssetToken(): string | null {
  return assetTokenStore ?? browserAssetToken;
}

/** Read the cached bearer token. Used by the native audio engine
 *  wiring to send Authorization on Rust-initiated HTTP fetches
 *  (cpal pipeline can't read api.ts internals through fetch since
 *  it owns its own ureq client). Returns null in browser builds
 *  where bearer auth isn't used. */
export function getBearerToken(): string | null { return bearerToken; }

/** Read the cached purpose=asset token. Exposed for the native audio /
 *  now-playing wiring that builds artwork URLs Rust-side (it can't read
 *  assetUrl's module state through fetch). Null in browser builds. */
export function getAssetToken(): string | null { return assetTokenStore; }

/** Read the configured API base. Used by the native audio engine
 *  wiring to construct absolute media URLs the Rust-side ureq
 *  client can fetch directly — same-origin paths from api.ts are
 *  meaningless to a Rust HTTP client. */
export function getApiBase(): string { return apiBase; }

/** Resolve a server asset path (`/artwork/...`, `/media/stream/...`,
 *  `/media/subtitles/...`) to a URL a browser asset element can load.
 *
 *  **Pass the COMPLETE path including any query string the asset
 *  endpoint expects** — the helper appends `?token=` (or `&token=`)
 *  at the END, so callers that concatenate their own `?w=300` after
 *  the helper's return value would corrupt the URL. Use template
 *  literals: `assetUrl(`/artwork/${path}?v=${ver}&w=300`)`, never
 *  `assetUrl('/artwork/'+path) + '?w=300'`.
 *
 *  - Same-origin browser builds (apiBase = "/api/v1"): returns the
 *    path unchanged so the browser hits the same origin (Go server
 *    or its embedded webui in production, Vite proxy in dev). The
 *    httpOnly auth cookie attaches automatically — no token needed
 *    in the URL.
 *  - Cross-origin (Tauri client pointed at any server): prepends
 *    the configured server origin AND appends `&token=<asset>` (or
 *    `?token=` if no other params) using the purpose=asset token —
 *    NOT the general bearer. The server rejects a general access
 *    token in `?token=` (a general-API credential must never travel
 *    in a URL that lands in logs / Referer / history); the asset
 *    token authenticates the read-only asset routes and can't be
 *    replayed as a Bearer. If no asset token is cached (talking to a
 *    pre-asset-token server, or before the first login/refresh) the
 *    URL is returned without a token — the request will 401 until an
 *    asset token is available, which is the safe failure.
 *
 *  Caller-supplied tokens (e.g. transcode segment tokens) take
 *  precedence — the helper doesn't overwrite an existing `token=`
 *  parameter.
 */
/** Produces a stable per-installation client_name string the server
 *  uses to attribute scrobbles to a specific device + populate the
 *  cross-device "Play on…" picker. Format:
 *    Web — Chrome on Windows
 *    Desktop — Windows  (Tauri builds set onscreen_client_kind to "Desktop")
 *  Stored in localStorage so a user who renames the entry via a
 *  future settings UI has their choice persist across reloads. */
export function getClientName(): string {
  if (typeof window === 'undefined') return 'Web';
  const stored = localStorage.getItem('onscreen_client_name');
  if (stored && stored.trim() !== '') return stored;
  const kind = localStorage.getItem('onscreen_client_kind') ?? 'Web';
  const ua = navigator.userAgent;
  // Best-effort extraction — order matters because UA strings
  // contain multiple browser identifiers (Chrome's UA also
  // contains "Safari" and "Mozilla"); pick the most-specific
  // engine first.
  const browser =
    /Edg\//.test(ua) ? 'Edge' :
    /OPR\//.test(ua) ? 'Opera' :
    /Firefox/.test(ua) ? 'Firefox' :
    /Chrome/.test(ua) ? 'Chrome' :
    /Safari/.test(ua) ? 'Safari' :
    'Browser';
  const os =
    /Windows/.test(ua) ? 'Windows' :
    /Mac OS|Macintosh/.test(ua) ? 'macOS' :
    /Linux/.test(ua) ? 'Linux' :
    /Android/.test(ua) ? 'Android' :
    /iPad|iPhone/.test(ua) ? 'iOS' :
    'Desktop';
  return `${kind} — ${browser} on ${os}`;
}

export function assetUrl(path: string): string {
  if (apiBase.startsWith('/')) return path;
  const base = apiBase.replace(/\/api\/v1\/?$/, '') + path;
  if (!assetTokenStore || /[?&]token=/.test(base)) return base;
  return base + (base.includes('?') ? '&' : '?') + 'token=' + encodeURIComponent(assetTokenStore);
}

/** The address of a picture, `w` pixels wide. `path` and `version` are what the API gives: a
 *  poster_path, say, with the updated_at beside it. A picture that is replaced keeps its path but
 *  gets another version, so the browser can keep what it has of this address. Without a version
 *  (an older server doesn't give one everywhere) it asks each time whether the picture is still
 *  the same. */
export function artworkUrl(path: string, version: number | string | undefined, w: number): string {
  const v = version ? `v=${encodeURIComponent(version)}&` : '';
  return assetUrl(`/artwork/${path.split('/').map(encodeURIComponent).join('/')}?${v}w=${w}`);
}

/** The `srcset` of a picture that is there in these widths. */
export function artworkSrcset(path: string, version: number | string | undefined, widths: number[]): string {
  return widths.map((w) => `${artworkUrl(path, version, w)} ${w}w`).join(', ');
}

/** The file name a Content-Disposition header gives: the UTF-8
 *  `filename*` form when present, else the plain `filename`. */
export function filenameFromDisposition(header: string | null): string | null {
  if (!header) return null;
  const star = /filename\*\s*=\s*UTF-8''([^;]+)/i.exec(header);
  if (star) {
    try { return decodeURIComponent(star[1].trim()); } catch { /* fall through */ }
  }
  const plain = /filename\s*=\s*"([^"]*)"|filename\s*=\s*([^;]+)/i.exec(header);
  const name = plain ? (plain[1] ?? plain[2] ?? '').trim() : '';
  return name || null;
}

/** Build the request headers, attaching Authorization when a bearer
 *  token is cached. Browser builds skip the bearer (cookies cover
 *  auth there). */
function authHeaders(): Record<string, string> {
  const h: Record<string, string> = { 'Content-Type': 'application/json' };
  if (bearerToken) h.Authorization = `Bearer ${bearerToken}`;
  // The language this app shows, so the server's error messages match it
  // (internal/i18n). A browser's own Accept-Language is its languages, which
  // a choice made in the app doesn't change.
  h['Accept-Language'] = locale();
  // Declarative playback capability profile (see docs/capability-profiles.md).
  // Memoized + browser-only; '' in SSR so the header is simply omitted and the
  // server falls back to its safe defaults.
  const caps = clientCapabilitiesHeader();
  if (caps) h['X-Client-Capabilities'] = caps;
  return h;
}

/** Pick the right credentials mode for a request.
 *
 *  - Same-origin (browser embed): 'same-origin' so cookies attach.
 *  - Tauri (always cross-origin, always bearer-mode): 'omit'.
 *    Bearer is in Authorization, no cookies needed, and 'omit'
 *    avoids the Access-Control-Allow-Credentials class of CORS
 *    errors entirely — preflight passes against any origin on
 *    the server's allowlist without the operator having to opt
 *    into credentialled CORS. Login (which runs before the
 *    bearer cache is hydrated) gets the same treatment because
 *    isTauri() is true the whole session.
 *  - Cross-origin browser (rare — e.g. embedded TV apps):
 *    'include' for cookie auth; server must echo
 *    Access-Control-Allow-Credentials: true.
 */
function credentialsMode(): RequestCredentials {
  if (apiBase.startsWith('/')) return 'same-origin';
  // Lazy require to avoid a static dep on the native helper at
  // module-load time — keeps the browser bundle clean and
  // sidesteps any future circularity if native.ts grows api.ts
  // imports.
  if (typeof window !== 'undefined' && (window as Window & { __TAURI_INTERNALS__?: unknown }).__TAURI_INTERNALS__) {
    return 'omit';
  }
  return 'include';
}

/** Told when the server gives no answer at all (down, or not in this network):
 *  the desktop app then looks for another way to it (lib/home.ts). */
const noAnswerListeners = new Set<() => void>();
export function onNoAnswer(fn: () => void): () => void {
  noAnswerListeners.add(fn);
  return () => {
    noAnswerListeners.delete(fn);
  };
}

/** Requests under way that write something: the last report of a film, say. */
let writes = 0;

/** How often the server has answered, whatever it said. Not when: a clock that
 *  was set back would make the last answer a new one for hours. */
let answers = 0;
export const answersSoFar = (): number => answers;
export function noteAnswer(): void {
  answers++;
}

/** Something in front of a server that is down answered, or a router while the
 *  internet is. The server itself may say 503 too: whoever hears of it asks. */
function somebodyElses(resp: Response): boolean {
  return (resp.status >= 502 && resp.status <= 504) || !!resp.headers?.get('content-type')?.startsWith('text/html');
}

/** fetch, with a word to those when it gets no answer. One that was called off isn't that. */
async function reach(doFetch: () => Promise<Response>, wanted: ProofWanted = {}): Promise<Response> {
  try {
    const proof = beforeRequest(wanted);
    if (proof) await proof;
    const resp = await doFetch();
    if (somebodyElses(resp)) for (const fn of [...noAnswerListeners]) fn();
    else noteAnswer();
    return resp;
  } catch (e) {
    if (!(e instanceof DOMException && e.name === 'AbortError')) for (const fn of [...noAnswerListeners]) fn();
    throw e;
  }
}

/** No answer for this long is a reason to look whether the box at home is still there. */
export const SLOW_ANSWER_MS = 3_000;
/** Told each time that a request has waited so long, while the desktop app plays
 *  from the box (lib/home.ts). One that lost its power refuses nothing, it only
 *  never answers. Null everywhere else: a slow server is no reason to do anything. */
let slowListener: (() => void) | null = null;
export function onSlowAnswer(fn: (() => void) | null): void {
  slowListener = fn;
}

/** The desktop app, while it plays from the box at home: the sign-in there is
 *  over, but not the one on the main server. True when it takes care of that. */
let refusedElsewhere: (() => boolean) | null = null;
export function onRefused(fn: (() => boolean) | null): void {
  refusedElsewhere = fn;
}

/** Told before the user is signed out, and waited for: the desktop app may be
 *  about to go on with the other server (lib/home.ts). */
let beforeSignOut: (() => Promise<void>) | null = null;
export function onSignOut(fn: (() => Promise<void>) | null): void {
  beforeSignOut = fn;
}

/** The shell has the tokens of the last sign-in or refresh. */
let tokensKept: Promise<void> = Promise.resolve();
export const waitForTokensKept = (): Promise<void> => tokensKept;

/** Persist new tokens via the Tauri shell, no-op in the browser.
 *  Fire-and-forget — failure to persist is non-fatal because the
 *  in-memory bearer is already updated. */
function persistTokensIfTauri(pair: TokenPair): Promise<void> {
  tokensKept = keepTokens(pair);
  return tokensKept;
}

async function keepTokens(pair: TokenPair): Promise<void> {
  const { access_token: access, refresh_token: refresh, asset_token: asset = '' } = pair;
  // Same-origin browser: the httpOnly cookies set by this same response ARE
  // the credentials, shared by every tab. A per-tab in-memory copy goes stale
  // the moment another tab rotates the pair, and the server prefers a body
  // refresh_token / Authorization header over the cookies — so this tab would
  // later spend the superseded refresh token: reuse, which deletes every
  // session of the user. Cache only where cookies can't reach the server
  // (Tauri, cross-origin embeds); browser builds keep the cache null, as
  // getBearerToken/getAssetToken document.
  if (!apiBase.startsWith('/')) setBearerToken(access, refresh, asset || null);
  else browserAssetToken = asset || null;
  try {
    const { isTauri, setStoredTokens } = await import('./native');
    const user = { user_id: pair.user_id, username: pair.username, is_admin: pair.is_admin };
    if (isTauri()) await setStoredTokens(access, refresh, asset, user, apiBase);
  } catch {
    // Tauri not present or store IPC unavailable — in-memory tokens
    // still work for this session.
  }
}

// ── Cross-tab refresh serialization ───────────────────────────────────────────
//
// Refresh tokens are one-shot: /auth/refresh rotates the token, and the server
// treats a superseded token coming back as theft and deletes EVERY session of
// the user (web, phone, TVs). In browser mode the refresh token is an httpOnly
// cookie shared by every tab of the origin, while ApiClient.refreshPromise only
// dedupes within one tab — so two tabs whose access tokens expire together
// would both POST the same cookie, and the second POST is "reuse" that signs
// the user out everywhere. The helpers below make the refresh a cross-tab
// critical section.
//
// Primary: the Web Locks API. Fallback, because navigator.locks exists only in
// secure contexts (self-hosters commonly open http://<LAN-IP>:7070) and not in
// older browsers: a best-effort localStorage lease.
//
// A tab never POSTs merely because it got tired of waiting. The holder's POST
// is capped at REFRESH_POST_TIMEOUT_MS — a hung one fails like a network
// error, which frees the lock for the next tab — and waiters wait longer than
// that. A wait that still runs out means the holder may be mid-POST with the
// very cookie this tab would send, so the waiter takes a refresh that landed
// meanwhile or else fails its own: the request that needed it fails, the tab
// stays signed in and the cookies are untouched. One failed request beats a
// reuse that signs the user out on every device.
//
// Cookie-mode sign-out runs in the same critical section (logoutAcrossTabs):
// a logout that overtakes another tab's refresh would revoke nothing and be
// undone by that refresh's Set-Cookie. It leaves a sign-out marker, so tabs
// queued behind it don't mistake an earlier refresh for a jar that still
// holds cookies (see REFRESHED_AT_KEY).
//
// What no ordering between tabs can prevent: a POST the server processed but
// whose response never arrived (a dropped connection, a tab closed mid-POST,
// or the timeout above) leaves the jar holding the superseded cookie, so the
// next refresh from any tab is reuse. That exposure is the same with or
// without these helpers.

const REFRESH_LOCK_NAME = 'onscreen-auth-refresh';
/** Rewritten by every successful refresh in any tab. A tab that queued behind
 *  another and sees it changed knows the cookie jar already holds a fresh pair
 *  and skips its own POST. That saves a rotation; it is not what prevents
 *  reuse (the lock is) — a second refresh after the first one sends the
 *  already-ROTATED cookie, which the server accepts.
 *  A cookie-mode sign-out writes it too, with a LOGOUT_MARKER_PREFIX value
 *  that says the opposite: the jar is being emptied. A waiter that finds one
 *  POSTs after all, and the server's 401 to the empty jar signs that tab out
 *  as well. Without it, a queue of refresh (tab C), sign-out (tab A), refresh
 *  (tab B) would show B the marker C changed; B would skip its POST, retry
 *  against the jar A just emptied, get a plain 401 and stay looking signed
 *  in. A marker that vanished (site data cleared) is no refresh either. */
const REFRESHED_AT_KEY = 'onscreen_auth_refreshed_at';
const LOGOUT_MARKER_PREFIX = 'logout:';
const REFRESH_LEASE_KEY = 'onscreen_auth_refresh_lease';
/** Cap on the POST made inside the critical section. Only a live tab can hold
 *  a Web Lock (closing or crashing the tab releases it), so a holder whose
 *  fetch hangs would otherwise keep every other tab waiting; the abort makes
 *  it fail like a network error, which releases the lock.
 *  The abort is itself a way to end up presenting a superseded cookie, and
 *  nothing client-side can prevent that: it ends this tab's fetch, not the
 *  server's work. If the server still processes the refresh, it rotates the
 *  token, the Set-Cookie carrying the new one is dropped with the aborted
 *  response, the jar keeps the old cookie, and the next refresh from any tab
 *  presents it — reuse. The cap trades that (a server more than 20 s late
 *  with a refresh) for never wedging every tab behind one hung fetch. */
const REFRESH_POST_TIMEOUT_MS = 20_000;
/** Fallback lease lifetime. Outlives the POST timeout, so a holder's POST has
 *  ended before its lease can lapse (see REFRESH_LEASE_MARGIN_MS); also how
 *  long a tab closed mid-refresh, which never releases its lease, blocks the
 *  others. */
const REFRESH_LEASE_MS = 30_000;
/** A lease claim is acted on only while it has at least the POST timeout plus
 *  this much life left. The settle below can stretch to seconds in a
 *  timer-throttled background tab, and a claim that aged meanwhile could lapse
 *  mid-POST — letting another tab claim the lease and POST the same cookie. */
const REFRESH_LEASE_MARGIN_MS = 5_000;
/** A real claim never expires more than REFRESH_LEASE_MS from now, while the
 *  clock holds still. A lease whose exp lies further ahead than that by more
 *  than this slack was left under a clock that has since been set back a long
 *  way, or is corrupt, and counts as lapsed: honouring it would wedge every
 *  tab's refresh until its bogus exp.
 *  A whole lease lifetime of slack, because a small step back (an NTP
 *  correction, a manual adjustment) during a live holder's POST pushes its
 *  lease just as far ahead — and a waiter that took that for bogus would
 *  claim the lease and POST the same cookie: reuse, which signs the user out
 *  on every device. The price is that a bogus lease inside the window is
 *  honoured until it lapses, at most REFRESH_LEASE_MS + this (~60 s), and
 *  waiters meanwhile time out and fail their request without posting
 *  (REFRESH_WAIT_MS). A step back of more than this during a POST still
 *  reads as bogus. */
const REFRESH_LEASE_CLOCK_SLACK_MS = REFRESH_LEASE_MS;
/** How long a tab waits for its turn: longer than a live holder can take (the
 *  POST timeout) and than a dead holder's lease lasts (unless a clock set back
 *  stretched it; see REFRESH_LEASE_CLOCK_SLACK_MS). A wait that runs out
 *  anyway never ends in a refresh POST — see refreshAcrossTabs. */
const REFRESH_WAIT_MS = 35_000;
const REFRESH_LEASE_POLL_MS = 100;
/** The longest a change of servers waits for a refresh (holdRefresh). */
const HOLD_REFRESH_WAIT_MS = 5_000;
/** Pause between claiming the lease and reading it back (see
 *  acquireRefreshLease). */
const REFRESH_LEASE_SETTLE_MS = 50;

// localStorage can be missing (SSR) or throw on access (storage blocked,
// Safari private-mode quota). Coordination then degrades to "none" — the
// pre-lock behaviour — rather than crashing the refresh.
function storageGet(key: string): string | null {
  try {
    return typeof localStorage === 'undefined' ? null : localStorage.getItem(key);
  } catch {
    return null;
  }
}

/** False when the write didn't happen (no storage, or it threw). */
function storageSet(key: string, value: string): boolean {
  try {
    if (typeof localStorage === 'undefined') return false;
    localStorage.setItem(key, value);
    return true;
  } catch {
    return false;
  }
}

function storageRemove(key: string): void {
  try {
    if (typeof localStorage !== 'undefined') localStorage.removeItem(key);
  } catch { /* best-effort */ }
}

/** Unique-enough id for the marker and the lease owner. Not
 *  crypto.randomUUID: that is secure-context-only too, and the fallback exists
 *  precisely for insecure contexts. Uniqueness is all that's needed here. */
function uniqueToken(): string {
  return Date.now().toString(36) + Math.random().toString(36).slice(2);
}

const sleep = (ms: number) => new Promise<void>((resolve) => setTimeout(resolve, ms));

/** What a caller brings to the cross-tab critical section. */
interface AuthCriticalSection<T> {
  /** The work, run while this tab holds the lock. Its signal aborts after
   *  REFRESH_POST_TIMEOUT_MS. */
  run: (signal: AbortSignal) => Promise<T>;
  /** Runs instead of `run` when this tab's wait for its turn ran out. */
  onWaitTimeout: () => Promise<T>;
  /** Lease fallback only: stop waiting as soon as this holds, then `run`
   *  (which checks for itself what that means). A queued Web Lock request
   *  simply waits for its grant. */
  stopWaiting?: () => boolean;
}

/** Run `cs` as the cross-tab auth critical section: under the Web Lock, or
 *  under the localStorage lease where the Locks API is missing. */
async function withAuthLock<T>(cs: AuthCriticalSection<T>): Promise<T> {
  const locks = typeof navigator === 'undefined' ? undefined : navigator.locks;
  if (locks && typeof locks.request === 'function') return withAuthWebLock(locks, cs);
  return withAuthLease(cs);
}

/** Run `post` with a signal that aborts after REFRESH_POST_TIMEOUT_MS. */
async function withPostTimeout<T>(post: (signal: AbortSignal) => Promise<T>): Promise<T> {
  const abort = new AbortController();
  const timer = setTimeout(() => abort.abort(), REFRESH_POST_TIMEOUT_MS);
  try {
    return await post(abort.signal);
  } finally {
    clearTimeout(timer);
  }
}

/** Run `refresh` as the cross-tab critical section, handing it a signal that
 *  aborts after REFRESH_POST_TIMEOUT_MS. Resolves true WITHOUT calling it when
 *  another tab completed a refresh while this one queued (and no sign-out
 *  came after it); rejects without calling it when this tab's wait ran out
 *  and no such refresh landed; otherwise resolves or rejects exactly as
 *  `refresh` does. */
async function refreshAcrossTabs(refresh: (signal: AbortSignal) => Promise<boolean>): Promise<boolean> {
  // Snapshot BEFORE queueing: a change seen once we hold the lock means some
  // tab refreshed in the meantime, and its Set-Cookie is already in the jar
  // (cookies are stored before that tab's fetch even resolved) — unless the
  // latest change is a sign-out's, which empties the jar (REFRESHED_AT_KEY).
  // Posting when unsure is safe: under the lock, the cookie sent is current.
  const markerBefore = storageGet(REFRESHED_AT_KEY);
  const refreshedMeanwhile = () => {
    const marker = storageGet(REFRESHED_AT_KEY);
    return marker !== null && marker !== markerBefore && !marker.startsWith(LOGOUT_MARKER_PREFIX);
  };
  return withAuthLock({
    run: async (signal) => {
      if (refreshedMeanwhile()) return true;
      const ok = await refresh(signal);
      // Published while still holding the lock, so the next tab in line sees it.
      if (ok) storageSet(REFRESHED_AT_KEY, uniqueToken());
      return ok;
    },
    // The wait for another tab's refresh ran out. That tab may still be
    // mid-POST with the cookie this one would send, and a second POST of it
    // is reuse — so never go ahead: take its refresh if one landed meanwhile,
    // otherwise fail like a network error does.
    onWaitTimeout: async () => {
      if (refreshedMeanwhile()) return true;
      throw new Error('auth refresh: timed out waiting for another tab');
    },
    stopWaiting: refreshedMeanwhile,
  });
}

/** Cookie-mode sign-out as the same critical section. A logout that overtakes
 *  another tab's refresh of the same cookie sends the pre-rotation cookie: the
 *  server finds nothing to delete under it, and the refresh's response then
 *  lands its Set-Cookie and signs the browser back in. Holding the lock, the
 *  logout carries whatever the last refresh left in the jar.
 *  No marker shortcut for the logout itself: a refresh that landed while this
 *  queued is exactly the session to revoke. And it publishes a sign-out
 *  marker, never a refresh's, so a tab queued behind it POSTs its refresh,
 *  finds the cleared jar and fails it — which signs that tab out too — even
 *  when another tab's refresh changed the marker while it queued. The marker
 *  goes out before the POST, so a lease-fallback waiter polling meanwhile
 *  keeps waiting (one that polls between the earlier refresh's release and
 *  this claim still takes that refresh, and its retry races the logout), and
 *  whether or not the POST works: all it can cost a waiter is a rotation.
 *  A wait that runs out POSTs anyway: a logout can't trip reuse detection (a
 *  superseded cookie just finds nothing to delete), and a sign-out that never
 *  reaches the server leaves the session alive. */
async function logoutAcrossTabs(logout: (signal: AbortSignal) => Promise<void>): Promise<void> {
  const run = (signal: AbortSignal) => {
    storageSet(REFRESHED_AT_KEY, LOGOUT_MARKER_PREFIX + uniqueToken());
    return logout(signal);
  };
  return withAuthLock({ run, onWaitTimeout: () => withPostTimeout(run) });
}

async function withAuthWebLock<T>(locks: LockManager, cs: AuthCriticalSection<T>): Promise<T> {
  // A Web Lock is released when the callback settles (throws included) and
  // when the holding tab closes or crashes, so a dead tab cannot keep it; a
  // live one is bounded by the POST timeout around cs.run. The abort here
  // only cancels a still-queued request, never a lock already granted.
  const abort = new AbortController();
  const timer = setTimeout(() => abort.abort(), REFRESH_WAIT_MS);
  let granted = false;
  try {
    return await locks.request(REFRESH_LOCK_NAME, { signal: abort.signal }, () => {
      granted = true;
      clearTimeout(timer);
      return withPostTimeout(cs.run);
    });
  } catch (e) {
    // The work itself failed (network error, POST timeout) — propagate.
    if (granted) throw e;
    if (abort.signal.aborted) return await cs.onWaitTimeout();
    // The Locks API refused the request (e.g. an opaque origin): coordinate
    // through the lease instead, which in turn goes uncoordinated only where
    // storage is unusable too.
    return await withAuthLease(cs);
  } finally {
    clearTimeout(timer);
  }
}

/** Fallback when navigator.locks is unavailable. BEST-EFFORT: localStorage has
 *  no atomic compare-and-set, so two tabs that both read "no lease" before
 *  either one's claim is visible to the other both claim it. The read-back
 *  after a settle in acquireRefreshLease resolves those (last writer wins,
 *  the other goes back to waiting) unless a claim reaches the other tab more
 *  slowly than the settle. Lease expiry and the POST timeout run on timers
 *  and the tab's clock, so a heavily throttled background tab can still
 *  outrun them; the margin check narrows that, it cannot close it. */
async function withAuthLease<T>(cs: AuthCriticalSection<T>): Promise<T> {
  const owner = uniqueToken();
  const lease = await acquireRefreshLease(owner, cs.stopWaiting);
  if (lease === 'timeout') return await cs.onWaitTimeout();
  try {
    // 'stopped' (another tab's refresh landed): cs.run sees that too and
    // skips its POST.
    return await withPostTimeout(cs.run);
  } finally {
    if (lease === 'held') releaseRefreshLease(owner);
  }
}

/** Remove the lease if it is still this owner's claim. One that lapsed and
 *  was taken over by another tab is not ours to remove. */
function releaseRefreshLease(owner: string): void {
  if (readRefreshLease()?.owner === owner) storageRemove(REFRESH_LEASE_KEY);
}

function readRefreshLease(): { owner: string; exp: number } | null {
  const raw = storageGet(REFRESH_LEASE_KEY);
  if (!raw) return null;
  try {
    const v = JSON.parse(raw) as { owner?: unknown; exp?: unknown };
    return typeof v.owner === 'string' && typeof v.exp === 'number' ? { owner: v.owner, exp: v.exp } : null;
  } catch {
    return null;
  }
}

/** Whether another tab's lease still holds: not yet expired, and no further
 *  ahead than a real claim can be (see REFRESH_LEASE_CLOCK_SLACK_MS). */
function refreshLeaseLive(lease: { exp: number }): boolean {
  const now = Date.now();
  return lease.exp > now && lease.exp <= now + REFRESH_LEASE_MS + REFRESH_LEASE_CLOCK_SLACK_MS;
}

/** Waits, at most REFRESH_WAIT_MS, until this tab holds the lease ('held').
 *  Stops early when stopWaiting() holds ('stopped': another tab's refresh
 *  landed) or when storage won't hold a lease ('uncoordinated': every tab of
 *  the origin is in the same spot, so there is nothing to coordinate with —
 *  the pre-lease behaviour). 'timeout' means another tab kept the lease the
 *  whole time. Every exit but 'held' withdraws this tab's claim if one from a
 *  round that didn't take is still standing: left behind, it would hold off
 *  every other tab until it lapsed. */
async function acquireRefreshLease(
  owner: string,
  stopWaiting?: () => boolean,
): Promise<'held' | 'stopped' | 'uncoordinated' | 'timeout'> {
  const deadline = Date.now() + REFRESH_WAIT_MS;
  let outcome: 'stopped' | 'uncoordinated' | 'timeout' = 'timeout';
  while (Date.now() < deadline) {
    if (stopWaiting?.()) {
      outcome = 'stopped';
      break;
    }
    const lease = readRefreshLease();
    if (lease && lease.owner !== owner && refreshLeaseLive(lease)) {
      await sleep(REFRESH_LEASE_POLL_MS);
      continue;
    }
    // Free, lapsed because its tab died mid-refresh, bogus, or our own claim
    // from a round that didn't take: claim it, then read it back after a
    // beat. A tab that claimed in the same instant overwrote one of the two
    // writes; only the surviving owner proceeds.
    if (!storageSet(REFRESH_LEASE_KEY, JSON.stringify({ owner, exp: Date.now() + REFRESH_LEASE_MS }))) {
      outcome = 'uncoordinated';
      break;
    }
    await sleep(REFRESH_LEASE_SETTLE_MS);
    const now = readRefreshLease();
    // Proceed only on our own claim with life left for the whole POST.
    // Otherwise go round again: another tab's claim won; the lease vanished
    // (a finishing holder's release raced our claim — the stopWaiting check
    // at the top sees its refresh); or the beat stretched in a throttled tab
    // and our claim aged — claim afresh (if it lapsed meanwhile, the new
    // claim races any other tab's through this same read-back).
    if (now?.owner === owner && now.exp - Date.now() >= REFRESH_POST_TIMEOUT_MS + REFRESH_LEASE_MARGIN_MS) {
      return 'held';
    }
  }
  releaseRefreshLease(owner);
  return outcome;
}

interface ApiResponse<T> {
  data: T;
}

interface ApiListResponse<T> {
  data: T[];
  meta: { total: number; cursor: string };
}

interface ApiError {
  error: {
    code: string;
    message: string;
    request_id: string;
  };
}

/** Error thrown by the API client on a non-2xx response. Carries the HTTP
 *  status and the server's error `code` so callers can branch on a specific
 *  condition (e.g. a PARENTAL_LIMIT 403 raised when a child starts playback
 *  outside their allowed hours or past their daily cap) instead of having to
 *  string-match the message. */
export class ApiRequestError extends Error {
  constructor(
    message: string,
    readonly status: number,
    readonly code: string,
  ) {
    super(message);
    this.name = 'ApiRequestError';
  }
}

/** ApiRequestError code (status 404) for a path that this OnScreen server doesn't
 *  have: it is older. Something in front of the server has no such answer. */
export const NO_SUCH_PATH_CODE = 'NO_SUCH_PATH';

/** ApiRequestError code (status 401) for a request that hit a 401 and could
 *  not get the session renewed for a reason that says nothing about the
 *  tokens — the server unreachable or failing, or another tab's refresh
 *  taking too long. The user stays signed in; retrying later can succeed. */
export const REFRESH_UNAVAILABLE_CODE = 'REFRESH_UNAVAILABLE';

/** Server error code (status 400) for a request that carried an OnScreen
 *  sign-in cookie twice: another app on this host (another port) or a
 *  sibling domain set one. The server reads neither until the user clears
 *  this site's cookies. On /auth/refresh or any other request, the tab is
 *  signed out and the sign-in page says why (takeAuthNotice). */
export const AUTH_COOKIE_CONFLICT_CODE = 'AUTH_COOKIE_CONFLICT';

/** sessionStorage key holding why this tab was signed out, for the sign-in
 *  page to explain (takeAuthNotice). Per tab: it is the tab that redirects. */
const AUTH_NOTICE_KEY = 'onscreen_auth_notice';

/** Why this tab was just signed out, for the sign-in page to show, read once:
 *  'cookie_conflict' (see AUTH_COOKIE_CONFLICT_CODE), 'sign_in_kept' (the
 *  desktop app: signed out, but the system's keychain didn't let go of the
 *  tokens), or null. */
export function takeAuthNotice(): AuthNotice | null {
  if (typeof sessionStorage === 'undefined') return null;
  try {
    const v = sessionStorage.getItem(AUTH_NOTICE_KEY);
    sessionStorage.removeItem(AUTH_NOTICE_KEY);
    return v === 'cookie_conflict' || v === 'sign_in_kept' ? v : null;
  } catch {
    return null;
  }
}

type AuthNotice = 'cookie_conflict' | 'sign_in_kept';
function setAuthNotice(notice: AuthNotice): void {
  if (typeof sessionStorage === 'undefined') return;
  try { sessionStorage.setItem(AUTH_NOTICE_KEY, notice); } catch { /* storage blocked: no message */ }
}

/** The error envelope's code, '' when the body isn't one. Reads the body. */
async function errorCodeOf(resp: Response): Promise<string> {
  try {
    const json = (await resp.json()) as ApiError;
    return json?.error?.code ?? '';
  } catch {
    return '';
  }
}

/** errorCodeOf without spending the body, which the caller still parses:
 *  reads a clone where the response can make one. */
async function peekErrorCode(resp: Response): Promise<string> {
  let copy = resp;
  try {
    if (typeof resp.clone === 'function') copy = resp.clone();
  } catch {
    return '';
  }
  return errorCodeOf(copy);
}

export interface UserMeta {
  user_id: string;
  username: string;
  is_admin: boolean;
}

export class ApiClient {
  // Dedupes refreshes within this tab (refreshSession); tryRefresh serializes
  // across tabs.
  private refreshPromise: Promise<boolean> | null = null;

  /** Store non-secret user metadata for UI routing. */
  setUser(meta: UserMeta | null) {
    if (meta) {
      localStorage.setItem('onscreen_user', JSON.stringify(meta));
    } else {
      localStorage.removeItem('onscreen_user');
    }
  }

  /** Read stored user metadata, or null if not logged in. */
  getUser(): UserMeta | null {
    const raw = localStorage.getItem('onscreen_user');
    if (!raw) return null;
    try { return JSON.parse(raw); } catch { return null; }
  }

  /**
   * Per-tab admin "view as" override. When set in sessionStorage, every
   * GET request gets `view_as=<userId>` appended so the server's
   * impersonation middleware substitutes the target user's claims.
   * Per-tab (sessionStorage) — admin's own tabs aren't affected, and
   * closing the impersonating tab clears the override.
   */
  private withViewAs(method: string, path: string): string {
    if (method !== 'GET' || typeof sessionStorage === 'undefined') return path;
    const targetId = sessionStorage.getItem('onscreen_view_as');
    if (!targetId) return path;
    const sep = path.includes('?') ? '&' : '?';
    return `${path}${sep}view_as=${encodeURIComponent(targetId)}`;
  }

  /**
   * Shared 401-retry wrapper.  Calls `doFetch` to get the response, then
   * `parseResponse` to turn it into the caller's desired shape.  On a 401
   * it attempts a single silent token refresh; only a refresh the server
   * rejected redirects to login, or a 400 AUTH_COOKIE_CONFLICT on any
   * request (the sign-in cookie sent twice: no request can succeed until
   * the user clears this site's cookies).
   */
  private async requestWithRetry<T>(
    path: string,
    doFetch: () => Promise<Response>,
    parseResponse: (resp: Response) => Promise<T>,
    retry = true,
    // Something is written: not lost because the box at home is slow (ProofWanted).
    patient = false,
  ): Promise<T> {
    const slow = slowListener ? setInterval(slowListener, SLOW_ANSWER_MS) : undefined;
    if (patient) writes++;
    try {
      return await this.requestOnce(path, doFetch, parseResponse, retry, patient);
    } finally {
      clearInterval(slow);
      if (patient) writes--;
    }
  }

  private async requestOnce<T>(
    path: string,
    doFetch: () => Promise<Response>,
    parseResponse: (resp: Response) => Promise<T>,
    retry: boolean,
    patient: boolean,
  ): Promise<T> {
    const resp = await reach(doFetch, { patient });

    if (resp.status === 400 && (await peekErrorCode(resp)) === AUTH_COOKIE_CONFLICT_CODE) {
      // The browser sent the access cookie twice: another app on this host
      // or a sibling domain planted one, and the server reads neither. Every
      // request gets this same 400 until the user clears this site's cookies
      // (no refresh can help: the 401 path below never runs), so the tab sat
      // signed in with every page failing. It is the verdict a refused
      // refresh gives (postRefresh): sign out here, and leave the sign-in
      // page the reason.
      setAuthNotice('cookie_conflict');
      this.signOutHere();
      return undefined as T;
    }

    if (resp.status === 401 && retry) {
      let refreshed: boolean;
      try {
        refreshed = await this.refreshSession();
      } catch {
        // The refresh got no verdict on the tokens: a network error, the
        // POST timeout, a timed-out wait for another tab's refresh, or the
        // server answering 5xx/429 (see postRefresh). They may well be fine,
        // so fail just this request — as the ApiRequestError pages already
        // show as an error — and keep the user signed in: no teardown, no
        // redirect. The teardown below would also clear the shared
        // onscreen_user under every other tab of the origin.
        throw new ApiRequestError(
          'Could not renew your session. Check your connection and try again.',
          401,
          REFRESH_UNAVAILABLE_CODE,
        );
      }
      if (refreshed) {
        return this.requestWithRetry(path, doFetch, parseResponse, false, patient);
      }
      if (refusedElsewhere?.()) {
        throw new ApiRequestError('Not signed in on this server any more.', 401, REFRESH_UNAVAILABLE_CODE);
      }
      // Refresh rejected → tokens are dead (server-side session purge,
      // logout-on-another-device bumped session_epoch, refresh token
      // expiry, or the keychain hydrated with values from a server
      // that no longer recognises them).
      this.signOutHere();
      return undefined as T;
    }

    return parseResponse(resp);
  }

  /** Tear the sign-in down after a verdict that the tokens are dead (or
   *  unreadable), so the user lands at a clean /login:
   *    1. Clear in-memory bearer cache so subsequent calls don't retry with
   *       the dead token.
   *    2. Wipe localStorage user metadata so the layout doesn't flash a
   *       "logged in" UI before the redirect.
   *    3. Native (Tauri) path: drop the stored refresh + access tokens from
   *       the keychain. Without this, the next app launch re-hydrates the
   *       dead tokens and lands the user right back here. */
  private signOutHere(): void {
    setBearerToken(null, null);
    this.setUser(null);
    if (typeof window !== 'undefined') {
      // Fire-and-forget — `clearStoredTokens` is a native-only IPC
      // and the import is dynamic so the browser bundle doesn't
      // pull in the Tauri shim. Failures (no Tauri / IPC denied)
      // are non-fatal: the in-memory + localStorage clear above
      // is enough to break the retry loop in this session.
      import('./native').then(({ isTauri, clearStoredTokens }) => {
        if (isTauri()) void clearStoredTokens();
      }).catch(() => {});
    }
    window.location.href = '/login';
  }

  private async request<T>(
    method: string,
    path: string,
    body?: unknown,
    retry = true,
    signal?: AbortSignal,
    // Per-call header overrides, laid over authHeaders(): a cast asks the
    // server on a Chromecast's behalf with that device's
    // X-Client-Capabilities instead of this browser's.
    headers?: Record<string, string>,
  ): Promise<T> {
    const finalPath = this.withViewAs(method, path);
    return this.requestWithRetry(
      finalPath,
      () => fetch(apiBase + finalPath, {
        method,
        headers: headers ? { ...authHeaders(), ...headers } : authHeaders(),
        credentials: credentialsMode(),
        body: body ? JSON.stringify(body) : undefined,
        signal,
      }),
      async (resp) => {
        if (resp.status === 204) return undefined as T;
        const json = (await resp.json()) as ApiResponse<T> | ApiError;
        if (!resp.ok) {
          const err = json as ApiError;
          throw new ApiRequestError(
            err.error?.message ?? `HTTP ${resp.status}`,
            resp.status,
            // {"error": "not found"}: the router's, not a handler's.
            err.error?.code ?? (typeof err.error === 'string' ? NO_SUCH_PATH_CODE : ''),
          );
        }
        return (json as ApiResponse<T>).data;
      },
      retry,
      method !== 'GET',
    );
  }

  async requestList<T>(path: string): Promise<{ items: T[]; total: number }> {
    const finalPath = this.withViewAs('GET', path);
    return this.requestWithRetry(
      finalPath,
      () => fetch(apiBase + finalPath, {
        method: 'GET',
        headers: authHeaders(),
        credentials: credentialsMode()
      }),
      async (resp) => {
        const json = await resp.json();
        if (!resp.ok) {
          const err = json as ApiError;
          throw new ApiRequestError(
            err.error?.message ?? `HTTP ${resp.status}`,
            resp.status,
            err.error?.code ?? '',
          );
        }
        const envelope = json as ApiListResponse<T>;
        return { items: envelope.data ?? [], total: envelope.meta?.total ?? 0 };
      }
    );
  }

  /** Refresh the session outside the 401 path — the SSO-callback bootstrap
   *  uses it to learn who just signed in. Same route as the 401 retry: joins
   *  a refresh already running in this tab, and in cookie mode runs as the
   *  cross-tab critical section. Resolves true once the session is fresh
   *  (refreshed here, or by another tab while this one queued — either way
   *  getUser() now holds the refreshed user), false only when the server
   *  rejected the tokens (401/403: they are dead) or refuses to read them
   *  (400 AUTH_COOKIE_CONFLICT, until the user clears this site's cookies;
   *  takeAuthNotice then says so); throws when the refresh
   *  got no verdict on them — a network error, a POST timeout, a timed-out
   *  wait for another tab, or a 5xx/429 answer. Never tears down or
   *  redirects: that is the caller's call.
   *  `signal` (a bearer-mode sign-out's POST cap) aborts the bearer-mode
   *  POST this call starts. A refresh this tab already had running is joined
   *  as it is: it wasn't begun with the signal, and giving up on it could
   *  let it land after the sign-out and store its pair and user again. */
  refreshSession(signal?: AbortSignal): Promise<boolean> {
    if (!this.refreshPromise) {
      this.refreshPromise = this.tryRefresh(signal).finally(() => {
        this.refreshPromise = null;
      });
    }
    return this.refreshPromise;
  }

  /** Wait for a refresh that is under way, and let no other start: the desktop
   *  app is about to go on with the other server (lib/home.ts). The page would
   *  be gone before the answer, and with it the only token that still works;
   *  the next use of the old one signs the user out everywhere. What the page is
   *  still reporting is waited for too. Resolves to what lets them start again,
   *  should it stay after all. */
  async holdRefresh(waitMs = HOLD_REFRESH_WAIT_MS): Promise<() => void> {
    const settled = async () => {
      while (this.refreshPromise) await this.refreshPromise.catch(() => {});
      await tokensKept;
      while (writes > 0) await sleep(50);
    };
    // Not for ever: a server that is gone doesn't answer any more.
    await Promise.race([settled(), sleep(waitMs)]);
    const before = this.refreshPromise;
    let refuse = () => {};
    const held = new Promise<boolean>((_, reject) => {
      refuse = () => reject(new Error('auth refresh: held'));
    });
    held.catch(() => {});
    this.refreshPromise = held;
    return () => {
      if (this.refreshPromise === held) this.refreshPromise = before;
      refuse();
    };
  }

  private tryRefresh(signal?: AbortSignal): Promise<boolean> {
    // Bearer (native) mode posts THIS window's in-memory refresh token, so
    // there is no shared credential to serialize — and another window's
    // refresh wouldn't have updated our copy, which makes the "another tab
    // already refreshed" shortcut wrong there. Cookie mode shares one refresh
    // cookie across every tab of the origin: cross-tab critical section, which
    // also caps the POST (REFRESH_POST_TIMEOUT_MS) so it can't hold the lock
    // forever.
    if (refreshTokenStore) return this.postRefresh(signal);
    return refreshAcrossTabs((postSignal) => this.postRefresh(postSignal));
  }

  private async postRefresh(signal?: AbortSignal): Promise<boolean> {
    // Only the server rejecting the tokens (401, or 403) or refusing to
    // read them (400 AUTH_COOKIE_CONFLICT) returns false; the caller
    // treats that as "tokens are dead" and tears down.
    // Everything that says nothing about the tokens throws, so the
    // caller fails just the request at hand and keeps them for the
    // next try: a network error or abort, a 5xx (the server couldn't
    // check the token, and leaves the cookies alone when it says so),
    // a 429, or any other unexpected answer. Without this distinction
    // a flaky LAN or a restarting server would log a user out after
    // one failed refresh, even though their tokens are perfectly valid.
    let resp: Response;
    try {
      // Browser path: refresh token is in an httpOnly cookie scoped
      // to /api/v1/auth — sent automatically. Native path: post the
      // stored refresh token in the body (the endpoint accepts both
      // — see auth.go's refresh handler) since cookies don't survive
      // cross-origin from the Tauri webview.
      const body: Record<string, string> = {};
      if (refreshTokenStore) {
        body.refresh_token = refreshTokenStore;
      }
      resp = await reach(() => fetch(apiBase + '/auth/refresh', {
        method: 'POST',
        headers: authHeaders(),
        credentials: credentialsMode(),
        body: refreshTokenStore ? JSON.stringify(body) : undefined,
        // The POST timeout (see REFRESH_POST_TIMEOUT_MS): every cookie-mode
        // refresh, and a bearer-mode sign-out's rotation (revokeSession).
        // Also bounds the body read below: aborted there, it lands in the
        // unreadable-body branch.
        signal,
      }), { fresh: true });
    } catch (e) {
      // Network error / DNS failure / fetch aborted — propagate so
      // the caller's catch keeps the user logged in for retry. The
      // /api/v1 hub poll on app foreground will re-trigger refresh
      // when the network comes back.
      throw e;
    }
    if (resp.status === 401 || resp.status === 403) {
      // Refresh token rejected: tokens dead. The keychain clear in
      // the caller means the user starts clean at /login rather than
      // re-loading a stale token.
      return false;
    }
    if (resp.status === 400 && (await errorCodeOf(resp)) === AUTH_COOKIE_CONFLICT_CODE) {
      // The browser sent the refresh cookie twice: one was planted by
      // another app on this host or a sibling domain, and the server reads
      // neither (spending the wrong one could switch this browser to
      // someone else's account). That is a verdict, not a hiccup: every
      // retry gets the same answer until the user clears this site's
      // cookies. So the tokens are dead to us (the caller signs out here),
      // and the sign-in page is left the reason so it can say what to do.
      setAuthNotice('cookie_conflict');
      return false;
    }
    if (!resp.ok) {
      throw new ApiRequestError(`auth refresh: HTTP ${resp.status}`, resp.status, REFRESH_UNAVAILABLE_CODE);
    }
    try {
      const json = (await resp.json()) as ApiResponse<TokenPair>;
      const pair = json.data;
      // Update stored user metadata + bearer cache. The persistent
      // store update is fire-and-forget — if it fails we still have
      // the in-memory copy and the user can re-login next launch.
      this.setUser({ user_id: pair.user_id, username: pair.username, is_admin: pair.is_admin });
      void persistTokensIfTauri(pair);
      return true;
    } catch (e) {
      // A 2xx whose body didn't arrive whole or didn't parse (the POST
      // timeout firing mid-read included). The server most likely
      // rotated the token. Cookie mode: its Set-Cookie already put the
      // new pair in the jar, so the session is probably fine — no
      // verdict, throw. Bearer mode: the new pair was only in this
      // body, and the refresh token we hold is superseded; sending it
      // again would be reuse, which signs the user out everywhere. To
      // us it is dead: false, and the caller's tear-down path runs.
      if (refreshTokenStore) return false;
      throw e;
    }
  }

  /** Revoke the current session on the server (best-effort; throws when the
   *  server can't be reached or, in bearer mode, can't rotate the token
   *  first). Cookie (browser) mode: the refresh cookie rides the POST, sent
   *  inside the cross-tab critical section refreshes run in (see
   *  logoutAcrossTabs). Bearer (native) mode has no cookie, so the refresh
   *  token must go in the body. Current servers revoke a body token even
   *  when the bearer has expired; older ones only honoured it alongside a
   *  VALID bearer (an expired one was treated as anonymous: still 204,
   *  nothing revoked), so bearer mode rotates first to guarantee a fresh
   *  bearer, then revokes the rotated refresh token — unless the server
   *  rejects the rotation, which means the token is dead already. Sent to
   *  the current apiBase, i.e. the server that issued the token — callers
   *  must run this BEFORE changing or clearing the server URL.
   *  Every POST this starts is capped at REFRESH_POST_TIMEOUT_MS, as the
   *  cookie-mode one is inside the critical section: a hung one fails like a
   *  network error instead of holding the sign-out forever. An abort can't
   *  cost a reuse here — authApi.logout discards the tokens right after —
   *  only the revocation. The one wait it doesn't cap is on a refresh this
   *  window already had running (see refreshSession); the layout's sign-out
   *  bounds that. */
  async revokeSession(): Promise<void> {
    if (!refreshTokenStore) {
      await logoutAcrossTabs((signal) => this.request('POST', '/auth/logout', undefined, false, signal));
      return;
    }
    if (credentialsMode() !== 'omit') {
      // A cross-origin browser embed holding its own token copy: its
      // refreshes don't take the cross-tab lock (tryRefresh), so there is
      // nothing for the logout to wait out.
      await withPostTimeout((signal) => this.request('POST', '/auth/logout', undefined, false, signal));
      return;
    }
    // Joins a refresh this window already has running rather than spending
    // the same refresh token twice (reuse).
    if (!(await withPostTimeout((signal) => this.refreshSession(signal))) || !refreshTokenStore) return;
    await withPostTimeout((signal) => reach(() => fetch(apiBase + '/auth/logout', {
      method: 'POST',
      headers: authHeaders(),
      credentials: credentialsMode(),
      body: JSON.stringify({ refresh_token: refreshTokenStore }),
      signal,
    }), { fresh: true, patient: true }));
  }

  get = <T>(path: string) => this.request<T>('GET', path);
  post = <T>(path: string, body?: unknown) => this.request<T>('POST', path, body);
  /** POST with headers that override the defaults for this call only (the
   *  global X-Client-Capabilities stays the browser's). */
  postWithHeaders = <T>(path: string, body: unknown, headers: Record<string, string>) =>
    this.request<T>('POST', path, body, true, undefined, headers);

  /** POST a file as the raw request body, typed by the blob (an image
   *  upload). Same auth, retry and error handling as the JSON calls. */
  async postBlob<T>(path: string, blob: Blob): Promise<T> {
    const finalPath = this.withViewAs('POST', path);
    return this.requestWithRetry(
      finalPath,
      () => fetch(apiBase + finalPath, {
        method: 'POST',
        headers: { ...authHeaders(), 'Content-Type': blob.type || 'application/octet-stream' },
        credentials: credentialsMode(),
        body: blob,
      }),
      async (resp) => {
        if (resp.status === 204) return undefined as T;
        const json = (await resp.json()) as ApiResponse<T> | ApiError;
        if (!resp.ok) {
          const err = json as ApiError;
          throw new ApiRequestError(err.error?.message ?? `HTTP ${resp.status}`, resp.status, err.error?.code ?? '');
        }
        return (json as ApiResponse<T>).data;
      },
    );
  }
  /** POST a multipart form (a file upload with fields). The browser sets
   *  the multipart Content-Type with its boundary, so ours is dropped. */
  async postForm<T>(path: string, form: FormData): Promise<T> {
    const finalPath = this.withViewAs('POST', path);
    return this.requestWithRetry(
      finalPath,
      () => {
        const headers = authHeaders();
        delete headers['Content-Type'];
        return fetch(apiBase + finalPath, {
          method: 'POST',
          headers,
          credentials: credentialsMode(),
          body: form,
        });
      },
      async (resp) => {
        const json = (await resp.json()) as ApiResponse<T> | ApiError;
        if (!resp.ok) {
          const err = json as ApiError;
          throw new ApiRequestError(err.error?.message ?? `HTTP ${resp.status}`, resp.status, err.error?.code ?? '');
        }
        return (json as ApiResponse<T>).data;
      },
    );
  }

  /** Fetch a file the server sends as an attachment (an export), with the
   *  same auth and refresh handling as the JSON calls. Returns the body and
   *  the filename from Content-Disposition (or `fallbackName`). */
  async fetchFile(method: 'GET' | 'POST', path: string, fallbackName: string): Promise<{ blob: Blob; filename: string }> {
    const finalPath = this.withViewAs(method, path);
    return this.requestWithRetry(
      finalPath,
      () => fetch(apiBase + finalPath, {
        method,
        headers: authHeaders(),
        credentials: credentialsMode(),
      }),
      async (resp) => {
        if (!resp.ok) {
          let message = `HTTP ${resp.status}`;
          let code = '';
          try {
            const err = (await resp.json()) as ApiError;
            message = err.error?.message ?? message;
            code = err.error?.code ?? '';
          } catch { /* not JSON */ }
          throw new ApiRequestError(message, resp.status, code);
        }
        return {
          blob: await resp.blob(),
          filename: filenameFromDisposition(resp.headers.get('Content-Disposition')) ?? fallbackName,
        };
      },
    );
  }

  /** POST that does NOT attempt the 401→refresh→logout cascade. For
   *  pre-session auth steps (TOTP verify) where a 401 means "wrong
   *  code, retry", not "session dead, bounce to /login". */
  postNoRefresh = <T>(path: string, body?: unknown) => this.request<T>('POST', path, body, false);
  /** GET with a one-time token in place of the session, and no refresh. */
  getWithBearer = <T>(path: string, token: string) =>
    this.request<T>('GET', path, undefined, false, undefined, { Authorization: `Bearer ${token}` });
  put = <T>(path: string, body?: unknown) => this.request<T>('PUT', path, body);
  patch = <T>(path: string, body?: unknown) => this.request<T>('PATCH', path, body);
  del = (path: string, body?: unknown) => this.request<void>('DELETE', path, body);
  delete = (path: string, body?: unknown) => this.request<void>('DELETE', path, body);

  /** For the few handlers that write a bare JSON body rather than the
   *  `{data}` envelope (GET/PUT /items/{id}/watch-status — the phone app
   *  parses that bare shape, so the server keeps it). Accepts either shape,
   *  so it keeps working if the server ever adds the envelope. Plain
   *  request() read `.data` off the bare body and returned undefined, so the
   *  detail page's Status menu never showed the saved value and every change
   *  toasted an error even though it had been saved. */
  async requestBare<T>(method: 'GET' | 'PUT', path: string, body?: unknown): Promise<T> {
    const finalPath = this.withViewAs(method, path);
    return this.requestWithRetry(
      finalPath,
      () => fetch(apiBase + finalPath, {
        method,
        headers: authHeaders(),
        credentials: credentialsMode(),
        body: body ? JSON.stringify(body) : undefined,
      }),
      async (resp) => {
        if (resp.status === 204) return undefined as T;
        const json = await resp.json();
        if (!resp.ok) {
          const err = json as ApiError;
          throw new ApiRequestError(
            err.error?.message ?? `HTTP ${resp.status}`,
            resp.status,
            err.error?.code ?? '',
          );
        }
        if (json && typeof json === 'object' && 'data' in json) {
          return (json as ApiResponse<T>).data;
        }
        return json as T;
      },
    );
  }

  /**
   * Start or stop the per-tab impersonation override. Pass a UserMeta
   * to begin viewing as that user (banner appears, every GET request
   * carries view_as); pass null to clear and return to the admin's
   * own view. Per-tab via sessionStorage so other tabs are unaffected.
   */
  setViewAs(target: { id: string; username: string } | null) {
    if (typeof sessionStorage === 'undefined') return;
    if (target) {
      sessionStorage.setItem('onscreen_view_as', target.id);
      sessionStorage.setItem('onscreen_view_as_name', target.username);
    } else {
      sessionStorage.removeItem('onscreen_view_as');
      sessionStorage.removeItem('onscreen_view_as_name');
    }
  }

  /** Returns the currently impersonated user's id+name, or null. */
  getViewAs(): { id: string; username: string } | null {
    if (typeof sessionStorage === 'undefined') return null;
    const id = sessionStorage.getItem('onscreen_view_as');
    const username = sessionStorage.getItem('onscreen_view_as_name');
    if (!id || !username) return null;
    return { id, username };
  }
}

export const api = new ApiClient();

// ── SSO-callback bootstrap ────────────────────────────────────────────────────
//
// Every SSO/SAML/OIDC callback lands on "/?<x>_auth=1" holding fresh auth
// cookies but no onscreen_user (a server response can't write localStorage).
// The root layout refreshes to learn who signed in (api.refreshSession), and
// the home page's auth gate must not bounce to /login before that settles.
// The refresh can take a while — queued behind another tab's for up to
// REFRESH_WAIT_MS, then its own capped POST — so the gate waits on the
// layout's actual promise rather than a fixed window.

let authBootstrap: Promise<void> | null = null;

/** Longest the gate waits on a registered bootstrap. A cookie-mode refresh
 *  ends on its own before this (a bounded wait, then a capped POST); the
 *  bound is for whatever else might hang. */
const AUTH_BOOTSTRAP_MAX_WAIT_MS = REFRESH_WAIT_MS + REFRESH_POST_TIMEOUT_MS + 5_000;
/** How long the gate waits for a bootstrap to register at all — the fixed
 *  window it used to give the layout. */
const AUTH_BOOTSTRAP_START_WAIT_MS = 3_000;
const AUTH_BOOTSTRAP_POLL_MS = 100;

/** The layout registers its SSO-callback refresh here as it starts it, and
 *  gets `refresh` back to await. */
export function trackAuthBootstrap<T>(refresh: Promise<T>): Promise<T> {
  authBootstrap = refresh.then(() => undefined, () => undefined);
  return refresh;
}

/** For the home page's auth gate on an SSO-callback landing: resolves once
 *  the layout's bootstrap refresh has settled — onscreen_user then holds the
 *  signed-in user, unless the refresh failed — or after
 *  AUTH_BOOTSTRAP_MAX_WAIT_MS. With no bootstrap registered yet it polls for
 *  up to AUTH_BOOTSTRAP_START_WAIT_MS, returning early once `ready()` holds
 *  and moving on to wait for a bootstrap that registers meanwhile. */
export async function waitForAuthBootstrap(ready: () => boolean): Promise<void> {
  const startBy = Date.now() + AUTH_BOOTSTRAP_START_WAIT_MS;
  while (!authBootstrap) {
    if (ready() || Date.now() >= startBy) return;
    await sleep(AUTH_BOOTSTRAP_POLL_MS);
  }
  let timer: ReturnType<typeof setTimeout> | undefined;
  const cap = new Promise<void>((resolve) => { timer = setTimeout(resolve, AUTH_BOOTSTRAP_MAX_WAIT_MS); });
  try {
    await Promise.race([authBootstrap, cap]);
  } finally {
    clearTimeout(timer);
  }
}

/** Forget the registered bootstrap (tests only). */
export function resetAuthBootstrap(): void {
  authBootstrap = null;
}

/** Fire-and-forget JSON request that survives page unmount. Uses
 *  `keepalive: true` so the browser keeps the request inflight after
 *  the page tears down — required for the watch page's "save progress
 *  on close" hook. Bypasses the standard request wrapper because:
 *   - response is irrelevant (caller can't await it; the page is gone)
 *   - 401 retry has nowhere to redirect mid-unmount
 *  Carries the same auth as regular requests: Authorization header for
 *  Tauri/bearer mode, cookie for browser/same-origin. A DELETE (the watch
 *  page ending its transcode session as the tab closes) has no body. */
export function apiBeacon(method: 'PUT' | 'POST' | 'DELETE', path: string, body?: unknown): void {
  fetchHere(apiBase + path, {
    method,
    headers: authHeaders(),
    credentials: credentialsMode(),
    body: body === undefined ? undefined : JSON.stringify(body),
    keepalive: true,
  }).catch(() => {});
}

// ── Auth ──────────────────────────────────────────────────────────────────────

export interface TokenPair {
  access_token: string;
  refresh_token: string;
  /** purpose=asset token for cross-origin asset `?token=`. Optional —
   *  absent on servers that predate the asset-token work. */
  asset_token?: string;
  expires_at: string;
  user_id: string;
  username: string;
  is_admin: boolean;
  /** Set when a TOTP-enabled account cleared the password step but owes
   *  a second factor. access/refresh are empty; post the code +
   *  login_challenge_token to authApi.totp.verify to finish. */
  totp_required?: boolean;
  login_challenge_token?: string;
}

/** Capture the access + refresh + asset tokens from a successful auth
 *  call so subsequent requests carry the bearer header and asset URLs
 *  carry the asset token. Browser builds short-circuit (the in-memory
 *  cache is unread there since the cookie path covers auth). */
async function captureTokens(pair: TokenPair): Promise<TokenPair> {
  await persistTokensIfTauri(pair);
  return pair;
}

export const authApi = {
  /** outpost: a small server in a household's home, set up with a code. */
  setupStatus: () => api.get<{ setup_required: boolean; outpost?: boolean }>('/setup/status'),
  login: async (username: string, password: string) => {
    // postNoRefresh, NOT post: on the login endpoint a 401 means "wrong
    // credentials — show the error", not "session expired, silently refresh".
    // A fresh login has no session to refresh, so the generic 401 path would
    // fire /auth/refresh (also 401) and then hard-redirect to /login, wiping
    // the form before any error banner renders. NoRefresh lets the 401
    // surface as an ApiRequestError the login page can display.
    const pair = await api.postNoRefresh<TokenPair>('/auth/login', { username, password });
    // A TOTP-gated account returns no tokens yet — don't persist empties;
    // the caller drives the second-factor step and captures on verify.
    if (pair.totp_required) return pair;
    return captureTokens(pair);
  },
  /** Two-factor auth. setup/activate/disable/status are authenticated
   *  (Settings → Security); verify is the public login second step. */
  totp: {
    status: () => api.get<{ enabled: boolean; recovery_codes_remaining: number }>('/auth/totp/status'),
    /** Enrolment takes the account's current password (the server refuses a
     *  setup without it, so a stolen session can't enrol its own app). */
    setup: (password: string) =>
      api.post<{ otpauth_url: string; secret: string }>('/auth/totp/setup', { password }),
    activate: (code: string) => api.post<{ recovery_codes: string[] }>('/auth/totp/activate', { code }),
    disable: (code: string) => api.post<{ enabled: boolean }>('/auth/totp/disable', { code }),
    verify: async (loginChallengeToken: string, code: string) =>
      captureTokens(await api.postNoRefresh<TokenPair>('/auth/totp/verify', {
        login_challenge_token: loginChallengeToken,
        code,
      })),
  },
  register: (username: string, password: string, email?: string) =>
    api.post<{ id: string; username: string }>('/auth/register', { username, password, email }),
  logout: async () => {
    await beforeSignOut?.();
    try {
      // revokeSession, not a bare POST: in bearer (Tauri) mode there is no
      // cookie, and a body-less logout revoked nothing — the 30-day refresh
      // token outlived "Sign out".
      await api.revokeSession();
    } finally {
      // Clear bearer + persisted tokens regardless of whether the
      // server-side logout succeeded — a leaked refresh token is a
      // worse outcome than a transient API error.
      setBearerToken(null, null, null);
      const native = await import('./native').catch(() => null); // null: no native shell
      if (native?.isTauri()) {
        try {
          await native.forgetSignIn(apiBase);
        } catch (e) {
          console.error('sign-out:', e);
          setAuthNotice('sign_in_kept'); // the sign-in page says so
        }
      }
    }
  },
  oidcEnabled: () => api.get<{ enabled: boolean; display_name: string }>('/auth/oidc/enabled'),
  ldapEnabled: () => api.get<{ enabled: boolean; display_name: string }>('/auth/ldap/enabled'),
  samlEnabled: () => api.get<{ enabled: boolean; display_name: string }>('/auth/saml/enabled'),
  ldapLogin: async (username: string, password: string) =>
    // postNoRefresh for the same reason as login above: a 401 is "bad
    // credentials", not a dead session to refresh-then-redirect away.
    captureTokens(await api.postNoRefresh<TokenPair>('/auth/ldap/login', { username, password })),
  forgotPasswordEnabled: () => api.get<{ enabled: boolean }>('/auth/forgot-password/enabled'),
  forgotPassword: (email: string) => api.post<{ message: string }>('/auth/forgot-password', { email }),
  resetPassword: (token: string, password: string) => api.post<{ message: string }>('/auth/reset-password', { token, password }),
  // This browser signs in with a code that somebody approves elsewhere (on an
  // outpost). on_main: the code can be approved on the main server too.
  startPair: () =>
    api.postNoRefresh<{ pin: string; device_token: string; poll_after: number; on_main?: boolean }>('/auth/pair/code', { web: true }),
  /** null while nobody approved it; throws PAIR_EXPIRED when it is over. */
  pollPair: async (deviceToken: string): Promise<TokenPair | null> => {
    const r = await api.getWithBearer<TokenPair | { status: string }>('/auth/pair/poll', deviceToken);
    return 'access_token' in r ? captureTokens(r) : null;
  },
  // Native client device pairing.
  claimPair: (pin: string, device_name?: string) =>
    api.post<{ status: string; device_name: string }>('/auth/pair/claim', { pin, device_name }),
  // What the server knows about the device that requested a pending PIN, so
  // the confirmation screen can describe what is being authorised rather than
  // showing a bare six-digit number. Returns 404 for an unknown or spent code.
  pendingPair: (pin: string) =>
    api.get<{ ip?: string; user_agent?: string; requested_at?: string; outpost?: string }>(
      `/auth/pair/pending?pin=${encodeURIComponent(pin)}`
    )
};

// ── Email (admin) ─────────────────────────────────────────────────────────────

export const emailApi = {
  enabled: () => api.get<{ enabled: boolean }>('/email/enabled'),
  sendTest: (to: string) => api.post<{ message: string }>('/email/test', { to })
};

// ── Jobs / status ─────────────────────────────────────────────────────────────

export interface JobsStatus {
  scans: { library_id: string; library_name?: string }[];
  missing_art_count: number;
  unmatched_count: number;
}

export const jobsApi = {
  get: () => api.get<JobsStatus>('/jobs')
};

// ── Capabilities (public feature-flag feed) ───────────────────────────────────

export interface CapabilitiesFeatures {
  transcode: boolean;
  trickplay: boolean;
  subtitles_external: boolean;
  subtitles_ocr: boolean;
  oidc: boolean;
  ldap: boolean;
  device_pairing: boolean;
  plugins: boolean;
  backup: boolean;
  people_credits: boolean;
  photos: boolean;
  music: boolean;
  webhooks: boolean;
  notifications: boolean;
  /** A TMDB key is configured, so Discover and requests work. Whether the
   *  signed-in account may request is per user (requestsApi.quota). */
  requests: boolean;
  /** An enabled Radarr or Sonarr feeds the Upcoming calendar. Absent on
   *  older servers. */
  upcoming?: boolean;
  /** The Live TV subsystem is wired — not that any tuner exists. */
  live_tv: boolean;
  dvr: boolean;
  /** live_tv, and at least one enabled tuner. Absent on older servers. */
  live_tv_configured?: boolean;
  lyrics: boolean;
  intro_markers: boolean;
  chapters: boolean;
  web_downloads: boolean;
}

export interface CapabilitiesResponse {
  features: CapabilitiesFeatures;
  // Other fields exist (server, codecs, limits, discovery) but the UI
  // only consumes features today; type-import what we use, ignore the rest.
}

export const capabilitiesApi = {
  get: () => api.get<CapabilitiesResponse>('/system/capabilities')
};

// ── Admin Fix Match (unmatched items tray) ────────────────────────────────────

export interface UnmatchedItem {
  id: string;
  library_id: string;
  type: 'movie' | 'show';
  title: string;
  year?: number;
}

export interface UnmatchedListResponse {
  items: UnmatchedItem[];
  total: number;
}

export const unmatchedApi = {
  list: (libraryId?: string) => {
    const qs = libraryId ? `?library_id=${encodeURIComponent(libraryId)}` : '';
    return api.get<UnmatchedListResponse>(`/admin/items/unmatched${qs}`);
  }
};

// ── Admin Missing Art (poster-fix tray) ───────────────────────────────────────

export interface MissingArtItem {
  id: string;
  library_id: string;
  type: 'movie' | 'show';
  title: string;
  year?: number;
  tmdb_id?: number;
}

export interface MissingArtListResponse {
  items: MissingArtItem[];
  total: number;
}

export const missingArtApi = {
  list: () => api.get<MissingArtListResponse>('/admin/items/missing-art')
};

// ── Report a problem (user) + Library health (admin) ─────────────────────────

export type IssueKind = 'video' | 'audio' | 'subtitles' | 'wrong_match' | 'other';
export type IssueStatus = 'open' | 'resolved' | 'dismissed';

/** A problem report as its reporter sees it. */
export interface MediaIssue {
  id: string;
  item_id: string;
  file_id?: string;
  kind: IssueKind;
  note?: string;
  status: IssueStatus;
  created_at: string;
  resolved_at?: string;
  resolution_note?: string;
}

/** One row of the admin queue. file_name is the file's base name only. */
export interface AdminMediaIssue extends MediaIssue {
  library_id: string;
  item_type: string;
  item_title: string;
  item_year?: number;
  show_title?: string;
  season_number?: number;
  episode_number?: number;
  poster_path?: string;
  reporter_id: string;
  reporter_username: string;
  resolved_by_username?: string;
  file_name?: string;
}

export interface DamagedFile {
  file_id: string;
  item_id: string;
  library_id: string;
  item_type: string;
  title: string;
  year?: number;
  show_title?: string;
  season_number?: number;
  episode_number?: number;
  path_basename: string;
  integrity_detail?: string;
  checked_at?: string;
}

export interface LibraryHealth {
  open_issues: number;
  damaged_files: DamagedFile[];
  damaged_total: number;
  unmatched_count: number;
  missing_art_count: number;
}

export interface RegrabResult {
  service_id: string;
  service_name: string;
  service_kind: 'radarr' | 'sonarr';
  command: 'MoviesSearch' | 'SeriesSearch' | 'SeasonSearch' | 'EpisodeSearch';
  command_id: number;
  arr_id: number;
  title: string;
  blocklisted: boolean;
  blocklisted_release?: string;
  /** Movie / episode only: the *arr app still has a file, so its search
   *  only grabs an upgrade. */
  has_file?: boolean;
}

/** Converted (lower-quality) download qualities, best first. */
export type DownloadQualityId = '1080p_8mbps' | '720p_4mbps' | '720p_2mbps' | '480p_1mbps';
export type DownloadStatus = 'queued' | 'running' | 'ready' | 'failed' | 'expired';

export interface DownloadQuality {
  id: DownloadQualityId;
  label: string;
  bitrate_kbps: number;
  max_height: number;
  /** false = above the caller's streaming (or, remotely, internet) limit. */
  allowed: boolean;
}

export interface DownloadOptions {
  file_id: string;
  qualities: DownloadQuality[];
  bitrate_cap_kbps?: number;
}

export interface DownloadJob {
  id: string;
  item_id: string;
  file_id: string;
  title: string;
  item_type: string;
  quality: DownloadQualityId;
  quality_label: string;
  status: DownloadStatus;
  /** Encode progress, 0..1. */
  progress: number;
  error?: string;
  size_bytes?: number;
  created_at: string;
  completed_at?: string;
  expires_at?: string;
  /** Present when ready: /api/v1/downloads/{id}/file (pass through assetUrl). */
  file_url?: string;
}

export const downloadsApi = {
  /** The converted qualities for an item and which the caller may take. */
  options: (itemId: string, fileId?: string) =>
    api.get<DownloadOptions>(
      `/items/${encodeURIComponent(itemId)}/downloads${fileId ? `?file_id=${encodeURIComponent(fileId)}` : ''}`,
    ),
  /** Create (201) or return the existing (200) conversion job. 403
   *  QUALITY_ABOVE_LIMIT, 429 TOO_MANY_DOWNLOADS, 422 NOT_CONVERTIBLE. */
  create: (itemId: string, quality: DownloadQualityId, fileId?: string) =>
    api.post<DownloadJob>(`/items/${encodeURIComponent(itemId)}/downloads`, {
      quality,
      ...(fileId ? { file_id: fileId } : {}),
    }),
  get: (jobId: string) => api.get<DownloadJob>(`/downloads/${encodeURIComponent(jobId)}`),
  listMine: () => api.get<DownloadJob[]>('/users/me/downloads'),
  remove: (jobId: string) => api.del(`/downloads/${encodeURIComponent(jobId)}`),
};

// ── Optimized versions (admin "Optimize…") ───────────────────────────────────

export type OptimizeProfileId = 'mobile_720p' | 'tv_1080p' | 'original_compatible';
export type OptimizeStatus = 'queued' | 'running' | 'ready' | 'failed';

export interface OptimizeProfile {
  id: OptimizeProfileId;
  label: string;
  max_height: number;
  bitrate_kbps: number;
  /** The original-quality profile keeps the source resolution. */
  keep_resolution?: boolean;
}

/** A playable optimized version (item detail optimized_versions, and the
 *  play decision's optimized_version). */
export interface OptimizedVersion {
  id: string;
  /** The source file it was made from. */
  file_id: string;
  profile: OptimizeProfileId;
  label: string;
  container: string;
  video_codec: string;
  audio_codec: string;
  audio_channels: number;
  width?: number;
  height?: number;
  bitrate_kbps?: number;
  size_bytes?: number;
  duration_ms?: number;
  /** /media/optimized/{id} — pass through assetUrl. */
  stream_url: string;
  stream_token?: string;
}

/** One optimized version or the job producing it (admin list). */
export interface OptimizeJob {
  id: string;
  item_id: string;
  file_id: string;
  library_id?: string;
  title?: string;
  item_type?: string;
  show_title?: string;
  season_index?: number;
  episode_index?: number;
  profile: OptimizeProfileId;
  profile_label: string;
  status: OptimizeStatus;
  /** Encode progress, 0..1. */
  progress: number;
  error?: string;
  size_bytes?: number;
  width?: number;
  height?: number;
  bitrate_kbps?: number;
  duration_ms?: number;
  created_at: string;
  started_at?: string;
  completed_at?: string;
}

export interface OptimizeResult {
  profile: OptimizeProfileId;
  items: number;
  queued: number;
  existing: number;
  skipped: number;
  truncated?: boolean;
  skipped_items?: { item_id: string; reason: string }[];
}

export type OptimizeSelection =
  | { item_ids: string[] }
  | { library_id: string }
  | { collection_id: string };

export const optimizeApi = {
  profiles: () => api.get<OptimizeProfile[]>('/optimize/profiles'),
  /** Queue an optimized version of every video item the selection covers. */
  create: (selection: OptimizeSelection, profile: OptimizeProfileId) =>
    api.post<OptimizeResult>('/optimize', { ...selection, profile }),
  list: (params: { item_id?: string; library_id?: string; status?: OptimizeStatus; limit?: number; offset?: number } = {}) => {
    const qs = new URLSearchParams();
    for (const [k, v] of Object.entries(params)) {
      if (v !== undefined && v !== '') qs.set(k, String(v));
    }
    const q = qs.toString();
    return api.get<{ jobs: OptimizeJob[]; counts: Partial<Record<OptimizeStatus, number>> }>(`/optimize/jobs${q ? `?${q}` : ''}`);
  },
  /** Cancel a job or delete a finished version (same id space). */
  remove: (id: string) => api.del(`/optimize/jobs/${encodeURIComponent(id)}`),
};

export const issuesApi = {
  /** The caller's own reports on an item, newest first. */
  listMine: (itemId: string) => api.get<MediaIssue[]>(`/items/${encodeURIComponent(itemId)}/issues`),
  /** 409 ALREADY_REPORTED for a second open report of the same kind;
   *  429 TOO_MANY_OPEN_ISSUES past the per-user cap. */
  create: (itemId: string, body: { kind: IssueKind; note?: string; file_id?: string }) =>
    api.post<MediaIssue>(`/items/${encodeURIComponent(itemId)}/issues`, body),
  adminList: (params: { status?: IssueStatus | 'all'; limit?: number; offset?: number } = {}) => {
    const qs = new URLSearchParams();
    if (params.status) qs.set('status', params.status);
    if (params.limit != null) qs.set('limit', String(params.limit));
    if (params.offset != null) qs.set('offset', String(params.offset));
    const q = qs.toString();
    return api.get<{ items: AdminMediaIssue[]; total: number }>(`/admin/issues${q ? `?${q}` : ''}`);
  },
  /** Resolve or dismiss an open report; the reporter is notified. */
  close: (issueId: string, status: 'resolved' | 'dismissed', note?: string) =>
    api.patch<MediaIssue>(`/admin/issues/${encodeURIComponent(issueId)}`, note ? { status, note } : { status }),
  libraryHealth: (params: { limit?: number; offset?: number } = {}) => {
    const qs = new URLSearchParams();
    if (params.limit != null) qs.set('limit', String(params.limit));
    if (params.offset != null) qs.set('offset', String(params.offset));
    const q = qs.toString();
    return api.get<LibraryHealth>(`/admin/library-health${q ? `?${q}` : ''}`);
  },
  /** Ask Radarr/Sonarr to search the item again. 409 NOT_MANAGED when no
   *  instance manages it; 503 ARR_UNAVAILABLE when one can't be reached. */
  regrab: (itemId: string, blocklist: boolean) =>
    api.post<RegrabResult>(`/admin/items/${encodeURIComponent(itemId)}/regrab`, { blocklist }),
};

// ── Admin Maintenance (bulk one-shot operations) ──────────────────────────────

export interface ReprobeResult {
  files_cleared: number;
  libraries_queued: number;
}

export const maintenanceApi = {
  // Re-probes existing files to backfill technical metadata (frame_rate,
  // replaygain_*) that the old persist bug dropped to NULL. Clears file
  // hashes so the next scan can't fast-skip, then enqueues that scan.
  // Optional libraryId scopes it; omit for every library.
  reprobeMetadata: (libraryId?: string) => {
    const qs = libraryId ? `?library_id=${encodeURIComponent(libraryId)}` : '';
    return api.post<ReprobeResult>(`/maintenance/reprobe-metadata${qs}`);
  }
};

// ── Invites (admin) ───────────────────────────────────────────────────────────

export const inviteApi = {
  create: (email?: string) => api.post<{ invite_url: string; id: string }>('/invites', { email }),
  list: () => api.get<Array<{ id: string; email: string | null; expires_at: string; used_at: string | null; created_at: string }>>('/invites'),
  del: (id: string) => api.del(`/invites/${id}`),
  accept: (token: string, username: string, password: string) => api.post<{ message: string }>('/invites/accept', { token, username, password })
};

// ── Users (admin) ─────────────────────────────────────────────────────────────

export interface User {
  id: string;
  username: string;
  is_admin: boolean;
  created_at: string;
  // Per-user request auto-approval. Stored as set, but the server ignores
  // both while the user has a content-rating ceiling, and admins' own
  // requests are always approved regardless.
  auto_approve_movies: boolean;
  auto_approve_tv: boolean;
  // Content-rating ceiling, when the list includes it. Managed profiles'
  // ceilings are also available from profileApi.list().
  max_content_rating?: string | null;
  // False blocks the user's new requests (admins are never blocked). Older
  // servers omit it — treat absent as true.
  can_request?: boolean;
  // Per-window request limits; null = the server default applies, 0 =
  // unlimited.
  request_quota_movies?: number | null;
  request_quota_tv?: number | null;
  // Label restriction: never shown items carrying a blocked label; when
  // allowed_labels is non-empty, shown only items carrying one of them.
  // Older servers omit both — treat absent as [].
  blocked_labels?: string[];
  allowed_labels?: string[];
  // The user signs in with a second factor (admins can reset it). Older
  // servers omit it.
  totp_enabled?: boolean;
}

/** Body and response of PUT /users/{id}/label-restrictions. An omitted list
 *  keeps its stored value; [] clears it. */
export interface LabelRestrictions {
  blocked_labels?: string[];
  allowed_labels?: string[];
}

/** Body of PUT /users/{id}/request-permissions. Every field is optional (at
 *  least one required); an omitted field keeps its stored value. A quota of
 *  null resets it to the server default, 0 is unlimited. */
export interface RequestPermissions {
  auto_approve_movies?: boolean;
  auto_approve_tv?: boolean;
  can_request?: boolean;
  quota_movies?: number | null;
  quota_tv?: number | null;
}

export interface SwitchableUser {
  id: string;
  username: string;
  is_admin: boolean;
  has_pin: boolean;
}

export const userApi = {
  list: () => api.requestList<User>('/users'),
  create: (username: string, password: string, email?: string) =>
    api.post<{ id: string; username: string }>('/auth/register', { username, password, email }),
  del: (id: string) => api.del(`/users/${id}`),
  resetPassword: (id: string, password: string) =>
    api.put<void>(`/users/${id}/password`, { password }),
  setAdmin: (id: string, isAdmin: boolean) =>
    api.patch<void>(`/users/${id}`, { is_admin: isAdmin }),
  /** Change the signed-in user's own password. Ends their other sign-ins;
   *  signed_out is true when this one ended too (a pre-session-id token). */
  changePassword: (currentPassword: string, newPassword: string) =>
    api.put<{ other_sessions_revoked: number; signed_out: boolean }>('/users/me/password', {
      current_password: currentPassword,
      new_password: newPassword,
    }),
  listSwitchable: () =>
    api.get<SwitchableUser[]>('/users/switchable'),
  pinSwitch: async (userId: string, pin: string) =>
    captureTokens(await api.post<TokenPair>('/auth/pin-switch', { user_id: userId, pin })),
  getPreferences: () =>
    api.get<UserPreferences>('/users/me/preferences'),
  /** "Download my data": a ZIP of everything the server keeps about the
   *  signed-in user. */
  exportMyData: () => api.fetchFile('POST', '/users/me/export', 'onscreen-data.zip'),
  /** Admin: the same archive for another user (a data request). */
  exportUserData: (userId: string) => api.fetchFile('POST', `/users/${userId}/export`, 'onscreen-data.zip'),
  setPreferences: (prefs: UserPreferences) =>
    api.put<void>('/users/me/preferences', prefs),
  /** The interface language saved on the account ("en" | "es" | "zh-Hans");
   *  null clears it so each device follows its own language. */
  setUILanguage: (lang: string | null) =>
    api.put<void>('/users/me/ui-language', { ui_language: lang }),
  /** The viewer's own playback quality limits, applied by the server on
   *  every device (see QualityProfileUpdate). */
  setQualityProfile: (p: QualityProfileUpdate) =>
    api.put<void>('/users/me/quality-profile', p),
  // Full ordered hub layout; empty array resets to the default layout.
  setHubLayout: (rows: HubRowPref[]) =>
    api.put<void>('/users/me/hub-layout', { rows }),
  setContentRating: (userId: string, maxContentRating: string | null) =>
    api.put<void>(`/users/${userId}/content-rating`, { max_content_rating: maxContentRating }),
  /** Blocked / allowed labels for the user and its managed profiles; signs
   *  them out so the change applies at once. Returns the stored lists. */
  setLabelRestrictions: (userId: string, r: LabelRestrictions) =>
    api.put<Required<LabelRestrictions>>(`/users/${userId}/label-restrictions`, r),
  getLibraries: (userId: string) =>
    api.get<UserLibraryAccess[]>(`/users/${userId}/libraries`),
  setLibraries: (userId: string, libraryIds: string[]) =>
    api.put<void>(`/users/${userId}/libraries`, { library_ids: libraryIds }),
  getWatchLimit: (userId: string) =>
    api.get<WatchLimitInfo>(`/users/${userId}/watch-limit`),
  setWatchLimit: (userId: string, policy: WatchLimitPolicy) =>
    api.put<void>(`/users/${userId}/watch-limit`, policy),
  /** Admin-enforced streaming caps for the target user (null = no cap). */
  getStreamingLimits: (userId: string) =>
    api.get<StreamingLimits>(`/users/${userId}/streaming-limits`),
  setStreamingLimits: (userId: string, limits: StreamingLimits) =>
    api.put<void>(`/users/${userId}/streaming-limits`, limits),
  /** Signed-in devices: the caller's own sign-ins (current one flagged). */
  listMySessions: () =>
    api.get<SignedInSession[]>('/users/me/sessions'),
  /** Sign one of the caller's other devices out. */
  revokeMySession: (sessionId: string) =>
    api.del(`/users/me/sessions/${sessionId}`),
  /** Sign out everywhere except this device. */
  revokeMyOtherSessions: () =>
    api.del('/users/me/sessions'),
  /** Admin: a user's signed-in devices. */
  listSessions: (userId: string) =>
    api.get<SignedInSession[]>(`/users/${userId}/sessions`),
  /** Admin: sign one of a user's devices out. */
  revokeSession: (userId: string, sessionId: string) =>
    api.del(`/users/${userId}/sessions/${sessionId}`),
  /** Admin: sign a user out on every device. */
  revokeAllSessions: (userId: string) =>
    api.del(`/users/${userId}/sessions`),
  /** Admin: turn another user's two-factor off (and sign them out on every
   *  device), so they can sign in with their password alone. Takes the
   *  ACTING admin's current password, plus their own 2FA code when they
   *  have 2FA on. */
  resetTwoFactor: (userId: string, password: string, totpCode: string) =>
    api.post<{ was_enabled: boolean; sessions_revoked: number }>(`/users/${userId}/totp/reset`, {
      password,
      totp_code: totpCode,
    }),
  /** Whether the target user's movie / TV requests skip the admin queue. */
  setRequestPermissions: (userId: string, perms: RequestPermissions) =>
    api.put<void>(`/users/${userId}/request-permissions`, perms),
  /** The caller's own watch policy + today's usage + whether playback is
   *  allowed right now. Used by the player to pre-check before starting a
   *  stream so a restricted child is blocked before any content plays. */
  getMyWatchLimit: () =>
    api.get<WatchLimitInfo>('/users/me/watch-limit')
};

/** A user's parental watch policy plus today's usage and current allowed
 *  state. All three limit fields are null when unrestricted; the window
 *  bounds are minutes from local midnight in [0,1440) and are set or cleared
 *  together. remaining_minutes is present only when a daily cap is set. */
export interface StreamingLimits {
  max_concurrent_streams: number | null;
  max_stream_bitrate_kbps: number | null;
  /** Internet-only bitrate cap; omitted on PUT = keep the stored value. */
  max_remote_stream_bitrate_kbps?: number | null;
}

/** One sign-in (refresh session) on the signed-in devices list. */
// ── Personal API keys ─────────────────────────────────────────────────────────

/** A personal API key as listed. The key itself is shown once, at creation;
 *  `prefix` is its first characters, enough to tell keys apart. */
export interface ApiKey {
  id: string;
  name: string;
  prefix: string;
  /** 'read_only' keys can only make GET requests. */
  scope: 'full' | 'read_only';
  created_at: string;
  /** Approximate (written at most every few minutes); null = never used. */
  last_used_at: string | null;
  expires_at: string | null;
  expired: boolean;
  /** Owner, on the admin list only. */
  user_id?: string;
  username?: string;
}

/** The creation response: the row plus the full key, shown this once. */
export interface CreatedApiKey extends ApiKey {
  key: string;
}

export const apiKeyApi = {
  listMine: () => api.get<ApiKey[]>('/users/me/api-keys'),
  create: (name: string, scope: ApiKey['scope'], expiresAt?: string | null) =>
    api.post<CreatedApiKey>('/users/me/api-keys', {
      name,
      scope,
      ...(expiresAt ? { expires_at: expiresAt } : {}),
    }),
  revoke: (id: string) => api.del(`/users/me/api-keys/${id}`),
  /** Admin: every user's keys. */
  adminList: () => api.get<ApiKey[]>('/admin/api-keys'),
  /** Admin: revoke any user's key. */
  adminRevoke: (id: string) => api.del(`/admin/api-keys/${id}`),
};

// ── Ebook reading position ────────────────────────────────────────────────────

/** Where the user is in an ebook, synced across their devices. `locator` is
 *  an EPUB CFI or a page number; `progression` runs 0–1 through the book. */
export interface ReadingProgress {
  locator: string;
  progression: number;
  /** The device the position was saved on. */
  device_name?: string;
  /** When the position was reached (the saving client's clock). */
  updated_at: string;
  /** PUT only: false when the server kept a newer position (returned here). */
  applied?: boolean;
}

export interface ReadingProgressSave {
  locator: string;
  progression: number;
  device_name?: string;
  updated_at?: string;
}

export const readingProgressApi = {
  /** null when nothing is saved for the book. */
  get: (itemId: string) => api.get<ReadingProgress | null>(`/items/${itemId}/reading-progress`),
  save: (itemId: string, p: ReadingProgressSave) =>
    api.put<ReadingProgress>(`/items/${itemId}/reading-progress`, p),
  /** Fire-and-forget save that survives the page closing. */
  beacon: (itemId: string, p: ReadingProgressSave) =>
    apiBeacon('PUT', `/items/${itemId}/reading-progress`, p),
};

// ── Automatic subtitle download (admin) ───────────────────────────────────────

export type HearingImpairedPref = 'prefer' | 'avoid' | 'any';

export interface SubtitleAutoSettings {
  enabled: boolean;
  /** Comma-separated language codes, e.g. "en,es". */
  languages: string;
  /** Always true: a language the file already has is never downloaded. */
  only_missing: boolean;
  prefer_hash_match: boolean;
  hearing_impaired: HearingImpairedPref;
  /** Read-only: whether OpenSubtitles is set up (nothing runs without it). */
  provider_configured: boolean;
}

/** A library's override; null fields follow the server-wide setting. */
export interface LibrarySubtitleAuto {
  library_id: string;
  enabled: boolean | null;
  languages: string | null;
}

export const subtitleAutoApi = {
  get: () => api.get<SubtitleAutoSettings>('/settings/subtitle-auto-download'),
  update: (s: Partial<Omit<SubtitleAutoSettings, 'only_missing' | 'provider_configured'>>) =>
    api.put<SubtitleAutoSettings>('/settings/subtitle-auto-download', s),
  getLibrary: (libraryId: string) =>
    api.get<LibrarySubtitleAuto>(`/libraries/${libraryId}/subtitle-auto-download`),
  updateLibrary: (libraryId: string, o: { enabled: boolean | null; languages: string | null }) =>
    api.put<LibrarySubtitleAuto>(`/libraries/${libraryId}/subtitle-auto-download`, o),
};

export interface SignedInSession {
  id: string;
  /** "Chrome on Windows", "Roku", … — empty for sign-ins made before devices
   *  were named, until their next renewal. */
  client_name: string;
  platform?: string;
  ip_address?: string;
  created_at: string;
  /** Approximate: sign-in or latest token renewal (about hourly in use). */
  last_seen_at: string;
  /** The sign-in this browser is using. */
  current: boolean;
}

export interface WatchLimitInfo {
  daily_limit_minutes: number | null;
  allowed_start_minute: number | null;
  allowed_end_minute: number | null;
  used_minutes_today: number;
  remaining_minutes?: number;
  allowed: boolean;
  reason?: string;
}

/** The settable parental policy. null on a field clears that limit; the two
 *  window bounds must be set or cleared together. */
export interface WatchLimitPolicy {
  daily_limit_minutes: number | null;
  allowed_start_minute: number | null;
  allowed_end_minute: number | null;
}

/** Per-user external-scrobble status. Credentials are never returned by the
 *  server — only what's linked. *_available says whether the admin has set
 *  the service up at all; the Last.fm / Trakt fields are absent from servers
 *  that predate them. */
export interface ScrobbleStatus {
  listenbrainz_linked: boolean;
  listenbrainz_enabled: boolean;
  lastfm_available?: boolean;
  lastfm_linked?: boolean;
  lastfm_username?: string;
  trakt_available?: boolean;
  trakt_linked?: boolean;
  trakt_username?: string;
}

/** Where a Last.fm / Trakt link stands after a complete call. */
export type ScrobbleLinkStatus = 'pending' | 'slow_down' | 'linked' | 'expired' | 'denied';

export interface ScrobbleLinkResult {
  status: ScrobbleLinkStatus;
  username?: string;
}

/** Last.fm link: the user approves OnScreen at auth_url, then the page polls
 *  complete with the sealed pending handle. */
export interface LastFMLinkStart {
  auth_url: string;
  pending: string;
}

/** Trakt link (device code): the user enters user_code at verification_url,
 *  and the page polls complete every interval seconds for expires_in. */
export interface TraktLinkStart {
  user_code: string;
  verification_url: string;
  expires_in: number;
  interval: number;
  pending: string;
}

export const scrobbleApi = {
  status: () => api.get<ScrobbleStatus>('/users/me/scrobble'),
  /** Link or update the ListenBrainz token. An empty token unlinks. */
  setListenBrainz: (token: string, enabled: boolean) =>
    api.put<void>('/users/me/scrobble/listenbrainz', { token, enabled }),
  startLastFM: () => api.post<LastFMLinkStart>('/users/me/scrobble/lastfm/link', {}),
  completeLastFM: (pending: string) =>
    api.post<ScrobbleLinkResult>('/users/me/scrobble/lastfm/link/complete', { pending }),
  unlinkLastFM: () => api.delete('/users/me/scrobble/lastfm'),
  startTrakt: () => api.post<TraktLinkStart>('/users/me/scrobble/trakt/link', {}),
  completeTrakt: (pending: string) =>
    api.post<ScrobbleLinkResult>('/users/me/scrobble/trakt/link/complete', { pending }),
  unlinkTrakt: () => api.delete('/users/me/scrobble/trakt')
};

export interface UserLibraryAccess {
  library_id: string;
  name: string;
  type: string;
  enabled: boolean;
}

export interface UserPreferences {
  preferred_audio_lang: string | null;
  preferred_subtitle_lang: string | null;
  max_content_rating: string | null;
  // When true, auto-select only forced subtitles in the preferred language
  // (show foreign-dialogue captions, not full subtitles). Returned by the
  // server's preferences response. Since migration 00066 it is derived:
  // subtitle_mode !== 'always'.
  forced_subtitles_only?: boolean;
  // When the preferred subtitle language comes on by itself: 'always',
  // 'forced' (forced tracks only) or 'foreign' (forced while the audio is in
  // that language, the full track when it isn't). Absent from older servers.
  subtitle_mode?: 'always' | 'forced' | 'foreign';
  // Optional on the wire: server returns it always, but the
  // setPreferences PUT body can omit it (server treats absent as
  // "leave unchanged" via SQL COALESCE).
  episode_use_show_poster?: boolean;
  // Whether the account signs in with an OnScreen password (false for SSO /
  // LDAP-only accounts and managed profiles): the Account page offers
  // "Change password" only when there's one to change. Absent before v2.6.
  has_password?: boolean;
  // Hub row customization — absent until the user customizes.
  hub_layout?: HubRowPref[];
  // The quality profile (PUT /users/me/quality-profile). null = no limit.
  max_video_bitrate_kbps?: number | null;
  max_audio_bitrate_kbps?: number | null;
  max_video_height?: number | null;
  preferred_video_codec?: string | null;
  /** The interface language the user chose; null = follow each device's
   *  language. Absent before v3. Set with userApi.setUILanguage. */
  ui_language?: string | null;
}

/** PUT /users/me/quality-profile. Replaces the whole profile: a null clears
 *  that limit, so forced_subtitles_only must be echoed from a fresh read. */
export interface QualityProfileUpdate {
  max_video_bitrate_kbps: number | null;
  max_audio_bitrate_kbps: number | null;
  max_video_height: number | null;
  preferred_video_codec: string | null;
  forced_subtitles_only: boolean;
  /** Wins over forced_subtitles_only when sent (servers with migration 00066). */
  subtitle_mode?: 'always' | 'forced' | 'foreign';
}

// One entry of the per-user hub layout. key: "continue_tv",
// "continue_movies", "continue_other", "next_up", "plan_to_watch",
// "trending", "libraries", "library:<uuid>" or "collection:<uuid>". Hub rows not present in the
// saved layout render enabled, after the configured rows — so new libraries
// appear without re-saving. Exception: a saved layout that predates
// next_up / plan_to_watch comes back from GET /users/me/preferences with
// those two inserted (enabled) right after the continue_* rows.
export interface HubRowPref {
  key: string;
  enabled: boolean;
}

// ── Libraries ─────────────────────────────────────────────────────────────────

export interface Library {
  id: string;
  name: string;
  type: 'movie' | 'show' | 'music' | 'photo' | 'dvr' | 'audiobook' | 'podcast' | 'home_video' | 'book' | 'anime' | 'cartoons';
  scan_paths: string[];
  agent: string;
  language: string;
  scan_interval_minutes?: number;
  // Visibility flag (v2.1+). false = public (every authenticated user
  // can see it); true = private (requires an explicit grant in the
  // library_access table). Admins bypass this check entirely.
  is_private: boolean;
  // When true, every newly-created user (invite, OIDC/SAML/LDAP JIT
  // auto-create) is automatically granted access. Only meaningful on
  // private libraries — the settings UI hides the toggle for public
  // libraries since the grant is a no-op.
  auto_grant_new_users: boolean;
  // Automatic seek-bar thumbnail (trickplay) generation after scans and in
  // the nightly backfill. Optional: servers before v2.5 don't send it.
  trickplay_enabled?: boolean;
  // Import movie.nfo <set> (and <tag>) groupings as manual collections.
  // Optional: servers before v2.6 don't send it.
  nfo_collections?: NFOCollectionsMode;
  // The order the library's shows are numbered in unless a show sets its
  // own. Optional: servers before v2.6 don't send it (aired).
  episode_order?: EpisodeOrder;
  // Write Kodi-compatible NFO files next to the media. Optional: servers
  // before v2.6 don't send it (off).
  save_nfo?: boolean;
  /** Set on a library that a linked server shares: only its name can change. */
  linked?: LinkedInfo;
  created_at: string;
  updated_at: string;
}

/** What a library imports from movie.nfo files as collections. */
export type NFOCollectionsMode = 'off' | 'sets' | 'sets_and_tags';

/** The order a show's episode files are numbered in. */
export type EpisodeOrder = 'aired' | 'dvd' | 'absolute';

// Per-library seek-bar thumbnail progress (admin). pending = not generated
// yet, including the item generating right now; failed includes items with
// no usable file.
export interface LibraryTrickplayStatus {
  enabled: boolean;
  total: number;
  done: number;
  pending: number;
  failed: number;
}

export const libraryApi = {
  trickplayStatus: (id: string) =>
    api.get<LibraryTrickplayStatus>(`/libraries/${id}/trickplay/status`),
  // Queues every item still missing thumbnails; resolves with how many were
  // newly queued (0 when everything is already done or in the queue).
  generateTrickplay: (id: string, includeFailed = false) =>
    api.post<{ status: 'queued'; queued: number }>(
      `/libraries/${id}/trickplay/generate${includeFailed ? '?include_failed=true' : ''}`
    ),
  list: () => api.get<Library[]>('/libraries'),
  get: (id: string) => api.get<Library>(`/libraries/${id}`),
  create: (body: Partial<Library>) => api.post<Library>('/libraries', body),
  update: (id: string, body: Partial<Library>) => api.patch<Library>(`/libraries/${id}`, body),
  del: (id: string) => api.del(`/libraries/${id}`),
  scan: (id: string) => api.post(`/libraries/${id}/scan`),
  detectIntros: (id: string) => api.post(`/libraries/${id}/detect-intros`)
};

// ── Media Items ───────────────────────────────────────────────────────────────

// MediaItem is the lightweight representation returned by the library
// items list endpoint. The watch page uses ItemDetail (with files +
// streams) instead of this shape.
export interface MediaItem {
  id: string;
  title: string;
  type: string;
  year?: number;
  summary?: string;
  rating?: number;
  duration_ms?: number;
  genres?: string[];
  poster_path?: string;
  // Foreign-language title for movies; author for audiobooks (the
  // scanner stashes the parsed audiobook author here in v2.0 to avoid
  // a migration just for one column). Surfaced in the library grid
  // when the item is an audiobook.
  original_title?: string;
  // Date taken / released. EXIF DateTimeOriginal for photos, file
  // mtime for home videos, TMDB release date for movies/episodes.
  // Drives the date-grouped grid on home video and photo libraries.
  taken_at?: string;
  created_at: string;
  updated_at: string;
  // Child rows listed via `type` (an album on the albums index) carry their
  // parent — the album's artist. Absent on top-level rows.
  parent_id?: string;
  parent_title?: string;
  // The caller's watch state (movies, episodes, videos). Absent = unwatched.
  watch_state?: 'watched' | 'in_progress' | 'unwatched';
  view_offset_ms?: number;
  // Shows only: episodes in total and episodes the caller hasn't watched.
  leaf_count?: number;
  unwatched_count?: number;
}

// 'artist' orders by the parent's title — the artist, for albums.
export type SortField = 'title' | 'year' | 'rating' | 'created_at' | 'taken_at' | 'artist';

export interface PhotoEXIF {
  taken_at?: string;
  camera_make?: string;
  camera_model?: string;
  lens_model?: string;
  focal_length_mm?: number;
  aperture?: number;
  shutter_speed?: string;
  iso?: number;
  flash?: boolean;
  orientation?: number;
  width?: number;
  height?: number;
  gps_lat?: number;
  gps_lon?: number;
  gps_alt?: number;
}

export interface ListItemsParams {
  sort?: SortField;
  sort_dir?: 'asc' | 'desc';
  genre?: string;
  year_min?: number;
  year_max?: number;
  rating_min?: number;
  // Override the library's default root item type. Lets a music library
  // page list music_video items alongside its artists, a podcast library
  // list episodes, etc. Validated server-side against an allow-list per
  // library type.
  type?: string;
  // Narrow by the caller's watch state (server-side; total stays exact).
  // Videos: watched = finished or marked played; in_progress = started,
  // not finished; unwatched = never started (or marked unplayed since).
  // Shows/seasons: watched = every episode watched; in_progress = some
  // episode watched or started, not all; unwatched = nothing started.
  watch?: WatchFilter;
}

export type WatchFilter = 'unwatched' | 'in_progress' | 'watched';

// One entry of a library listing's A-Z jump index
// (GET /libraries/{id}/items/letters): a first letter of the sort titles
// ("#" for anything but A-Z), how many items start with it, and the
// 0-based offset of the first one in /items for the same parameters.
// Letters come in listing order (Z first when sort_dir=desc).
export interface ItemLetter {
  letter: string;
  count: number;
  offset: number;
}

// Where an item sits in a library listing
// (GET /libraries/{id}/items/position): its 0-based row in /items for the
// same parameters, and that listing's total.
export interface ItemPosition {
  offset: number;
  total: number;
}

// ── Settings ──────────────────────────────────────────────────────────────────

export interface OpenSubtitlesSettings {
  api_key: string;
  username: string;
  password: string; // "****" if set, "" if empty
  languages: string;
  enabled: boolean;
}

export interface OIDCSettings {
  enabled: boolean;
  display_name: string;
  issuer_url: string;
  client_id: string;
  client_secret: string; // "****" if set, "" if empty
  scopes: string;
  username_claim: string;
  groups_claim: string;
  admin_group: string;
}

export interface LDAPSettings {
  enabled: boolean;
  display_name: string;
  host: string;
  start_tls: boolean;
  use_ldaps: boolean;
  skip_tls_verify: boolean;
  bind_dn: string;
  bind_password: string; // "****" if set, "" if empty
  user_search_base: string;
  user_filter: string;
  username_attr: string;
  email_attr: string;
  admin_group_dn: string;
}

export interface SAMLSettings {
  enabled: boolean;
  display_name: string;
  idp_metadata_url: string;
  entity_id: string;
  sp_certificate_pem: string;
  sp_private_key_pem: string; // "****" if set, "" if empty
  email_attribute: string;
  username_attribute: string;
  groups_attribute: string;
  admin_group: string;
}

export interface SMTPSettings {
  enabled: boolean;
  host: string;
  port: number;
  username: string;
  password: string; // "****" if set, "" if empty
  from: string;
}

export interface OTelSettings {
  enabled: boolean;
  endpoint: string;          // OTLP/gRPC URL, e.g. http://localhost:4317
  sample_ratio: number;      // 0.0–1.0
  deployment_env: string;    // tagged on every span; e.g. "production"
}

export interface StorageSettings {
  enabled: boolean;
  backend: string;           // "local" | "s3"
  endpoint: string;          // S3 host, no scheme (e.g. s3.us-west-2.amazonaws.com)
  region: string;
  bucket: string;
  access_key: string;
  secret_key: string;        // "****" if set, "" if empty
  use_ssl: boolean;
  media_root: string;        // local path prefix stripped to form the object key
  path_prefix: string;       // prefix inside the bucket
  cdn_base_url: string;      // optional CDN origin for signed URLs
  path_mappings: Record<string, string>; // local backend: from→to prefix remap (multi-site DR)
  unreadable?: boolean;      // stored, but not with the server's SECRET_KEY: the rest looks empty. Sent back: see settingsApi.update
}

export interface StorageTestResult {
  ok: boolean;
  error?: string;
}

// Cluster-wide server toggles that used to be env-only. Restart-required.
// ABR fields live in TranscodeConfig (Settings ▸ Transcode), not here.
export interface SystemSettings {
  server_name: string;
  retain_months: number;
  tmdb_rate_limit: number;
  public_asset_cache: boolean;
  static_abr_enabled: boolean;
  missing_file_grace_minutes: number;
  scan_file_concurrency: number;
  scan_library_concurrency: number;
  discovery_enabled: boolean;
  discovery_port: number;
  // Household IANA time zone the parental watch limits run on; "" = unset
  // (the server's own zone, time_zone_default). Applies without a restart.
  // Optional so a save without it keeps the stored zone.
  time_zone?: string;
  // Read-only: the zone used while time_zone is unset ("" = it has no name).
  time_zone_default?: string;
}

export interface TLSStatus {
  configured: boolean;
  source: 'env-file' | 'uploaded' | 'none';
  subject?: string;
  not_after?: string;
  unreadable?: boolean; // one is stored, but not with the server's SECRET_KEY
}

export interface NodeSettings {
  node_id: string;
  is_current: boolean;
  listen_addr: string;
  metrics_addr: string;
  worker_health_addr: string;
  cache_path: string;
  static_abr_root: string;
  site_id: string;
  transcode_qsv_decode: boolean;
  disable_embedded_worker: boolean;
}

export interface NodeSummary {
  node_id: string;
  updated_at: string;
}

export interface NodeList {
  current_node_id: string;
  nodes: NodeSummary[];
}

export interface GeneralSettings {
  base_url: string;            // public URL — used for OAuth redirects, LAN discovery
  log_level: string;           // debug | info | warn | error
  cors_allowed_origins: string[];
}

/** Auto-approve defaults stamped onto new full accounts (register, invite,
 *  SSO/LDAP provisioning). Changing them never touches existing users, and
 *  managed household profiles always start with both off. */
export interface RequestSettings {
  default_auto_approve_movies: boolean;
  default_auto_approve_tv: boolean;
  // Live server-wide request quotas for users without their own: requests
  // per quota_window_days-day window, 0 = unlimited. Past the limit a request
  // still goes through but waits for an admin. Admins are exempt.
  quota_movies?: number;
  quota_tv?: number;
  quota_window_days?: number;
}

export interface ExternalRatings {
  imdb_id: string;
  imdb_rating?: number; // 0-10
  imdb_votes?: number;
  rotten_tomatoes?: number; // critics' Tomatometer, 0-100
  metacritic?: number; // 0-100
}

export interface ServerSettings {
  tmdb_api_key: string;
  tvdb_api_key: string;
  /** OMDb key for IMDb / Rotten Tomatoes / Metacritic scores. */
  omdb_api_key?: string;
  /** fanart.tv key for clear logos, banners and disc art. */
  fanarttv_api_key?: string;
  /** OMDb lookups the key allows a day (1000 for a free key). */
  omdb_daily_limit?: number;
  arr_api_key: string;
  arr_webhook_url: string;
  arr_path_mappings?: Record<string, string>;
  transcode_encoders: string;
  web_downloads_enabled: boolean;
  opensubtitles: OpenSubtitlesSettings;
  lastfm: LastFMAppSettings;
  trakt: TraktAppSettings;
  oidc: OIDCSettings;
  ldap: LDAPSettings;
  saml: SAMLSettings;
  smtp: SMTPSettings;
  otel: OTelSettings;
  general: GeneralSettings;
  requests: RequestSettings;
  /** Stored, but not with the SECRET_KEY the server has now: "tmdb_api_key",
   *  "oidc", "storage"… They look empty above. */
  unreadable?: string[];
}

/** The Last.fm API account users' Last.fm scrobbling runs under. The key is
 *  shown; the secret comes back as "****" when set, and sending "****" back
 *  keeps it. */
export interface LastFMAppSettings {
  api_key: string;
  shared_secret: string;
}

/** The Trakt API application users' Trakt scrobbling runs under. Same
 *  masking as LastFMAppSettings. */
export interface TraktAppSettings {
  client_id: string;
  client_secret: string;
}

export interface OpenSubtitlesUpdate {
  api_key?: string;
  username?: string;
  password?: string;
  languages?: string;
  enabled?: boolean;
}

export interface EncoderEntry {
  encoder: string;
  label: string;
}

export interface EncoderInfo {
  detected: EncoderEntry[];
  current: string;
}

export interface WorkerInfo {
  id: string;
  addr: string;
  capabilities: string[];
  max_sessions: number;
  active_sessions: number;
  registered_at: string;
}

export interface WorkerSlotConfig {
  addr: string;
  name: string;
  encoder: string;
  max_sessions?: number;
}

export interface FleetConfig {
  embedded_enabled: boolean;
  embedded_encoder: string;
  /** Cap on embedded concurrent sessions; omit/0 = TRANSCODE_MAX_SESSIONS default. */
  embedded_max_sessions?: number;
  workers: WorkerSlotConfig[];
}

export interface FleetWorkerStatus {
  id: string;
  addr: string;
  name: string;
  encoder: string;
  online: boolean;
  active_sessions: number;
  max_sessions: number;
  /** Cost-weighted utilization 0–100 (a 4K stream reads far higher than a 480p one). */
  load_percent: number;
  /** Node has a GPU HDR→SDR tonemap path; the dispatcher routes HDR jobs here first. */
  gpu_tonemap: boolean;
  capabilities: string[];
  /** Per-worker encoder→label map (e.g. "h264_nvenc"→"NVIDIA GeForce RTX 4080 Laptop GPU").
   *  The Device dropdown for each worker row reads this rather than the host's merged
   *  encoder list so options match what THIS worker actually has. */
  encoder_labels?: Record<string, string>;
}

export interface FleetStatus {
  embedded_enabled: boolean;
  embedded_disabled_by_env: boolean;
  embedded_encoder: string;
  embedded_online: boolean;
  embedded_active_sessions: number;
  embedded_max_sessions: number;
  /** Cost-weighted utilization 0–100 of the embedded worker. */
  embedded_load_percent: number;
  /** Embedded worker has a GPU HDR→SDR tonemap path. */
  embedded_gpu_tonemap: boolean;
  embedded_capabilities: string[];
  workers: FleetWorkerStatus[];
  /** This server's LAN IPv4, for showing worker-reachable connection URLs. "" if undetected. */
  server_lan_ip: string;
}

export interface TranscodeConfig {
  nvenc_preset: string;
  nvenc_tune: string;
  nvenc_rc: string;
  maxrate_ratio: number;
  max_bitrate_kbps: number;
  max_width: number;
  max_height: number;
  // Adaptive-bitrate HLS ladder. Server backfills nil ptr fields with the
  // env-effective default before responding, so these are always present on GET.
  abr: boolean;
  abr_max_height: number;        // 0 = no hard ceiling
  abr_auto_max_height: number;   // soft ceiling for AUTO playback
  // Internet streaming limit (kbps) for clients outside the home network;
  // 0 / absent = unlimited. Read live, no restart.
  remote_max_bitrate_kbps?: number;
  /** Extra CIDRs treated as the home network (besides private / Tailscale). */
  local_networks?: string[];
}

// DVR post-processing settings (Settings ▸ Live TV). Everything defaults to
// off. The script / comskip fields are read-only: those executables are set
// only through the server's environment, never through the API.
export interface DVRSettings {
  remux: boolean;
  remux_container: 'mkv' | 'mp4';
  transcode: boolean;
  transcode_codec: 'h264' | 'hevc';
  transcode_quality: 'high' | 'balanced' | 'small';
  delete_original: boolean;
  commercials: 'off' | 'mark' | 'cut';
  readonly script_configured?: boolean;
  readonly script_path?: string;
  readonly comskip_configured?: boolean;
  readonly commercial_detector?: 'comskip' | 'builtin';
}

export interface WorkerCredentials {
  database_url: string;
  valkey_url: string;
  secret_key: string;
}

export const settingsApi = {
  get: () => api.get<ServerSettings>('/settings'),
  /** `unreadable`: the list this page got from get(). If it is no longer right,
   *  the page shows something else than what is stored, and the server refuses
   *  (409 SETTINGS_CHANGED) instead of overwriting it. forget_unreadable clears
   *  entries of that list; saving them empty doesn't. */
  update: (body: Partial<ServerSettings> & { forget_unreadable?: string[] }) => api.patch<void>('/settings', body),
  getEncoders: () => api.get<EncoderInfo>('/settings/encoders'),
  getWorkers: () => api.get<WorkerInfo[]>('/settings/workers'),
  getFleet: () => api.get<FleetStatus>('/settings/fleet'),
  updateFleet: (body: FleetConfig) => api.put<void>('/settings/fleet', body),
  revealWorkerCredentials: (password: string, totpCode: string) =>
    api.post<WorkerCredentials>('/settings/worker-credentials', { password, totp_code: totpCode }),
  getDVR: () => api.get<DVRSettings>('/settings/dvr'),
  updateDVR: (body: DVRSettings) => api.put<void>('/settings/dvr', body),
  getTranscodeConfig: () => api.get<TranscodeConfig>('/settings/transcode-config'),
  updateTranscodeConfig: (body: TranscodeConfig) => api.put<void>('/settings/transcode-config', body),
  testEmail: (to: string) => api.post<{ message: string }>('/email/test', { to }),
  getStorage: () => api.get<StorageSettings>('/settings/storage'),
  updateStorage: (body: StorageSettings) => api.put<void>('/settings/storage', body),
  testStorage: (body: StorageSettings) => api.post<StorageTestResult>('/settings/storage/test', body),
  getSystem: () => api.get<SystemSettings>('/settings/system'),
  updateSystem: (body: SystemSettings) => api.put<void>('/settings/system', body),

  getTLS: () => api.get<TLSStatus>('/settings/tls'),
  updateTLS: (body: { cert_pem: string; key_pem: string }) => api.put<void>('/settings/tls', body),

  getNodes: () => api.get<NodeList>('/settings/nodes'),
  getNode: (nodeID: string) => api.get<NodeSettings>(`/settings/node/${encodeURIComponent(nodeID)}`),
  updateNode: (nodeID: string, body: NodeSettings) => api.put<void>(`/settings/node/${encodeURIComponent(nodeID)}`, body),
  deleteNode: (nodeID: string) => api.delete(`/settings/node/${encodeURIComponent(nodeID)}`),
  getRemoteAccess: () => api.get<RemoteAccess>('/settings/remote-access'),
  updateRemoteAccess: (body: RemoteAccessUpdate) => api.put<RemoteAccess>('/settings/remote-access', body),
};

/** Settings ▸ Remote access: automatic router port mapping. */
export interface RemoteAccessUpdate {
  map_port: boolean;
  /** 0 = the server's listen port. */
  external_port: number;
  protocol: 'TCP';
}

export type RemoteAccessState = 'disabled' | 'loopback_only' | 'standby' | 'no_gateway' | 'mapped' | 'error';

export interface RemoteAccessStatus {
  enabled: boolean;
  state: RemoteAccessState;
  gateway_found: boolean;
  method?: 'upnp' | 'pcp' | 'nat-pmp';
  gateway_addr?: string;
  local_ip?: string;
  internal_port?: number;
  external_ip?: string;
  external_port?: number;
  lease_seconds?: number;
  permanent?: boolean;
  last_renewal?: string;
  expires_at?: string;
  last_error?: string;
  last_error_at?: string;
  node?: string;
  updated_at: string;
}

export interface RemoteAccess extends RemoteAccessUpdate {
  listen_addr: string;
  listen_port?: number;
  loopback_only: boolean;
  https: boolean;
  status: RemoteAccessStatus;
  reachability_hint?: string;
}

// ── Linked servers ────────────────────────────────────────────────────────────

/** Settings ▸ Linked servers: other homes' OnScreen servers. */
export interface LinkSettings {
  enabled: boolean;
  /** What the other home sees. */
  name: string;
  /** Open the link port, so other servers can connect here. */
  accept: boolean;
  /** This server's public names or addresses, host[:port]. */
  addresses: string[];
  map_port: boolean;
  /** 0 = the link port itself. */
  external_port: number;
}

export type LinkStatus = 'awaiting_approval' | 'awaiting_peer' | 'active' | 'ended';
export type LinkProblem =
  | 'no_address' | 'unreachable' | 'refused' | 'wrong_server' | 'not_onscreen' | 'no_websocket' | 'certificate' | 'duplicate';

export interface LinkedServer {
  id: string;
  name: string;
  label: string;
  peer_name: string;
  fingerprint: string;
  status: LinkStatus;
  version?: string;
  addresses: string[];
  learned_addresses: string[];
  last_seen_at?: string;
  created_at: string;
  connected: boolean;
  /** This server opened the connection. */
  outbound: boolean;
  address?: string;
  since?: string;
  rtt_ms?: number;
  problem?: LinkProblem;
  problem_at?: string;
}

export interface LinkInvite {
  id: string;
  created_at: string;
  expires_at: string;
}

export interface LinksView {
  settings: LinkSettings;
  suggested_name?: string;
  fingerprint: string;
  listen_port: number;
  running: boolean;
  listening: boolean;
  listen_error?: string;
  /** Where other servers are told to find this one. */
  reachable: string[];
  /** What a linked server found when it tried this one's port. */
  port: { checked: boolean; open: boolean; address?: string; by?: string; at?: string };
  router?: RemoteAccessStatus;
  links: LinkedServer[];
  invites: LinkInvite[];
}

/** A library or title that a linked server shares. */
export interface LinkedInfo {
  /** What this server's admin calls the other one. */
  server: string;
  online: boolean;
  /** "withdrawn": the other server stopped sharing the library. */
  state?: 'withdrawn';
  /** Its admin lets people here take files with them. */
  downloads?: boolean;
}

export interface LinkShareSetting {
  library_id: string;
  /** Titles rated above it, or not rated, aren't shared. "" = share all. */
  max_rating: string;
  blocked_labels: string[];
  /** Nothing of it is converted for the other server. */
  direct_only: boolean;
  /** Its viewers may take files with them. */
  downloads: boolean;
}

/** A library of this server, and what the other one sees of it. */
export interface LinkOwnLibrary {
  id: string;
  name: string;
  type: string;
  shared: boolean;
  max_rating: string;
  blocked_labels: string[];
  /** Nothing of it is converted for the other server. */
  direct_only: boolean;
  /** Its viewers may take files with them. */
  downloads: boolean;
}

/** A library the other server shares. library_id is its copy here, once added. */
export interface LinkTheirLibrary {
  id: string;
  name: string;
  type: string;
  items: number;
  library_id?: string;
  local_name?: string;
  state?: '' | 'withdrawn' | 'failed';
  synced_at?: string;
}

/** What the other server's viewers may play from here. 0: no limit. */
export interface LinkPlayLimits {
  max_streams: number;
  max_kbps: number;
  /** For how many of them this server converts something at a time. */
  max_conversions: number;
}

export interface LinkSharingView {
  play: LinkPlayLimits;
  own: LinkOwnLibrary[];
  theirs: LinkTheirLibrary[];
}

export const linksApi = {
  get: () => api.get<LinksView>('/admin/links'),
  updateSettings: (body: LinkSettings) => api.put<LinksView>('/admin/links/settings', body),
  invite: () => api.post<LinkInvite & { code: string }>('/admin/links/invites', {}),
  withdrawInvite: (id: string) => api.delete(`/admin/links/invites/${id}`),
  accept: (body: { code: string; address?: string }) =>
    api.post<{ link: LinkedServer; reply_code?: string; problem?: LinkProblem }>('/admin/links/accept', body),
  approve: (id: string) => api.post<LinkedServer>(`/admin/links/${id}/approve`, {}),
  update: (id: string, body: { label?: string; addresses?: string[] }) => api.patch<LinkedServer>(`/admin/links/${id}`, body),
  remove: (id: string) => api.delete(`/admin/links/${id}`),
  sharing: (id: string) => api.get<LinkSharingView>(`/admin/links/${id}/sharing`),
  updateShares: (id: string, libraries: LinkShareSetting[], play?: LinkPlayLimits) =>
    api.put<LinkSharingView>(`/admin/links/${id}/shares`, { libraries, play }),
  addLibrary: (id: string, library: string, name = '') =>
    api.post<{ library_id: string }>(`/admin/links/${id}/libraries`, { id: library, name }),
};

/** An account of a household; its profiles come with it. */
export interface OutpostAccount {
  id: string;
  username: string;
  profiles: number;
  /** Looks after the box in the home. */
  caretaker: boolean;
  /** An admin of this server; only said about who can be picked. */
  admin?: boolean;
}

/** A small server of this one in a household's home. */
export type Outpost = LinkedServer & {
  accounts: OutpostAccount[];
  /** It stops playing what it keeps after so many days without contact. 0: never. */
  lock_days: number;
  /** Libraries that it may not keep files from. */
  withheld: string[];
  /** What it last said about itself; empty before that. */
  report: Partial<OutpostReport>;
  reported_at?: string;
};

export interface OutpostReport {
  titles: number;
  bytes: number;
  room: number;
  waiting: number;
  waiting_bytes: number;
  /** It couldn't take over a change, or its disk is missing. */
  problem: string;
  problem_at: string;
  followed: string;
}

export interface OutpostsView {
  /** An outpost could reach this server, so a setup code can be made. */
  ready: boolean;
  outposts: Outpost[];
  codes: (LinkInvite & { accounts: OutpostAccount[] })[];
  /** Who can be on an outpost: accounts, not profiles. */
  people: OutpostAccount[];
  /** Libraries that an outpost can keep files from. */
  libraries: { id: string; name: string; type: string }[];
  /** How fast files are copied to all outposts together, in kbit/s. 0: no limit. */
  kbps: number;
}

/** A title that an outpost keeps, or doesn't yet. */
export interface ShelfTitle {
  id: string;
  title: string;
  type: string;
  /** The show or the artist. */
  parent?: string;
  season?: number;
  number?: number;
  year?: number;
  size: number;
  done: number;
  /** By this account. */
  watched?: boolean;
  /** It is here, and neither picked nor taken off. */
  unpicked?: boolean;
  problem?: string;
}

/** Something that was picked for an outpost. */
export interface ShelfPick {
  id: string;
  title: string;
  /** "playlist" too; "" when it isn't known here right now. */
  type: string;
  parent?: string;
  season?: number;
  number?: number;
  year?: number;
  /** What plays in it, and how much of that is on the box. */
  total: number;
  kept: number;
}

export interface ShelfDevice {
  id: string;
  name: string;
  label: string;
  platform: string;
  address: string;
  seen_at: string;
  /** What won't play on it without the main server. */
  fails: ShelfTitle[];
}

export interface ShelfRules {
  bytes: number | null;
  from: number | null;
  until: number | null;
  kbps: number | null;
}

/** On an outpost: what it keeps, and its settings. */
export interface Shelf {
  kept: ShelfTitle[];
  waiting: ShelfTitle[];
  left: ShelfTitle[];
  /** Kept titles that this account may not see. */
  hidden: number;
  hidden_bytes: number;
  titles: number;
  bytes: number;
  room: number;
  waiting_count: number;
  waiting_bytes: number;
  /** Picked, and no room for it. */
  left_count: number;
  /** Here, and neither picked nor taken off. */
  unpicked: number;
  unpicked_bytes: number;
  copying?: ShelfTitle;
  active: boolean;
  /** Bytes a second. */
  speed: number;
  /** Files aren't copied at this hour. */
  paused: boolean;
  rules: ShelfRules;
  offline: boolean;
  since?: string;
  locked: boolean;
  lock_days: number;
  problem?: string;
  converts?: { hd: number; uhd: number };
  devices: ShelfDevice[];
  caretaker: boolean;
  main: string;
  addresses?: string[];
  /** What was picked, for the caretaker; null while the main server can't be asked. */
  picks: ShelfPick[] | null;
  /** For the caretaker: where devices at home reach the box, and which couldn't. */
  home?: { addresses: string[]; secure?: boolean; misses: { device: string; address: string; at: string }[] };
}

export interface KeptState {
  total: number;
  kept: number;
  waiting: boolean;
  pinned: boolean;
  /** This account looks after the box, and the main server is there. */
  can_pin: boolean;
  /** What it takes, for whoever can pick it. */
  size?: number;
}

/** On a main server: an outpost that this account looks after. */
export interface MyOutpost {
  id: string;
  name: string;
  pinned: boolean;
}

export interface Household {
  accounts: string[];
  caretaker: string | null;
}

/** On an outpost: how far its setup is. */
export interface OutpostStatus {
  state: 'new' | 'connecting' | 'copying' | 'ready';
  main?: string;
  problem?: LinkProblem;
  /** The main server that removed this outpost. */
  ended?: string;
}

export const outpostApi = {
  status: () => api.get<OutpostStatus>('/outpost/status'),
  connect: (body: { code: string; name?: string; address?: string }) => api.post<OutpostStatus>('/outpost/connect', body),
  shelf: () => api.get<Shelf>('/outpost/shelf'),
  setRules: (rules: ShelfRules) => api.put<void>('/outpost/rules', rules),
  title: (id: string) => api.get<KeptState>(`/outpost/titles/${id}`),
  pin: (id: string, on: boolean): Promise<KeptState> => (on ? api.put<KeptState>(`/outpost/pins/${id}`, {}) : api.delete(`/outpost/pins/${id}`).then(() => outpostApi.title(id))),
  takeOff: (id: string) => api.delete(`/outpost/pins/${id}`),
  /** What is there and isn't picked any more. */
  takeOffRest: () => api.delete('/outpost/unpicked'),
  unpinPlaylist: (id: string) => api.delete(`/outpost/pins/playlists/${id}`),
  labelDevice: (id: string, label: string) => api.patch<void>(`/outpost/devices/${id}`, { label }),
  forgetDevice: (id: string) => api.delete(`/outpost/devices/${id}`),
  setMain: (address: string) => api.put<void>('/outpost/main', { address }),
  disconnect: () => api.delete('/outpost/main'),
  newDisk: () => api.post<void>('/outpost/disk', {}),
};

/** What outposts keep, picked on the main server. */
export const myOutpostsApi = {
  list: (kind: 'item' | 'playlist', id: string) => api.get<MyOutpost[]>(`/outposts?${kind}=${id}`),
  pin: (outpost: string, kind: 'item' | 'playlist', id: string, on: boolean) => {
    const path = `/outposts/${outpost}/pins/${kind}s/${id}`;
    return on ? api.put<void>(path, {}) : api.delete(path);
  },
};

export const outpostsApi = {
  get: () => api.get<OutpostsView>('/admin/outposts'),
  createCode: (household: Household) => api.post<LinkInvite & { code: string }>('/admin/outposts/codes', household),
  withdrawCode: (id: string) => api.delete(`/admin/outposts/codes/${id}`),
  update: (id: string, body: { label?: string; lock_days?: number; withheld?: string[] } & Partial<Household>) =>
    api.patch<Outpost>(`/admin/outposts/${id}`, body),
  setSpeed: (kbps: number) => api.put<void>('/admin/outposts/speed', { kbps }),
  remove: (id: string) => api.delete(`/admin/outposts/${id}`),
};

// ── Filesystem browser ────────────────────────────────────────────────────────

export interface BrowseResult {
  path: string;
  parent: string;
  dirs: string[];
}

export const fsApi = {
  browse: (path = '/') =>
    api.get<BrowseResult>(`/fs/browse?path=${encodeURIComponent(path)}`)
};

// ── Media Items ───────────────────────────────────────────────────────────────

// The listing parameters /items, /items/letters and /items/position share.
function setListItemsParams(qs: URLSearchParams, params?: ListItemsParams) {
  if (params?.sort) qs.set('sort', params.sort);
  if (params?.sort_dir) qs.set('sort_dir', params.sort_dir);
  if (params?.genre) qs.set('genre', params.genre);
  if (params?.year_min != null) qs.set('year_min', String(params.year_min));
  if (params?.year_max != null) qs.set('year_max', String(params.year_max));
  if (params?.rating_min != null) qs.set('rating_min', String(params.rating_min));
  if (params?.type) qs.set('type', params.type);
  if (params?.watch) qs.set('watch', params.watch);
}

export const mediaApi = {
  listItems: (libraryId: string, limit = 50, offset = 0, params?: ListItemsParams) => {
    const qs = new URLSearchParams();
    qs.set('limit', String(limit));
    qs.set('offset', String(offset));
    setListItemsParams(qs, params);
    return api.requestList<MediaItem>(`/libraries/${libraryId}/items?${qs.toString()}`);
  },
  // The A-Z jump index of the listing listItems returns for the same
  // params. Empty unless sorted by title; a server without the endpoint
  // answers 404.
  itemLetters: (libraryId: string, params?: ListItemsParams) => {
    const qs = new URLSearchParams();
    setListItemsParams(qs, params);
    return api.get<ItemLetter[]>(`/libraries/${libraryId}/items/letters?${qs.toString()}`);
  },
  // Where itemId sits in the listing listItems returns for the same params.
  // 404 when it isn't in that listing; a server without the endpoint
  // answers 404 too.
  itemPosition: (libraryId: string, itemId: string, params?: ListItemsParams) => {
    const qs = new URLSearchParams();
    qs.set('item_id', itemId);
    setListItemsParams(qs, params);
    return api.get<ItemPosition>(`/libraries/${libraryId}/items/position?${qs.toString()}`);
  },
  // One random item matching the same filters as listItems ("Surprise me").
  // 404 when nothing matches.
  randomItem: (libraryId: string, params?: Omit<ListItemsParams, 'sort' | 'sort_dir'>) => {
    const qs = new URLSearchParams();
    if (params?.genre) qs.set('genre', params.genre);
    if (params?.year_min != null) qs.set('year_min', String(params.year_min));
    if (params?.year_max != null) qs.set('year_max', String(params.year_max));
    if (params?.rating_min != null) qs.set('rating_min', String(params.rating_min));
    if (params?.type) qs.set('type', params.type);
    if (params?.watch) qs.set('watch', params.watch);
    return api.get<{ id: string; type: string }>(`/libraries/${libraryId}/random?${qs.toString()}`);
  },
  // Genre / year facets count the library's top-level type unless `type`
  // names another level — a music library's genres and years are on its
  // albums ('album'), not its artists.
  genres: (libraryId: string, type?: string) =>
    api.get<GenreCount[]>(`/libraries/${libraryId}/genres${type ? `?type=${encodeURIComponent(type)}` : ''}`),
  years: (libraryId: string, type?: string) =>
    api.get<YearCount[]>(`/libraries/${libraryId}/years${type ? `?type=${encodeURIComponent(type)}` : ''}`),
  // eventCollections returns the auto-created event_folder collections
  // for a home_video library — one per non-root subfolder under the
  // library's scan paths. Empty for any other library type.
  eventCollections: (libraryId: string) =>
    api.get<EventCollection[]>(`/libraries/${libraryId}/event-collections`),
  enrichItem: (id: string) =>
    api.post<void>(`/items/${id}/enrich`),
};

// WatchStatus mirrors WatchStatusResponse on the server. Status is
// one of the five anime-tracker classifications shipped as a generic
// per-(user, item) feature.
export type WatchStatusValue =
  | 'plan_to_watch'
  | 'watching'
  | 'on_hold'
  | 'completed'
  | 'dropped';

export interface WatchStatus {
  status: WatchStatusValue;
  created_at: string;
  updated_at: string;
}

// Per-user audiobook listening speed. source says where it came from:
// 'book' (set on this book), 'recent' (the user's latest speed on another
// book) or 'default' (1.0, nothing set yet).
export interface PlaybackRate {
  rate: number;
  source: 'book' | 'recent' | 'default';
}

// A bookmark in an audiobook. item_id is the playable item the position is
// in: the book itself for a single-file book, else a chapter, which
// item_title / item_index name (item_index is omitted for a single-file
// book's own bookmarks).
export interface Bookmark {
  id: string;
  item_id: string;
  item_title: string;
  item_index?: number;
  position_ms: number;
  note: string;
  created_at: string;
}

export interface EventCollection {
  id: string;
  name: string;
  poster_path?: string;
}

export interface LyricsResponse {
  plain: string;
  synced: string;
}

export const lyricsApi = {
  get: (itemId: string) => api.get<LyricsResponse>(`/items/${itemId}/lyrics`),
};

export interface GenreCount {
  name: string;
  count: number;
}

export interface YearCount {
  year: number;
  count: number;
}

// ── People (cast/crew) ────────────────────────────────────────────────────────

export interface PersonSummary {
  id: string;
  tmdb_id?: number;
  name: string;
  profile_path?: string;
}

export interface Credit {
  person: PersonSummary;
  role: string; // 'cast' | 'director' | 'writer' | 'producer' | 'creator'
  character?: string;
  job?: string;
  order: number;
}

export interface Person {
  id: string;
  tmdb_id?: number;
  name: string;
  profile_path?: string;
  bio?: string;
  birthday?: string;
  deathday?: string;
  place_of_birth?: string;
}

export interface FilmographyEntry {
  item_id: string;
  library_id: string;
  title: string;
  type: string;
  year?: number;
  poster_path?: string;
  updated_at?: number; // the version of the pictures, see artworkUrl
  rating?: number;
  role: string;
  character?: string;
  job?: string;
}

// ── Studios / networks ───────────────────────────────────────────────────────

/** A studio (movies) or network (shows) on an item's details. */
export interface StudioRef {
  id: string;
  name: string;
  kind: 'studio' | 'network';
}

/** A studio with how many of its titles the caller can see. */
export interface Studio extends StudioRef {
  tmdb_id?: number;
  item_count: number;
}

export interface StudioItemsParams {
  sort?: 'title' | 'year' | 'rating' | 'created_at';
  sort_dir?: 'asc' | 'desc';
  library_id?: string;
}

export const studiosApi = {
  list: async (params?: { library_id?: string; kind?: 'studio' | 'network' }) => {
    const qs = new URLSearchParams();
    if (params?.library_id) qs.set('library_id', params.library_id);
    if (params?.kind) qs.set('kind', params.kind);
    const q = qs.toString();
    return (await api.requestList<Studio>(`/studios${q ? `?${q}` : ''}`)).items;
  },
  get: (id: string) => api.get<Studio>(`/studios/${id}`),
  items: (id: string, limit = 50, offset = 0, params?: StudioItemsParams) => {
    const qs = new URLSearchParams();
    qs.set('limit', String(limit));
    qs.set('offset', String(offset));
    if (params?.sort) qs.set('sort', params.sort);
    if (params?.sort_dir) qs.set('sort_dir', params.sort_dir);
    if (params?.library_id) qs.set('library_id', params.library_id);
    return api.requestList<MediaItem>(`/studios/${id}/items?${qs.toString()}`);
  }
};

export const peopleApi = {
  credits: (itemId: string) => api.get<Credit[]>(`/items/${itemId}/credits`),
  get: (id: string) => api.get<Person>(`/people/${id}`),
  filmography: (id: string) => api.get<FilmographyEntry[]>(`/people/${id}/filmography`),
  search: (q: string) => api.get<PersonSummary[]>(`/people?q=${encodeURIComponent(q)}`)
};

// ── Item detail (player) ──────────────────────────────────────────────────────

export interface AudioStream {
  index: number;
  codec: string;
  channels: number;
  language: string;
  title: string;
}

export interface SubtitleStream {
  index: number;
  codec: string;
  language: string;
  title: string;
  forced: boolean;
  sdh?: boolean;
  /** The file marks this track default (absent from older servers). */
  default?: boolean;
  /** The admin's server-wide timing correction in ms (positive = later),
   *  already applied to the served cues. Absent from older servers. */
  offset_ms?: number;
  /** A bitmap track (PGS, VobSub, DVB) the browser can't draw: it plays as
   *  its OCR text version or burned into a transcode. Absent from older
   *  servers (fall back to the codec). */
  image_based?: boolean;
  /** id of the files[].external_subtitles entry OCR'd from this stream. */
  text_version_id?: string;
}

export interface ExternalSubtitle {
  id: string;
  file_id: string;
  language: string;
  title?: string;
  forced: boolean;
  sdh: boolean;
  source: string;
  source_id?: string;
  url: string;
  /** Server-wide timing correction in ms, already applied to `url`'s cues. */
  offset_ms?: number;
}

export interface SubtitleSearchResult {
  provider_file_id: number;
  file_name: string;
  language: string;
  release: string;
  hearing_impaired: boolean;
  hd: boolean;
  from_trusted: boolean;
  rating: number;
  download_count: number;
  uploader_name: string;
}

export interface Chapter {
  title: string;
  start_ms: number;
  end_ms: number;
  /** /trickplay/{item}/chapter_NNN.jpg once the item's seek-bar thumbnails
   *  (and with them the chapter thumbnails) exist; pass through assetUrl. */
  thumb_url?: string;
}

export interface ItemFile {
  id: string;
  stream_url: string;
  container?: string;
  video_codec?: string;
  audio_codec?: string;
  resolution_w?: number;
  resolution_h?: number;
  bitrate?: number;
  hdr_type?: string;
  // This file's own length — for one part of a multi-part movie, that
  // part's. The item's duration_ms is the whole movie's.
  duration_ms?: number;
  // Edition label from the file name ("Director's Cut", "Extended",
  // "1080p"). Undefined when the name gives none.
  edition?: string;
  // 1-based part number when this file is one part of a multi-part movie
  // ("cd1" + "cd2"). The server streams all parts as one movie and never
  // direct-plays a part. Undefined for every other file.
  part_index?: number;
  faststart: boolean;
  // Video bit depth (8/10/12) of the primary video stream, from pix_fmt.
  // Distinct from bit_depth (audio). Undefined until the file is (re)probed.
  video_bit_depth?: number;
  // Deep-decode integrity probe verdict: 'unchecked' | 'ok' | 'damaged'.
  // Damaged files get a "file is damaged" badge + playback pre-empt.
  integrity_status?: string;
  // Failure summary behind a damaged verdict. Server sends it to admins only.
  integrity_detail?: string;
  // Audio quality fields (music libraries — undefined for video).
  bit_depth?: number;
  sample_rate?: number;
  channel_layout?: string;
  lossless?: boolean;
  replaygain_track_gain?: number;
  replaygain_track_peak?: number;
  replaygain_album_gain?: number;
  replaygain_album_peak?: number;
  // Where the replaygain_* values came from: the file's own tags, or the
  // server's loudness analysis (EBU R128 → ReplayGain 2.0). Absent when the
  // file has none, or on an older server.
  replaygain_source?: 'tags' | 'analyzed';
  audio_streams: AudioStream[];
  subtitle_streams: SubtitleStream[];
  external_subtitles?: ExternalSubtitle[];
  chapters: Chapter[];
  // Ad breaks DVR commercial detection found in this file (absent when
  // none). Separate from the item's markers, which are intro/credits only.
  commercials?: CommercialMarker[];
  // Per-file 24h PASETO bound to the requesting user. Used in the
  // `?token=` query of the download URL on clients that can't carry
  // cookies (mobile browser save-as, Android Download Manager). Omitted
  // by the server when the stream-token maker isn't wired.
  stream_token?: string;
}

export interface CommercialMarker {
  start_ms: number;
  end_ms: number;
  source: 'comskip' | 'heuristic';
}

export interface Marker {
  kind: 'intro' | 'credits';
  start_ms: number;
  end_ms: number;
  source: 'auto' | 'manual' | 'chapter';
}

export interface ItemDetail {
  id: string;
  library_id: string;
  /** Set on a title that a linked server shares: it's looked after there. */
  linked_from?: LinkedInfo;
  title: string;
  type: string;
  // Foreign-language title for movies, author name for audiobooks
  // (re-purposed by the scanner). Used as a byline fallback when the
  // parent author lookup fails.
  original_title?: string;
  year?: number;
  summary?: string;
  rating?: number; // external critic score (provider)
  audience_rating?: number; // external audience score (provider)
  user_rating?: number; // the signed-in user's own 0-10 rating
  community_rating?: number; // mean of all OnScreen users' ratings
  rating_count?: number; // number of OnScreen user ratings behind community_rating
  /** Movies and shows: IMDb / Rotten Tomatoes / Metacritic scores, when the
   *  server has an OMDb key and has fetched them. */
  external_ratings?: ExternalRatings;
  duration_ms?: number;
  poster_path?: string;
  fanart_path?: string;
  /** Transparent clear logo (PNG). Fetch it without ?w=/?h= — a resize
   *  re-encodes as JPEG and loses the transparency. */
  logo_path?: string;
  /** Wide banner strip. */
  banner_path?: string;
  /** Disc / CD art. */
  disc_art_path?: string;
  /** Movies: production companies; shows: networks. Provider order. */
  studios?: StudioRef[];
  content_rating?: string;
  genres: string[];
  parent_id?: string;
  grandparent_id?: string;
  index?: number;
  // Episodes: the last episode a multi-episode file covers ("S01E01-E02"
  // → index 1, index_end 2). Absent for a single episode.
  index_end?: number;
  // Shows: the show's own episode order. Absent = follows the library.
  episode_order?: EpisodeOrder;
  view_offset_ms: number;
  // Playable videos only: the caller's watch state (manual marks included).
  watch_state?: 'watched' | 'in_progress' | 'unwatched';
  updated_at: number;
  is_favorite: boolean;
  // ISO timestamp of media_items.originally_available_at — populated
  // for movies/episodes (TMDB release date), photos (EXIF taken),
  // home videos (file mtime). The metadata editor pre-fills its date
  // field from this when present.
  taken_at?: string;
  files: ItemFile[];
  /** Pre-made MP4 copies (admin "Optimize…"), highest bitrate first. Never
   *  part of files: playing files[0] still plays the source. */
  optimized_versions?: OptimizedVersion[];
  markers?: Marker[];
  tmdb_id?: number;
  tvdb_id?: number;
  // Anime-native external IDs. Populated when an anime library
  // matched the show / movie via the AniList agent. Surfaced on
  // the detail page as deep-link buttons (anilist.co, MAL).
  anilist_id?: number;
  mal_id?: number;
  // Anime episode subtype (`ova`, `ona`, `special`, `movie`).
  // Absent / `episode` = ordinary episode.
  kind?: string;
  // Manga / book reader page-flip direction. `ltr` (Western), `rtl`
  // (manga), `ttb` (webtoon / manhwa / manhua vertical strip).
  // Absent → reader picks library-type default at open time.
  reading_direction?: 'ltr' | 'rtl' | 'ttb';
  // Music-specific fields (undefined for non-music items).
  musicbrainz_id?: string;
  musicbrainz_release_id?: string;
  musicbrainz_release_group_id?: string;
  musicbrainz_artist_id?: string;
  musicbrainz_album_artist_id?: string;
  disc_total?: number;
  track_total?: number;
  original_year?: number;
  compilation?: boolean;
  release_type?: string;
  // Movies only: the TMDB franchise collection the movie belongs to
  // (the "Part of the <Name>" shelf). Absent when none.
  collection?: ItemCollectionRef;
  // Movies and shows: the manual (admin-curated) collections the item is in.
  collections?: ItemManualCollectionRef[];
  // Pre-fill the admin metadata editor. sort_title is omitted when empty.
  sort_title?: string;
  tagline?: string;
  // Metadata fields an admin edited, which refreshes leave alone. Older
  // servers omit it.
  locked_fields?: string[];
  // The item's own admin labels (admins only; absent otherwise and when
  // none). Per-user label restrictions match them.
  labels?: string[];
}

// Body of PATCH /items/{id} for the admin metadata editor. Each field is
// "set when present" and locked once set; strings clear with '', year and
// rating with null. taken_at is the release date (YYYY-MM-DD).
export interface MetadataEdit {
  title?: string;
  sort_title?: string;
  original_title?: string;
  summary?: string;
  tagline?: string;
  taken_at?: string;
  year?: number | null;
  rating?: number | null;
  content_rating?: string;
  genres?: string[];
  unlock_fields?: string[];
}

/** PATCH /items/bulk body (admin): one edit for up to 500 items. */
export interface BulkEditRequest {
  item_ids: string[];
  set?: { content_rating?: string | null; genres?: string[] };
  add_genres?: string[];
  remove_genres?: string[];
  add_labels?: string[];
  remove_labels?: string[];
  lock?: string[];
  unlock?: string[];
}

export interface BulkEditSkip {
  item_id: string;
  title?: string;
  field?: string;
  reason: 'locked' | 'not_applicable' | 'not_found' | 'linked';
}

export interface BulkEditResult {
  matched: number;
  updated: number;
  labels_added: number;
  labels_removed: number;
  skipped: BulkEditSkip[];
}

export interface MetadataEditResult {
  id: string;
  title: string;
  summary: string | null;
  originally_available_at: string | null;
  sort_title: string;
  original_title: string | null;
  tagline: string | null;
  year: number | null;
  rating: number | null;
  content_rating: string | null;
  genres: string[];
  locked_fields: string[];
}

export interface FavoriteItem {
  id: string;
  title: string;
  type: string;
  year?: number;
  poster_path?: string;
  updated_at?: number; // the version of the pictures, see artworkUrl
  duration_ms?: number;
  favorited_at: string;
}

export interface ChildItem {
  id: string;
  title: string;
  type: string;
  year?: number;
  summary?: string;
  rating?: number;
  duration_ms?: number;
  poster_path?: string;
  thumb_path?: string;
  index?: number;
  // Episodes: last episode of a multi-episode file. Absent = single episode.
  index_end?: number;
  // Tracks: disc within the album (index is the track on that disc).
  // Absent = no disc tag, i.e. disc 1. Children arrive in (disc, track) order.
  disc_number?: number;
  // Episode subtype within an anime show (`ova`, `ona`, `special`,
  // `movie`). Absent or `episode` = ordinary episode. Surfaced as a
  // badge on the episode list.
  kind?: string;
  /** Release date, YYYY-MM-DD (a podcast episode's publish date). */
  originally_available_at?: string;
  // Per-user playback state populated by the server's children
  // endpoint. Used by show / season detail pages to render the
  // watched indicator + in-progress bar on each episode row.
  view_offset_ms?: number;
  watched?: boolean;
  created_at: string;
  updated_at: number;
}

export interface MatchCandidate {
  tmdb_id: number;
  title: string;
  year?: number;
  summary?: string;
  poster_url?: string;
  rating?: number;
}

export interface PosterCandidate {
  url: string;
  width: number;
  height: number;
  language?: string | null;
  vote: number;
}

// ── Collections & Playlists ──────────────────────────────────────────────────

export interface Collection {
  id: string;
  name: string;
  description?: string;
  type: 'auto_genre' | 'playlist' | 'franchise' | 'event_folder' | 'photo_album' | 'smart_playlist' | 'manual';
  genre?: string;
  poster_path?: string;
  created_at: string;
  // Manual collections only (type 'manual', admin-curated, shared):
  // how the items are listed, the member whose poster is the cover (absent =
  // the first member's), and how many members the caller can see.
  // poster_path carries the cover.
  item_order?: CollectionItemOrder;
  poster_item_id?: string;
  item_count?: number;
  // Manual collections, v2.6: on the home screen (an admin promoted it); a
  // smart collection's rules (its members follow them; hand edits are
  // refused); set when an admin uploaded a cover (collectionPosterUrl, it
  // wins over poster_path); 'nfo' when imported from movie.nfo files.
  promoted?: boolean;
  rules?: CollectionRules;
  poster_version?: number;
  source?: string;
  // Franchise collections only (type 'franchise'): the TMDB collection id
  // and art. `parts` is set on GET /collections/{id} — every film of the
  // franchise the caller may see, owned (item_id) or not (item_id null).
  tmdb_collection_id?: number;
  poster_url?: string;
  backdrop_url?: string;
  parts?: FranchisePart[];
}

/** One film of a franchise collection. item_id is set when it's in the
 *  server and visible to the caller; otherwise it's a missing part (only
 *  listed for profiles without a rating ceiling) with the caller's own
 *  open request status, if any. */
export interface FranchisePart {
  tmdb_id: number;
  title: string;
  year?: number;
  release_date?: string;
  poster_url?: string;
  overview?: string;
  item_id: string | null;
  // Every copy of this film the caller can see (e.g. a 4K and a 1080p
  // library), lowest id first; item_id is the first of these.
  item_ids?: string[];
  request_status: 'pending' | 'approved' | 'downloading' | null;
}

/** How a manual collection lists its members: the admin's own order, oldest
 *  first, or by title. */
export type CollectionItemOrder = 'custom' | 'release' | 'title';

/** A smart collection's rules: movies and/or shows, optionally one genre, a
 *  year range, a minimum rating and some libraries; limit caps the members
 *  (default 200, at most 500). */
export interface CollectionRules {
  types: ('movie' | 'show')[];
  genres?: string[];
  year_min?: number;
  year_max?: number;
  rating_min?: number;
  library_ids?: string[];
  limit?: number;
}

/** The URL of a manual collection's uploaded cover, or null without one. */
export function collectionPosterUrl(c: Pick<Collection, 'id' | 'poster_version'>): string | null {
  if (c.poster_version == null) return null;
  return assetUrl(`/api/v1/collections/${c.id}/poster?v=${c.poster_version}`);
}

/** A franchise or manual collection with visible items in one library
 *  (GET /libraries/{id}/collections — the library Collections tab). */
export interface LibraryCollection {
  id: string;
  name: string;
  type: 'franchise' | 'manual';
  tmdb_collection_id?: number;
  poster_url?: string;
  poster_path?: string;
  item_count: number;
  /** A manual collection's uploaded cover (collectionPosterUrl). */
  poster_version?: number;
}

/** The franchise a movie belongs to, on the movie's detail response. */
export interface ItemCollectionRef {
  id: string;
  name: string;
  part_count: number;
  owned_count: number;
}

/** A manual collection a movie or show belongs to, on its detail response. */
export interface ItemManualCollectionRef {
  id: string;
  name: string;
}

export interface CollectionItem {
  id: string;
  title: string;
  type: string;
  year?: number;
  rating?: number;
  poster_path?: string;
  updated_at?: number; // the version of the pictures, see artworkUrl
  duration_ms?: number;
  position?: number;
}

// ── Labels (admin) ───────────────────────────────────────────────────────────

export interface LabelInUse {
  label: string;
  item_count: number;
}

/** Admin labels on items — what per-user label restrictions match. The
 *  server lower-cases labels and collapses whitespace. */
export const labelApi = {
  /** Every label on a live item, with its item count (autocomplete). */
  list: async () => (await api.requestList<LabelInUse>('/labels')).items,
  /** Replace one item's labels; returns the stored (normalised) list. */
  setItem: async (itemId: string, labels: string[]) =>
    (await api.put<{ labels: string[] }>(`/items/${itemId}/labels`, { labels })).labels,
  /** Add and/or remove labels on up to 500 items. */
  apply: (itemIds: string[], change: { add?: string[]; remove?: string[] }) =>
    api.post<{ added: number; removed: number }>('/labels/apply', { item_ids: itemIds, ...change })
};

/** Mirror of the server's itemlabel.Normalize, so chips show what will be
 *  stored: lower-case, whitespace collapsed and trimmed. */
export function normalizeLabel(s: string): string {
  return s.trim().split(/\s+/).filter(Boolean).join(' ').toLowerCase();
}

export const collectionApi = {
  /** The caller's collections plus server-owned ones. TMDB franchise
   *  collections are opt-in on the server (?include=franchise) so native
   *  home screens that render every collection as a row aren't flooded;
   *  pass includeFranchise where the UI has a place for them. */
  list: (opts: { includeFranchise?: boolean } = {}) =>
    api.get<Collection[]>(opts.includeFranchise ? '/collections?include=franchise' : '/collections'),
  get: (id: string) => api.get<Collection>(`/collections/${id}`),
  create: (name: string, description?: string) =>
    api.post<Collection>('/collections', { name, description }),
  /** A shared, admin-curated collection (admins only). */
  createManual: (name: string, description?: string, itemOrder: CollectionItemOrder = 'custom',
                 extra: { rules?: CollectionRules; promoted?: boolean } = {}) =>
    api.post<Collection>('/collections', { name, description, type: 'manual', item_order: itemOrder, ...extra }),
  /** Fields left out keep their value. */
  update: (id: string, name: string, description?: string) =>
    api.patch<Collection>(`/collections/${id}`, { name, description }),
  /** A manual collection's settings; poster_item_id '' goes back to the
   *  first member's poster. Fields left out keep their value. */
  updateSettings: (id: string, settings: {
    name?: string; description?: string; item_order?: CollectionItemOrder; poster_item_id?: string;
    /** On the home screen for everyone who can see it. */
    promoted?: boolean;
    /** Rules make it smart; null makes it hand-picked again (members stay). */
    rules?: CollectionRules | null;
  }) =>
    api.patch<Collection>(`/collections/${id}`, settings),
  /** Uploads a cover (a JPEG at most 1 MB — see fitCoverImage). */
  uploadPoster: (id: string, image: Blob) =>
    api.postBlob<Collection>(`/collections/${id}/poster`, image),
  /** Back to the chosen (or first) member's poster. */
  deletePoster: (id: string) => api.delete(`/collections/${id}/poster`),
  /** Adds several movies / shows to a manual collection at once. */
  addItems: (collectionId: string, mediaItemIds: string[]) =>
    api.post<void>(`/collections/${collectionId}/items`, { media_item_ids: mediaItemIds }),
  /** A manual collection's custom order: every member, in order. */
  reorder: (collectionId: string, itemIds: string[]) =>
    api.put<void>(`/collections/${collectionId}/items/order`, { item_ids: itemIds }),
  delete: (id: string) => api.delete(`/collections/${id}`),
  items: (id: string, limit = 50, offset = 0) =>
    api.requestList<CollectionItem>(`/collections/${id}/items?limit=${limit}&offset=${offset}`),
  addItem: (collectionId: string, mediaItemId: string) =>
    api.post<void>(`/collections/${collectionId}/items`, { media_item_id: mediaItemId }),
  removeItem: (collectionId: string, itemId: string) =>
    api.delete(`/collections/${collectionId}/items/${itemId}`),
  /** Franchise collections with visible items in a library. */
  forLibrary: (libraryId: string) =>
    api.get<LibraryCollection[]>(`/libraries/${libraryId}/collections`),
};

export interface Playlist {
  id: string;
  name: string;
  description?: string;
  // 'playlist' (static, items in collection_items) or 'smart_playlist'
  // (rules-evaluated, items resolved at query time). The frontend
  // branches on this to surface a "Smart" badge and gate the manual
  // add/remove buttons.
  type: 'playlist' | 'smart_playlist';
  rules?: SmartPlaylistRules;
  created_at: string;
  updated_at: string;
}

export interface SmartPlaylistRules {
  types?: string[];
  genres?: string[];
  year_min?: number;
  year_max?: number;
  rating_min?: number;
  limit?: number;
}

export interface PlaylistItem {
  id: string;
  title: string;
  type: string;
  year?: number;
  rating?: number;
  poster_path?: string;
  updated_at?: number; // the version of the pictures, see artworkUrl
  duration_ms?: number;
  position: number;
}

export const playlistApi = {
  list: () => api.get<Playlist[]>('/playlists'),
  create: (name: string, description?: string, rules?: SmartPlaylistRules) =>
    api.post<Playlist>('/playlists', rules ? { name, description, rules } : { name, description }),
  update: (id: string, name: string, description?: string) =>
    api.patch<Playlist>(`/playlists/${id}`, { name, description }),
  delete: (id: string) => api.delete(`/playlists/${id}`),
  items: (id: string) =>
    api.requestList<PlaylistItem>(`/playlists/${id}/items`),
  addItem: (playlistId: string, mediaItemId: string) =>
    api.post<void>(`/playlists/${playlistId}/items`, { media_item_id: mediaItemId }),
  removeItem: (playlistId: string, itemId: string) =>
    api.delete(`/playlists/${playlistId}/items/${itemId}`),
  reorder: (playlistId: string, itemIds: string[]) =>
    api.put<void>(`/playlists/${playlistId}/items/order`, { item_ids: itemIds }),
  /** The playlist as an .m3u8 download: paths relative to the library
   *  root, or the server's absolute paths. */
  exportM3U: (id: string, absolute = false) =>
    api.fetchFile('GET', `/playlists/${id}/export.m3u8${absolute ? '?paths=absolute' : ''}`, 'playlist.m3u8'),
  /** Create a playlist from an .m3u / .m3u8 file. */
  importM3U: (file: File, name?: string) => {
    const form = new FormData();
    form.append('file', file, file.name);
    if (name && name.trim()) form.append('name', name.trim());
    return api.postForm<M3UImportResult>('/playlists/import', form);
  },
};

/** How one imported playlist line was matched. */
export type M3UMatchMethod = 'path' | 'relative' | 'suffix' | 'tags';

/** POST /playlists/import result. */
export interface M3UImportResult {
  playlist: Playlist;
  total: number;
  matched: number;
  unmatched: number;
  added: number;
  by_method: Record<M3UMatchMethod, number>;
  matches: { line: number; entry: string; item_id: string; title: string; method: M3UMatchMethod }[];
  matches_truncated: boolean;
  unmatched_entries: { line: number; entry: string; reason: 'url' | 'not_found' }[];
  unmatched_truncated: boolean;
}

// ── Photos: map + albums ─────────────────────────────────────────────────────

/** One geotagged photo from GET /photos/map. The server applies the
 *  caller's library access and content-rating ceiling. */
export interface PhotoMapPoint {
  id: string;
  library_id: string;
  title: string;
  poster_path?: string;
  lat: number;
  lon: number;
  taken_at?: string;
  created_at: string;
}

/** Optional bounding box + cap for GET /photos/map. Each edge is
 *  independent; the server filters with a plain BETWEEN, so a box that
 *  crosses the antimeridian must be sent as two queries. */
export interface PhotoMapQuery {
  min_lat?: number;
  max_lat?: number;
  min_lon?: number;
  max_lon?: number;
  limit?: number;
}

/** A photo album (a `photo_album` collection). Albums are owner-only:
 *  the list holds the caller's own albums and nobody else's. item_count
 *  and cover_path come from the list; create / update responses omit them. */
export interface PhotoAlbum {
  id: string;
  name: string;
  description?: string;
  cover_path?: string;
  item_count: number;
  created_at: string;
  updated_at: string;
}

export interface PhotoAlbumItem {
  id: string;
  library_id: string;
  title: string;
  poster_path?: string;
  taken_at?: string;
  camera_make?: string;
  camera_model?: string;
  width?: number;
  height?: number;
  orientation?: number;
  added_at: string;
}

export const photoApi = {
  /** Geotagged photos in a library. `total` is the library-wide count
   *  (ignoring the box), so total > items.length means the answer was
   *  truncated at the limit. */
  map: (libraryId: string, q: PhotoMapQuery = {}) => {
    const qs = new URLSearchParams({ library_id: libraryId });
    for (const k of ['min_lat', 'max_lat', 'min_lon', 'max_lon', 'limit'] as const) {
      const v = q[k];
      if (v != null && Number.isFinite(v)) qs.set(k, String(v));
    }
    return api.requestList<PhotoMapPoint>(`/photos/map?${qs.toString()}`);
  },
};

export const photoAlbumApi = {
  list: () => api.get<PhotoAlbum[]>('/photo-albums'),
  create: (name: string, description?: string) =>
    api.post<PhotoAlbum>('/photo-albums', description ? { name, description } : { name }),
  /** Rename. The server keeps the old name for a blank one. */
  rename: (id: string, name: string) =>
    api.patch<PhotoAlbum>(`/photo-albums/${encodeURIComponent(id)}`, { name }),
  delete: (id: string) => api.delete(`/photo-albums/${encodeURIComponent(id)}`),
  /** Newest-taken first. The server returns up to 5000 per request. */
  items: (id: string) =>
    api.requestList<PhotoAlbumItem>(`/photo-albums/${encodeURIComponent(id)}/items`),
  /** Adding a photo that's already in the album is a no-op. */
  addItem: (albumId: string, mediaItemId: string) =>
    api.post<void>(`/photo-albums/${encodeURIComponent(albumId)}/items`, { media_item_id: mediaItemId }),
  removeItem: (albumId: string, mediaItemId: string) =>
    api.delete(`/photo-albums/${encodeURIComponent(albumId)}/items/${encodeURIComponent(mediaItemId)}`),
};

/** A face on a photo. The box is normalised to 0..1 of the upright photo. */
export interface PhotoFace {
  id: string;
  item_id: string;
  x: number;
  y: number;
  w: number;
  h: number;
  score: number;
  source?: 'auto' | 'manual';
  person_id?: string;
  person_name?: string;
}

/** A face shown cropped from its photo (people covers, unnamed faces,
 *  suggestions). */
export interface PhotoFaceThumb {
  id: string;
  item_id: string;
  x: number;
  y: number;
  w: number;
  h: number;
  score?: number;
}

export interface PhotoPerson {
  id: string;
  library_id: string;
  name: string;
  photo_count: number;
  cover?: PhotoFaceThumb;
  /** Whether the caller may rename / delete / name faces. */
  can_edit: boolean;
}

export interface PhotoListItem {
  id: string;
  library_id: string;
  title: string;
  poster_path?: string;
  taken_at?: string;
  width?: number;
  height?: number;
  orientation?: number;
  created_at: string;
  updated_at: string;
}

/** Faces, people and the face-data admin action (migration 00057). Face
 *  matching is manual: faces are detected, people are named by hand. */
export const photoPeopleApi = {
  itemFaces: (itemId: string) =>
    api.get<{ faces: PhotoFace[]; can_edit: boolean }>(`/items/${encodeURIComponent(itemId)}/faces`),
  /** Name a face. A name the library already has reuses that person; an
   *  empty name (or person_id null) unnames it. */
  nameFace: (faceId: string, name: string) =>
    api.put<PhotoFace>(`/photos/faces/${encodeURIComponent(faceId)}`, { name }),
  assignFace: (faceId: string, personId: string | null) =>
    api.put<PhotoFace>(`/photos/faces/${encodeURIComponent(faceId)}`, { person_id: personId }),
  deleteFace: (faceId: string) => api.delete(`/photos/faces/${encodeURIComponent(faceId)}`),
  unnamedFaces: async (libraryId: string, limit = 60, offset = 0) =>
    (await api.requestList<PhotoFaceThumb>(
      `/photos/faces?library_id=${encodeURIComponent(libraryId)}&limit=${limit}&offset=${offset}`,
    )).items,
  people: async (libraryId: string) =>
    (await api.requestList<PhotoPerson>(`/photos/people?library_id=${encodeURIComponent(libraryId)}`)).items,
  person: (id: string) => api.get<PhotoPerson>(`/photos/people/${encodeURIComponent(id)}`),
  personItems: (id: string, limit = 200, offset = 0) =>
    api.requestList<PhotoListItem>(`/photos/people/${encodeURIComponent(id)}/items?limit=${limit}&offset=${offset}`),
  suggestions: async (id: string, limit = 24) =>
    (await api.requestList<PhotoFaceThumb>(`/photos/people/${encodeURIComponent(id)}/suggestions?limit=${limit}`)).items,
  renamePerson: (id: string, name: string) =>
    api.patch<PhotoPerson>(`/photos/people/${encodeURIComponent(id)}`, { name }),
  deletePerson: (id: string) => api.delete(`/photos/people/${encodeURIComponent(id)}`),
  /** Admin: delete every face, person and detection record of a library. */
  deleteFaceData: (libraryId: string) =>
    api.delete(`/admin/photos/face-data?library_id=${encodeURIComponent(libraryId)}`),
};

export interface PhotoLibrarySettings {
  library_id: string;
  raw_jpeg_pairing: boolean;
}

/** Admin: per-library photo options. */
export const photoSettingsApi = {
  get: (libraryId: string) =>
    api.get<PhotoLibrarySettings>(`/libraries/${encodeURIComponent(libraryId)}/photo-settings`),
  update: (libraryId: string, rawJpegPairing: boolean) =>
    api.put<PhotoLibrarySettings>(`/libraries/${encodeURIComponent(libraryId)}/photo-settings`, {
      raw_jpeg_pairing: rawJpegPairing,
    }),
};

export interface MemoryPhoto {
  id: string;
  library_id: string;
  title: string;
  poster_path?: string;
  taken_at: string;
  width?: number;
  height?: number;
  orientation?: number;
  updated_at: string;
}

export interface MemoryGroup {
  kind: 'on_this_day' | 'this_week';
  year: number;
  years_ago: number;
  title: string;
  total: number;
  cover: MemoryPhoto;
  items: MemoryPhoto[];
}

export interface MemoriesResponse {
  date: string;
  groups: MemoryGroup[];
}

export const memoriesApi = {
  /** date is the viewer's local YYYY-MM-DD, so "today" follows them. */
  get: (date: string) => api.get<MemoriesResponse>(`/photos/memories?date=${encodeURIComponent(date)}`),
};

export interface ManagedProfile {
  id: string;
  username: string;
  avatar_url?: string;
  has_pin: boolean;
  created_at: string;
  max_content_rating?: string | null;
  // When true (default) the profile sees the parent owner's library
  // grants. When false the profile uses its own library_access rows
  // — set explicit grants via userApi.setLibraries(profileId, [...])
  // to narrow what the profile can see.
  inherit_library_access: boolean;
  // Label restriction, inherited from the owner at creation.
  blocked_labels?: string[];
  allowed_labels?: string[];
}

export const profileApi = {
  list: () => api.get<ManagedProfile[]>('/profiles'),
  create: (username: string, avatar_url?: string, pin?: string) =>
    api.post<ManagedProfile>('/profiles', { username, avatar_url, pin }),
  update: (id: string, username: string, avatar_url?: string) =>
    api.patch<ManagedProfile>(`/profiles/${id}`, { username, avatar_url }),
  delete: (id: string) => api.delete(`/profiles/${id}`),
  setLibraryInherit: (id: string, inherit: boolean) =>
    api.put<void>(`/profiles/${id}/library-inherit`, { inherit }),
};

export const itemApi = {
  get: (id: string) => api.get<ItemDetail>(`/items/${id}`),
  exif: (id: string) => api.get<PhotoEXIF>(`/items/${id}/exif`),
  children: (id: string) =>
    api.requestList<ChildItem>(`/items/${id}/children`),
  progress: (id: string, viewOffsetMs: number, durationMs: number, state: 'playing' | 'paused' | 'stopped',
             decision?: 'directPlay' | 'directStream' | 'remux' | 'transcode', clientName?: string) =>
    api.put<void>(`/items/${id}/progress`, {
      view_offset_ms: viewOffsetMs,
      duration_ms: durationMs,
      state,
      // client_name drives the device picker in the cross-device
      // "Play on…" remote control. Browser builds derive a label
      // from userAgent + a "Web —" prefix so the user can tell the
      // browser apart from native clients in the picker. A cast reports
      // as the Chromecast it plays on (clientName).
      client_name: clientName ?? getClientName(),
      // decision feeds the analytics direct-vs-transcode split.
      ...(decision ? { decision } : {}),
    }),
  searchMatch: (id: string, query: string, year?: number) =>
    api.get<MatchCandidate[]>(`/items/${id}/match/search?query=${encodeURIComponent(query)}${year ? `&year=${year}` : ''}`),
  applyMatch: (id: string, tmdbId: number) =>
    api.post<void>(`/items/${id}/match`, { tmdb_id: tmdbId }),
  listPosters: (id: string, tmdbId: number) =>
    api.get<PosterCandidate[]>(`/items/${id}/posters?tmdb_id=${tmdbId}`),
  applyPoster: (id: string, url: string) =>
    api.post<void>(`/items/${id}/poster`, { url }),
  /** Admin: a picture for an item (a JPEG at most 1 MB — see fitCoverImage). */
  uploadPoster: (id: string, image: Blob) =>
    api.postBlob<void>(`/items/${id}/poster`, image),
  /** Admin: an album or artist has the picture from their files again. If
   *  they have none, that is a 409, and the old one stays. */
  resetPoster: (id: string) => api.delete(`/items/${id}/poster`),
  // Admin: a show's own episode order; null follows the library's again.
  // The server re-enriches the show's episodes when it changes.
  setEpisodeOrder: (id: string, order: EpisodeOrder | null) =>
    api.put<{ id: string; episode_order: EpisodeOrder | null }>(`/items/${id}/episode-order`, { episode_order: order }),
  // updateMetadata edits the title / summary / taken-at on items the
  // metadata agent doesn't enrich (home_video + photo). Each field is
  // "set when present" — pass undefined to leave a field unchanged,
  // empty string to clear (title rejects empty server-side). taken_at
  // accepts YYYY-MM-DD or full RFC3339; the server stores midnight UTC
  // for date-only inputs since the date-grouped grid only keys on
  // (year, month).
  updateMetadata: (id: string, fields: { title?: string; summary?: string; taken_at?: string }) =>
    api.patch<{ id: string; title: string; summary: string | null; originally_available_at: string | null }>(`/items/${id}`, fields),
  // editMetadata is the same endpoint for the movie / show / season /
  // episode editor: the fields it sets are locked against refreshes, and
  // unlock_fields releases locks.
  editMetadata: (id: string, fields: MetadataEdit) =>
    api.patch<MetadataEditResult>(`/items/${id}`, fields),
  // Admin bulk edit for a library selection: content rating, genres,
  // labels and locks on up to 500 items in one transaction. Locked fields
  // are skipped (and reported) unless the request unlocks them.
  bulkEdit: (body: BulkEditRequest) =>
    api.patch<BulkEditResult>('/items/bulk', body),
  remove: (id: string) => api.delete(`/items/${id}`),
  // Cross-device transfer — list distinct clients the user has
  // recently scrobbled from (drives the "Play on…" picker), and
  // broadcast a transfer event the receiving client filters by
  // target_client_name and starts playback on a match.
  listDevices: () =>
    api.get<{ client_name: string; last_seen: string }[]>(`/playback/devices`),
  transfer: (itemId: string, targetClientName: string, positionMs: number) =>
    api.post<void>(`/playback/transfer`, {
      item_id: itemId,
      target_client_name: targetClientName,
      position_ms: positionMs,
    }),
  addFavorite: (id: string) => api.post<void>(`/items/${id}/favorite`, {}),
  // Per-user star rating (0-10). setRating upserts; clearRating un-rates.
  setRating: (id: string, score: number) =>
    api.put<{ score: number }>(`/items/${id}/rating`, { score }),
  clearRating: (id: string) => api.delete(`/items/${id}/rating`),
  removeFavorite: (id: string) => api.delete(`/items/${id}/favorite`),
  listMarkers: (id: string) => api.requestList<Marker>(`/items/${id}/markers`),
  upsertMarker: (id: string, kind: 'intro' | 'credits', startMs: number, endMs: number) =>
    api.put<Marker>(`/items/${id}/markers/${kind}`, { start_ms: startMs, end_ms: endMs }),
  deleteMarker: (id: string, kind: 'intro' | 'credits') =>
    api.delete(`/items/${id}/markers/${kind}`),
  trickplayStatus: (id: string) =>
    api.get<{
      status: 'not_started' | 'pending' | 'done' | 'failed' | 'skipped';
      sprite_count?: number;
      interval_sec?: number;
      thumb_width?: number;
      thumb_height?: number;
      last_error?: string;
    }>(`/items/${id}/trickplay`),

  // Watching-status: per-user Plan to Watch / Watching / etc.
  // GET answers 200 with status "" when no row exists. Both answer with a
  // bare body, not the {data} envelope (see requestBare).
  getWatchStatus: (id: string) =>
    api.requestBare<WatchStatus>('GET', `/items/${id}/watch-status`),
  setWatchStatus: (id: string, status: WatchStatusValue) =>
    api.requestBare<WatchStatus>('PUT', `/items/${id}/watch-status`, { status }),
  clearWatchStatus: (id: string) =>
    api.delete(`/items/${id}/watch-status`),

  // Audiobook listening speed (0.5-3.0) and bookmarks, per user. {id} is
  // the book or one of its chapters (it resolves to the book); a new
  // bookmark goes on the playable item — the single-file book, or the
  // chapter being played. The list covers the whole book, in listening
  // order. Non-audiobooks are 422; a server without these routes is 404.
  getPlaybackRate: (id: string) =>
    api.get<PlaybackRate>(`/items/${id}/playback-rate`),
  setPlaybackRate: (id: string, rate: number) =>
    api.put<void>(`/items/${id}/playback-rate`, { rate }),
  listBookmarks: (id: string) =>
    api.get<Bookmark[]>(`/items/${id}/bookmarks`),
  addBookmark: (id: string, positionMs: number, note = '') =>
    api.post<Bookmark>(`/items/${id}/bookmarks`, { position_ms: positionMs, note }),
  updateBookmark: (bookmarkId: string, note: string) =>
    api.patch<void>(`/bookmarks/${bookmarkId}`, { note }),
  deleteBookmark: (bookmarkId: string) =>
    api.delete(`/bookmarks/${bookmarkId}`),

  // Played / unplayed without playing. On a show or season the server
  // applies it to every episode underneath that the caller can see.
  markWatched: (id: string) => api.post<void>(`/items/${id}/watched`, {}),
  markUnwatched: (id: string) => api.delete(`/items/${id}/watched`),
  // Hide an item from Continue Watching until it's played again.
  dismissContinueWatching: (id: string) =>
    api.post<void>(`/items/${id}/dismiss-continue-watching`, {}),
  // Show or season: which episode Play should start (see UpNext).
  upNext: (id: string) => api.get<UpNext>(`/items/${id}/up-next`),
};

export const subtitleApi = {
  search: (itemId: string, params: { lang?: string; query?: string } = {}) => {
    const qs = new URLSearchParams();
    if (params.lang) qs.set('lang', params.lang);
    if (params.query) qs.set('query', params.query);
    const suffix = qs.toString() ? `?${qs}` : '';
    return api.requestList<SubtitleSearchResult>(`/items/${itemId}/subtitles/search${suffix}`);
  },
  download: (itemId: string, body: {
    file_id: string;
    provider_file_id: number;
    language: string;
    title?: string;
    hearing_impaired?: boolean;
    rating?: number;
    download_count?: number;
  }) => api.post<ExternalSubtitle>(`/items/${itemId}/subtitles/download`, body),
  remove: (itemId: string, subId: string) =>
    api.delete(`/items/${itemId}/subtitles/${subId}`),
  // OCR is job-queued in v2.1+: POST returns 202 with a job descriptor,
  // and clients poll the GET endpoint until status is "completed" or
  // "failed". The synchronous v2.0 behavior 524'd behind reverse proxies
  // with sub-multi-minute response timeouts (Cloudflare Tunnel = 100 s)
  // for feature-length PGS tracks.
  ocr: (itemId: string, body: {
    file_id: string;
    stream_index: number;
    language?: string;
    title?: string;
    forced?: boolean;
    sdh?: boolean;
  }) => api.post<OCRJob>(`/items/${itemId}/subtitles/ocr`, body),
  ocrStatus: (itemId: string, jobId: string) =>
    api.get<OCRJob>(`/items/${itemId}/subtitles/ocr/${jobId}`),
  // Admin: the server-wide timing correction (ms, positive = later) of an
  // external subtitle or an embedded stream. The server shifts the cues it
  // serves, so every client gets corrected timing.
  setOffset: (subId: string, offsetMs: number) =>
    api.put<ExternalSubtitle>(`/subtitles/${subId}/offset`, { offset_ms: offsetMs }),
  setStreamOffset: (fileId: string, streamIndex: number, offsetMs: number) =>
    api.put<{ file_id: string; stream_index: number; offset_ms: number }>(
      `/files/${fileId}/subtitle-streams/${streamIndex}/offset`, { offset_ms: offsetMs }),
};

export interface OCRJob {
  job_id: string;
  status: 'running' | 'completed' | 'failed';
  file_id: string;
  stream_index: number;
  started_at: string;
  completed_at?: string;
  error?: string;
  subtitle?: ExternalSubtitle;
}

// ── Music discovery ───────────────────────────────────────────────────────────

/** An artist like another (GET /music/artists/{id}/similar). */
export interface SimilarArtist {
  id: string;
  title: string;
  poster_path?: string;
  updated_at: number;
  score: number;
  shared_genres: string[];
  co_listened: boolean;
}

/** A track an artist is credited on without being its album's artist. */
export interface ArtistAppearance {
  id: string;
  title: string;
  index?: number;
  disc_number?: number;
  duration_ms?: number;
  role: 'featured' | 'artist';
  album_id: string;
  album_title: string;
  album_year?: number;
  album_poster_path?: string;
  album_updated_at: number;
  album_artist_id?: string;
  album_artist_title?: string;
}

/** One instant-mix track: everything a player queue needs. */
export interface MixTrack {
  id: string;
  title: string;
  duration_ms?: number;
  index?: number;
  album_id: string;
  album_title: string;
  album_poster_path?: string;
  artist_id?: string;
  artist_title?: string;
  file_id: string;
  replaygain_track_gain?: number;
  replaygain_track_peak?: number;
  replaygain_album_gain?: number;
  replaygain_album_peak?: number;
}

export const musicApi = {
  similarArtists: async (artistId: string, limit = 20) =>
    (await api.requestList<SimilarArtist>(`/music/artists/${artistId}/similar?limit=${limit}`)).items,
  appearsOn: async (artistId: string) =>
    (await api.requestList<ArtistAppearance>(`/music/artists/${artistId}/appears-on`)).items,
  /** A fresh ~50-track mix seeded with a track, album or artist. */
  mix: async (seedId: string, limit = 50) =>
    (await api.requestList<MixTrack>(`/music/mix?seed=${encodeURIComponent(seedId)}&limit=${limit}`)).items
};

export const favoritesApi = {
  list: (limit = 100, offset = 0) =>
    api.requestList<FavoriteItem>(`/favorites?limit=${limit}&offset=${offset}`)
};

// ── Watchlist ─────────────────────────────────────────────────────────────────
// The caller's watching statuses as a list (GET /watchlist). Statuses are set
// and cleared through itemApi.setWatchStatus / clearWatchStatus.

export interface WatchlistItem {
  id: string;
  library_id: string;
  type: string;
  title: string;
  year?: number;
  /** Episode / season / track number. */
  index?: number;
  parent_id?: string;
  /** Season for an episode, album for a track, show for a season. */
  parent_title?: string;
  /** Season number for an episode. */
  parent_index?: number;
  grandparent_id?: string;
  /** Show for an episode, artist for a track. */
  grandparent_title?: string;
  /** The item's poster, else its parent's, else its grandparent's. */
  poster_path?: string;
  fanart_path?: string;
  thumb_path?: string;
  updated_at?: number; // the version of the pictures, see artworkUrl
  duration_ms?: number;
  watch_state: 'watched' | 'in_progress' | 'unwatched';
  status: WatchStatusValue;
  status_created_at: string;
  status_updated_at: string;
}

export type WatchlistSort = 'recent' | 'title';

export interface WatchlistQuery {
  status?: WatchStatusValue | 'all';
  type?: string;
  sort?: WatchlistSort;
  limit?: number;
  offset?: number;
}

export interface WatchlistStatusCount {
  total: number;
  types: Record<string, number>;
}

export interface WatchlistCounts {
  total: number;
  statuses: Record<WatchStatusValue, WatchlistStatusCount>;
}

export function watchlistQueryString(q: WatchlistQuery = {}): string {
  const p = new URLSearchParams();
  p.set('status', q.status ?? 'plan_to_watch');
  if (q.type) p.set('type', q.type);
  if (q.sort && q.sort !== 'recent') p.set('sort', q.sort);
  p.set('limit', String(q.limit ?? 50));
  p.set('offset', String(q.offset ?? 0));
  return p.toString();
}

export const watchlistApi = {
  list: (q: WatchlistQuery = {}) =>
    api.requestList<WatchlistItem>(`/watchlist?${watchlistQueryString(q)}`),
  counts: () => api.get<WatchlistCounts>('/watchlist/counts'),
};

// ── Live TV ───────────────────────────────────────────────────────────────────

export interface LiveTVChannel {
  id: string;
  tuner_id: string;
  tuner_name: string;
  tuner_type: string;
  number: string;
  callsign?: string;
  name: string;
  logo_url?: string;
  enabled: boolean;
  sort_order: number;
  created_at: string;
  updated_at: string;
}

export interface LiveTVNowNext {
  channel_id: string;
  program_id: string;
  title: string;
  subtitle?: string;
  starts_at: string;
  ends_at: string;
  season_num?: number;
  episode_num?: number;
}

export interface LiveTVTuner {
  id: string;
  type: string;
  name: string;
  config: Record<string, unknown>;
  tune_count: number;
  enabled: boolean;
  last_seen_at?: string;
  created_at: string;
  updated_at: string;
}

export interface LiveTVProgram {
  id: string;
  channel_id: string;
  title: string;
  subtitle?: string;
  description?: string;
  category?: string[];
  rating?: string;
  season_num?: number;
  episode_num?: number;
  original_air_date?: string;
  starts_at: string;
  ends_at: string;
}

export const liveTvApi = {
  channels: () => api.requestList<LiveTVChannel>('/tv/channels'),
  nowNext: () => api.requestList<LiveTVNowNext>('/tv/channels/now-next'),
  // Window is RFC3339 UTC; missing args means "now → now+4h" server-side.
  guide: (from?: string, to?: string) => {
    const qs = new URLSearchParams();
    if (from) qs.set('from', from);
    if (to) qs.set('to', to);
    const path = '/tv/guide' + (qs.toString() ? '?' + qs.toString() : '');
    return api.requestList<LiveTVProgram>(path);
  },
  // Stream URLs are used directly by the player; not fetched as JSON.
  streamUrl: (channelId: string) => `/api/v1/tv/channels/${channelId}/stream.m3u8`,

  // Admin endpoints for the settings UI.
  listTuners: () => api.requestList<LiveTVTuner>('/tv/tuners'),
  createTuner: (body: { type: string; name: string; config: Record<string, unknown>; tune_count?: number }) =>
    api.post<LiveTVTuner>('/tv/tuners', body),
  updateTuner: (id: string, body: { name: string; config: Record<string, unknown>; tune_count?: number; enabled?: boolean }) =>
    api.patch<LiveTVTuner>(`/tv/tuners/${id}`, body),
  deleteTuner: (id: string) => api.delete(`/tv/tuners/${id}`),
  rescanTuner: (id: string) => api.post<{ channel_count: number }>(`/tv/tuners/${id}/rescan`, {}),
  // POST (UDP broadcast has side effects) but returns a list envelope.
  // api.post unwraps .data — and since this handler uses respond.List,
  // .data is the array itself.
  discoverTuners: () =>
    api.post<Array<{ device_id: string; base_url: string; tune_count: number; model?: string }>>(
      '/tv/tuners/discover', {}),

  // EPG sources.
  listEPGSources: () => api.requestList<LiveTVEPGSource>('/tv/epg-sources'),
  createEPGSource: (body: { type: string; name: string; config: Record<string, unknown>; refresh_interval_min?: number }) =>
    api.post<LiveTVEPGSource>('/tv/epg-sources', body),
  deleteEPGSource: (id: string) => api.delete(`/tv/epg-sources/${id}`),
  refreshEPGSource: (id: string) =>
    api.post<{ programs_ingested: number; channels_auto_matched: number; unmapped_channels: number; skipped: number }>(
      `/tv/epg-sources/${id}/refresh`, {}),
  setChannelEPGID: (channelId: string, epgChannelID: string | null) =>
    api.patch<void>(`/tv/channels/${channelId}/epg-id`, { epg_channel_id: epgChannelID }),
  listUnmappedChannels: () =>
    api.requestList<{ id: string; number: string; callsign?: string; name: string; logo_url?: string }>('/tv/channels/unmapped'),
  listEPGIDs: () => api.requestList<string>('/tv/epg-ids'),
  // Include disabled channels in the listing (admin view).
  listAllChannels: () => api.requestList<LiveTVChannel>('/tv/channels?enabled=false'),
  setChannelEnabled: (channelId: string, enabled: boolean) =>
    api.patch<void>(`/tv/channels/${channelId}`, { enabled }),
  reorderChannels: (channelIDs: string[]) =>
    api.put<void>('/tv/channels/order', { channel_ids: channelIDs }),

  // Live broadcasts ("go live" / RTMP ingest). A broadcast is an rtmp tuner
  // device; delete it with deleteTuner(tuner_id).
  listBroadcasts: () => api.requestList<LiveTVBroadcast>('/tv/broadcasts'),
  createBroadcast: (name: string) =>
    api.post<LiveTVBroadcast>('/tv/broadcasts', { name }),

  // DVR.
  listSchedules: () => api.requestList<LiveTVSchedule>('/tv/schedules'),
  createSchedule: (body: Partial<LiveTVSchedule> & { type: string }) =>
    api.post<LiveTVSchedule>('/tv/schedules', body),
  deleteSchedule: (id: string) => api.delete(`/tv/schedules/${id}`),
  listRecordings: (status?: string) =>
    api.requestList<LiveTVRecording>('/tv/recordings' + (status ? `?status=${status}` : '')),
  cancelRecording: (id: string) => api.delete(`/tv/recordings/${id}`),
  // Admin: queue commercial detection / re-run post-processing (202).
  detectCommercials: (id: string) => api.post<{ postprocess_status: string }>(`/tv/recordings/${id}/detect-commercials`),
  reprocessRecording: (id: string) => api.post<{ postprocess_status: string }>(`/tv/recordings/${id}/postprocess`),
};

export interface LiveTVBroadcast {
  tuner_id: string;
  channel_id?: string;
  name: string;
  stream_key: string;
  ingest_url: string;
  enabled: boolean;
  is_live: boolean;
}

export interface LiveTVSchedule {
  id: string;
  type: 'once' | 'series' | 'channel_block';
  program_id?: string;
  channel_id?: string;
  title_match?: string;
  new_only: boolean;
  time_start?: string;
  time_end?: string;
  padding_pre_sec: number;
  padding_post_sec: number;
  priority: number;
  retention_days?: number;
  enabled: boolean;
}

export interface LiveTVRecording {
  id: string;
  schedule_id?: string;
  channel_id: string;
  channel_number: string;
  channel_name: string;
  channel_logo?: string;
  program_id?: string;
  title: string;
  subtitle?: string;
  season_num?: number;
  episode_num?: number;
  status: 'scheduled' | 'recording' | 'completed' | 'failed' | 'cancelled' | 'superseded';
  starts_at: string;
  ends_at: string;
  item_id?: string;
  error?: string;
  // DVR post-processing; both absent when it never ran for this recording.
  postprocess_status?: 'queued' | 'processing' | 'processed' | 'failed';
  postprocess_message?: string;
}

export interface LiveTVEPGSource {
  id: string;
  type: string;
  name: string;
  config: Record<string, unknown>;
  refresh_interval_min: number;
  enabled: boolean;
  last_pull_at?: string;
  last_error?: string;
  created_at: string;
  updated_at: string;
}

// ── Analytics ─────────────────────────────────────────────────────────────────

export interface AnalyticsOverview {
  total_items: number;
  total_files: number;
  total_size_bytes: number;
  total_plays: number;
  total_watch_time_ms: number;
}

export interface LibraryAnalytics {
  id: string;
  name: string;
  type: string;
  item_count: number;
  total_size_bytes: number;
  res_4k: number;
  res_1080p: number;
  res_720p: number;
  res_sd: number;
}

export interface CodecCount   { codec: string;     count: number; }
export interface ContainerCount { container: string; count: number; }
export interface DayCount     { date: string;       count: number; }
export interface DayBytes     { date: string;       bytes: number; }

export interface TopPlayedItem {
  id: string;
  title: string;
  year?: number;
  type: string;
  poster_path?: string;
  parent_title?: string; // show/artist for episodes/tracks
  play_count: number;
}

export interface RecentPlay {
  title: string;
  year?: number;
  type: string;
  parent_title?: string;
  user_name?: string;
  occurred_at: string; // RFC 3339, UTC
  client_name?: string;
  duration_ms?: number;
}

export interface TopUser {
  user_id: string;
  username: string;
  play_count: number;
  watch_time_ms: number;
}

export interface ClientCount { client: string; count: number; }
export interface HourCount  { hour: number;  count: number; }

export interface CompletionStats {
  plays: number;      // plays of media with a known runtime
  completed: number;  // final position reached >= 90%
}

export interface DayStreamTypes {
  date: string;
  direct_play?: number;   // directPlay (absent on servers before the split)
  direct_stream?: number; // directStream + remux (absent on servers before the split)
  transcode: number;
  unknown: number;        // no decision attributed (older history, or a client that didn't report one)
  direct: number;         // direct_play + direct_stream — kept for backward compatibility
}

// Same four-way split as DayStreamTypes, per client, over the page's range.
export interface ClientStreamTypes {
  client: string;         // client_name, or 'Unknown client'
  direct_play: number;
  direct_stream: number;
  transcode: number;
  unknown: number;
  total: number;
}

export interface StreamTotals {
  direct_play: number;
  direct_stream: number;
  transcode: number;
  unknown: number;
}

export interface AnalyticsData {
  range_days: number;
  overview: AnalyticsOverview;
  libraries: LibraryAnalytics[];
  video_codecs: CodecCount[];
  containers: ContainerCount[];
  plays_by_day: DayCount[];
  bandwidth_by_day: DayBytes[];
  top_played: TopPlayedItem[];
  recent_plays: RecentPlay[];
  top_users: TopUser[];
  clients: ClientCount[];
  plays_by_hour: HourCount[];
  completion: CompletionStats;
  stream_types_by_day: DayStreamTypes[];
  stream_types_by_client?: ClientStreamTypes[]; // top 8 by total; absent on older servers
  stream_totals?: StreamTotals;                 // absent on older servers
}

export const analyticsApi = {
  // tz makes the server bucket the per-day charts in the viewer's local days;
  // days selects the 7/30/90 window; refresh bypasses the server-side
  // 5-minute cache (manual refresh button).
  get: (opts?: { refresh?: boolean; days?: number }) => {
    const params = new URLSearchParams();
    try {
      params.set('tz', Intl.DateTimeFormat().resolvedOptions().timeZone);
    } catch { /* no Intl zone — server defaults to UTC */ }
    if (opts?.days) params.set('days', String(opts.days));
    if (opts?.refresh) params.set('refresh', 'true');
    return api.get<AnalyticsData>(`/analytics?${params}`);
  }
};

// ── Webhooks ──────────────────────────────────────────────────────────────────

export interface WebhookEndpoint {
  id: string;
  url: string;
  events: string[];
  enabled: boolean;
}

export const webhookApi = {
  list: () => api.requestList<WebhookEndpoint>('/webhooks'),
  create: (body: { url: string; secret?: string; events: string[] }) =>
    api.post<WebhookEndpoint>('/webhooks', body),
  update: (id: string, body: { url?: string; secret?: string; events?: string[]; enabled?: boolean }) =>
    api.patch<WebhookEndpoint>(`/webhooks/${id}`, body),
  del: (id: string) => api.del(`/webhooks/${id}`),
  test: (id: string) => api.post<void>(`/webhooks/${id}/test`)
};

// ── Notification agents (admin) ───────────────────────────────────────────────
// Server-wide Discord / Telegram / ntfy / Gotify / email channels
// (Settings → Notifications). Secrets are write-only: responses carry
// secret_configured, never the value.

export type NotificationAgentKind = 'discord' | 'telegram' | 'ntfy' | 'gotify' | 'email';

export interface NotificationAgentConfig {
  chat_id?: string;
  server_url?: string;
  topic?: string;
  recipients?: string[];
}

export interface NotificationAgent {
  id: string;
  kind: NotificationAgentKind;
  name: string;
  enabled: boolean;
  events: string[];
  config: NotificationAgentConfig;
  secret_configured: boolean;
  allow_private_network: boolean;
  last_success_at: string | null;
  last_error: string | null;
  last_error_at: string | null;
  created_at: string;
  updated_at: string;
}

export interface NotificationAgentEvent {
  key: string;
  label: string;
  description: string;
  group: 'requests' | 'library' | 'server';
  default_for: NotificationAgentKind[];
}

export interface NotificationAgentCreateInput {
  kind: NotificationAgentKind;
  name: string;
  enabled?: boolean;
  events?: string[];
  config?: NotificationAgentConfig;
  secret?: string;
  allow_private_network?: boolean;
}

export interface NotificationAgentUpdateInput {
  name?: string;
  enabled?: boolean;
  events?: string[];
  config?: NotificationAgentConfig;
  /** Blank or omitted keeps the stored secret. */
  secret?: string;
  clear_secret?: boolean;
  allow_private_network?: boolean;
}

export interface NotificationAgentTestResult {
  ok: boolean;
  error?: string;
}

export const notificationAgentApi = {
  list: () => api.requestList<NotificationAgent>('/admin/notification-agents'),
  events: () => api.get<NotificationAgentEvent[]>('/admin/notification-agents/events'),
  create: (body: NotificationAgentCreateInput) =>
    api.post<NotificationAgent>('/admin/notification-agents', body),
  update: (id: string, body: NotificationAgentUpdateInput) =>
    api.patch<NotificationAgent>(`/admin/notification-agents/${id}`, body),
  del: (id: string) => api.del(`/admin/notification-agents/${id}`),
  test: (id: string) => api.post<NotificationAgentTestResult>(`/admin/notification-agents/${id}/test`)
};

// ── Podcast feed subscriptions (admin) ───────────────────────────────────────

export interface PodcastFeed {
  id: string;
  library_id: string;
  feed_url: string;
  title: string;
  author?: string;
  description?: string;
  image_url?: string;
  site_url?: string;
  language?: string;
  /** Folder the episodes download into. */
  folder: string;
  auto_download: boolean;
  /** Downloaded episodes kept, newest first. 0 keeps all. */
  keep_latest: number;
  last_checked_at?: string;
  last_error?: string;
  /** The podcast item in the library, once an episode has been scanned. */
  show_item_id?: string;
  /** Present in list responses. */
  episode_count?: number;
  downloaded_count?: number;
  created_at: string;
}

export type PodcastEpisodeStatus = 'available' | 'downloading' | 'downloaded' | 'failed' | 'removed';

export interface PodcastEpisode {
  id: string;
  feed_id: string;
  title: string;
  description?: string;
  published_at?: string;
  duration_ms?: number;
  enclosure_length?: number;
  season?: number;
  episode?: number;
  status: PodcastEpisodeStatus;
  error?: string;
  /** The library item, once the downloaded file has been scanned. */
  media_item_id?: string;
  downloaded_at?: string;
}

export interface PodcastSubscribeInput {
  library_id: string;
  feed_url: string;
  /** Default true. */
  auto_download?: boolean;
  /** Default 0 (keep all). */
  keep_latest?: number;
  /** Newest episodes to download now. Default 1. */
  download_latest?: number;
}

export interface PodcastRefreshResult {
  new_episodes: number;
  downloading: number;
  removed: number;
  not_modified: boolean;
}

export const podcastApi = {
  listFeeds: (libraryId?: string) =>
    api.requestList<PodcastFeed>(
      libraryId ? `/admin/podcast-feeds?library_id=${encodeURIComponent(libraryId)}` : '/admin/podcast-feeds'
    ),
  getFeed: (id: string) => api.get<PodcastFeed>(`/admin/podcast-feeds/${id}`),
  subscribe: (body: PodcastSubscribeInput) => api.post<PodcastFeed>('/admin/podcast-feeds', body),
  updateFeed: (id: string, body: { auto_download?: boolean; keep_latest?: number }) =>
    api.patch<PodcastFeed>(`/admin/podcast-feeds/${id}`, body),
  unsubscribe: (id: string, deleteFiles: boolean) =>
    api.del(`/admin/podcast-feeds/${id}${deleteFiles ? '?delete_files=true' : ''}`),
  refresh: (id: string) => api.post<PodcastRefreshResult>(`/admin/podcast-feeds/${id}/refresh`),
  episodes: (id: string, limit = 50, offset = 0) =>
    api.requestList<PodcastEpisode>(`/admin/podcast-feeds/${id}/episodes?limit=${limit}&offset=${offset}`),
  download: (episodeId: string) => api.post<PodcastEpisode>(`/admin/podcast-episodes/${episodeId}/download`),
  deleteDownload: (episodeId: string) => api.del(`/admin/podcast-episodes/${episodeId}/download`)
};

// ── Import from Plex / Jellyfin / Emby (admin) ───────────────────────────────

export type ImportKind = 'plex' | 'jellyfin' | 'emby';

export interface ImportAccount {
  id: string;
  name: string;
  /** The source shows this account's watched state, resume points, ratings
   *  and playlists. A Plex server does only for its owner; other Plex
   *  accounts bring their play history (and watched state from it). */
  full_state: boolean;
  /** The OnScreen user with the same name, if any. */
  suggested_user_id?: string;
}

export interface ImportConnection {
  kind: ImportKind;
  server_name: string;
  version: string;
  accounts: ImportAccount[];
}

export interface ImportOptions {
  watched: boolean;
  ratings: boolean;
  favorites: boolean;
  playlists: boolean;
  history: boolean;
}

export interface ImportAccountMapping {
  account_id: string;
  account_name?: string;
  user_id: string;
}

export interface ImportCounts {
  watched: number;
  resume_points: number;
  plays: number;
  ratings: number;
  favorites: number;
  playlists: number;
  playlist_items: number;
}

export interface ImportStats {
  source_items?: number;
  referenced?: number;
  matched?: number;
  unmatched?: number;
  plays_outside_retention?: number;
  planned?: ImportCounts;
  written?: ImportCounts;
  write_progress?: number;
}

export type ImportStatus = 'running' | 'succeeded' | 'failed' | 'cancelled';

export interface ImportJob {
  id: string;
  source_kind: ImportKind;
  source_url: string;
  server_name?: string;
  status: ImportStatus;
  dry_run: boolean;
  options: Partial<ImportOptions>;
  mapping: ImportAccountMapping[];
  phase: string;
  stats: ImportStats;
  /** A sample of the source items nothing here matched. */
  unmatched: string[];
  error?: string;
  created_at: string;
  updated_at: string;
  finished_at?: string;
}

export interface ImportSource {
  kind: ImportKind;
  url: string;
  token: string;
}

export const importApi = {
  connect: (src: ImportSource) => api.post<ImportConnection>('/admin/imports/connect', src),
  start: (body: ImportSource & { mapping: ImportAccountMapping[]; options: ImportOptions; dry_run: boolean }) =>
    api.post<ImportJob>('/admin/imports', body),
  list: () => api.requestList<ImportJob>('/admin/imports'),
  get: (id: string) => api.get<ImportJob>(`/admin/imports/${id}`),
  cancel: (id: string) => api.post<void>(`/admin/imports/${id}/cancel`)
};

// ── Plugins (admin) ───────────────────────────────────────────────────────────

export type PluginRole = 'notification' | 'metadata' | 'task';

export interface Plugin {
  id: string;
  name: string;
  role: PluginRole;
  transport: string;
  endpoint_url: string;
  allowed_hosts: string[];
  enabled: boolean;
  created_at: string;
  updated_at: string;
}

export interface PluginCreateInput {
  name: string;
  role: PluginRole;
  endpoint_url: string;
  allowed_hosts?: string[];
  enabled?: boolean;
}

export interface PluginUpdateInput {
  name?: string;
  endpoint_url?: string;
  allowed_hosts?: string[];
  enabled?: boolean;
}

export const pluginApi = {
  list: () => api.requestList<Plugin>('/admin/plugins'),
  create: (body: PluginCreateInput) => api.post<Plugin>('/admin/plugins', body),
  update: (id: string, body: PluginUpdateInput) => api.patch<Plugin>(`/admin/plugins/${id}`, body),
  del: (id: string) => api.del(`/admin/plugins/${id}`),
  test: (id: string) => api.post<void>(`/admin/plugins/${id}/test`)
};

// ── Active Sessions ───────────────────────────────────────────────────────────

export interface ActiveSession {
  id: string;
  decision: string;
  position_ms: number;
  client_name?: string;
  started_at: string;
  title: string;
  year?: number;
  type?: string;
  poster_path?: string;
  parent_title?: string; // show/artist for episodes/tracks
  duration_ms?: number;
  bitrate_kbps?: number;
  selected_rendition?: string; // ABR rung the player settled on
  // ── Who / where / why (absent on older servers) ──
  user_id?: string;
  username?: string;        // owning account (for a managed profile, its owner)
  profile_name?: string;    // managed profile name, when the viewer is one
  client_ip?: string;       // admins only
  location?: 'lan' | 'remote';
  source?: StreamFormat;
  output?: StreamFormat;    // absent for direct play (the output IS the source)
  transcode_reasons?: string[];
  /** Whether POST /sessions/{id}/stop can act on this card. */
  can_stop?: boolean;
  /** Set when the direct play is of an optimized version, not the source. */
  optimized_version?: { id: string; profile?: string; label?: string };
}

/** One side of a Now Playing card's source → output line. Codec/container
 *  values are scanner identifiers ("hevc", "truehd", "matroska"; "hls"). */
export interface StreamFormat {
  container?: string;
  video_codec?: string;
  audio_codec?: string;
  width?: number;
  height?: number;
  bitrate_kbps?: number;
  audio_channels?: number;
  hdr?: string;
  /** Output only: the audio goes to the viewer's AV receiver undecoded
   *  (copied, or re-encoded to E-AC-3 / AC-3 for it). */
  audio_passthrough?: boolean;
}

export const sessionsApi = {
  list: () => api.get<ActiveSession[]>('/sessions'),
  /** Stop a session from the dashboard. No seg token needed — the Bearer
   *  identifies the caller; owners may stop their own sessions and ADMINS
   *  may stop anyone's (audit-logged server-side). The server revokes the
   *  seg token from the session record. */
  stop: (sessionId: string) => api.del(`/transcode/sessions/${sessionId}`),
  /** Admin "stop this stream" for EVERY playback mode (direct play too):
   *  tears down a server session, messages the viewer over SSE and briefly
   *  refuses that device's stream. 404 = the stream already ended. The id is
   *  percent-encoded (direct-play ids embed the client address, e.g. an IPv6
   *  "::1|item|user"); the server unescapes it before matching. */
  adminStop: (sessionId: string, message?: string) =>
    api.post<void>(`/sessions/${encodeURIComponent(sessionId)}/stop`, message ? { message } : {})
};

// ── Hub (home page) ──────────────────────────────────────────────────────────

export interface HubItem {
  id: string;
  title: string;
  /** Parent show name — set only for episode tiles in recently-added strips. */
  show_title?: string;
  type: string;
  year?: number;
  poster_path?: string;
  fanart_path?: string;
  thumb_path?: string;
  view_offset_ms?: number;
  duration_ms?: number;
  updated_at: number;
  /** Episode tiles in Next Up: position within the show. */
  season_number?: number;
  episode_number?: number;
  /** Last episode of a multi-episode file; absent for a single episode. */
  episode_number_end?: number;
  show_id?: string;
}

export interface HubLibraryRow {
  library_id: string;
  library_name: string;
  library_type: string;
  items: HubItem[];
}

/** A promoted collection on the home screen (layout key collection:<id>). */
export interface HubCollectionRow {
  collection_id: string;
  name: string;
  items: HubItem[];
}

export interface HubData {
  // Legacy combined feed; clients should prefer the split arrays
  // below. Kept for backward compatibility — same items as
  // continue_watching_tv + continue_watching_movies + continue_watching_other.
  continue_watching: HubItem[];
  // Pre-split rows: TV episodes (one tile per show), movies, and
  // a fallback bucket for audiobooks / podcasts / anything else
  // that ends up in-progress. Empty arrays when there's nothing.
  continue_watching_tv?: HubItem[];
  continue_watching_movies?: HubItem[];
  continue_watching_other?: HubItem[];
  recently_added: HubItem[];
  recently_added_by_library: HubLibraryRow[];
  // Global "what others are watching" row aggregated from watch_events
  // over the last 7 days. Same content for every user (no
  // personalisation), filtered to library access + parental ceiling.
  trending: HubItem[];
  // The next unwatched episode of each show the caller is part-way
  // through (last episode finished, next one not started).
  next_up?: HubItem[];
  // Items the caller marked Plan to Watch, newest first.
  plan_to_watch?: HubItem[];
  // Collections an admin put on the home screen, with the members the
  // caller can see (v2.6+).
  collection_rows?: HubCollectionRow[];
}

// What the Play button on a show or season should start.
//   resume  — an episode is part-watched
//   next    — the episode after the last one finished
//   start   — nothing watched yet (first episode)
//   rewatch — everything watched (first episode again)
//   none    — no playable episodes
export interface UpNext {
  mode: 'resume' | 'next' | 'start' | 'rewatch' | 'none';
  episode?: {
    id: string;
    title: string;
    season_id: string;
    season_number: number;
    episode_number: number;
    episode_number_end?: number;
    view_offset_ms?: number;
    duration_ms?: number;
    thumb_path?: string;
  };
}

export const hubApi = {
  get: () => api.get<HubData>('/hub')
};

// ── Search ────────────────────────────────────────────────────────────────────

export interface SearchResult {
  id: string;
  library_id: string;
  title: string;
  type: string;
  year?: number;
  poster_path?: string;
  thumb_path?: string;
  updated_at?: number; // the version of the pictures, see artworkUrl
}

export const searchApi = {
  search: (query: string, libraryId?: string, limit = 20) => {
    const params = new URLSearchParams({ q: query, limit: String(limit) });
    if (libraryId) params.set('library_id', libraryId);
    return api.get<SearchResult[]>(`/search?${params}`);
  }
};

// ── Watch History ─────────────────────────────────────────────────────────

export interface WatchHistoryItem {
  id: string;
  media_id: string;
  title: string;
  type: string;
  year?: number;
  thumb_path?: string;
  updated_at?: number; // the version of the pictures, see artworkUrl
  client_name?: string;
  duration_ms?: number;
  occurred_at: string;
}

export const historyApi = {
  list: (limit = 50, offset = 0) =>
    api.requestList<WatchHistoryItem>(`/history?limit=${limit}&offset=${offset}`)
};

// ── Transcode ─────────────────────────────────────────────────────────────────

export interface TranscodeSession {
  session_id: string;
  playlist_url: string;
  token: string;
  start_offset_sec: number;
  // Seconds to seek forward in the stream on startup to skip the
  // silent head of seg 0 when mid-stream AAC re-encode needs
  // warmup. Scrubber offset stays at start_offset_sec; the player
  // just starts playback at (start_offset_sec + seg0_audio_gap_sec).
  seg0_audio_gap_sec: number;
  // Segment container: 'ts' (MPEG-TS) or 'fmp4' (.m4s + init). Absent on a
  // pre-encoded ladder and on older servers — read the playlist then. A
  // Chromecast needs it up front (hlsSegmentFormat in the LOAD).
  segment_format?: 'ts' | 'fmp4';
  // Night mode filters this session's sound. Absent: it doesn't, whatever was
  // asked (an older server, no worker that can, no sound track).
  night_mode?: boolean;
  // The fastest speed the conversion keeps up with, when that is above 1.
  playback_rate?: number;
}

/** The transcode-start body (POST /items/{id}/transcode), for callers that
 *  build it themselves (the Chromecast sender) rather than through start(). */
export interface TranscodeStartBody {
  file_id?: string;
  height: number;
  position_ms: number;
  video_copy: boolean;
  audio_stream_index?: number | null;
  // Explicit codec answers beat the X-Client-Capabilities header (both ways).
  supports_hevc?: boolean;
  burn_subtitle_stream_index?: number;
  night_mode?: boolean;
}

export interface PlaybackDecision {
  decision: string;
  file_id: string;
  reason?: string;
  max_bitrate_kbps?: number;
  optimized_version?: OptimizedVersion;
  source_decision?: string;
  source_reason?: string;
  // Night mode was asked for and this verdict includes it.
  night_mode?: boolean;
}

export const transcodeApi = {
  // burnSubtitleStreamIndex is an image subtitle's ABSOLUTE stream index
  // (subtitle_streams[].index) to burn into the picture — a full re-encode,
  // so the caller sends videoCopy false with it. Sent only when set; the
  // server answers 400 INVALID_SUBTITLE_STREAM / SUBTITLE_NOT_IMAGE /
  // BURN_IN_UNSUPPORTED when it can't.
  // extras.nightMode and extras.playbackRate (only above 1x) are requests the
  // response answers: a field it leaves out was not applied.
  start: (itemId: string, height: number, positionMs: number, fileId?: string, videoCopy?: boolean, audioStreamIndex?: number, supportsHEVC?: boolean, supportsAV1?: boolean, burnSubtitleStreamIndex?: number, extras: { nightMode?: boolean; playbackRate?: number } = {}) =>
    api.post<TranscodeSession>(`/items/${itemId}/transcode`, {
      file_id: fileId,
      height,
      position_ms: positionMs,
      video_copy: videoCopy ?? false,
      audio_stream_index: audioStreamIndex ?? null,
      supports_hevc: supportsHEVC ?? false,
      supports_av1: supportsAV1 ?? false,
      ...(burnSubtitleStreamIndex !== undefined ? { burn_subtitle_stream_index: burnSubtitleStreamIndex } : {}),
      ...(extras.nightMode ? { night_mode: true } : {}),
      ...((extras.playbackRate ?? 1) > 1 ? { playback_rate: extras.playbackRate } : {})
    }),
  // Server-authoritative play decision (capability profiles). Returns the
  // server's verdict for a file given the client's X-Client-Capabilities header.
  // The web sends optimized=1, so a source that would transcode may come back
  // as directPlay of an optimized_version (reason optimized_version), with the
  // source's own verdict in source_decision. docs/capability-profiles.md.
  decide: (itemId: string, fileId?: string, nightMode = false) =>
    api.post<PlaybackDecision>(`/items/${itemId}/playback-decision`,
      { ...(fileId ? { file_id: fileId } : {}), ...(nightMode ? { night_mode: true } : {}) }),
  // The same two calls made on another device's behalf: `caps` is that
  // device's X-Client-Capabilities profile (a Chromecast's, see
  // #lib/cast), sent instead of this browser's for these calls only.
  decideFor: (itemId: string, caps: string, fileId?: string, nightMode = false) =>
    api.postWithHeaders<PlaybackDecision>(`/items/${itemId}/playback-decision`,
      { ...(fileId ? { file_id: fileId } : {}), ...(nightMode ? { night_mode: true } : {}) },
      { 'X-Client-Capabilities': caps }),
  startFor: (itemId: string, caps: string, body: TranscodeStartBody) =>
    api.postWithHeaders<TranscodeSession>(`/items/${itemId}/transcode`, body,
      { 'X-Client-Capabilities': caps }),
  stop: (sessionId: string, token: string) =>
    api.del(`/transcode/sessions/${sessionId}?token=${encodeURIComponent(token)}`)
};

// ── Audit Log ─────────────────────────────────────────────────────────────────

export interface AuditLogEntry {
  id: string;
  user_id: string | null;
  action: string;
  target: string | null;
  detail: any;
  ip_addr: string | null;
  created_at: string;
}

export const auditApi = {
  list: (limit = 50, offset = 0) =>
    api.get<AuditLogEntry[]>(`/audit?limit=${limit}&offset=${offset}`)
};

// ── Notifications ────────────────────────────────────────────────────────────

export interface Notification {
  id: string;
  type: string;
  title: string;
  body: string;
  item_id?: string;
  read: boolean;
  created_at: number;
}

export const notificationApi = {
  list: (limit = 20, offset = 0) =>
    api.get<Notification[]>(`/notifications?limit=${limit}&offset=${offset}`),
  unreadCount: () =>
    api.get<{ count: number }>('/notifications/unread-count'),
  markRead: (id: string) =>
    api.post<void>(`/notifications/${id}/read`, {}),
  markAllRead: () =>
    api.post<void>('/notifications/read-all', {}),
};

// ── Scheduled Tasks (admin) ──────────────────────────────────────────────────

export interface ScheduledTask {
  id: string;
  name: string;
  task_type: string;
  config: Record<string, unknown>;
  cron_expr: string;
  enabled: boolean;
  last_run_at: string | null;
  next_run_at: string;
  last_status: string;
  last_error: string;
  created_at: string;
  updated_at: string;
}

export interface TaskRun {
  id: string;
  task_id: string;
  started_at: string;
  ended_at: string | null;
  status: string;
  output: string;
  error: string;
}

export interface CreateTaskBody {
  name: string;
  task_type: string;
  cron_expr: string;
  config?: Record<string, unknown>;
  enabled?: boolean;
}

export interface UpdateTaskBody {
  name?: string;
  task_type?: string;
  cron_expr?: string;
  config?: Record<string, unknown>;
  enabled?: boolean;
}

export const tasksApi = {
  list: () => api.get<ScheduledTask[]>('/admin/tasks'),
  types: () => api.get<string[]>('/admin/tasks/types'),
  create: (body: CreateTaskBody) => api.post<ScheduledTask>('/admin/tasks', body),
  update: (id: string, body: UpdateTaskBody) =>
    api.patch<ScheduledTask>(`/admin/tasks/${id}`, body),
  del: (id: string) => api.del(`/admin/tasks/${id}`),
  runNow: (id: string) => api.post<{ queued: boolean }>(`/admin/tasks/${id}/run`, {}),
  runs: (id: string, limit = 50) =>
    api.get<TaskRun[]>(`/admin/tasks/${id}/runs?limit=${limit}`)
};

// ── Discover (TMDB search for the request UI) ────────────────────────────────

export interface DiscoverItem {
  type: 'movie' | 'show';
  tmdb_id: number;
  title: string;
  year?: number;
  overview?: string;
  rating?: number;
  poster_url?: string;
  fanart_url?: string;
  in_library: boolean;
  library_item_id?: string;
  has_active_request: boolean;
  active_request_id?: string;
  active_request_status?: string;
  // Shows in the caller's library only: aired seasons the library doesn't
  // fully hold ([] = nothing missing). Absent otherwise.
  missing_seasons?: number[];
  // In the library with aired seasons missing ("Request more seasons").
  partially_available?: boolean;
}

/** One season of a show for the request season picker
 *  (GET /discover/tv/{tmdb_id}/seasons). Specials (0) come last. */
export interface SeasonInfo {
  season_number: number;
  name: string;
  episode_count: number;
  aired_episodes: number;
  air_date: string | null; // YYYY-MM-DD
  poster_url?: string;
  // Episodes on disk in libraries the caller can see.
  owned_episodes: number;
  // Status of the caller's active request covering this season, or null.
  requested: 'pending' | 'approved' | 'downloading' | null;
  request_id?: string;
}

export const discoverApi = {
  search: (q: string, limit = 20) =>
    api.get<DiscoverItem[]>(`/discover/search?q=${encodeURIComponent(q)}&limit=${limit}`),
  /** A show's seasons with library + request state, for the season picker. */
  seasons: (tmdbId: number) => api.get<SeasonInfo[]>(`/discover/tv/${encodeURIComponent(String(tmdbId))}/seasons`),
};

// ── Media Requests ───────────────────────────────────────────────────────────

export type RequestStatus =
  | 'pending'
  | 'approved'
  | 'declined'
  | 'downloading'
  | 'available'
  | 'failed';

export interface MediaRequest {
  id: string;
  user_id: string;
  type: 'movie' | 'show';
  tmdb_id: number;
  title: string;
  year?: number;
  poster_url?: string;
  overview?: string;
  status: RequestStatus;
  seasons?: number[];
  requested_service_id?: string;
  quality_profile_id?: number;
  root_folder?: string;
  service_id?: string;
  decline_reason?: string;
  decided_by?: string;
  decided_at?: string;
  fulfilled_item_id?: string;
  fulfilled_at?: string;
  // True when the server approved the request on creation (the requester
  // has auto-approve for this type, or is an admin) and handed it to
  // Radarr/Sonarr. A failed hand-off leaves it pending and false.
  auto_approved: boolean;
  created_at: string;
  updated_at: string;
  // Who asked. Set on admin (scope=all) listings.
  username?: string;
  // Live Radarr/Sonarr state for approved/downloading requests, refreshed
  // by the server's arr sync. Absent until the first sync after approval.
  download?: RequestDownload;
  // Show requests: requested seasons already complete in the library while
  // the rest are still coming ("partially available"; status is unchanged).
  seasons_available?: number[];
}

// searching      — monitored in *arr, no release grabbed yet
// queued         — grabbed, waiting in the download client
// downloading    — transferring (progress/eta set)
// import_pending — downloaded, waiting for *arr to import
// stalled        — the download client reports no progress / a warning
// failed         — the grab or import failed (message says why)
export interface RequestDownload {
  state: 'searching' | 'queued' | 'downloading' | 'import_pending' | 'stalled' | 'failed';
  progress?: number; // 0..1
  eta?: string; // RFC3339
  size_bytes?: number;
  message?: string;
  updated_at: string;
}

export interface CreateRequestBody {
  type: 'movie' | 'show';
  tmdb_id: number;
  seasons?: number[];
  requested_service_id?: string;
  quality_profile_id?: number;
  root_folder?: string;
}

export interface ApproveRequestBody {
  service_id?: string;
  quality_profile_id?: number;
  root_folder?: string;
}

function buildRequestsQuery(params: {
  scope?: 'mine' | 'all';
  status?: RequestStatus;
  limit?: number;
  offset?: number;
}): string {
  const qs = new URLSearchParams();
  if (params.scope === 'all') qs.set('scope', 'all');
  if (params.status) qs.set('status', params.status);
  qs.set('limit', String(params.limit ?? 50));
  qs.set('offset', String(params.offset ?? 0));
  return qs.toString();
}

export const requestsApi = {
  list: (params: { status?: RequestStatus; limit?: number; offset?: number } = {}) =>
    api.requestList<MediaRequest>(`/requests?${buildRequestsQuery({ scope: 'mine', ...params })}`),
  get: (id: string) => api.get<MediaRequest>(`/requests/${id}`),
  create: (body: CreateRequestBody) => api.post<CreatedRequest>('/requests', body),
  cancel: (id: string) => api.post<void>(`/requests/${id}/cancel`),
  /** The caller's own request allowance (can_request + per-type quota). */
  quota: () => api.get<RequestQuota>('/requests/quota'),
};

/** POST /requests response: the request plus whether it went over the
 *  requester's quota (and so waits for an admin instead of auto-approving). */
export type CreatedRequest = MediaRequest & { over_quota?: boolean };

export interface RequestQuotaUsage {
  limit: number; // 0 = unlimited
  used: number; // non-declined requests of this type in the window
  remaining: number | null; // null = unlimited
}

export interface RequestQuota {
  can_request: boolean;
  window_days: number;
  movies: RequestQuotaUsage;
  tv: RequestQuotaUsage;
}

export const requestsAdminApi = {
  list: (params: { status?: RequestStatus; limit?: number; offset?: number } = {}) =>
    api.requestList<MediaRequest>(`/requests?${buildRequestsQuery({ scope: 'all', ...params })}`),
  approve: (id: string, body: ApproveRequestBody = {}) =>
    api.post<MediaRequest>(`/admin/requests/${id}/approve`, body),
  decline: (id: string, reason?: string) =>
    api.post<MediaRequest>(`/admin/requests/${id}/decline`, { reason: reason ?? '' }),
  del: (id: string) => api.del(`/admin/requests/${id}`),
  /** Requests waiting for approval (admin nav badge). */
  pendingCount: () => api.get<{ count: number }>('/requests/pending-count'),
};

// ── Arr Services (admin) ─────────────────────────────────────────────────────

export type ArrServiceKind = 'radarr' | 'sonarr';

export interface ArrService {
  id: string;
  name: string;
  kind: ArrServiceKind;
  base_url: string;
  api_key_set: boolean;
  default_quality_profile_id?: number;
  default_root_folder?: string;
  default_tags: number[];
  minimum_availability?: string;
  series_type?: string;
  season_folder?: boolean;
  language_profile_id?: number;
  is_default: boolean;
  enabled: boolean;
  created_at: string;
  updated_at: string;
}

export interface ArrServiceCreate {
  name: string;
  kind: ArrServiceKind;
  base_url: string;
  api_key: string;
  default_quality_profile_id?: number | null;
  default_root_folder?: string | null;
  default_tags?: number[];
  minimum_availability?: string | null;
  series_type?: string | null;
  season_folder?: boolean | null;
  language_profile_id?: number | null;
  is_default?: boolean;
  enabled?: boolean;
}

export interface ArrServiceUpdate {
  name?: string;
  base_url?: string;
  api_key?: string;
  default_quality_profile_id?: number | null;
  default_root_folder?: string | null;
  default_tags?: number[];
  minimum_availability?: string | null;
  series_type?: string | null;
  season_folder?: boolean | null;
  language_profile_id?: number | null;
  enabled?: boolean;
}

export interface ArrQualityProfile { id: number; name: string; }
export interface ArrRootFolder     { id: number; path: string; free_space?: number; }
export interface ArrTag            { id: number; label: string; }
export interface ArrLanguageProfile { id: number; name: string; }

export interface ArrProbeResult {
  status: string;
  version?: string;
  app_name?: string;
  quality_profiles: ArrQualityProfile[];
  root_folders: ArrRootFolder[];
  tags: ArrTag[];
  language_profiles: ArrLanguageProfile[];
}

export interface ArrProbeBody {
  kind?: ArrServiceKind;
  base_url?: string;
  api_key?: string;
  service_id?: string;
}

export const arrServicesApi = {
  list: () => api.requestList<ArrService>('/admin/arr-services'),
  get: (id: string) => api.get<ArrService>(`/admin/arr-services/${id}`),
  create: (body: ArrServiceCreate) => api.post<ArrService>('/admin/arr-services', body),
  update: (id: string, body: ArrServiceUpdate) =>
    api.patch<ArrService>(`/admin/arr-services/${id}`, body),
  del: (id: string) => api.del(`/admin/arr-services/${id}`),
  setDefault: (id: string) =>
    api.post<ArrService>(`/admin/arr-services/${id}/set-default`, {}),
  probe: (body: ArrProbeBody) => api.post<ArrProbeResult>('/admin/arr-services/probe', body),
  /** Reachability, the instance's own health checks, disk space, queue size. */
  health: (id: string) => api.get<ArrServiceHealth>(`/admin/arr-services/${id}/health`),
};

export interface ArrHealthCheck {
  type: 'notice' | 'warning' | 'error';
  source: string;
  message: string;
  wiki_url?: string; // http(s) only
}

export interface ArrDisk {
  path: string;
  label: string;
  free_bytes: number;
  total_bytes: number;
}

export interface ArrServiceHealth {
  reachable: boolean;
  version?: string;
  error?: string; // short generic reason when !reachable
  checks: ArrHealthCheck[];
  disks: ArrDisk[]; // mounts behind the root folders
  queue_count: number | null; // null = queue unreadable
}

// ── Upcoming (arr calendar) ──────────────────────────────────────────────────

export type UpcomingKind = 'movie' | 'episode';
export type UpcomingReleaseType = 'cinema' | 'digital' | 'physical' | 'airing';
// downloaded = has a file; missing = date passed with no file; upcoming = still ahead.
export type UpcomingStatus = 'downloaded' | 'missing' | 'upcoming';

export interface UpcomingItem {
  id: string;                        // "radarr:<serviceId>:<movieId>:digital" etc. — unique per entry
  kind: UpcomingKind;
  title: string;                     // movie title, or the series title for episodes
  subtitle: string;                  // episodes: "S02E05 · Episode Title"; movies: ""
  release_type: UpcomingReleaseType;
  date: string;                      // RFC3339 UTC
  all_day: boolean;                  // true = a release DATE (UTC day); false = an air time (local day)
  status: UpcomingStatus;
  poster_url: string | null;         // https only
  year: number | null;
  overview: string;
  certification: string;
  network: string;                   // episodes only
  service: string;                   // the arr service's display name
  item_id: string | null;            // the movie / show already in OnScreen, when matched
}

export interface UpcomingService {
  name: string;
  kind: ArrServiceKind;
  ok: boolean;
  error: string;                     // short generic message when !ok
}

export interface UpcomingResponse {
  from: string;                      // YYYY-MM-DD
  to: string;                        // YYYY-MM-DD
  items: UpcomingItem[];             // sorted by date, then title
  services: UpcomingService[];       // one per enabled service; empty when none configured
}

export const upcomingApi = {
  // from / to are inclusive YYYY-MM-DD calendar days; the server caps the span at 62 days.
  get: (from: string, to: string) =>
    api.get<UpcomingResponse>(
      `/upcoming?from=${encodeURIComponent(from)}&to=${encodeURIComponent(to)}`,
    ),
};
