import { afterEach, beforeEach, describe, expect, it } from 'vitest';
import { setLocale } from '../i18n/index.svelte';
import {
  SoundCheck,
  VIDEO_SPEEDS,
  carrySpeed,
  forgetRefusedSpeeds,
  offeredSpeeds,
  refuseSpeedOn,
  sessionMaxRate,
  settleSpeed,
  speedNeedsReopen,
  speedRefusedOn,
  speedRow,
  speedRows,
  takeCarriedSpeed,
} from './videoSpeed';

afterEach(async () => {
  await setLocale('en');
});

describe('the picker', () => {
  it('offers 0.5× to 2×, ● on the speed playing', async () => {
    expect(speedRows(1.5).map((r) => r.label)).toEqual(['0.5×', '0.75×', '1×', '1.25×', '1.5×', '1.75×', '2×']);
    expect(speedRows(1.5).findIndex((r) => r.current)).toBe(4);
    await setLocale('es');
    expect(speedRows(1)[4].label).toBe('1,5×');
  });

  it('opens on the speed playing', () => {
    expect(VIDEO_SPEEDS[speedRow(1)]).toBe(1);
    expect(VIDEO_SPEEDS[speedRow(0.5)]).toBe(0.5);
    expect(VIDEO_SPEEDS[speedRow(1.1)]).toBe(1);
  });
});

describe('a stream that has no slow speeds', () => {
  it('leaves them out, and still opens on the speed playing', async () => {
    const speeds = offeredSpeeds(false);
    expect(speeds).toEqual([1, 1.25, 1.5, 1.75, 2]);
    expect(offeredSpeeds(true)).toBe(VIDEO_SPEEDS);
    expect(speedRows(1.5, speeds).map((r) => r.current)).toEqual([false, false, true, false, false]);
    expect(speedRow(1.5, speeds)).toBe(2);
    expect(speedRow(0.5, speeds)).toBe(0);
  });
});

describe('what a stream can feed', () => {
  it('is what the session answered, 1× when it says nothing', () => {
    expect(sessionMaxRate({ playback_rate: 1.5 })).toBe(1.5);
    expect(sessionMaxRate({})).toBe(1);
    expect(sessionMaxRate({ playback_rate: 0.5 })).toBe(1);
    expect(sessionMaxRate({ playback_rate: '2' })).toBe(1);
    expect(sessionMaxRate({ playback_rate: NaN })).toBe(1);
  });

  it('opens the session again only to go faster than that', () => {
    expect(speedNeedsReopen(0.5, 1)).toBe(false);
    expect(speedNeedsReopen(1, 1)).toBe(false);
    expect(speedNeedsReopen(1.25, 1)).toBe(true);
    expect(speedNeedsReopen(1.5, 1.5)).toBe(false);
    expect(speedNeedsReopen(1.25, 1.5)).toBe(false);
    expect(speedNeedsReopen(2, 1.5)).toBe(true);
    // A file played as it is takes any.
    expect(speedNeedsReopen(2, Infinity)).toBe(false);
  });
});

describe('settleSpeed', () => {
  it('plays at the speed asked for when the stream can be fed at it', () => {
    expect(settleSpeed(1.5, 1.5)).toEqual({ rate: 1.5, refused: false });
    expect(settleSpeed(2, Infinity)).toEqual({ rate: 2, refused: false });
    expect(settleSpeed(0.5, 1)).toEqual({ rate: 0.5, refused: false });
    expect(settleSpeed(1, 1)).toEqual({ rate: 1, refused: false });
  });

  it('goes back to 1× and says so when the server is too old to answer', () => {
    expect(settleSpeed(1.5, sessionMaxRate({}))).toEqual({ rate: 1, refused: true });
  });

  it('takes the fastest listed speed the session can feed', () => {
    expect(settleSpeed(2, 1.5)).toEqual({ rate: 1.5, refused: false });
    expect(settleSpeed(2, 1.6)).toEqual({ rate: 1.5, refused: false });
    expect(settleSpeed(1.5, 1.1)).toEqual({ rate: 1, refused: true });
  });
});

describe('into the next episode', () => {
  it('goes with the episode the player moves on to, once', () => {
    carrySpeed('e2', 1.5);
    expect(takeCarriedSpeed('e2')).toBe(1.5);
    // Closed and opened again: 1×.
    expect(takeCarriedSpeed('e2')).toBe(1);
  });

  it('is dropped by any other title', () => {
    carrySpeed('e2', 1.5);
    expect(takeCarriedSpeed('m1')).toBe(1);
    expect(takeCarriedSpeed('e2')).toBe(1);
  });

  it('is nothing at 1×, and a 1× episode drops an earlier one', () => {
    carrySpeed('e2', 1.5);
    carrySpeed('e2', 1);
    expect(takeCarriedSpeed('e2')).toBe(1);
  });
});

describe('a TV that ignores the speed', () => {
  beforeEach(forgetRefusedSpeeds);
  afterEach(forgetRefusedSpeeds);

  it('is remembered for that way of playing only', () => {
    expect(speedRefusedOn('file')).toBe(false);
    refuseSpeedOn('file');
    expect(speedRefusedOn('file')).toBe(true);
    expect(speedRefusedOn('session')).toBe(false);
  });
});

describe('SoundCheck', () => {
  /** Feeds a sample a second; `bytes(s)` is what the element has decoded. */
  function run(c: SoundCheck, from: number, to: number, rate: number, bytes: (s: number) => unknown) {
    const seen = new Set<string>();
    for (let s = from; s <= to; s++) seen.add(c.sample(s * 1000, s * 1000 * rate, rate, bytes(s)));
    return seen;
  }

  it('catches sound that stops when the speed changes', () => {
    const c = new SoundCheck();
    expect(run(c, 0, 10, 1, (s) => s * 16_000).has('silent')).toBe(false);
    expect(run(c, 11, 25, 1.5, () => 160_000).has('silent')).toBe(true);
  });

  it('is happy while the count keeps growing', () => {
    const c = new SoundCheck();
    run(c, 0, 10, 1, (s) => s * 16_000);
    const seen = run(c, 11, 60, 2, (s) => s * 32_000);
    expect(seen.has('silent')).toBe(false);
    expect(seen.has('ok')).toBe(true);
  });

  it('never blames a TV that does not count, or was not seen counting', () => {
    expect(run(new SoundCheck(), 0, 60, 1.5, () => undefined)).toEqual(new Set(['pending']));
    expect(run(new SoundCheck(), 0, 60, 1.5, () => 0)).toEqual(new Set(['pending']));
    const flat = new SoundCheck();
    run(flat, 0, 20, 1, () => 0);
    expect(run(flat, 21, 60, 1.5, () => 0)).toEqual(new Set(['pending']));
  });

  it('starts over with a new source, whose count starts at 0', () => {
    const c = new SoundCheck();
    run(c, 0, 10, 1, (s) => s * 16_000);
    expect(run(c, 11, 40, 1.5, (s) => (s - 11) * 24_000).has('silent')).toBe(false);
  });

  it('is not fooled by a picture that stands still', () => {
    const c = new SoundCheck();
    run(c, 0, 10, 1, (s) => s * 16_000);
    for (let s = 11; s < 40; s++) expect(c.sample(s * 1000, 15_000, 1.5, 160_000)).toBe('pending');
  });
});
