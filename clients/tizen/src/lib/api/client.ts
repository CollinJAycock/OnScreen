// OnScreen API client for the webOS TV app.
//
// Differences from web/src/lib/api.ts:
// - Bearer tokens (not cookies) — TV runs cross-origin, can't share cookies.
// - Configurable origin — user enters their server URL on first launch.
// - No /login redirect — on 401, surface to caller; route decides.

import { clearCodecDemotions, clientCapabilitiesHeader } from './capabilities';
import { locale, t, type MessageKey } from '../i18n/index.svelte';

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
// Which of the two servers is in use (lib/home).
const SLOT_KEY = 'onscreen.slot';

/** The main server, whose address was entered, or the box at home that belongs to it. */
export type Slot = 'main' | 'box';
// Wall-clock ceiling on a single API request. Long enough for a cold
// transcode-start on a slow box, short enough that a dead connection
// surfaces an error instead of hanging the UI indefinitely.
const REQUEST_TIMEOUT_MS = 20_000;

// How long the box at home may take before the app asks whether it is still there. One that lost
// its power refuses nothing, it just never answers, and the timeout above would take 40 s to say so.
const BOX_SLOW_MS = 3000;

// What a screen shows when the server can't be reached or doesn't answer:
// what went wrong and what to do (Samsung's checklist asks for both), not
// the browser's "Failed to fetch". Message keys: the text is the
// language's when the error is thrown.
export const UNREACHABLE_MESSAGE: MessageKey = 'common.serverUnreachable';
export const TIMED_OUT_MESSAGE: MessageKey = 'common.serverTimedOut';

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
    return await read(await fetch(url, { ...init, signal: controller.signal }));
  } catch (e) {
    if (controller.signal.aborted && !(e instanceof ApiError)) throw new RequestTimedOut(t(TIMED_OUT_MESSAGE));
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

/** Why the stored sign-in was cleared: the user signed out (Settings, Change
 *  server), or a refresh got the server's verdict that it is dead (revoked,
 *  expired, signed out everywhere), from whichever caller found out. */
export type SignOutReason = 'signedOut' | 'rejected';

/** Told when a server gives no answer: not at all, or, the box at home, not for a while. */
const silentListeners = new Set<(slot: Slot) => void>();
export function onSilent(fn: (slot: Slot) => void): () => void {
  silentListeners.add(fn);
  return () => {
    silentListeners.delete(fn);
  };
}

// For both servers: what belongs to the user goes with either.
const signedOutListeners = new Set<(reason: SignOutReason, slot: Slot) => void>();

export class ApiClient {
  private refreshing: Promise<RefreshOutcome> | null = null;
  // logout() rotates before it revokes; a 401 on that rotation is part of
  // signing out, not news for the app.
  private loggingOut = false;

  constructor(readonly slot: Slot = 'main') {}

  private silent() {
    for (const fn of [...silentListeners]) fn(this.slot);
  }

  /** Where this server's part of what is stored is. */
  private key(name: string): string {
    return this.slot === 'box' ? name.replace('onscreen.', 'onscreen.box.') : name;
  }

  getOrigin(): string | null {
    return localStorage.getItem(this.key(ORIGIN_KEY));
  }

  setOrigin(origin: string) {
    localStorage.setItem(this.key(ORIGIN_KEY), origin.replace(/\/$/, ''));
  }

  clearOrigin() {
    localStorage.removeItem(this.key(ORIGIN_KEY));
  }

  /** Sign out and forget the server, so the next launch starts at Setup
   *  (Settings' "Forget server", the home screen's "Change server"). The
   *  revoke goes out first, to the server that issued the token (logout). */
  async forgetServer(): Promise<void> {
    try {
      await this.logout();
    } finally {
      this.clearOrigin();
    }
  }

  getToken(): string | null {
    return localStorage.getItem(this.key(TOKEN_KEY));
  }

  /** The purpose=asset token used for `?token=` on asset URLs. */
  getAssetToken(): string | null {
    return localStorage.getItem(this.key(ASSET_KEY));
  }

  /** When the stored asset token was minted (this TV's clock, ms), or null
   *  when unknown (none stored, or stored by a build that didn't record it). */
  getAssetTokenIssuedAt(): number | null {
    const at = Number(localStorage.getItem(this.key(ASSET_AT_KEY)));
    return at > 0 && Number.isFinite(at) ? at : null;
  }

  getUser(): UserMeta | null {
    const raw = localStorage.getItem(this.key(USER_KEY));
    if (!raw) return null;
    try {
      return JSON.parse(raw) as UserMeta;
    } catch {
      return null;
    }
  }

  setTokens(pair: TokenPair) {
    localStorage.setItem(this.key(TOKEN_KEY), pair.access_token);
    localStorage.setItem(this.key(REFRESH_KEY), pair.refresh_token);
    if (pair.asset_token) {
      localStorage.setItem(this.key(ASSET_KEY), pair.asset_token);
      localStorage.setItem(this.key(ASSET_AT_KEY), String(Date.now()));
    } else {
      localStorage.removeItem(this.key(ASSET_KEY));
      localStorage.removeItem(this.key(ASSET_AT_KEY));
    }
    localStorage.setItem(
      this.key(USER_KEY),
      JSON.stringify({
        user_id: pair.user_id,
        username: pair.username,
        is_admin: pair.is_admin
      })
    );
  }

  clearTokens(reason: SignOutReason = 'signedOut') {
    localStorage.removeItem(this.key(TOKEN_KEY));
    localStorage.removeItem(this.key(REFRESH_KEY));
    localStorage.removeItem(this.key(ASSET_KEY));
    localStorage.removeItem(this.key(ASSET_AT_KEY));
    localStorage.removeItem(this.key(USER_KEY));
    for (const fn of [...signedOutListeners]) {
      try {
        fn(reason, this.slot);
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
  onSignedOut(fn: (reason: SignOutReason, slot: Slot) => void): () => void {
    signedOutListeners.add(fn);
    return () => {
      signedOutListeners.delete(fn);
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
  async logout(): Promise<void> {
    this.loggingOut = true;
    try {
      // Share an in-flight refresh so we don't double-rotate the token.
      if (
        (localStorage.getItem(this.key(REFRESH_KEY)) || this.refreshing) &&
        (await this.refreshTokensOutcome()) === 'ok'
      ) {
        const refresh = localStorage.getItem(this.key(REFRESH_KEY));
        if (refresh) {
          await this.raw('POST', '/api/v1/auth/logout', { refresh_token: refresh }, true);
        }
      }
    } catch {
      // Unreachable server / network error — still sign out locally.
    } finally {
      this.loggingOut = false;
      this.clearTokens();
      // Sign-out and Forget server both come here: a codec demotion
      // (lib/player/demotion) is tried again from scratch.
      clearCodecDemotions();
    }
  }

  private async tryRefresh(): Promise<RefreshOutcome> {
    const refresh = localStorage.getItem(this.key(REFRESH_KEY));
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
      if (localStorage.getItem(this.key(REFRESH_KEY)) === refresh) {
        this.clearTokens(this.loggingOut ? 'signedOut' : 'rejected');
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

  /** With another token than the stored one, or none: signing in on the box (lib/home). */
  getAs<T>(token: string | null, path: string): Promise<T> {
    return this.raw<T>('GET', path, undefined, token);
  }
  postAs<T>(token: string | null, path: string, body?: unknown): Promise<T> {
    return this.raw<T>('POST', path, body, token);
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
      throw new Error(t(UNREACHABLE_MESSAGE));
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

  private async raw<T>(
    method: string,
    path: string,
    body?: unknown,
    auth: boolean | string | null = false,
    upgraded = false,
    envelope = false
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
      const tok = typeof auth === 'string' ? auth : this.getToken();
      if (tok) headers['Authorization'] = `Bearer ${tok}`;
    }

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
      // The request itself goes on: a box that is there may only be slow.
      const slow = this.slot === 'box' ? setTimeout(() => this.silent(), BOX_SLOW_MS) : undefined;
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
        break;
      } catch (e) {
        clearTimeout(timer);
        if (attempt < attempts) continue;
        this.silent();
        if (c.signal.aborted) {
          throw new Error(t(TIMED_OUT_MESSAGE));
        }
        // DNS / TLS / connection-refused — normalise to a readable message.
        throw new Error(t(UNREACHABLE_MESSAGE));
      } finally {
        clearTimeout(slow);
      }
    }

    if (resp.type === 'opaqueredirect' || (resp.status >= 300 && resp.status < 400)) {
      clearTimeout(timer);
      // Stale http:// origin for a server that now answers on https (the
      // pairing-screen-with-no-code field report). Rediscover the upgrade
      // with an unauthenticated probe, adopt the same-host https origin and
      // replay once against it — credentials never ride a redirect.
      if (!upgraded && (await this.probeTlsUpgrade(origin))) {
        return this.raw<T>(method, path, body, auth, true, envelope);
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
            code = 'NO_ROUTE'; // the server doesn't have such a path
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
      if (controller.signal.aborted && !(e instanceof ApiError)) throw new Error(t(TIMED_OUT_MESSAGE));
      throw e;
    } finally {
      clearTimeout(timer);
    }
  }
}

export const servers: Record<Slot, ApiClient> = { main: new ApiClient('main'), box: new ApiClient('box') };

/** The one in use. An importer always sees the current one (a live binding): nothing may keep it
 *  in a variable of its own. */
export let api: ApiClient = servers[localStorageSlot()];

function localStorageSlot(): Slot {
  try {
    return localStorage.getItem(SLOT_KEY) === 'box' ? 'box' : 'main';
  } catch {
    return 'main'; // no storage: a test
  }
}

export function activate(slot: Slot): void {
  localStorage.setItem(SLOT_KEY, slot);
  api = servers[slot];
}
