// In the desktop app the web UI is served by the app itself
// (http://tauri.localhost on Windows, tauri://localhost elsewhere), not by the
// server. Every media URL the player hands the <video> element or hls.js must
// therefore go through assetUrl() and come out absolute: the server's
// relative stream_url / playlist_url used to resolve against the app, and no
// title played in the desktop app (black screen on direct play,
// manifestParsingError on remux / transcode).
import { render, waitFor } from '@testing-library/svelte';
import { readable } from 'svelte/store';

const SERVER = 'http://nas:7070';

const mockGet = vi.hoisted(() => vi.fn());
const mockDecide = vi.hoisted(() => vi.fn());
const mockStart = vi.hoisted(() => vi.fn());
const mockLoadSource = vi.hoisted(() => vi.fn());
const hls = vi.hoisted(() => ({ supported: true }));

// hls.js needs Media Source Extensions, which jsdom lacks: a stand-in that
// records what it was asked to load.
vi.mock('hls.js', () => {
  const names = () => new Proxy({}, { get: (_t, k) => String(k) });
  class FakeHls {
    static isSupported() {
      return hls.supported;
    }
    static Events = names();
    static ErrorTypes = names();
    static ErrorDetails = names();
    levels = [];
    currentLevel = -1;
    loadSource = mockLoadSource;
    attachMedia = vi.fn();
    on = vi.fn();
    off = vi.fn();
    destroy = vi.fn();
    recoverMediaError = vi.fn();
    startLoad = vi.fn();
    stopLoad = vi.fn();
  }
  return { default: FakeHls };
});
vi.mock('$app/navigation', () => ({ goto: vi.fn() }));
vi.mock('#lib/stores/page.svelte.ts', () => ({
  page: {
    subscribe: (fn: (v: unknown) => void) =>
      readable({ url: new URL('http://tauri.localhost/watch/ep-1'), params: { id: 'ep-1' }, state: {} }).subscribe(fn),
  },
}));
vi.mock('#lib/api.ts', () => ({
  itemApi: {
    get: mockGet,
    children: vi.fn().mockResolvedValue([]),
    upNext: vi.fn().mockRejectedValue(new Error('none')),
    getWatchStatus: vi.fn().mockRejectedValue(new Error('404')),
    progress: vi.fn().mockResolvedValue(undefined),
  },
  peopleApi: { credits: vi.fn().mockResolvedValue([]) },
  userApi: {
    getPreferences: vi.fn().mockResolvedValue({}),
    getMyWatchLimit: vi.fn().mockResolvedValue({ allowed: true }),
  },
  mediaApi: {},
  libraryApi: {},
  transcodeApi: { decide: mockDecide, start: mockStart, stop: vi.fn().mockResolvedValue(undefined) },
  subtitleApi: {},
  // What #lib/api's assetUrl does in the desktop app: the server's origin in
  // front, and the asset token unless the URL carries a token of its own.
  assetUrl: (p: string) =>
    SERVER + p + (/[?&]token=/.test(p) ? '' : (p.includes('?') ? '&' : '?') + 'token=asset'),
  apiBeacon: vi.fn(),
  ApiRequestError: class extends Error {},
}));
vi.mock('#lib/stores/toast.ts', () => ({ toast: { success: vi.fn(), error: vi.fn(), info: vi.fn() } }));

import Page from './+page.svelte';

type FileOverrides = Record<string, unknown>;
function item(type: string, file: FileOverrides) {
  return {
    id: 'ep-1', library_id: 'lib', title: 'Pilot', type, genres: [],
    view_offset_ms: 0, updated_at: 1, is_favorite: false, duration_ms: 600000,
    files: [{
      id: 'f-1', stream_url: '/media/stream/f-1', container: 'mp4', video_codec: 'h264',
      audio_codec: 'aac', resolution_w: 1920, resolution_h: 1080, duration_ms: 600000,
      faststart: true, ...file,
    }],
  };
}
const PLAYLIST = '/api/v1/transcode/sessions/s1/playlist.m3u8?token=tk1';
const session = { session_id: 's1', token: 'tk1', playlist_url: PLAYLIST, start_offset_sec: 0 };

const videoSrc = (c: HTMLElement) => c.querySelector('video')?.getAttribute('src') ?? null;

beforeEach(() => {
  vi.clearAllMocks();
  vi.restoreAllMocks();
  hls.supported = true;
  localStorage.setItem('onscreen_user', JSON.stringify({ id: 'u1', username: 'viewer' }));
  mockStart.mockResolvedValue({ ...session });
});

describe('player URLs in the desktop app', () => {
  it('direct play loads the file from the server, with the asset token', async () => {
    mockGet.mockResolvedValue(item('episode', {}));
    mockDecide.mockResolvedValue({ file_id: 'f-1', decision: 'directPlay' });
    const { container } = render(Page);
    await waitFor(() => expect(videoSrc(container)).toBe(`${SERVER}/media/stream/f-1?token=asset`));
    expect(mockStart).not.toHaveBeenCalled();
  });

  it.each([
    ['remux', 'directStream', { container: 'mkv', audio_codec: 'eac3' }],
    ['transcode', 'transcode', { container: 'mkv', video_codec: 'hevc' }],
  ])('%s hands hls.js the server playlist, keeping its session token', async (_name, decision, file) => {
    mockGet.mockResolvedValue(item('episode', file));
    mockDecide.mockResolvedValue({ file_id: 'f-1', decision });
    render(Page);
    await waitFor(() => expect(mockLoadSource).toHaveBeenCalled());
    expect(mockLoadSource).toHaveBeenCalledWith(SERVER + PLAYLIST);
  });

  it('native HLS (no MSE) gets the same absolute playlist', async () => {
    hls.supported = false;
    vi.spyOn(HTMLMediaElement.prototype, 'canPlayType').mockImplementation((t: string) =>
      /mpegurl/i.test(t) ? 'maybe' : '',
    );
    mockGet.mockResolvedValue(item('episode', { container: 'mkv', audio_codec: 'eac3' }));
    mockDecide.mockResolvedValue({ file_id: 'f-1', decision: 'directStream' });
    const { container } = render(Page);
    await waitFor(() => expect(videoSrc(container)).toBe(SERVER + PLAYLIST));
    expect(mockLoadSource).not.toHaveBeenCalled();
  });

  it('an audio-only file plays from the server too', async () => {
    mockGet.mockResolvedValue(item('track', { container: 'flac', video_codec: undefined, audio_codec: 'flac' }));
    mockDecide.mockResolvedValue({ file_id: 'f-1', decision: 'directPlay' });
    const { container } = render(Page);
    await waitFor(() => expect(videoSrc(container)).toBe(`${SERVER}/media/stream/f-1?token=asset`));
  });

  it('a failed direct play without a server verdict still falls back to a transcode', async () => {
    // The retry checks the element is on the source file: it must compare
    // against the same absolute URL it loaded.
    mockGet.mockResolvedValue(item('episode', {}));
    mockDecide.mockRejectedValue(new Error('offline'));
    const { container } = render(Page);
    await waitFor(() => expect(videoSrc(container)).toBe(`${SERVER}/media/stream/f-1?token=asset`));
    expect(mockStart).not.toHaveBeenCalled();

    container.querySelector('video')!.dispatchEvent(new Event('error'));
    await waitFor(() => expect(mockStart).toHaveBeenCalledTimes(1));
    await waitFor(() => expect(mockLoadSource).toHaveBeenCalledWith(SERVER + PLAYLIST));
  });
});
