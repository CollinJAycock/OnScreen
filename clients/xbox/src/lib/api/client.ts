// OnScreen API client for the Xbox TV app.
//
// Differences from web/src/lib/api.ts:
// - Bearer tokens (not cookies), as in the other TV apps.
// - The origin is the server that served this page (lib/shell): the Xbox
//   shell asks for the server and loads <server>/tvapp/. Setup's stored origin
//   only matters in vite dev.
// - No /login redirect — on 401, surface to caller; route decides.

import { clearCodecDemotions, clientCapabilitiesHeader } from './capabilities';
import { locale } from '../i18n/index.svelte';
import { beforeRequest } from '../serverProof';
import { servedOrigin } from '../shell';

const ORIGIN_KEY = 'onscreen.api_origin';
const TOKEN_KEY = 'onscreen.access_token';
const REFRESH_KEY = 'onscreen.refresh_token';
// purpose=asset token. Goes in `?token=` on asset URLs instead of the
// general access token — the server rejects a general token in a URL.
const ASSET_KEY = 'onscreen.asset_token';
// When the stored asset token was minted, by this TV's clock (ms). The event
// stream (#lib/events) refreshes ahead of the token's expiry by it.
const ASSET_AT_KEY = 'onscreen.asset_token_at';
const USER_KEY = 'onscreen.user';
// Wall-clock ceiling on a single API request. Long enough for a cold
// transcode-start on a slow box, short enough that a dead connection
// surfaces an error instead of hanging the UI indefinitely.
const REQUEST_TIMEOUT_MS = 20_000;

export interface UserMeta {
  user_id: string;
  username: string;
  is_admin: boolean;
}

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
   *  a second factor. Tokens are empty; post the code +
   *  login_challenge_token to totpVerify to finish. */
  totp_required?: boolean;
  login_challenge_token?: string;
}

/**
 * True when `hostname` can only be a local-network (or loopback) address:
 * RFC1918 / CGNAT (Tailscale) / link-local / loopback IPv4, ULA / link-local
 * / loopback IPv6, single-label names and the conventional local suffixes.
 * Used to decide whether a plaintext http:// origin is the usual self-hosted
 * LAN setup (allowed, flagged as unencrypted) or a server reached across the
 * internet in cleartext (passwords + refresh tokens sniffable on any hop —
 * needs explicit confirmation).
 */
export function isLocalNetworkHost(hostname: string): boolean {
  const h = hostname.toLowerCase().replace(/^\[/, '').replace(/\]$/, '').replace(/\.$/, '');
  if (!h) return false;
  if (h === 'localhost' || h.endsWith('.localhost')) return true;
  if (/\.(local|lan|home\.arpa|internal)$/.test(h)) return true;
  const v4 = /^(\d{1,3})\.(\d{1,3})\.(\d{1,3})\.(\d{1,3})$/.exec(h);
  if (v4) {
    const [a, b] = [Number(v4[1]), Number(v4[2])];
    return (
      a === 10 ||
      a === 127 ||
      (a === 172 && b >= 16 && b <= 31) ||
      (a === 192 && b === 168) ||
      (a === 169 && b === 254) ||
      (a === 100 && b >= 64 && b <= 127)
    );
  }
  if (h.includes(':')) {
    return h === '::1' || /^f[cd][0-9a-f]{2}:/.test(h) || /^fe[89ab][0-9a-f]:/.test(h);
  }
  // Single-label names ("nas", "plexbox") only resolve via local DNS.
  return !h.includes('.');
}

/** True when `origin` is plaintext http:// to a host that is NOT on the
 *  local network — credentials would cross the internet unencrypted. */
export function isCleartextRemote(origin: string): boolean {
  try {
    const u = new URL(origin);
    return u.protocol === 'http:' && !isLocalNetworkHost(u.hostname);
  } catch {
    return false;
  }
}

/**
 * fetch(), bounded by one timer from the request to the end of `read`, which
 * consumes the response. fetch() resolves once the headers are in, and the
 * timers used to be cleared right there: a body that then stalled (a wedged
 * proxy, Wi-Fi gone mid-answer) was waited on for ever. On /auth/refresh that
 * left the app's one refresh pending, and every 401 after it waited on it:
 * the app was wedged until relaunched. The timer aborts the body read too,
 * which rejects with the "timed out" error.
 */
export async function fetchWithin<T>(
  url: string,
  init: RequestInit,
  read: (resp: Response) => Promise<T> | T,
  ms = REQUEST_TIMEOUT_MS,
): Promise<T> {
  const controller = new AbortController();
  const timer = setTimeout(() => controller.abort(), ms);
  try {
    return await noticeSlow(async () => {
      await beforeRequest();
      const resp = await fetch(url, { ...init, signal: controller.signal });
      noteResponse(resp);
      return read(resp);
    });
  } catch (e) {
    if (controller.signal.aborted && !(e instanceof ApiError)) throw new RequestTimedOut(`Request timed out after ${ms / 1000}s: ${url}`);
    throw e;
  } finally {
    clearTimeout(timer);
  }
}

/** fetchWithin's timer fired. */
export class RequestTimedOut extends Error {}

/** A list response as the server sends it: the rows plus meta (total =
 *  every row the caller can see, across all pages). */
export interface ListEnvelope<T> {
  data?: T;
  meta?: { total?: number; cursor?: string };
}

/** The response with its body read in full (null for a 401, which
 *  authedFetch answers with a refresh instead), for fetchWithin. */
async function bufferedResponse(resp: Response): Promise<Response | null> {
  if (resp.status === 401) return null;
  // A null-body status can't be given a body.
  if (resp.status === 204 || resp.status === 205 || resp.status === 304) {
    return new Response(null, { status: resp.status, statusText: resp.statusText, headers: resp.headers });
  }
  const body = await resp.blob();
  return new Response(body, { status: resp.status, statusText: resp.statusText, headers: resp.headers });
}

/** ApiError code (status 404) for a path that this OnScreen server doesn't have:
 *  it is older. Something in front of the server has no such answer. */
export const NO_SUCH_PATH_CODE = 'NO_SUCH_PATH';

export class ApiError extends Error {
  status: number;
  code: string;
  constructor(status: number, code: string, message: string) {
    super(message);
    this.status = status;
    this.code = code;
  }
}

/** A 401. code is the server's error code when the body carried one (the
 *  2FA step's TOTP_LOCKED: the daily cap refuses even the right code), else
 *  UNAUTHORIZED; the message stays generic either way. */
export class Unauthorized extends ApiError {
  constructor(code = 'UNAUTHORIZED') {
    super(401, code, 'not authenticated');
  }
}

/** How a token refresh ended. 'rejected' is the server's verdict that the
 *  refresh token is dead (401: expired, unknown, revoked, or a retired one
 *  replayed, which has just signed the user out everywhere); the stored
 *  sign-in is dropped. 'failed' is no verdict at all (offline, a timeout,
 *  503 while the server can't check the token, 429): the stored tokens stay,
 *  good for a later retry. */
export type RefreshOutcome = 'ok' | 'rejected' | 'failed';

/** Told when the server gives no answer at all: the shell may know another way
 *  to it (lib/home). */
const silentListeners = new Set<() => void>();
export function onSilent(fn: () => void): () => void {
  silentListeners.add(fn);
  return () => {
    silentListeners.delete(fn);
  };
}

/** No answer for this long is a reason to look whether the box at home is still there. */
export const SLOW_ANSWER_MS = 3_000;
/** Told each time that a request has waited so long, on the page of the box
 *  (lib/home). One that lost its power refuses nothing, it only never answers.
 *  Null everywhere else: a slow server is no reason to do anything. */
let slowListener: (() => void) | null = null;
export function onSlowAnswer(fn: (() => void) | null): void {
  slowListener = fn;
}
/** How often the server has answered, whatever it said. Not when: a clock that
 *  was set back would make the last answer a new one for hours. */
let answers = 0;
export const answersSoFar = (): number => answers;
export function noteAnswer(): void {
  answers++;
}
/** The same for a response, or a word to those who want to know when there is
 *  none: something in front of a server that is down answered, or a router while
 *  the internet is. The server itself may say 503 too; whoever hears of it asks. */
function noteResponse(resp: Response): void {
  const somebodyElses = (resp.status >= 502 && resp.status <= 504) || !!resp.headers?.get('content-type')?.startsWith('text/html');
  if (!somebodyElses) return noteAnswer();
  for (const fn of [...silentListeners]) fn();
}

async function noticeSlow<T>(request: () => Promise<T>): Promise<T> {
  const slow = slowListener ? setInterval(slowListener, SLOW_ANSWER_MS) : undefined;
  try {
    return await request();
  } finally {
    clearInterval(slow);
  }
}

/** The longest a change of servers waits for a refresh (holdRefresh). */
const HOLD_REFRESH_WAIT_MS = 5_000;
const HOLD_POLL_MS = 50;

/** Told before the user is signed out, and waited for: the app may be about to
 *  go on with the other server's page (lib/home). */
let beforeSignOut: ((reason: SignOutReason) => Promise<void>) | null = null;
export function onSignOut(fn: ((reason: SignOutReason) => Promise<void>) | null): void {
  beforeSignOut = fn;
}

/** Why the stored sign-in was cleared: the user signed out, or did so to change
 *  the server (the shell's server prompt comes next), or a refresh got the
 *  server's verdict that it is dead (revoked, expired, signed out everywhere),
 *  from whichever caller found out. */
export type SignOutReason = 'signedOut' | 'changeServer' | 'rejected';

export class ApiClient {
  private refreshing: Promise<RefreshOutcome> | null = null;
  private signedOutListeners = new Set<(reason: SignOutReason) => void>();
  private tokensListeners = new Set<() => void>();
  /** Under way: the last report of a film, say, or the end of its session. */
  private writes = 0;
  // logout() rotates before it revokes; a 401 on that rotation is part of
  // signing out, not news for the app. What for, while it does.
  private loggingOut: SignOutReason | null = null;

  /** The API's origin: the server this page was served from (lib/shell:
   *  the Xbox app loads <server>/tvapp/), or, in vite dev only, the one Setup
   *  stored. */
  getOrigin(): string | null {
    let loc: { protocol: string; origin: string } | null = null;
    try {
      loc = globalThis.location ?? null;
    } catch {
      loc = null;
    }
    return servedOrigin(loc, import.meta.env.DEV) ?? localStorage.getItem(ORIGIN_KEY);
  }

  setOrigin(origin: string) {
    localStorage.setItem(ORIGIN_KEY, origin.replace(/\/$/, ''));
  }

  /** Sign out and forget the server (Settings' "Forget server", the home
   *  screen's "Change server"). The revoke goes out first, to the server
   *  that issued the token (logout); the caller then asks the shell for its
   *  server prompt (lib/shell changeServer). */
  async forgetServer(): Promise<void> {
    try {
      await this.logout('changeServer');
    } finally {
      localStorage.removeItem(ORIGIN_KEY);
    }
  }

  getToken(): string | null {
    return localStorage.getItem(TOKEN_KEY);
  }

  /** The purpose=asset token used for `?token=` on asset URLs. */
  getAssetToken(): string | null {
    return localStorage.getItem(ASSET_KEY);
  }

  /** When the stored asset token was minted (this TV's clock, ms), or null
   *  when unknown (none stored, or stored by a build that didn't record it). */
  getAssetTokenIssuedAt(): number | null {
    const at = Number(localStorage.getItem(ASSET_AT_KEY));
    return at > 0 && Number.isFinite(at) ? at : null;
  }

  getUser(): UserMeta | null {
    const raw = localStorage.getItem(USER_KEY);
    if (!raw) return null;
    try {
      return JSON.parse(raw) as UserMeta;
    } catch {
      return null;
    }
  }

  /** The stored sign-in as the server gave it, for the shell (lib/home);
   *  null when signed out. */
  getPair(): TokenPair | null {
    const [access, refresh, user] = [this.getToken(), localStorage.getItem(REFRESH_KEY), this.getUser()];
    if (!access || !refresh || !user) return null;
    return { access_token: access, refresh_token: refresh, asset_token: this.getAssetToken() ?? undefined, expires_at: '', ...user };
  }

  /** `at`: when they were minted, for ones that come from the shell. */
  setTokens(pair: TokenPair, at = Date.now()) {
    localStorage.setItem(TOKEN_KEY, pair.access_token);
    localStorage.setItem(REFRESH_KEY, pair.refresh_token);
    if (pair.asset_token) {
      localStorage.setItem(ASSET_KEY, pair.asset_token);
      localStorage.setItem(ASSET_AT_KEY, String(at));
    } else {
      localStorage.removeItem(ASSET_KEY);
      localStorage.removeItem(ASSET_AT_KEY);
    }
    localStorage.setItem(
      USER_KEY,
      JSON.stringify({
        user_id: pair.user_id,
        username: pair.username,
        is_admin: pair.is_admin
      })
    );
    for (const fn of [...this.tokensListeners]) fn();
  }

  /** Told when there are new tokens: a sign-in, or a refresh. */
  onTokens(fn: () => void): () => void {
    this.tokensListeners.add(fn);
    return () => {
      this.tokensListeners.delete(fn);
    };
  }

  clearTokens(reason: SignOutReason = 'signedOut') {
    localStorage.removeItem(TOKEN_KEY);
    localStorage.removeItem(REFRESH_KEY);
    localStorage.removeItem(ASSET_KEY);
    localStorage.removeItem(ASSET_AT_KEY);
    localStorage.removeItem(USER_KEY);
    for (const fn of [...this.signedOutListeners]) {
      try {
        fn(reason);
      } catch {
        /* one listener can't keep the sign-out from the others */
      }
    }
  }

  /** Told when the stored sign-in is cleared (sign-out, forget server, or a
   *  refresh rejected by the server): app-wide connections that authenticate
   *  as the user, like the event stream (#lib/events), close then rather
   *  than outlive it, and a rejection sends the app to sign-in even when the
   *  caller that found out (a heartbeat mid-film) has no way to. Returns the
   *  unsubscribe. */
  onSignedOut(fn: (reason: SignOutReason) => void): () => void {
    this.signedOutListeners.add(fn);
    return () => {
      this.signedOutListeners.delete(fn);
    };
  }

  async login(username: string, password: string): Promise<TokenPair> {
    const pair = await this.raw<TokenPair>('POST', '/api/v1/auth/login', { username, password });
    // A TOTP-gated account returns no tokens yet — the caller drives the
    // second-factor step and calls totpVerify, which persists tokens.
    if (!pair.totp_required) this.setTokens(pair);
    return pair;
  }

  /** Second step of a two-factor login: exchange the challenge token +
   *  code (or recovery code) for a real token pair. */
  async totpVerify(loginChallengeToken: string, code: string): Promise<TokenPair> {
    const pair = await this.raw<TokenPair>('POST', '/api/v1/auth/totp/verify', {
      login_challenge_token: loginChallengeToken,
      code,
    });
    this.setTokens(pair);
    return pair;
  }

  /** Revoke the session server-side, then drop local tokens.
   *
   *  The server only honours a JSON-body refresh_token on /auth/logout when
   *  the request carries a VALID bearer (Auth.Optional — an expired bearer is
   *  silently treated as anonymous and the body ignored, still 204). A bare
   *  unauthenticated POST therefore revoked nothing and the 30-day refresh
   *  token outlived "Sign out". Rotate first so the bearer is guaranteed
   *  fresh, then revoke the rotated refresh token with it. Best-effort:
   *  local tokens are always cleared, and errors never block sign-out.
   *  Must run BEFORE the caller clears/changes the origin so the revoke
   *  goes to the server that issued the token. */
  async logout(reason: SignOutReason = 'signedOut'): Promise<void> {
    this.loggingOut = reason;
    try {
      await beforeSignOut?.(reason);
      // Share an in-flight refresh so we don't double-rotate the token.
      if (
        (localStorage.getItem(REFRESH_KEY) || this.refreshing) &&
        (await this.refreshTokensOutcome()) === 'ok'
      ) {
        const refresh = localStorage.getItem(REFRESH_KEY);
        if (refresh) {
          await this.raw('POST', '/api/v1/auth/logout', { refresh_token: refresh }, true);
        }
      }
    } catch {
      // Unreachable server / network error — still sign out locally.
    } finally {
      this.loggingOut = null;
      this.clearTokens(reason);
      // Sign-out and Forget server both come here: a codec demotion
      // (lib/player/demotion) is tried again from scratch.
      clearCodecDemotions();
    }
  }

  private async tryRefresh(): Promise<RefreshOutcome> {
    const refresh = localStorage.getItem(REFRESH_KEY);
    // Nothing to refresh with: no request can bring the sign-in back.
    if (!refresh) return 'rejected';
    try {
      const pair = await this.raw<TokenPair>('POST', '/api/v1/auth/refresh', {
        refresh_token: refresh
      });
      this.setTokens(pair);
      return 'ok';
    } catch (e) {
      // Only a 401 is a verdict on the token (server: AuthHandler.Refresh).
      // A 503 there means it couldn't check it, and must not sign anyone out.
      if (!(e instanceof Unauthorized)) return 'failed';
      // Drop the dead sign-in, as the native clients do: presenting it again
      // can't succeed. Unless a new sign-in replaced it while this was out.
      if (localStorage.getItem(REFRESH_KEY) === refresh) {
        this.clearTokens(this.loggingOut ?? 'rejected');
      }
      return 'rejected';
    }
  }

  /** Force a token refresh and report success. Used by long-lived
   *  out-of-band connections (the EventSource sync stream) that carry a
   *  `?token=` asset token which can expire mid-movie — they refresh,
   *  then reconnect with the freshly-minted asset token. Shares the
   *  in-flight refresh so a concurrent API 401 doesn't double-refresh. */
  async refreshTokens(): Promise<boolean> {
    return (await this.refreshTokensOutcome()) === 'ok';
  }

  /** refreshTokens, saying why a refresh didn't land (see RefreshOutcome).
   *  The app's ONE refresh in flight, shared by every caller: every refresh
   *  rotates the refresh token, and two rotations of the same token read as
   *  reuse, which signs the user out on every device. */
  refreshTokensOutcome(): Promise<RefreshOutcome> {
    if (!this.refreshing) {
      this.refreshing = this.tryRefresh().finally(() => (this.refreshing = null));
    }
    return this.refreshing;
  }

  /** Wait for a refresh that is under way, and let no other start: the shell is
   *  about to load the other server's page (lib/home). This one would be gone
   *  before the answer, and with it the only token that still works; the next
   *  use of the old one signs the user out everywhere. What the page is still
   *  reporting is waited for too. Resolves to what lets them start again,
   *  should the page stay after all. */
  async holdRefresh(): Promise<() => void> {
    // Not for ever: a server that is gone doesn't answer any more.
    const until = Date.now() + HOLD_REFRESH_WAIT_MS;
    while ((this.refreshing || this.writes > 0) && Date.now() < until) {
      const soon = new Promise((r) => setTimeout(r, HOLD_POLL_MS));
      await (this.refreshing ? Promise.race([this.refreshing, soon]) : soon);
    }
    let release: (r: RefreshOutcome) => void = () => {};
    const held = new Promise<RefreshOutcome>((r) => (release = r));
    this.refreshing = held;
    return () => {
      if (this.refreshing === held) this.refreshing = null;
      release('failed');
    };
  }

  async get<T>(path: string): Promise<T> {
    return this.authed<T>('GET', path);
  }
  async post<T>(path: string, body?: unknown): Promise<T> {
    return this.authed<T>('POST', path, body);
  }
  async put<T>(path: string, body?: unknown): Promise<T> {
    return this.authed<T>('PUT', path, body);
  }
  async del<T>(path: string): Promise<T> {
    return this.authed<T>('DELETE', path);
  }
  /** GET that keeps the response envelope ({ data, meta }) instead of
   *  unwrapping `data`, for list endpoints whose meta.total the caller needs
   *  (collection paging stops on it). Otherwise exactly get(). */
  async getEnvelope<T>(path: string): Promise<ListEnvelope<T>> {
    return this.authed<ListEnvelope<T>>('GET', path, undefined, true, true);
  }

  mediaUrl(path: string): string {
    const origin = this.getOrigin();
    if (!origin) throw new Error('API origin not configured');
    return `${origin}${path}`;
  }

  /**
   * URL for an asset endpoint (artwork, media stream, subtitles)
   * that `<img>` / `<video>` / `<track>` can load directly.
   *
   * Browsers can't attach Authorization headers to those element
   * fetches, so we put the purpose=asset token in `?token=<paseto>` —
   * the server's RequiredAllowQueryToken middleware accepts asset (and
   * file-bound stream) tokens there but REJECTS the general access
   * token in a URL. The asset token can't be replayed as a Bearer, so
   * a leak (logs, Referer) doesn't grant general API access.
   *
   * Returns the path unchanged when no asset token is cached (caller
   * gets a clean URL that'll 401, surface that, and trigger
   * re-auth instead of silently swapping in a stale token).
   *
   * If the path already has a `?token=` (e.g. an HLS playlist with a
   * pre-baked transcode token, or a file-bound stream token), the
   * existing one wins — we don't overwrite.
   */
  assetUrl(path: string): string {
    const origin = this.getOrigin();
    if (!origin) throw new Error('API origin not configured');
    const url = `${origin}${path}`;
    const tok = this.getAssetToken();
    if (!tok) return url;
    if (/[?&]token=/.test(url)) return url;
    return url + (url.includes('?') ? '&' : '?') + 'token=' + encodeURIComponent(tok);
  }

  /**
   * Refresh-aware fetch for endpoints that return non-JSON bodies
   * (image blobs, raw text) which can't go through `get`/`post`. Adds the
   * Bearer header, applies the same request timeout, and on a 401
   * refreshes the token once and retries — so a token that expired mid-
   * session recovers instead of dead-ending on the bare access token.
   *
   * `path` may be an absolute URL or an origin-relative path; either way
   * the caller gets the raw Response back to consume as `.blob()` /
   * `.text()` / `.json()`. An absolute URL must be on the configured server
   * origin — the general access token is never sent to another host (e.g. a
   * third-party metadata/poster URL handed in by a future caller).
   */
  async authedFetch(path: string, retry = true): Promise<Response> {
    const origin = this.getOrigin();
    if (!origin) throw new Error('API origin not configured');
    const url = /^https?:\/\//i.test(path) ? path : `${origin}${path}`;
    let sameOrigin = false;
    try {
      sameOrigin = new URL(url).origin === new URL(origin).origin;
    } catch {
      sameOrigin = false;
    }
    if (!sameOrigin) throw new Error('authedFetch: refusing to send credentials off the server origin');
    const tok = this.getToken();
    let resp: Response | null;
    try {
      // The whole body is read inside the request timer (fetchWithin) and
      // handed back buffered, so a caller's .blob() / .text() can't stall.
      resp = await fetchWithin(url, { headers: tok ? { Authorization: `Bearer ${tok}` } : {} }, bufferedResponse);
    } catch (e) {
      if (e instanceof RequestTimedOut) throw e;
      throw new Error(`Network error: ${(e as Error)?.message ?? 'request failed'}`);
    }
    if (!resp) {
      if (retry && (await this.refreshTokens())) return this.authedFetch(path, false);
      throw new Unauthorized();
    }
    return resp;
  }

  private async authed<T>(
    method: string,
    path: string,
    body?: unknown,
    retry = true,
    envelope = false
  ): Promise<T> {
    try {
      return await this.raw<T>(method, path, body, true, false, envelope);
    } catch (e) {
      if (e instanceof Unauthorized && retry && (await this.refreshTokens())) {
        return this.authed<T>(method, path, body, false, envelope);
      }
      throw e;
    }
  }

  /** When fetch transparently followed a cleartext→TLS redirect, persist the
   *  https origin the server actually answered on. Same-host upgrades only —
   *  a redirect can never downgrade the scheme or move us to another host.
   *  Returns true when the stored origin changed. */
  private adoptTlsUpgrade(origin: string, resp: Response): boolean {
    if (!resp.redirected || !resp.url) return false;
    try {
      const asked = new URL(origin);
      const answered = new URL(resp.url);
      if (asked.protocol !== 'http:' || answered.protocol !== 'https:') return false;
      if (asked.hostname.toLowerCase() !== answered.hostname.toLowerCase()) return false;
      this.setOrigin(answered.origin);
      return true;
    } catch {
      return false;
    }
  }

  /** Unauthenticated probe that follows redirects to discover a same-host
   *  http→https upgrade. Carries no token and no body, so following the
   *  redirect can't leak credentials; adopts the https origin if found. */
  private async probeTlsUpgrade(origin: string): Promise<boolean> {
    if (!origin.startsWith('http://')) return false;
    try {
      // Bounded like every request: raw() waits on it.
      return await fetchWithin(`${origin}/api/v1/system/capabilities`, {}, (resp) => this.adoptTlsUpgrade(origin, resp));
    } catch {
      return false;
    }
  }

  private raw<T>(
    method: string,
    path: string,
    body?: unknown,
    auth = false,
    upgraded = false,
    envelope = false
  ): Promise<T> {
    const sent = noticeSlow(() => this.send<T>(method, path, body, auth, upgraded, envelope));
    if (method !== 'GET') {
      this.writes++;
      const done = () => void this.writes--;
      sent.then(done, done);
    }
    return sent;
  }

  private async send<T>(
    method: string,
    path: string,
    body: unknown,
    auth: boolean,
    upgraded: boolean,
    envelope: boolean
  ): Promise<T> {
    const origin = this.getOrigin();
    if (!origin) throw new Error('API origin not configured');

    const headers: Record<string, string> = {};
    if (body !== undefined) headers['Content-Type'] = 'application/json';
    // Declarative capability profile on every request (docs/capability-profiles.md),
    // mirroring the web client. Drives server-side transcode target selection.
    headers['X-Client-Capabilities'] = clientCapabilitiesHeader();
    // The app's language, so the server's error messages match the screen
    // (internal/i18n). The TV's own Accept-Language is its menu language.
    headers['Accept-Language'] = locale();
    if (auth) {
      const tok = this.getToken();
      if (tok) headers['Authorization'] = `Bearer ${tok}`;
    }

    // The box at home proves itself first, and with the refresh token at stake
    // by a proof of this moment (lib/home).
    const proof = beforeRequest({ fresh: path.startsWith('/api/v1/auth/'), patient: method !== 'GET' });
    if (proof) await proof;

    // Abort a hung request so a stalled TCP connection (TV dropped Wi-Fi,
    // server wedged) doesn't leave the caller waiting forever. A timeout
    // and a transport failure both surface as a clean Error the caller
    // can catch and retry, rather than a never-settling promise.
    // A GET that hangs or can't connect is sent once more before the caller
    // sees the error: a GET is safe to repeat, and a page whose first read
    // stalls otherwise stays on its error (a Series X once sat 20 s on an
    // artist page's item read).
    const attempts = method === 'GET' ? 2 : 1;
    let resp!: Response;
    // The last attempt's: it runs on while the body is read (below).
    let controller!: AbortController;
    let timer: ReturnType<typeof setTimeout> | undefined;
    for (let attempt = 1; ; attempt++) {
      const c = new AbortController();
      controller = c;
      timer = setTimeout(() => c.abort(), REQUEST_TIMEOUT_MS);
      try {
        resp = await fetch(`${origin}${path}`, {
          method,
          headers,
          body: body === undefined ? undefined : JSON.stringify(body),
          signal: c.signal,
          // Every raw() call carries a credential (password, refresh token or
          // Bearer). Following a 307/308 would replay the body (and on the old
          // TV Chromium possibly the Authorization header) to wherever the
          // Location points, including another host. The JSON API never
          // redirects; a stale http origin is healed below via a probe.
          redirect: 'manual'
        });
        noteResponse(resp);
        break;
      } catch (e) {
        clearTimeout(timer);
        if (attempt < attempts) continue;
        for (const fn of [...silentListeners]) fn();
        if (c.signal.aborted) {
          throw new Error(`Request timed out after ${REQUEST_TIMEOUT_MS / 1000}s: ${method} ${path}`);
        }
        // DNS / TLS / connection-refused — normalise to a readable message.
        throw new Error(`Network error: ${(e as Error)?.message ?? 'request failed'}`);
      }
    }

    if (resp.type === 'opaqueredirect' || (resp.status >= 300 && resp.status < 400)) {
      clearTimeout(timer);
      // Stale http:// origin for a server that now answers on https (the
      // pairing-screen-with-no-code field report). Rediscover the upgrade
      // with an unauthenticated probe, adopt the same-host https origin and
      // replay once against it — credentials never ride a redirect.
      if (!upgraded && (await this.probeTlsUpgrade(origin))) {
        return this.send<T>(method, path, body, auth, true, envelope);
      }
      throw new ApiError(resp.status, 'REDIRECT', 'server redirected the request; not following it with credentials');
    }

    if (resp.status === 401) {
      // Keep the server's code: on the 2FA step, TOTP_LOCKED (past the daily
      // cap the right code is refused too) needs saying, where any other 401
      // is just "try again". The body is read inside the request timer, as
      // below.
      let code: string | undefined;
      try {
        const j = await resp.json();
        if (typeof j?.error?.code === 'string' && j.error.code) code = j.error.code;
      } catch {
        // non-JSON (or cut off) body: a plain 401
      }
      clearTimeout(timer);
      throw new Unauthorized(code);
    }

    // fetch() resolved on the headers; the request's timer runs on until the
    // body is read (see fetchWithin): a stalled body used to hang the caller,
    // and on /auth/refresh the whole app.
    try {
      if (!resp.ok) {
        let code = 'ERROR';
        let msg = resp.statusText;
        try {
          const j = await resp.json();
          if (typeof j?.error === 'string') {
            code = NO_SUCH_PATH_CODE; // {"error": "not found"}: the router's
          } else if (j?.error) {
            code = j.error.code ?? code;
            msg = j.error.message ?? msg;
          }
        } catch {
          // non-JSON (or cut off) error body
        }
        throw new ApiError(resp.status, code, msg);
      }

      if (resp.status === 204) return undefined as T;
      const j = await resp.json();
      // API shape: { data: ... } for success; unwrap for caller convenience
      // (getEnvelope keeps the whole body for its meta).
      return (envelope ? j : (j?.data ?? j)) as T;
    } catch (e) {
      if (controller.signal.aborted && !(e instanceof ApiError)) throw new Error(`Request timed out after ${REQUEST_TIMEOUT_MS / 1000}s: ${method} ${path}`);
      throw e;
    } finally {
      clearTimeout(timer);
    }
  }
}

export const api = new ApiClient();
