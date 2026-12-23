// Playback speed for video (v3.3), done by the player: 0.5× to 2×, pitch kept.
// Books keep their own speed (lib/audiobookSpeed), saved per book; a video's
// lasts for the title, carries into the next episode and is stored nowhere.
//
// A file the TV plays itself takes any speed. A server session doesn't: the
// server converts at about real time with a minute of lead, so above 1× the
// stream runs dry unless the session was asked to keep up (playback_rate on
// the start, echoed as the fastest speed it can feed; no echo = 1×). So going
// faster than the live session can feed opens it again at the same point.
//
// Pure but for what is carried between two players in memory. Kept identical
// in the webOS and Xbox apps; Samsung's players have no speed for video.

import { formatRate, sameRate } from '../audiobookSpeed';
import type { PickerRow } from './actions';

/** Speeds the picker offers, on every app. */
export const VIDEO_SPEEDS: readonly number[] = [0.5, 0.75, 1, 1.25, 1.5, 1.75, 2];

/** The speeds a stream can be given: without the slow ones where the player
 *  has none for it (Xbox, on a stream the server is still writing). */
export function offeredSpeeds(slower: boolean): readonly number[] {
  return slower ? VIDEO_SPEEDS : VIDEO_SPEEDS.filter((r) => r >= 1);
}

/** The picker's rows, ● on the speed playing. */
export function speedRows(speed: number, speeds = VIDEO_SPEEDS): PickerRow[] {
  return speeds.map((r) => ({ label: formatRate(r), current: sameRate(r, speed) }));
}

/** The row the picker opens on: the speed playing, else 1×. */
export function speedRow(speed: number, speeds = VIDEO_SPEEDS): number {
  const at = speeds.findIndex((r) => sameRate(r, speed));
  return at < 0 ? speeds.indexOf(1) : at;
}

/** The fastest speed a session's start answer says it can feed. */
export function sessionMaxRate(resp: { playback_rate?: unknown }): number {
  const r = resp.playback_rate;
  return typeof r === 'number' && Number.isFinite(r) && r > 1 ? r : 1;
}

/** A speed the live stream can't feed (`maxRate`: sessionMaxRate, or Infinity
 *  for a file played as it is) needs the stream opened again. */
export function speedNeedsReopen(rate: number, maxRate: number): boolean {
  return rate > maxRate && !sameRate(rate, maxRate);
}

/**
 * The speed a newly bound stream plays at when `wanted` was asked for: that,
 * or the fastest listed one it can feed. `refused`: it was asked to go
 * faster than normal and can't (a server before v3.3), so it plays at 1× and
 * the viewer is told.
 */
export function settleSpeed(wanted: number, maxRate: number): { rate: number; refused: boolean } {
  if (!speedNeedsReopen(wanted, maxRate)) return { rate: wanted, refused: false };
  let rate = 1;
  for (const r of VIDEO_SPEEDS) if (r > rate && !speedNeedsReopen(r, maxRate)) rate = r;
  return { rate, refused: rate === 1 };
}

// ── Into the next episode ───────────────────────────────────────────────

let carried: { itemId: string; rate: number } | null = null;

/** The player moves on to `itemId` (the next episode) at this speed. */
export function carrySpeed(itemId: string, rate: number): void {
  carried = sameRate(rate, 1) ? null : { itemId, rate };
}

/** The speed the player before this one left for `itemId`, else 1×. Read
 *  once: any other way into a player starts at 1×. */
export function takeCarriedSpeed(itemId: string): number {
  const c = carried;
  carried = null;
  return c && c.itemId === itemId ? c.rate : 1;
}

// ── A TV that can't ─────────────────────────────────────────────────────

/** The ways a video plays, each its own player underneath: a session through
 *  hls.js, a file on the page's element, and on Xbox the console's own
 *  player for either. */
export type SpeedPath = 'session' | 'file' | 'native-session' | 'native-file';

const refusedPaths = new Set<SpeedPath>();

/** This TV was caught not changing speed on `path`: no control there until
 *  the app starts again. */
export function refuseSpeedOn(path: SpeedPath): void {
  refusedPaths.add(path);
}

export function speedRefusedOn(path: SpeedPath): boolean {
  return refusedPaths.has(path);
}

/** Tests only. */
export function forgetRefusedSpeeds(): void {
  refusedPaths.clear();
}

/**
 * Detects a TV that changes a video's speed but plays it without sound (some
 * TV pipelines have no way to resample it). There is nothing to hear from
 * here, but Chromium counts the audio it decodes (webkitAudioDecodedByteCount):
 * once that count has been seen growing at 1×, a picture that moves on at
 * another speed while it stands still has no sound. Two windows running, as
 * RateCheck, before the verdict. A pipeline that never counts says nothing,
 * so it is never blamed.
 */
export class SoundCheck {
  private counts = false;
  private strikes = 0;
  private startWall = -1;
  private startMedia = 0;
  private startBytes = 0;
  private rate = 1;
  private readonly windowMs: number;

  constructor(windowMs = 3000) {
    this.windowMs = windowMs;
  }

  /** Start a fresh window (a seek, a stall, a pause). */
  reset(): void {
    this.startWall = -1;
  }

  /** One sample while playing. `bytes`: what the element has decoded, or
   *  anything else when it doesn't say. */
  sample(wallMs: number, mediaMs: number, rate: number, bytes: unknown): 'pending' | 'ok' | 'silent' {
    if (typeof bytes !== 'number' || !Number.isFinite(bytes)) return 'pending';
    // A new source counts from 0 again.
    if (this.startWall < 0 || !sameRate(rate, this.rate) || bytes < this.startBytes) {
      if (!sameRate(rate, this.rate)) this.strikes = 0;
      this.rate = rate;
      this.startWall = wallMs;
      this.startMedia = mediaMs;
      this.startBytes = bytes;
      return 'pending';
    }
    if (wallMs - this.startWall < this.windowMs) return 'pending';
    const moved = mediaMs - this.startMedia;
    const grew = bytes > this.startBytes;
    this.startWall = wallMs;
    this.startMedia = mediaMs;
    this.startBytes = bytes;
    if (grew) {
      this.strikes = 0;
      if (sameRate(rate, 1)) this.counts = true;
      return 'ok';
    }
    // A picture that isn't moving is a stall, not a silent one.
    if (!this.counts || sameRate(rate, 1) || moved <= 0) return 'pending';
    this.strikes++;
    return this.strikes >= 2 ? 'silent' : 'pending';
  }
}
