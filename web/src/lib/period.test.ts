import { describe, expect, it } from 'vitest';
import { periodFromMinutes, periodToMinutes } from '#lib/period.ts';

describe('periodFromMinutes', () => {
  it.each([
    [43200, 30, 'days'],
    [1440, 1, 'days'],
    [2880, 2, 'days'],
    [720, 12, 'hours'],
    [1500, 25, 'hours'],
    [90, 90, 'minutes'],
    [15, 15, 'minutes'],
    [0, 0, 'minutes'],
  ])('%d minutes are %d %s', (minutes, amount, unit) => {
    expect(periodFromMinutes(minutes)).toEqual({ amount, unit });
  });
});

describe('periodToMinutes', () => {
  it('gives back what it was made from', () => {
    for (const minutes of [1, 15, 60, 90, 1440, 43200]) {
      expect(periodToMinutes(periodFromMinutes(minutes), 7)).toBe(minutes);
    }
  });
  it('rounds to whole minutes, at least one', () => {
    expect(periodToMinutes({ amount: 0.5, unit: 'days' }, 7)).toBe(720);
    expect(periodToMinutes({ amount: 0.2, unit: 'minutes' }, 7)).toBe(1);
  });
  it.each([null, 0, -3, NaN])('keeps the stored value for %s', (amount) => {
    expect(periodToMinutes({ amount, unit: 'days' }, 15)).toBe(15);
  });
});
