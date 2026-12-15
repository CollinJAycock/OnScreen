import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest';
import {
  canDirectPlay,
  canRemuxVideo,
  videoBitDepthOK,
  detectClientCaps,
  clientCapabilitiesHeader,
  demoteCodec,
  isCodecDemoted,
  resetDemotedCodecs,
  settleWithin,
  VERDICT_WAIT_MS,
  type ClientCaps,
} from './playback-decision';
import type { ItemFile } from './api';

const FULL: ClientCaps = { hevc: true, hevc10bit: true, av1: true, hdr: true };
const BASIC: ClientCaps = { hevc: false, hevc10bit: false, av1: false, hdr: false };

function f(o: Partial<ItemFile>): ItemFile {
  return { id: 'x', stream_url: '/s', faststart: true, ...o } as ItemFile;
}

describe('multi-part movies', () => {
  it('a part is never direct-played, but still remuxes', () => {
    const part = f({ container: 'mp4', video_codec: 'h264', audio_codec: 'aac', part_index: 1 });
    expect(canDirectPlay(part, FULL)).toBe(false);
    expect(canRemuxVideo(part, FULL)).toBe(true);
    expect(canDirectPlay({ ...part, part_index: undefined }, FULL)).toBe(true);
  });
});

describe('videoBitDepthOK', () => {
  it('8-bit always passes', () => {
    expect(videoBitDepthOK(f({ video_codec: 'h264', video_bit_depth: 8 }), BASIC)).toBe(true);
  });
  it('undefined depth assumes 8-bit', () => {
    expect(videoBitDepthOK(f({ video_codec: 'hevc' }), BASIC)).toBe(true);
  });
  it('10-bit H.264 (Hi10P) never passes', () => {
    expect(videoBitDepthOK(f({ video_codec: 'h264', video_bit_depth: 10 }), FULL)).toBe(false);
  });
  it('10-bit HEVC needs Main 10', () => {
    expect(videoBitDepthOK(f({ video_codec: 'hevc', video_bit_depth: 10 }), { ...BASIC, hevc: true, hevc10bit: false })).toBe(false);
    expect(videoBitDepthOK(f({ video_codec: 'hevc', video_bit_depth: 10 }), { ...BASIC, hevc: true, hevc10bit: true })).toBe(true);
  });
  it('10-bit AV1 tracks 8-bit support (not separately gated)', () => {
    expect(videoBitDepthOK(f({ video_codec: 'av1', video_bit_depth: 10 }), BASIC)).toBe(true);
  });
  it('12-bit HEVC (Main 12) never passes — a Main 10 decoder cannot decode it', () => {
    // Regression: Fruits Basket S1E1 is HEVC 12-bit; hevc10bit must NOT imply Main 12.
    expect(videoBitDepthOK(f({ video_codec: 'hevc', video_bit_depth: 12 }), FULL)).toBe(false);
  });
});

describe('canDirectPlay', () => {
  it('faststart mp4 h264/aac 8-bit → true', () => {
    expect(canDirectPlay(f({ container: 'mp4', video_codec: 'h264', audio_codec: 'aac', faststart: true }), BASIC)).toBe(true);
  });
  it('mkv container → false (remux territory)', () => {
    expect(canDirectPlay(f({ container: 'matroska', video_codec: 'h264', audio_codec: 'aac' }), BASIC)).toBe(false);
  });
  it('non-faststart mp4/mov → true (the browser range-reads the tail moov)', () => {
    expect(canDirectPlay(f({ container: 'mp4', video_codec: 'h264', audio_codec: 'aac', faststart: false }), BASIC)).toBe(true);
    expect(canDirectPlay(f({ container: 'mov', video_codec: 'hevc', audio_codec: 'aac', faststart: false, video_bit_depth: 10 }),
      { ...BASIC, hevc: true, hevc10bit: true })).toBe(true);
  });
  it('eac3 audio → false', () => {
    expect(canDirectPlay(f({ container: 'mp4', video_codec: 'h264', audio_codec: 'eac3' }), BASIC)).toBe(false);
  });
  it('hevc only when client supports it', () => {
    const file = f({ container: 'mp4', video_codec: 'hevc', audio_codec: 'aac' });
    expect(canDirectPlay(file, BASIC)).toBe(false);
    expect(canDirectPlay(file, { ...BASIC, hevc: true })).toBe(true);
  });
  it('10-bit HEVC needs Main 10 even with HEVC support', () => {
    const file = f({ container: 'mp4', video_codec: 'hevc', audio_codec: 'aac', video_bit_depth: 10 });
    expect(canDirectPlay(file, { ...BASIC, hevc: true, hevc10bit: false })).toBe(false);
    expect(canDirectPlay(file, { ...BASIC, hevc: true, hevc10bit: true })).toBe(true);
  });
  it('HDR on SDR display → false; HDR display → true', () => {
    const file = f({ container: 'mp4', video_codec: 'h264', audio_codec: 'aac', hdr_type: 'hdr10' });
    expect(canDirectPlay(file, { ...BASIC, hdr: false })).toBe(false);
    expect(canDirectPlay(file, { ...BASIC, hdr: true })).toBe(true);
  });
  it('damaged file → false regardless of caps; ok/unchecked stay playable', () => {
    const base = { container: 'mp4', video_codec: 'h264', audio_codec: 'aac', faststart: true };
    expect(canDirectPlay(f({ ...base, integrity_status: 'damaged' }), FULL)).toBe(false);
    expect(canDirectPlay(f({ ...base, integrity_status: 'ok' }), BASIC)).toBe(true);
    expect(canDirectPlay(f({ ...base, integrity_status: 'unchecked' }), BASIC)).toBe(true);
  });
});

describe('canRemuxVideo', () => {
  it('h264 → true', () => {
    expect(canRemuxVideo(f({ video_codec: 'h264' }), BASIC)).toBe(true);
  });
  it('hevc only with client support', () => {
    expect(canRemuxVideo(f({ video_codec: 'hevc' }), BASIC)).toBe(false);
    expect(canRemuxVideo(f({ video_codec: 'hevc' }), { ...BASIC, hevc: true })).toBe(true);
  });
  it('av1 not remuxable into MPEG-TS → false', () => {
    expect(canRemuxVideo(f({ video_codec: 'av1' }), FULL)).toBe(false);
  });
  it('10-bit H.264 → false (Hi10P stays undecodable after copy)', () => {
    expect(canRemuxVideo(f({ video_codec: 'h264', video_bit_depth: 10 }), FULL)).toBe(false);
  });
  it('HDR on SDR display → false', () => {
    expect(canRemuxVideo(f({ video_codec: 'h264', hdr_type: 'hdr10' }), { ...BASIC, hdr: false })).toBe(false);
  });
  it('damaged file → false (broken bitstream survives a stream copy)', () => {
    expect(canRemuxVideo(f({ video_codec: 'h264', integrity_status: 'damaged' }), FULL)).toBe(false);
  });
});

describe('canDirectPlay audio channel ceiling', () => {
  const audio = (channels: number) =>
    f({
      container: 'mp4', video_codec: 'h264', audio_codec: 'aac', faststart: true,
      audio_streams: [{ index: 0, codec: 'aac', channels, language: 'en', title: '' }] as ItemFile['audio_streams'],
    });

  it('7.1 AAC → false: the layout is fixed in the bitstream and the header we send declares maxaudiochannels=6', () => {
    // Before the check, the local fallback handed the <video> element 7.1
    // audio the server had just been told this client cannot decode.
    expect(canDirectPlay(audio(8), BASIC)).toBe(false);
  });
  it('5.1 and stereo pass; unknown channel count passes (no false transcodes)', () => {
    expect(canDirectPlay(audio(6), BASIC)).toBe(true);
    expect(canDirectPlay(audio(2), BASIC)).toBe(true);
    expect(canDirectPlay(f({ container: 'mp4', video_codec: 'h264', audio_codec: 'aac', faststart: true }), BASIC)).toBe(true);
  });
});

// ── Runtime codec demotion ───────────────────────────────────────────────────
//
// The QA failure these pin: Windows Chrome's isTypeSupported answers true for
// every HEVC probe with the HEVC Video Extensions missing, then MSE rejects
// the actual append. The demotion must reach BOTH consumers of the claim —
// detectClientCaps (local heuristics) and the memoized X-Client-Capabilities
// header (what the server's preferHEVC trusts). Demoting only page-local state
// left the header claiming h265, so the "fallback" transcode came back as the
// very codec that had just failed.
describe('runtime codec demotion', () => {
  beforeEach(() => {
    resetDemotedCodecs();
    // A browser whose probe claims everything — the liar in the QA repro.
    vi.stubGlobal('MediaSource', { isTypeSupported: () => true });
  });
  afterEach(() => {
    resetDemotedCodecs();
    vi.unstubAllGlobals();
  });

  it('demoteCodec("hevc") rebuilds the MEMOIZED header without h265 and drops maxbitdepth to 8', () => {
    const before = clientCapabilitiesHeader(); // memoize from the lying probe
    expect(before).toContain('h265');
    expect(before).toContain('maxbitdepth=10');

    demoteCodec('hevc');

    const after = clientCapabilitiesHeader();
    expect(after).not.toContain('h265');
    expect(after).toContain('maxbitdepth=8'); // hevc10bit falls with hevc
    expect(after).toContain('h264'); // everything else intact
    expect(after).toContain('av1');
  });

  it('opts in to optimized versions (optimized=1)', () => {
    expect(clientCapabilitiesHeader().split(',')).toContain('optimized=1');
  });

  it('demoteCodec("av1") drops only av1', () => {
    clientCapabilitiesHeader();
    demoteCodec('av1');
    const after = clientCapabilitiesHeader();
    expect(after).not.toContain('av1');
    expect(after).toContain('h265');
    expect(after).toContain('maxbitdepth=10');
  });

  it('detectClientCaps overrides the probe for demoted codecs', () => {
    expect(detectClientCaps()).toMatchObject({ hevc: true, hevc10bit: true, av1: true });
    demoteCodec('hevc');
    expect(detectClientCaps()).toMatchObject({ hevc: false, hevc10bit: false, av1: true });
    demoteCodec('av1');
    expect(detectClientCaps()).toMatchObject({ hevc: false, hevc10bit: false, av1: false });
  });

  it('isCodecDemoted maps file codec strings onto the registry', () => {
    expect(isCodecDemoted('hevc')).toBe(false);
    demoteCodec('hevc');
    expect(isCodecDemoted('hevc')).toBe(true);
    expect(isCodecDemoted('h265')).toBe(true);
    expect(isCodecDemoted('HEVC')).toBe(true);
    expect(isCodecDemoted('av1')).toBe(false);
    expect(isCodecDemoted('h264')).toBe(false);
    expect(isCodecDemoted(undefined)).toBe(false);
  });

  it('persists demotions to sessionStorage so the next page load starts demoted', () => {
    demoteCodec('hevc');
    expect(JSON.parse(sessionStorage.getItem('onscreen:demoted-codecs') ?? '[]')).toContain('hevc');
    // resetDemotedCodecs (tests / troubleshooting) clears the persisted state too.
    resetDemotedCodecs();
    expect(sessionStorage.getItem('onscreen:demoted-codecs')).toBeNull();
  });

  it('is idempotent', () => {
    demoteCodec('hevc');
    demoteCodec('hevc');
    expect(JSON.parse(sessionStorage.getItem('onscreen:demoted-codecs') ?? '[]')).toEqual(['hevc']);
  });
});

describe('settleWithin', () => {
  beforeEach(() => vi.useFakeTimers());
  afterEach(() => vi.useRealTimers());

  it('resolves true as soon as the verdict lands inside the bound', async () => {
    let land!: () => void;
    const verdict = new Promise<void>((r) => (land = r));
    const waited = settleWithin(verdict, VERDICT_WAIT_MS);
    await vi.advanceTimersByTimeAsync(100);
    land();
    await expect(waited).resolves.toBe(true);
  });

  it('treats a failed verdict fetch as settled (local fallback), never rejects', async () => {
    await expect(settleWithin(Promise.reject(new Error('boom')), VERDICT_WAIT_MS)).resolves.toBe(true);
  });

  it('gives up after the bound so a slow server cannot hang playback', async () => {
    const never = new Promise<void>(() => {});
    let result: boolean | undefined;
    void settleWithin(never, VERDICT_WAIT_MS).then((v) => (result = v));
    await vi.advanceTimersByTimeAsync(VERDICT_WAIT_MS - 1);
    expect(result).toBeUndefined();
    await vi.advanceTimersByTimeAsync(1);
    expect(result).toBe(false);
  });

  it('a verdict landing after the timeout does not flip the result', async () => {
    let land!: () => void;
    const late = new Promise<void>((r) => (land = r));
    const waited = settleWithin(late, 50);
    await vi.advanceTimersByTimeAsync(50);
    land();
    await expect(waited).resolves.toBe(false);
  });
});
