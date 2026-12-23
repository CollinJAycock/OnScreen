import { afterEach, describe, expect, it } from 'vitest';
import type { PlaybackDecision } from '../api/types';
import { setLocale } from '../i18n/index.svelte';
import { nightModeApplied, nightModeRows, nightModeSaved, offersNightMode, planNightSwitch, saveNightMode } from './nightMode';

function memoryStorage() {
  const m = new Map<string, string>();
  return {
    getItem: (k: string) => (m.has(k) ? (m.get(k) as string) : null),
    setItem: (k: string, v: string) => void m.set(k, String(v)),
    removeItem: (k: string) => void m.delete(k),
  };
}

const decision = (d: Partial<PlaybackDecision>) => d as PlaybackDecision;

afterEach(async () => {
  await setLocale('en');
});

describe("this TV's setting", () => {
  it('is off until switched on, and remembered', () => {
    const s = memoryStorage();
    expect(nightModeSaved(s)).toBe(false);
    saveNightMode(true, s);
    expect(nightModeSaved(s)).toBe(true);
    saveNightMode(false, s);
    expect(nightModeSaved(s)).toBe(false);
  });

  it('is off, without an error, where the storage is blocked', () => {
    const blocked = {
      getItem: () => {
        throw new Error('blocked');
      },
      setItem: () => {
        throw new Error('full');
      },
      removeItem: () => {
        throw new Error('blocked');
      },
    };
    expect(nightModeSaved(blocked)).toBe(false);
    expect(() => saveNightMode(true, blocked)).not.toThrow();
    expect(() => saveNightMode(false, blocked)).not.toThrow();
    expect(nightModeSaved(null)).toBe(false);
  });
});

describe('offersNightMode', () => {
  it('is for a video with sound', () => {
    expect(offersNightMode({ video: true, type: 'movie', hasSound: true })).toBe(true);
    expect(offersNightMode({ video: true, type: 'episode', hasSound: true })).toBe(true);
    expect(offersNightMode({ video: true, type: 'movie', hasSound: false })).toBe(false);
  });

  it("is not for music, books, nor a podcast's video episode", () => {
    expect(offersNightMode({ video: false, type: 'track', hasSound: true })).toBe(false);
    expect(offersNightMode({ video: false, type: 'audiobook', hasSound: true })).toBe(false);
    expect(offersNightMode({ video: true, type: 'podcast_episode', hasSound: true })).toBe(false);
  });
});

describe('nightModeApplied', () => {
  it('is only what the server says: an answer without the field is not filtered', () => {
    expect(nightModeApplied({ night_mode: true })).toBe(true);
    expect(nightModeApplied({ night_mode: false })).toBe(false);
    expect(nightModeApplied({})).toBe(false);
    expect(nightModeApplied(null)).toBe(false);
    expect(nightModeApplied(undefined)).toBe(false);
  });
});

describe('planNightSwitch', () => {
  const at = { liveVideoCopy: true, mustReencode: false };

  it('re-opens with the picture untouched when the server says it can', () => {
    const d = decision({ decision: 'directStream', night_mode: true });
    expect(planNightSwitch({ ...at, on: true, decision: d })).toEqual({ kind: 'reopen', videoCopy: true });
    // From an optimized version, whose source needs a transcode.
    const t = decision({ decision: 'transcode', night_mode: true });
    expect(planNightSwitch({ ...at, on: true, decision: t })).toEqual({ kind: 'reopen', videoCopy: false });
  });

  it('leaves the stream alone when the server decided without it', () => {
    const d = decision({ decision: 'directPlay' });
    expect(planNightSwitch({ ...at, on: true, decision: d })).toEqual({ kind: 'unavailable' });
  });

  it('asks the start when the decision failed, copying the video as now', () => {
    expect(planNightSwitch({ ...at, on: true, decision: null })).toEqual({ kind: 'reopen', videoCopy: true });
    expect(planNightSwitch({ ...at, liveVideoCopy: false, on: true, decision: null })).toEqual({
      kind: 'reopen',
      videoCopy: false,
    });
  });

  it('goes back to the plain verdict when switched off', () => {
    const direct = decision({ decision: 'directPlay' });
    expect(planNightSwitch({ ...at, on: false, decision: direct })).toEqual({ kind: 'reopen', videoCopy: true });
    const optimized = decision({
      decision: 'directPlay',
      reason: 'optimized_version',
      optimized_version: { stream_url: '/media/x.mp4' } as PlaybackDecision['optimized_version'],
      source_decision: 'transcode',
    });
    // The verdict kept is the source's: the version's fallback.
    expect(planNightSwitch({ ...at, on: false, decision: optimized })).toEqual({ kind: 'reopen', videoCopy: false });
  });

  it('never copies a video this TV has already refused', () => {
    const d = decision({ decision: 'directStream', night_mode: true });
    expect(planNightSwitch({ on: true, decision: d, liveVideoCopy: false, mustReencode: true })).toEqual({
      kind: 'reopen',
      videoCopy: false,
    });
    const back = decision({ decision: 'directPlay' });
    expect(planNightSwitch({ on: false, decision: back, liveVideoCopy: false, mustReencode: true })).toEqual({
      kind: 'reopen',
      videoCopy: false,
    });
  });
});

describe('nightModeRows', () => {
  it('marks what the live stream has', async () => {
    expect(nightModeRows(false)).toEqual([
      { label: 'Off', current: true },
      { label: 'On', current: false },
    ]);
    await setLocale('zh-Hans');
    expect(nightModeRows(true)).toEqual([
      { label: '关闭', current: false },
      { label: '开启', current: true },
    ]);
  });
});
