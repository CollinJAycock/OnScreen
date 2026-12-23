// Night mode (v3.3): quieter loud scenes, clearer speech. The server does it,
// filtering a session's sound (stereo AAC) and leaving the picture alone
// where the TV can play it, so any player here can play it. Asked for with
// night_mode on the play decision and on every session start; each answers
// night_mode: true when it applies. An answer without the field is a stream
// that isn't filtered (an older server, no worker that can, no sound track):
// it plays as normal, and the control must not read "on" over it.
//
// Remembered on this TV, not on the account. Pure but for the storage; the
// watch page keeps the state. Kept identical in the webOS, Tizen and Xbox apps.

import type { PlaybackDecision, TranscodeSession } from '../api/types';
import { t } from '../i18n/index.svelte';
import type { PickerRow } from './actions';
import { sourceVerdict } from './playDecision';

const KEY = 'onscreen.night_mode';

/** Whether this TV has night mode on. Off by default. */
export function nightModeSaved(storage: Pick<Storage, 'getItem'> | null = safeStorage()): boolean {
  try {
    return storage?.getItem(KEY) === '1';
  } catch {
    return false;
  }
}

export function saveNightMode(
  on: boolean,
  storage: Pick<Storage, 'setItem' | 'removeItem'> | null = safeStorage(),
): void {
  try {
    if (on) storage?.setItem(KEY, '1');
    else storage?.removeItem(KEY);
  } catch {
    /* storage full or blocked: on for this title only */
  }
}

function safeStorage(): Storage | null {
  try {
    return typeof localStorage === 'undefined' ? null : localStorage;
  } catch {
    return null;
  }
}

/** Whether a title gets the control: a video with sound. Not a podcast's
 *  video episode, nor anything on the now-playing view (`video` false). */
export function offersNightMode(o: { video: boolean; type: string | null | undefined; hasSound: boolean }): boolean {
  return o.video && o.hasSound && o.type !== 'podcast_episode' && o.type !== 'podcast';
}

/** Whether an answer (a decision, a start) says the sound is filtered. */
export function nightModeApplied(
  r: Pick<PlaybackDecision, 'night_mode'> | Pick<TranscodeSession, 'night_mode'> | null | undefined,
): boolean {
  return r?.night_mode === true;
}

/** What switching night mode on or off in the player does. */
export type NightSwitch =
  /** The server won't: say so and leave the stream alone. */
  | { kind: 'unavailable' }
  /** Open the stream again here, stream-copying the video or not. */
  | { kind: 'reopen'; videoCopy: boolean };

/**
 * The switch, once the server has decided the file with night mode as it is
 * to be (`decision`; null when that call failed, and the start's own answer
 * then settles it). The live stream keeps playing until the new one opens, so
 * a server that says no costs nothing.
 *
 * The video keeps its verdict: night mode only touches the sound. Except
 * where this TV has already refused the stream-copied video (`mustReencode`),
 * which the server doesn't know.
 */
export function planNightSwitch(o: {
  on: boolean;
  decision: PlaybackDecision | null;
  liveVideoCopy: boolean;
  mustReencode: boolean;
}): NightSwitch {
  if (o.on && o.decision && !nightModeApplied(o.decision)) return { kind: 'unavailable' };
  const verdict = sourceVerdict(o.decision);
  if (o.mustReencode) return { kind: 'reopen', videoCopy: false };
  return { kind: 'reopen', videoCopy: verdict ? verdict !== 'transcode' : o.liveVideoCopy };
}

/** The picker: Off, On (row 1). `on` is what the live stream has. */
export function nightModeRows(on: boolean): PickerRow[] {
  return [
    { label: t('player.off'), current: !on },
    { label: t('player.on'), current: on },
  ];
}
