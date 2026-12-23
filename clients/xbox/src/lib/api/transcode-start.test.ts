import { beforeEach, describe, expect, it, vi } from 'vitest';

const post = vi.hoisted(() => vi.fn(async () => ({})));
vi.mock('./client', async (orig) => {
  const real = await orig<typeof import('./client')>();
  return { ...real, api: { ...real.api, post } };
});

import { transcode } from './endpoints';

function sent(): { url: string; body: Record<string, unknown> } {
  expect(post).toHaveBeenCalledTimes(1);
  const [url, body] = post.mock.calls[0] as unknown as [string, Record<string, unknown>];
  return { url, body };
}

beforeEach(() => {
  post.mockClear();
});

describe('transcode.start', () => {
  const plain = { itemId: 'i1', fileId: 'f1', height: 0, positionMs: 0, videoCopy: true };

  it('leaves night mode and the speed out when they are off', async () => {
    await transcode.start({ ...plain, nightMode: false, playbackRate: 1 });
    const { url, body } = sent();
    expect(url).toBe('/api/v1/items/i1/transcode');
    expect(body).toMatchObject({ file_id: 'f1', video_copy: true });
    expect(body).not.toHaveProperty('night_mode');
    expect(body).not.toHaveProperty('playback_rate');
  });

  it('asks for the filtered sound, still copying the video', async () => {
    await transcode.start({ ...plain, nightMode: true });
    expect(sent().body).toMatchObject({ video_copy: true, night_mode: true });
  });

  it('says how fast it will be played, above 1× only', async () => {
    await transcode.start({ ...plain, playbackRate: 1.5 });
    expect(sent().body).toMatchObject({ playback_rate: 1.5 });
    post.mockClear();
    await transcode.start({ ...plain, playbackRate: 0.5 });
    expect(sent().body).not.toHaveProperty('playback_rate');
  });
});

describe('transcode.decide', () => {
  it('names the file, and night mode only when it is on', async () => {
    await transcode.decide('i1', 'f1');
    expect(sent()).toEqual({ url: '/api/v1/items/i1/playback-decision', body: { file_id: 'f1' } });
    post.mockClear();
    await transcode.decide('i1', 'f1', { nightMode: false });
    expect(sent().body).toEqual({ file_id: 'f1' });
    post.mockClear();
    await transcode.decide('i1', 'f1', { nightMode: true });
    expect(sent().body).toEqual({ file_id: 'f1', night_mode: true });
    post.mockClear();
    await transcode.decide('i1');
    expect(sent().body).toEqual({});
  });
});
