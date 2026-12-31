// Whether this server is an outpost: a small server in a household's home that keeps
// part of what its main server has (docs/outposts.md).
import { authApi, outpostApi } from '#lib/api.ts';

let asked: Promise<boolean> | null = null;

/** Asked once for each load of the app. */
export function isOutpost(): Promise<boolean> {
  asked ??= authApi.setupStatus().then(
    (s) => s.outpost === true,
    () => {
      asked = null;
      return false;
    },
  );
  return asked;
}

/** On an outpost, for the one who looks after it: the ids of what they picked. null for everybody else, and elsewhere. */
export async function picksHere(): Promise<Set<string> | null> {
  if (!(await isOutpost())) return null;
  const s = await outpostApi.shelf().catch(() => null);
  return s?.caretaker && s.picks ? new Set(s.picks.map((p) => p.id)) : null;
}

/** The kinds of title that can be picked. */
export const pickable = (type: string) => ['movie', 'show', 'season', 'episode', 'album', 'track'].includes(type);

/** "2 d 4 h", "3 h 20 min", "5 min": how long copying so much takes. '' when unknown. */
export function duration(bytes: number, perSecond: number, unit: (n: number, u: 'day' | 'hour' | 'minute') => string): string {
  if (bytes <= 0 || perSecond <= 0) return '';
  const min = Math.max(1, Math.round(bytes / perSecond / 60));
  const [d, h, m] = [Math.floor(min / 1440), Math.floor((min % 1440) / 60), min % 60];
  if (d) return h ? `${unit(d, 'day')} ${unit(h, 'hour')}` : unit(d, 'day');
  if (h) return m ? `${unit(h, 'hour')} ${unit(m, 'minute')}` : unit(h, 'hour');
  return unit(m, 'minute');
}

/** Minutes since midnight as the value of a time field, and back. */
export const toTime = (m: number | null) => (m === null ? '' : `${String(Math.floor(m / 60)).padStart(2, '0')}:${String(m % 60).padStart(2, '0')}`);
export function fromTime(s: string): number | null {
  const m = /^(\d{2}):(\d{2})$/.exec(s);
  return m ? Number(m[1]) * 60 + Number(m[2]) : null;
}
