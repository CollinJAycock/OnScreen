import { describe, expect, it, vi } from 'vitest';

const post = vi.hoisted(() => vi.fn(async () => ({})));
vi.mock('./client', async (orig) => {
  const real = await orig<typeof import('./client')>();
  return { ...real, api: { ...real.api, post } };
});

import { transcode } from './endpoints';

describe('transcode.start', () => {
  it('asks for MPEG-TS segments: AVPlay refuses the fMP4 HLS the server writes for HEVC', async () => {
    await transcode.start({ itemId: 'i1', fileId: 'f1', height: 0, positionMs: 0, videoCopy: true, supportsHEVC: true });
    expect(post).toHaveBeenCalledTimes(1);
    const [url, body] = post.mock.calls[0] as unknown as [string, Record<string, unknown>];
    expect(url).toBe('/api/v1/items/i1/transcode');
    expect(body).toMatchObject({ file_id: 'f1', video_copy: true, supports_hevc: true, segment_container: 'ts' });
    expect(body).not.toHaveProperty('burn_subtitle_stream_index');
  });

  it('sends a burn-in as the absolute stream index (0 included)', async () => {
    post.mockClear();
    await transcode.start({ itemId: 'i1', height: 0, positionMs: 0, videoCopy: false, burnSubtitleStreamIndex: 0 });
    const [, body] = post.mock.calls[0] as unknown as [string, Record<string, unknown>];
    expect(body).toMatchObject({ video_copy: false, burn_subtitle_stream_index: 0 });
    expect(body).not.toHaveProperty('night_mode');
  });

  it('asks for night mode on the decision and the start, only when it is on', async () => {
    const bodies = () => post.mock.calls.map((c) => (c as unknown as [string, Record<string, unknown>])[1]);
    post.mockClear();
    await transcode.decide('i1', 'f1', { nightMode: true });
    await transcode.start({ itemId: 'i1', fileId: 'f1', height: 0, positionMs: 0, videoCopy: true, nightMode: true });
    expect(bodies()[0]).toEqual({ file_id: 'f1', night_mode: true });
    expect(bodies()[1]).toMatchObject({ video_copy: true, night_mode: true, segment_container: 'ts' });
    post.mockClear();
    await transcode.decide('i1', 'f1', { nightMode: false });
    await transcode.start({ itemId: 'i1', height: 0, positionMs: 0, videoCopy: true, nightMode: false });
    expect(bodies()[0]).toEqual({ file_id: 'f1' });
    expect(bodies()[1]).not.toHaveProperty('night_mode');
  });
});
