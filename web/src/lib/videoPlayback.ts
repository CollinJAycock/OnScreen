// Night mode and video speed on the web player.
//
// Night mode is a sound filter on the server (quieter loud scenes, clearer
// speech), so a stream that uses it is always an HLS session. Speed is the
// <video> element's own rate; the server only has to know about it when it is
// converting the stream, because it converts at about playing speed and a
// faster player would run the stream dry. The watch page owns the playback
// switching; this module owns the decisions so they can be tested without a
// <video>.

import type { ItemFile } from '#lib/api.ts';

const NIGHT_MODE_KEY = 'onscreen_night_mode';

/** Speeds the video player offers. Above 2x the server doesn't convert. */
export const VIDEO_SPEEDS: readonly number[] = [0.5, 0.75, 1, 1.25, 1.5, 1.75, 2];

/** The viewer's saved choice for this browser; off unless they turned it on. */
export function loadNightMode(): boolean {
  try { return window.localStorage.getItem(NIGHT_MODE_KEY) === '1'; } catch { return false; }
}

export function saveNightMode(on: boolean): void {
  try { window.localStorage.setItem(NIGHT_MODE_KEY, on ? '1' : '0'); } catch { /* private window */ }
}

type VideoItem = { type: string; files?: ItemFile[] } | null | undefined;

// Titles that play as sound, even when the file carries a cover picture that
// a probe lists as a video stream.
const AUDIO_TYPES: ReadonlySet<string> = new Set([
  'track', 'album', 'artist', 'audiobook', 'audiobook_chapter', 'podcast', 'podcast_episode',
]);

/** Speed is offered for video only: audiobooks have their own speed control. */
export function speedOffered(item: VideoItem): boolean {
  return !!item && !AUDIO_TYPES.has(item.type) && !!item.files?.[0]?.video_codec;
}

/** Night mode is offered for a video that has sound to filter. */
export function nightModeOffered(item: VideoItem): boolean {
  if (!speedOffered(item)) return false;
  const file = item!.files![0];
  return !!file.audio_codec || (file.audio_streams?.length ?? 0) > 0;
}

/** Whether a speed needs a new session: the running one is being converted,
 *  and only as fast as `sessionRate` (what its start answered; 1 when the
 *  server said nothing). Direct play takes any speed. */
export function speedNeedsRestart(speed: number, converting: boolean, sessionRate: number): boolean {
  return converting && speed > sessionRate;
}
