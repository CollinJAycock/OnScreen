// Readable names for the subtitle and audio menus.
//
// A track without a title used to show its raw ISO code ("eng", "spa"), and a
// file with several untitled tracks in one language listed them identically:
// Transformers: Rise of the Beasts on QA offered "eng (burned in)" twice and
// "spa (burned in)" four times, with nothing to tell them apart, and a
// 30-track Blu-ray listed English 7th, under Arabic and Bulgarian. These
// helpers name the language in the UI's language, tell duplicates apart, and
// put the viewer's language first and commentary last.

import { langMatches, normalizeLang } from './subtitle-select';

const namers = new Map<string, Intl.DisplayNames | null>();

function namer(uiLocale: string): Intl.DisplayNames | null {
  let n = namers.get(uiLocale);
  if (n === undefined) {
    try {
      n = new Intl.DisplayNames([uiLocale, 'en'], { type: 'language', fallback: 'none' });
    } catch {
      n = null; // no Intl.DisplayNames: callers fall back to the code
    }
    namers.set(uiLocale, n);
  }
  return n;
}

/** A language code's name in the UI language: "eng" → "English", and
 *  "Inglés" under Spanish. The code as given when the browser can't name it,
 *  '' for none. Region subtags are dropped ("pt-BR" → "Portuguese"). */
export function languageName(code: string | null | undefined, uiLocale: string): string {
  if (!code) return '';
  const norm = normalizeLang(code);
  let name: string | undefined;
  try {
    name = norm ? namer(uiLocale)?.of(norm) : undefined;
  } catch {
    name = undefined; // not a well-formed tag
  }
  if (!name || name.toLowerCase() === norm) return code;
  return name.charAt(0).toLocaleUpperCase(uiLocale) + name.slice(1);
}

const FORMATS: Record<string, string> = {
  hdmv_pgs_subtitle: 'PGS', pgssub: 'PGS', dvd_subtitle: 'VobSub', dvb_subtitle: 'DVB', xsub: 'XSUB',
  subrip: 'SRT', srt: 'SRT', ass: 'ASS', ssa: 'SSA', webvtt: 'WebVTT', mov_text: 'TX3G',
  ac3: 'AC3', eac3: 'E-AC3', truehd: 'TrueHD', dts: 'DTS', aac: 'AAC', flac: 'FLAC', opus: 'Opus',
  mp3: 'MP3', vorbis: 'Vorbis', pcm_s16le: 'PCM', pcm_s24le: 'PCM', alac: 'ALAC',
};

/** A codec's short display name ("hdmv_pgs_subtitle" → "PGS"). */
export function formatName(codec: string | null | undefined): string {
  const c = (codec ?? '').toLowerCase();
  return FORMATS[c] ?? c.toUpperCase();
}

export interface MenuTrack {
  /** The track's name: its title, else its language's name. */
  label: string;
  /** What the menu already shows next to the name ("(forced)", "(SDH)",
   *  "online", the channel count…), so two tracks only clash when this
   *  matches too. */
  shown?: string;
  /** Its format, the first thing to tell clashing tracks apart by. */
  format?: string;
}

/** The menu labels for tracks, made distinct where several would read the
 *  same: by format when the clashing tracks' formats differ ("English · SRT",
 *  "English · PGS"), then by a running number from the second one on
 *  ("English", "English 2"). Order is kept. */
export function distinctLabels(tracks: MenuTrack[]): string[] {
  const out = tracks.map((tr) => tr.label);
  const groups = new Map<string, number[]>();
  tracks.forEach((tr, i) => {
    const k = `${tr.label.toLowerCase()}|${tr.shown ?? ''}`;
    groups.set(k, [...(groups.get(k) ?? []), i]);
  });
  for (const idx of groups.values()) {
    if (idx.length < 2) continue;
    const formats = new Set(idx.map((i) => tracks[i].format ?? ''));
    if (formats.size > 1) {
      for (const i of idx) if (tracks[i].format) out[i] = `${tracks[i].label} · ${tracks[i].format}`;
    }
    const seen = new Map<string, number>();
    for (const i of idx) {
      const k = out[i].toLowerCase();
      const n = (seen.get(k) ?? 0) + 1;
      seen.set(k, n);
      if (n > 1) out[i] = `${out[i]} ${n}`;
    }
  }
  return out;
}

/** A commentary track, by its title (English, French, Italian, Spanish,
 *  Portuguese, and the Scandinavian/German "Kommentar"). */
export function isCommentary(title: string | null | undefined): boolean {
  return !!title && /comm?ent|kommentar/i.test(title);
}

/** Tracks for a menu: the preferred language first, commentary last, file
 *  order otherwise. A copy; the input is untouched. */
export function orderTracks<T>(
  items: readonly T[],
  language: (t: T) => string | null | undefined,
  title: (t: T) => string | null | undefined,
  preferred: string | null | undefined,
): T[] {
  const rank = (x: T) => (isCommentary(title(x)) ? 2 : preferred && langMatches(language(x), preferred) ? 0 : 1);
  return items
    .map((x, i) => ({ x, i, r: rank(x) }))
    .sort((a, b) => a.r - b.r || a.i - b.i)
    .map(({ x }) => x);
}
