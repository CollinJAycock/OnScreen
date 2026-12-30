// A period that the server keeps in minutes, as a number and a unit to edit it
// by: 43200 is 30 days, 90 is 90 minutes. No Svelte, no network.

export const PERIOD_UNITS = ['minutes', 'hours', 'days'] as const;
export type PeriodUnit = (typeof PERIOD_UNITS)[number];
export type Period = { amount: number | null; unit: PeriodUnit };

const MINUTES: Record<PeriodUnit, number> = { minutes: 1, hours: 60, days: 24 * 60 };

/** The period in the largest unit that leaves a whole number. */
export function periodFromMinutes(minutes: number): Period {
  let unit: PeriodUnit = 'minutes';
  for (const u of PERIOD_UNITS) {
    if (minutes > 0 && minutes % MINUTES[u] === 0) unit = u;
  }
  return { amount: minutes / MINUTES[unit], unit };
}

/** Whole minutes, at least one. A field that is empty or not above zero leaves `stored` as it is. */
export function periodToMinutes(period: Period, stored: number): number {
  if (!period.amount || !(period.amount > 0)) return stored;
  return Math.max(1, Math.round(period.amount * MINUTES[period.unit]));
}
