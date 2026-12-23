import type { ItemFile } from '#lib/api.ts';
import {
  VIDEO_SPEEDS, loadNightMode, nightModeOffered, saveNightMode, speedNeedsRestart, speedOffered,
} from './videoPlayback';

const video = { id: 'f', video_codec: 'h264', audio_codec: 'aac' } as ItemFile;

describe('speedOffered', () => {
  it('is for video titles only', () => {
    expect(speedOffered({ type: 'movie', files: [video] })).toBe(true);
    expect(speedOffered({ type: 'episode', files: [video] })).toBe(true);
    expect(speedOffered(null)).toBe(false);
    expect(speedOffered({ type: 'movie', files: [] })).toBe(false);
  });
  it('is not offered for sound, not even with a cover picture as its video stream', () => {
    expect(speedOffered({ type: 'audiobook', files: [{ ...video, video_codec: 'mjpeg' }] })).toBe(false);
    expect(speedOffered({ type: 'movie', files: [{ ...video, video_codec: undefined }] })).toBe(false);
  });
});

describe('nightModeOffered', () => {
  it('needs a sound track', () => {
    expect(nightModeOffered({ type: 'movie', files: [video] })).toBe(true);
    const silent = { ...video, audio_codec: undefined } as ItemFile;
    expect(nightModeOffered({ type: 'movie', files: [silent] })).toBe(false);
    const listed = { ...silent, audio_streams: [{ index: 1 }] } as unknown as ItemFile;
    expect(nightModeOffered({ type: 'movie', files: [listed] })).toBe(true);
  });
});

describe('speedNeedsRestart', () => {
  it('leaves direct play alone at any speed', () => {
    for (const s of VIDEO_SPEEDS) expect(speedNeedsRestart(s, false, 1)).toBe(false);
  });
  it('restarts a conversion only for a speed it does not keep up with', () => {
    expect(speedNeedsRestart(0.5, true, 1)).toBe(false);
    expect(speedNeedsRestart(1, true, 1)).toBe(false);
    expect(speedNeedsRestart(1.25, true, 1)).toBe(true);
    expect(speedNeedsRestart(1.5, true, 2)).toBe(false);
    expect(speedNeedsRestart(2, true, 1.5)).toBe(true);
  });
});

describe('the saved night mode choice', () => {
  it('is off until turned on, and remembered', () => {
    localStorage.clear();
    expect(loadNightMode()).toBe(false);
    saveNightMode(true);
    expect(loadNightMode()).toBe(true);
    saveNightMode(false);
    expect(loadNightMode()).toBe(false);
  });
});
