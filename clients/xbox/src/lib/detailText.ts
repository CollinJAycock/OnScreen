// Text on the item detail page's hero, worded like the Android TV detail page
// (DetailFragment.bindDetail / configurePlayButtons) so both TV clients read
// the same, in the app's language (lib/i18n). Pure; unit-tested.

import type { ExternalRatings } from './api/types';
import { t } from './i18n/index.svelte';

/** "1:02:03" with hours, "4:05" without (Android's fmtTimecode). */
export function formatTimecode(ms: number): string {
  const total = Math.max(0, Math.floor((Number.isFinite(ms) ? ms : 0) / 1000));
  const h = Math.floor(total / 3600);
  const m = Math.floor((total % 3600) / 60);
  const s = total % 60;
  const ss = String(s).padStart(2, '0');
  return h > 0 ? `${h}:${String(m).padStart(2, '0')}:${ss}` : `${m}:${ss}`;
}

/** The leaf Play button with a resume point: "Resume from 1:02:03". */
export function resumeLabel(offsetMs: number): string {
  return t('item.resumeFrom', { time: formatTimecode(offsetMs) });
}

/**
 * Runtime on the meta line: "2h 5m", "45m". Whole minutes, rounded down like
 * Android. Empty under a minute (a short track would otherwise read "0m"),
 * and for a missing or nonsense duration.
 */
export function formatRuntime(ms: number | null | undefined): string {
  if (ms == null || !Number.isFinite(ms) || ms < 60_000) return '';
  const min = Math.floor(ms / 60_000);
  return min >= 60
    ? t('item.runtimeHours', { hours: Math.floor(min / 60), minutes: min % 60 })
    : t('item.runtimeMinutes', { minutes: min });
}

/** Up to `max` genres for the meta line, comma-separated ('' for none).
 *  Blank and repeated names are dropped so a messy tag list can't show
 *  "Drama, , Drama". */
export function genreLine(genres: readonly string[] | null | undefined, max = 3): string {
  if (!Array.isArray(genres)) return '';
  const out: string[] = [];
  for (const g of genres) {
    const name = typeof g === 'string' ? g.trim() : '';
    if (!name || out.indexOf(name) >= 0) continue;
    out.push(name);
    if (out.length >= max) break;
  }
  return out.join(', ');
}

/** A movie's studios or a show's networks for the meta line: up to `max`
 *  names, comma-separated, blanks and repeats dropped ('' for none). */
export function studioLine(
  studios: readonly { name?: string | null }[] | null | undefined,
  max = 2
): string {
  if (!Array.isArray(studios)) return '';
  return genreLine(studios.map((s) => (s && typeof s.name === 'string' ? s.name : '')), max);
}

/** A movie's or show's scores elsewhere, for the meta line after the ★
 *  rating: "IMDb 9.3", "RT 91%", "Metacritic 82", in that order, only those
 *  the server knows. The same texts in every OnScreen app and language
 *  (brand names, web/src/lib/externalRatings.ts). */
export function externalRatings(r: ExternalRatings | null | undefined): string[] {
  if (!r) return [];
  const known = (n: number | null | undefined): n is number => typeof n === 'number' && Number.isFinite(n);
  const out: string[] = [];
  if (known(r.imdb_rating)) out.push(`IMDb ${r.imdb_rating.toFixed(1)}`);
  if (known(r.rotten_tomatoes)) out.push(`RT ${r.rotten_tomatoes}%`);
  if (known(r.metacritic)) out.push(`Metacritic ${r.metacritic}`);
  return out;
}

/** An episode's (or any numbered child's) number: "4", or "1–2" for a
 *  multi-episode file (index_end). '' without a number. */
export function episodeNumber(index?: number | null, indexEnd?: number | null): string {
  if (index == null || !index) return '';
  return indexEnd != null && indexEnd > index ? `${index}–${indexEnd}` : String(index);
}

/** A card's text placeholder when it has no art: the title's first two
 *  characters ("3." for "3. Pilot", "TH" for "The Wire"), except a
 *  multi-episode range, which shows whole ("1–2" for "1–2. Pilot") rather
 *  than cut off at "1–". */
export function posterPlaceholder(title: string): string {
  const range = /^(\d+–\d+)\./.exec(title);
  return range ? range[1] : title.slice(0, 2).toUpperCase();
}

/** A grid card's title: "4. Title", "1–2. Title" for a multi-episode file,
 *  the bare title without a number. */
export function numberedTitle(c: { title: string; index?: number | null; index_end?: number | null }): string {
  const n = episodeNumber(c.index, c.index_end);
  return n ? `${n}. ${c.title}` : c.title;
}
