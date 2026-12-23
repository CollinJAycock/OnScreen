// The console's own player, standing in for the watch page's <video>.
//
// The Xbox web view decodes neither HEVC, AV1 nor Dolby audio, and can't put
// the TV into HDR (see lib/api/capabilities). The shell can: it plays a stream
// in the console's MediaPlayerElement behind the transparent web view
// (shell/NativePlayer.cs). NativeVideo is that player in the shape of the
// HTMLVideoElement the watch page drives — src, play(), pause(), currentTime,
// paused, ended, readyState, error and the media events in the order a
// browser fires them — so the page's player screen, pickers, subtitles and
// progress reporting run on it unchanged. Commands go to the shell as
// "native" messages; its "nativeEvent" answers are played back as events,
// each load tagged with a generation so an old source's late events are
// dropped. A playlist URL is fine: the console plays HLS itself, so the page
// takes its native-HLS branch (canPlayType says so) instead of hls.js.

import { onNativeEvent, postNative, type NativeEvent } from '../shell';

export interface NativeTransport {
  post(command: Record<string, unknown>): boolean;
  subscribe(fn: (e: NativeEvent) => void): () => void;
}

const shellTransport: NativeTransport = { post: postNative, subscribe: onNativeEvent };

/** A TimeRanges from the shell's flat [start, end, start, end, ...]. */
export class Ranges {
  private readonly r: number[];
  constructor(flat: unknown) {
    this.r = Array.isArray(flat) ? flat.filter((n): n is number => typeof n === 'number' && Number.isFinite(n)) : [];
    if (this.r.length % 2) this.r.pop();
  }
  get length(): number {
    return this.r.length / 2;
  }
  start(i: number): number {
    return this.r[i * 2];
  }
  end(i: number): number {
    return this.r[i * 2 + 1];
  }
}

const NO_RANGES = new Ranges([]);

/** HTMLMediaElement's readyState values. */
const HAVE_NOTHING = 0;
const HAVE_METADATA = 1;
const HAVE_CURRENT_DATA = 2;
const HAVE_ENOUGH_DATA = 4;

/** A playlist the server is still writing has no end: the console reports
 *  TimeSpan.MaxValue (some 29,000 years) for its duration. */
const ENDLESS_SEC = 1e8;

/** How far the console may list a growing playlist and still start it at its
 *  head: with more than ~32 s it starts that far before the end, as if live
 *  (its seekable range ends up to three segments short of the list then). */
const HEAD_START_MAX_SEC = 16;
/** Where startsLate has the page seek: the head, but not 0, which the
 *  console sat on for seconds with little listed. */
export const HEAD_SEC = 0.1;

/** On a growing playlist the console now and then loses the seek to where the
 *  stream is to start (1 start in 8 with 10 s segments, on a PC) and begins
 *  ~32 s before the end after all, or lands a seek back near where it was.
 *  Seeking again doesn't move it; loading the stream again does. A seek has
 *  landed once it played this long from less than LATE_SEC past its target. */
const LATE_SEC = 4;
const LANDED_MS = 1500;
const LANDING_TRIES = 2;

/** How much of a growing playlist has to be listed ahead for the console to
 *  play it faster than normal, by the length of its segments. With less it
 *  drops back to 1× by itself, without a word, and asked again and again near
 *  the end it sticks and skips ahead. Measured with the same Windows player:
 *  4 s segments held from 23 s on (19 s didn't), 10 s ones from 50-60 s. */
export const SPEED_LEAD_SEC = { reencoded: 24, copied: 50 };
/** A growing playlist is given a speed only once it is seen moving, this many
 *  clock events in a row: given one while it was still getting to its start,
 *  the console now and then (3 times in 20) jumped 30 s on and froze there. */
const MOVING_EVENTS = 2;
/** A playing stream is timed over this long to see whether the console
 *  dropped the speed. */
const DROP_WINDOW_MS = 2000;
const DROP_MARGIN_SEC = 15;

export class NativeVideo extends EventTarget {
  /** Whether the next load is HDR10 for the TV (the shell switches to an
   *  HDR10 display mode for it). Set before src. */
  hdr = false;
  /** Whether the next load carries Dolby Vision (profile 8.1, or 7 the server
   *  converts): the shell asks for a Dolby Vision display mode, else HDR10.
   *  Set before src. */
  dolbyVision = false;
  /** What a growing playlist needs listed ahead to be played faster
   *  (SPEED_LEAD_SEC). Set before src. */
  speedLeadSec = SPEED_LEAD_SEC.copied;
  /** Called with true while the native player has a source (the page clears
   *  its background then, so the video behind it shows). */
  onActive: ((active: boolean) => void) | null = null;

  private url = '';
  private gen = 0;
  private time = 0;
  private dur = NaN;
  /** Where the stream was asked to be, until it is seen to play from there;
   *  and that it is being loaded again for that. */
  private landing: { sec: number; sinceMs: number | null; tries: number } | null = null;
  private reloading = false;
  /** The speed asked for, and the one the console is taken to play at. */
  private rate = 1;
  private givenRate = 1;
  /** Where the timing of the playing stream started (DROP_WINDOW_MS). */
  private timed: { wallMs: number; mediaSec: number } | null = null;
  /** Clock events in a row that moved it on. */
  private moving = 0;
  /** speedLeadSec, or more once the console dropped the speed with that. */
  private needSec = SPEED_LEAD_SEC.copied;
  private seekableRanges = NO_RANGES;
  private bufferedRanges = NO_RANGES;
  private state = {
    paused: true,
    ended: false,
    seeking: false,
    readyState: HAVE_NOTHING as number,
    error: null as { code: number; message: string } | null,
  };
  private readonly off: () => void;

  constructor(
    private readonly transport: NativeTransport = shellTransport,
    private readonly now: () => number = () => performance.now(),
  ) {
    super();
    this.off = transport.subscribe((e) => this.onEvent(e));
  }

  /** Stop listening (the page is going). */
  dispose(): void {
    this.off();
  }

  // ── HTMLMediaElement surface ────────────────────────────────────────

  get src(): string {
    return this.url;
  }
  set src(value: string) {
    this.url = value;
    this.reset();
    if (!value) {
      this.transport.post({ op: 'stop' });
      this.onActive?.(false);
      return;
    }
    this.postLoad();
    this.onActive?.(true);
    this.fire('emptied');
    this.fire('loadstart');
  }
  get currentSrc(): string {
    return this.url;
  }
  getAttribute(name: string): string | null {
    return name === 'src' && this.url ? this.url : null;
  }
  removeAttribute(name: string): void {
    if (name === 'src' && this.url) this.src = '';
  }
  /** With no src: the source is released (removeAttribute already did). */
  load(): void {}

  get currentTime(): number {
    return this.time;
  }
  set currentTime(sec: number) {
    if (!Number.isFinite(sec)) return;
    this.time = Math.max(0, sec);
    this.moving = 0;
    this.landing = { sec: this.time, sinceMs: null, tries: this.reloading ? (this.landing?.tries ?? 0) : 0 };
    this.state.seeking = true;
    // Loading again: it goes there once it can.
    if (!this.reloading) this.transport.post({ op: 'seek', t: this.time });
    this.fire('seeking');
  }
  get duration(): number {
    return this.dur;
  }
  /** How far the stream reaches (a server session's playlist grows). */
  get seekable(): Ranges {
    return this.seekableRanges;
  }
  get buffered(): Ranges {
    return this.bufferedRanges;
  }
  /** Left alone, the console would start this playlist well after its head
   *  (read at loadedmetadata): the page seeks to HEAD_SEC first. */
  get startsLate(): boolean {
    return this.growing && this.listedEnd() > HEAD_START_MAX_SEC;
  }
  get paused(): boolean {
    return this.state.paused;
  }
  get ended(): boolean {
    return this.state.ended;
  }
  get seeking(): boolean {
    return this.state.seeking;
  }
  get readyState(): number {
    return this.state.readyState;
  }
  get error(): { code: number; message: string } | null {
    return this.state.error;
  }
  get playbackRate(): number {
    return this.rate;
  }
  set playbackRate(r: number) {
    if (!Number.isFinite(r) || r <= 0 || r === this.rate) return;
    this.rate = r;
    this.giveRate();
    this.fire('ratechange');
  }
  /** Whether the console plays this slower than normal. It takes a playlist
   *  the server is still writing for live, and refuses there; once that is
   *  finished, and on a file, any speed is fine. */
  get canPlaySlower(): boolean {
    return !this.growing;
  }
  /** The console doesn't play at the speed asked for yet: the stream has to
   *  get going first, or have enough listed ahead. */
  get rateHeld(): boolean {
    return this.givenRate !== this.rate;
  }
  defaultPlaybackRate = 1;
  /** The element is invisible either way: the picture is behind the page. */
  hidden = false;

  play(): Promise<void> {
    if (!this.url) return Promise.reject(new DOMException('no source', 'NotSupportedError'));
    if (this.state.ended) this.state.ended = false;
    this.transport.post({ op: 'play' });
    if (this.state.paused) {
      this.state.paused = false;
      this.fire('play');
    }
    return Promise.resolve();
  }
  pause(): void {
    this.moving = 0;
    if (this.url) this.transport.post({ op: 'pause' });
    if (!this.state.paused) {
      this.state.paused = true;
      this.fire('pause');
    }
  }
  /** HLS (the console plays it itself) and the files a direct play hands
   *  over. */
  canPlayType(type: string): '' | 'maybe' {
    return /mpegurl|mp4|matroska|mkv|quicktime/i.test(type) ? 'maybe' : '';
  }

  // ── The shell's events ─────────────────────────────────────────────

  private onEvent(e: NativeEvent): void {
    if (e.gen !== this.gen || !this.url) return;
    if (this.reloading) {
      this.onReloaded(e);
      return;
    }
    if ('s' in e) this.seekableRanges = new Ranges(e.s);
    if ('b' in e) this.bufferedRanges = new Ranges(e.b);
    if (Number.isFinite(e.d) && e.d > 0 && e.d !== this.dur) {
      this.dur = e.d;
      if (this.state.readyState >= HAVE_METADATA) this.fire('durationchange');
    }
    if (this.landedLate(e)) {
      this.reload();
      return;
    }
    this.watchRate(e);
    switch (e.ev) {
      case 'loadedmetadata':
        this.state.readyState = HAVE_METADATA;
        // From the head, unless the page seeks.
        this.landing = { sec: 0, sinceMs: null, tries: 0 };
        this.fire('durationchange');
        this.fire('loadedmetadata');
        this.state.readyState = HAVE_ENOUGH_DATA;
        this.fire('loadeddata');
        this.fire('canplay');
        break;
      case 'state':
        this.onState(String(e.state));
        break;
      case 'seeked':
        this.time = e.t;
        this.state.seeking = false;
        this.fire('seeked');
        this.fire('timeupdate');
        break;
      case 'time':
        // While a seek is out the shell still reports the old point.
        if (this.state.seeking || this.state.readyState < HAVE_METADATA || e.t === this.time) return;
        this.time = e.t;
        this.fire('timeupdate');
        break;
      case 'ended':
        this.time = Number.isFinite(this.dur) ? this.dur : e.t;
        this.state.ended = true;
        this.fire('timeupdate');
        if (!this.state.paused) {
          this.state.paused = true;
          this.fire('pause');
        }
        this.fire('ended');
        break;
      case 'error':
        this.state.error = {
          code: typeof e.code === 'number' ? e.code : 4,
          message: typeof e.msg === 'string' ? e.msg : 'native playback failed',
        };
        this.fire('error');
        break;
    }
  }

  private onState(s: string): void {
    if (s === 'playing') {
      this.state.readyState = HAVE_ENOUGH_DATA;
      if (this.state.paused) {
        this.state.paused = false;
        this.fire('play');
      }
      this.fire('playing');
    } else if (s === 'paused') {
      // Before the first play the shell sits paused: not a 'pause'. Nor is
      // it on the way back into a stream loaded again.
      if (!this.state.paused && !this.state.ended && !this.landing?.tries) {
        this.state.paused = true;
        this.fire('pause');
      }
    } else if (s === 'buffering') {
      if (this.state.readyState >= HAVE_METADATA) {
        this.state.readyState = HAVE_CURRENT_DATA;
        this.fire('waiting');
      }
    }
  }

  // ── Where a seek lands ─────────────────────────────────────────────

  /** Whether the stream turns out to play well past where it was asked to. */
  private landedLate(e: NativeEvent): boolean {
    const l = this.landing;
    if (!l || (e.ev !== 'seeked' && (e.ev !== 'time' || this.state.seeking))) return false;
    if (!this.growing || this.listedEnd() <= HEAD_START_MAX_SEC) return false;
    const wallMs = this.now();
    if (l.sinceMs === null && !this.state.paused) l.sinceMs = wallMs;
    const playedMs = l.sinceMs === null ? 0 : wallMs - l.sinceMs;
    const late = e.t - l.sec - (playedMs / 1000) * Math.max(1, this.rate) > LATE_SEC;
    if (late && l.tries < LANDING_TRIES) return true;
    if (late || playedMs > LANDED_MS) this.landing = null;
    return false;
  }

  /** The same stream again, for the seek that didn't land. The page only
   *  sees that seek take longer. */
  private reload(): void {
    const l = this.landing;
    if (!l) return;
    l.tries++;
    l.sinceMs = null;
    this.gen++;
    this.reloading = true;
    this.time = l.sec;
    this.state.seeking = true;
    this.state.readyState = HAVE_CURRENT_DATA;
    this.givenRate = 1;
    this.timed = null;
    this.moving = 0;
    this.postLoad();
    this.fire('waiting');
  }

  private onReloaded(e: NativeEvent): void {
    if (e.ev === 'error') {
      this.reloading = false;
      this.onEvent(e);
    } else if (e.ev === 'loadedmetadata') {
      this.reloading = false;
      this.state.readyState = HAVE_ENOUGH_DATA;
      this.transport.post({ op: 'seek', t: Math.max(HEAD_SEC, this.landing?.sec ?? 0) });
      if (!this.state.paused) this.transport.post({ op: 'play' });
    }
  }

  private postLoad(): void {
    this.transport.post({ op: 'load', url: this.url, gen: this.gen, hdr: this.hdr, dv: this.dolbyVision });
  }

  // ── Speed ──────────────────────────────────────────────────────────

  /** Hand the console the speed asked for, if it would keep it now. 1× it
   *  takes any time, and is what it gets instead of a speed there is no room
   *  for. */
  private giveRate(): void {
    let r = this.rate;
    if (r !== 1) {
      if (this.state.readyState < HAVE_METADATA) return;
      if (this.growing) {
        if (this.moving < MOVING_EVENTS) return;
        if (r > 1 && this.listedEnd() - this.time < this.needSec) r = 1;
      }
    }
    if (r === this.givenRate) return;
    this.givenRate = r;
    this.timed = null;
    this.transport.post({ op: 'rate', rate: r });
  }

  /** On every event: the stream got going, or there is room now, for a speed
   *  still held. Or the console plays at 1× although it was given more (it
   *  says nothing when it drops a speed): it has to be given it again. */
  private watchRate(e: NativeEvent): void {
    const playing = !this.state.paused && !this.state.seeking && this.state.readyState >= HAVE_ENOUGH_DATA;
    if (e.ev !== 'time' || !playing) {
      this.timed = null;
      this.moving = 0;
      return;
    }
    this.moving = e.t > this.time ? this.moving + 1 : 0;
    if (this.givenRate > 1) {
      const wallMs = this.now();
      const from = this.timed;
      if (!from || wallMs - from.wallMs >= DROP_WINDOW_MS) {
        this.timed = { wallMs, mediaSec: e.t };
        if (from && Math.abs(((e.t - from.mediaSec) * 1000) / (wallMs - from.wallMs) - 1) < 0.1) {
          this.givenRate = 1;
          // Not again until clearly more is listed than it dropped it with.
          // (Dropped with plenty ahead, it isn't for want of that.)
          const lead = this.listedEnd() - e.t;
          if (lead < 2 * this.speedLeadSec) this.needSec = Math.max(this.needSec, lead + DROP_MARGIN_SEC);
        }
      }
    }
    if (this.givenRate !== this.rate) this.giveRate();
  }

  /** A playlist the server is still writing (a file or a finished one has a
   *  duration). */
  private get growing(): boolean {
    return !(this.dur < ENDLESS_SEC);
  }

  /** How far the stream reaches so far. */
  private listedEnd(): number {
    const r = this.seekableRanges;
    return r.length > 0 ? r.end(r.length - 1) : 0;
  }

  private reset(): void {
    this.gen++;
    this.time = 0;
    this.dur = NaN;
    this.landing = null;
    this.reloading = false;
    // A new source plays at 1×, whatever the last one was at.
    this.rate = 1;
    this.givenRate = 1;
    this.timed = null;
    this.moving = 0;
    this.needSec = this.speedLeadSec;
    this.seekableRanges = NO_RANGES;
    this.bufferedRanges = NO_RANGES;
    this.state = { paused: true, ended: false, seeking: false, readyState: HAVE_NOTHING, error: null };
  }

  private fire(type: string): void {
    this.dispatchEvent(new Event(type));
  }
}

/**
 * Whether a server origin is on the home network: a private or loopback
 * address, a .local name or a bare host name. The native player only takes a
 * file as it is (direct play) from such a server. It downloads a file as fast
 * as the link allows, which over the internet (through a proxy such as
 * Cloudflare, which pulls the whole file from the server) filled the server's
 * uplink for a minute and stalled the app's own requests; a server session's
 * HLS is fetched a segment at a time instead.
 */
export function onHomeNetwork(origin: string): boolean {
  let host: string;
  try {
    host = new URL(origin).hostname.toLowerCase().replace(/^\[|\]$/g, '');
  } catch {
    return false;
  }
  if (host === 'localhost' || host.endsWith('.local') || (!host.includes('.') && !host.includes(':'))) return true;
  const v4 = /^(\d+)\.(\d+)\.(\d+)\.(\d+)$/.exec(host);
  if (v4) {
    const [a, b] = [Number(v4[1]), Number(v4[2])];
    return a === 10 || a === 127 || (a === 192 && b === 168) || (a === 172 && b >= 16 && b <= 31) || (a === 169 && b === 254);
  }
  // IPv6 loopback, unique-local (fc00::/7) and link-local (fe80::/10).
  return host === '::1' || /^f[cd][0-9a-f]{2}:/.test(host) || /^fe[89ab][0-9a-f]:/.test(host);
}
