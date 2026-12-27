// "Always skip intros" and "Always skip ads" on the watch page: when the page
// may seek by itself, and that it never costs the viewer their place.
import { fireEvent, render, waitFor } from '@testing-library/svelte';
import { tick } from 'svelte';
import type { Writable } from 'svelte/store';

type CastState = { positionSec: number; paused: boolean; ended: boolean; buffering: boolean };
type FakeCast = { seek: ReturnType<typeof vi.fn>; onState: (s: CastState) => void; loaded: () => void };

const mockGet = vi.hoisted(() => vi.fn());
const mockProgress = vi.hoisted(() => vi.fn());
const casts = vi.hoisted(() => [] as unknown[]) as FakeCast[];

vi.mock('$app/navigation', () => ({ goto: vi.fn() }));
vi.mock('#lib/stores/page.svelte.ts', async () => {
  const { writable } = await import('svelte/store');
  return {
    page: writable({ url: new URL('http://localhost/watch/ep-1'), params: { id: 'ep-1' }, state: {} }),
  };
});
vi.mock('#lib/api.ts', () => ({
  itemApi: {
    get: mockGet,
    children: vi.fn().mockResolvedValue({ items: [], total: 0 }),
    upNext: vi.fn().mockRejectedValue(new Error('none')),
    getWatchStatus: vi.fn().mockRejectedValue(new Error('404')),
    progress: mockProgress,
  },
  peopleApi: { credits: vi.fn().mockResolvedValue([]) },
  userApi: {
    getPreferences: vi.fn().mockResolvedValue({}),
    getMyWatchLimit: vi.fn().mockResolvedValue({ allowed: true }),
  },
  mediaApi: {},
  libraryApi: {},
  transcodeApi: { decide: vi.fn(async (_item: string, fileId: string) => ({ decision: 'directPlay', file_id: fileId })) },
  subtitleApi: {},
  assetUrl: (p: string) => p,
  apiBeacon: vi.fn(),
  getClientName: () => 'web',
  getRemoteAssetToken: () => null,
  ApiRequestError: class ApiRequestError extends Error {},
}));
vi.mock('#lib/castSession.ts', () => ({
  // Starts when loaded() is called, and is asked to seek from then on.
  CastController: class {
    seek = vi.fn();
    loaded: () => void = () => {};
    constructor(_window: unknown, _origin: string, _deps: unknown, readonly onState: (s: CastState) => void) {
      casts.push(this as unknown as FakeCast);
    }
    start() {
      return new Promise((resolve) => { this.loaded = () => resolve(true); });
    }
    async end() { return 0; }
    detach() {}
  },
}));

import { page } from '#lib/stores/page.svelte.ts';
import { AUTO_SKIP_ADS_KEY } from '#lib/commercials.ts';
import Page from './+page.svelte';

const pageStore = page as unknown as Writable<{ url: URL; params: { id: string }; state: object }>;
function goTo(id: string) {
  pageStore.set({ url: new URL(`http://localhost/watch/${id}`), params: { id }, state: {} });
}

const FIRST_MINUTE = { start_ms: 0, end_ms: 60000 };
/** Ten minutes long. `intro` and `ads` are where those are, resumeMs where the viewer left off. */
function episode(id: string, { intro, ads, resumeMs = 0 }: { intro?: typeof FIRST_MINUTE; ads?: typeof FIRST_MINUTE; resumeMs?: number }) {
  return {
    id, library_id: 'lib', title: `Title ${id}`, type: 'episode', genres: [], index: Number(id.split('-')[1]),
    view_offset_ms: resumeMs, updated_at: 1, is_favorite: false, duration_ms: 600000,
    markers: intro ? [{ kind: 'intro', source: 'auto', ...intro }] : [],
    files: [{
      id: `f-${id}`, stream_url: `/media/stream/f-${id}`, container: 'mp4', video_codec: 'h264',
      audio_codec: 'aac', resolution_w: 1920, resolution_h: 1080, duration_ms: 600000, faststart: true,
      audio_streams: [{ index: 1, codec: 'aac', channels: 2, language: 'en', title: '' }],
      commercials: ads ? [ads] : [],
    }],
  };
}

async function settle() {
  for (let i = 0; i < 8; i++) {
    await new Promise((r) => setTimeout(r, 0));
    await tick();
  }
}
/** The page's <video> with this episode's file on its way. */
async function loading(container: HTMLElement, id = 'ep-1') {
  return waitFor(() => {
    const el = container.querySelector('video');
    expect(el?.getAttribute('src')).toBe(`/media/stream/f-${id}`);
    return el!;
  });
}
/** Its length is known now. No timeupdate comes yet: the browser sends one when a seek is done. */
async function loaded(video: HTMLVideoElement) {
  vi.spyOn(video, 'readyState', 'get').mockReturnValue(1);
  vi.spyOn(video, 'duration', 'get').mockReturnValue(600);
  await fireEvent(video, new Event('loadedmetadata'));
  await settle();
}
async function playTo(video: HTMLVideoElement, sec: number) {
  video.currentTime = sec;
  await fireEvent(video, new Event('timeupdate'));
  await settle();
}

beforeEach(() => {
  vi.clearAllMocks();
  vi.spyOn(HTMLMediaElement.prototype, 'play').mockResolvedValue(undefined);
  localStorage.clear();
  sessionStorage.clear();
  localStorage.setItem('onscreen_user', JSON.stringify({ user_id: 'u1', username: 'viewer' }));
  localStorage.setItem('onscreen_auto_skip_intros', '1');
  localStorage.setItem(AUTO_SKIP_ADS_KEY, '1');
  mockProgress.mockResolvedValue(undefined);
  goTo('ep-1');
});

describe('skipping by itself', () => {
  // The page has the markers before it has a video to seek in.
  it('opens an episode that starts with its intro after the intro, and plays it when asked to', async () => {
    mockGet.mockImplementation(async (id: string) => episode(id, { intro: FIRST_MINUTE }));
    const video = await loading(render(Page).container);
    await loaded(video);
    expect(video.currentTime).toBe(60);
    await playTo(video, 60);
    await playTo(video, 5);
    expect(video.currentTime).toBe(5);
  });

  it.each(['intro', 'ads'])('leaves the resume point alone when the episode starts with its %s', async (what) => {
    mockGet.mockImplementation(async (id: string) => episode(id, { [what]: FIRST_MINUTE, resumeMs: 300000 }));
    const video = await loading(render(Page).container);
    await loaded(video);
    expect(video.currentTime).toBe(300);
    await playTo(video, video.currentTime);
    await fireEvent(video, new Event('pause'));
    expect(mockProgress).toHaveBeenCalledWith('ep-1', 300000, 600000, 'paused', expect.anything());
  });

  it('skips the intro of the next episode too when it is at the same place', async () => {
    mockGet.mockImplementation(async (id: string) => episode(id, { intro: { start_ms: 90000, end_ms: 150000 } }));
    const { container } = render(Page);
    for (const id of ['ep-1', 'ep-2']) {
      goTo(id);
      const video = await loading(container, id);
      await loaded(video);
      expect(video.currentTime).toBe(0);
      await playTo(video, 95);
      expect(video.currentTime).toBe(150);
    }
  });
});

describe('skipping by itself on a Chromecast', () => {
  const w = window as unknown as Record<string, unknown>;
  const context = {
    setOptions: vi.fn(), addEventListener: vi.fn(), removeEventListener: vi.fn(),
    getCurrentSession: () => ({ getCastDevice: () => ({ friendlyName: 'Living room' }) }),
  };
  beforeEach(() => {
    casts.length = 0;
    w.cast = { framework: { CastContext: { getInstance: () => context }, CastContextEventType: { SESSION_STATE_CHANGED: 'sessionstatechanged' } } };
    w.chrome = { cast: { media: { DEFAULT_MEDIA_RECEIVER_APP_ID: 'X' }, AutoJoinPolicy: { ORIGIN_SCOPED: 'origin' } } };
  });
  afterEach(() => {
    for (const k of ['cast', 'chrome', '__onGCastApiAvailable', '__onscreenCastAvailable', '__onscreenCastConfigured']) delete w[k];
    document.querySelectorAll('script[data-cast-sdk]').forEach((s) => s.remove());
  });

  // It starts right on the TV: nothing is ever loaded in the page.
  it('skips the intro of the next episode once it plays there', async () => {
    mockGet.mockImplementation(async (id: string) => episode(id, { intro: id === 'ep-2' ? FIRST_MINUTE : undefined }));
    const { container } = render(Page);
    await loaded(await loading(container));
    (w.__onGCastApiAvailable as (ok: boolean) => void)(true);
    await settle();
    context.addEventListener.mock.calls.at(-1)![1]({ sessionState: 'SESSION_STARTED' });
    await settle();
    await fireEvent.click(container.querySelector('button[title*="ast"]')!);
    await settle();
    casts[0].loaded();
    await settle();

    goTo('ep-2');
    await settle();
    expect(casts).toHaveLength(2);
    const [, tv] = casts;
    expect(container.querySelector('video')!.getAttribute('src')).toBeNull();
    tv.onState({ positionSec: 1, paused: false, ended: false, buffering: true });
    await settle();
    expect(tv.seek).not.toHaveBeenCalled(); // it would be lost: the TV is still loading
    tv.loaded();
    await settle();
    expect(tv.seek).toHaveBeenCalledWith(60);
  });
});
