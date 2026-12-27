// Night mode and video speed on the watch page: what each asks the server
// for, when the stream is restarted, and that neither control claims
// something the server didn't do.
import { fireEvent, render, screen, waitFor } from '@testing-library/svelte';
import { tick } from 'svelte';
import type { Writable } from 'svelte/store';

const mockGet = vi.hoisted(() => vi.fn());
const mockChildren = vi.hoisted(() => vi.fn());
const mockDecide = vi.hoisted(() => vi.fn());
const mockStart = vi.hoisted(() => vi.fn());
const mockStop = vi.hoisted(() => vi.fn());
const mockToast = vi.hoisted(() => ({ success: vi.fn(), error: vi.fn(), info: vi.fn() }));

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
    children: mockChildren,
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
  transcodeApi: { decide: mockDecide, start: mockStart, stop: mockStop },
  subtitleApi: {},
  assetUrl: (p: string) => p,
  apiBeacon: vi.fn(),
  getClientName: () => 'web',
  getRemoteAssetToken: () => null,
  ApiRequestError: class ApiRequestError extends Error {
    constructor(message: string, readonly status: number, readonly code: string) {
      super(message);
    }
  },
}));
vi.mock('#lib/stores/toast.ts', () => ({ toast: mockToast }));

import { page } from '#lib/stores/page.svelte.ts';
import Page from './+page.svelte';

const pageStore = page as unknown as Writable<{ url: URL; params: { id: string }; state: object }>;
function goTo(id: string) {
  pageStore.set({ url: new URL(`http://localhost/watch/${id}`), params: { id }, state: {} });
}

function episode(id: string) {
  const index = Number(id.split('-')[1]);
  return {
    id, library_id: 'lib', title: `Title ${id}`, type: 'episode', genres: [], index, parent_id: 'season',
    view_offset_ms: 0, updated_at: 1, is_favorite: false, duration_ms: 600000,
    files: [{
      id: `f-${id}`, stream_url: `/media/stream/f-${id}`, container: 'mp4', video_codec: 'h264',
      audio_codec: 'aac', resolution_w: 1920, resolution_h: 1080, duration_ms: 600000, faststart: true,
      audio_streams: [{ index: 1, codec: 'aac', channels: 2, language: 'en', title: '' }],
    }],
  };
}

let sessions = 0;
/** Start answers with a session carrying `echo`. */
function startEchoes(echo: object) {
  mockStart.mockImplementation(async () => {
    sessions += 1;
    return { session_id: `s${sessions}`, token: `t${sessions}`, playlist_url: `/hls/s${sessions}.m3u8`, start_offset_sec: 0, seg0_audio_gap_sec: 0, ...echo };
  });
}
/** The verdict without night mode, and with it (null: the server ignores the field). */
function verdicts(plain: string, night: string | null) {
  mockDecide.mockImplementation(async (_item: string, fileId: string, on: boolean) => (
    on && night ? { decision: night, file_id: fileId, night_mode: true } : { decision: plain, file_id: fileId }
  ));
}
const extras = (call: number) => mockStart.mock.calls[call][9];
const videoCopy = (call: number) => mockStart.mock.calls[call][4];
const positionMs = (call: number) => mockStart.mock.calls[call][2];

async function settle() {
  for (let i = 0; i < 8; i++) {
    await new Promise((r) => setTimeout(r, 0));
    await tick();
  }
}
/** The page with a stream on its way: nothing has loaded yet. */
async function openLoading() {
  const view = render(Page);
  const video = await waitFor(() => {
    const el = view.container.querySelector('video');
    expect(el?.getAttribute('src')).toBeTruthy();
    return el!;
  });
  return { ...view, video };
}
async function open() {
  const { video, ...view } = await openLoading();
  await fireEvent(video, new Event('loadedmetadata'));
  await settle();
  return { ...view, video };
}
async function clickNightMode() {
  await fireEvent.click(screen.getByTitle('Audio track'));
  await fireEvent.click(screen.getByRole('menuitemcheckbox', { name: /Night mode/ }));
  await settle();
}
async function nightModeShown(): Promise<boolean> {
  await fireEvent.click(screen.getByTitle('Audio track'));
  const on = screen.getByRole('menuitemcheckbox', { name: /Night mode/ }).getAttribute('aria-checked') === 'true';
  await fireEvent.click(screen.getByTitle('Audio track'));
  return on;
}
async function pickSpeed(label: string) {
  await fireEvent.click(screen.getByTitle('Playback speed'));
  await fireEvent.click(screen.getByRole('menuitemradio', { name: label }));
  await settle();
}

beforeEach(() => {
  vi.clearAllMocks();
  vi.spyOn(HTMLMediaElement.prototype, 'play').mockResolvedValue(undefined);
  // jsdom plays nothing; HLS goes through the browser's own player (as on
  // iOS), so a session's playlist shows up as the <video>'s src.
  vi.spyOn(HTMLMediaElement.prototype, 'canPlayType')
    .mockImplementation((type: string) => (type.toLowerCase().includes('mpegurl') ? 'maybe' : ''));
  sessions = 0;
  localStorage.clear();
  sessionStorage.clear();
  localStorage.setItem('onscreen_user', JSON.stringify({ user_id: 'u1', username: 'viewer' }));
  goTo('ep-1');
  mockGet.mockImplementation((id: string) => Promise.resolve(episode(id)));
  mockChildren.mockResolvedValue({ items: [episode('ep-1'), episode('ep-2'), episode('ep-3')], total: 3 });
  mockStop.mockResolvedValue(undefined);
  verdicts('directPlay', 'directStream');
  startEchoes({});
});

describe('night mode', () => {
  it('moves a direct play to a session with the picture copied, and is remembered', async () => {
    startEchoes({ night_mode: true });
    const { video } = await open();
    expect(mockStart).not.toHaveBeenCalled();
    expect(await nightModeShown()).toBe(false);

    await clickNightMode();
    expect(mockDecide).toHaveBeenLastCalledWith('ep-1', 'f-ep-1', true);
    expect(mockStart).toHaveBeenCalledTimes(1);
    expect(extras(0).nightMode).toBe(true);
    expect(videoCopy(0)).toBe(true);
    expect(video.getAttribute('src')).toBe('/hls/s1.m3u8');
    expect(await nightModeShown()).toBe(true);
    expect(localStorage.getItem('onscreen_night_mode')).toBe('1');

    await clickNightMode();
    expect(mockStop).toHaveBeenCalledWith('s1', 't1');
    expect(video.getAttribute('src')).toBe('/media/stream/f-ep-1');
    expect(await nightModeShown()).toBe(false);
    expect(localStorage.getItem('onscreen_night_mode')).toBe('0');
    expect(mockToast.error).not.toHaveBeenCalled();
  });

  it('leaves the stream alone and says so when the server cannot do it', async () => {
    verdicts('directPlay', null);
    const { video } = await open();
    await clickNightMode();
    expect(mockStart).not.toHaveBeenCalled();
    expect(video.getAttribute('src')).toBe('/media/stream/f-ep-1');
    expect(mockToast.error).toHaveBeenCalledWith("Night mode isn't available for this video on this server.");
    expect(await nightModeShown()).toBe(false);
    expect(localStorage.getItem('onscreen_night_mode')).toBeNull();
  });

  it('does not show itself on for a session whose sound is not filtered', async () => {
    await open();
    await clickNightMode();
    expect(mockStart).toHaveBeenCalledTimes(1);
    expect(mockToast.error).toHaveBeenCalledTimes(1);
    expect(await nightModeShown()).toBe(false);
    expect(localStorage.getItem('onscreen_night_mode')).toBeNull();
  });

  it('turned on earlier, is asked for from the first call', async () => {
    localStorage.setItem('onscreen_night_mode', '1');
    startEchoes({ night_mode: true });
    await open();
    expect(mockDecide).toHaveBeenCalledTimes(1);
    expect(mockDecide).toHaveBeenCalledWith('ep-1', 'f-ep-1', true);
    expect(mockStart).toHaveBeenCalledTimes(1);
    expect(extras(0).nightMode).toBe(true);
    expect(await nightModeShown()).toBe(true);
  });

  it('turned on earlier, still starts a session when there is no verdict', async () => {
    localStorage.setItem('onscreen_night_mode', '1');
    mockDecide.mockRejectedValue(new Error('offline'));
    startEchoes({ night_mode: true });
    await open();
    expect(mockStart).toHaveBeenCalledTimes(1);
    expect(extras(0).nightMode).toBe(true);
    expect(videoCopy(0)).toBe(true);
  });

  it('turned on while the file is still loading, keeps the resume point and plays', async () => {
    startEchoes({ night_mode: true });
    mockGet.mockImplementation((id: string) => Promise.resolve({ ...episode(id), view_offset_ms: 300000 }));
    const { video } = await openLoading();
    await clickNightMode();
    expect(mockStart).toHaveBeenCalledTimes(1);
    expect(positionMs(0)).toBe(300000);
    const play = vi.mocked(video.play);
    play.mockClear();
    await fireEvent(video, new Event('loadedmetadata'));
    expect(play).toHaveBeenCalled();
  });

  it('turned on while the player is still on its way to the resume point, starts there', async () => {
    startEchoes({ night_mode: true });
    mockGet.mockImplementation((id: string) => Promise.resolve({ ...episode(id), view_offset_ms: 300000 }));
    const { video } = await openLoading();
    vi.spyOn(video, 'readyState', 'get').mockReturnValue(1);
    vi.spyOn(video, 'duration', 'get').mockReturnValue(600);
    await fireEvent(video, new Event('loadedmetadata')); // no timeupdate before that part has arrived
    await clickNightMode();
    expect(positionMs(0)).toBe(300000);
  });

  it('is not offered for a video without sound', async () => {
    mockGet.mockImplementation((id: string) => {
      const ep = episode(id);
      ep.files[0].audio_codec = '';
      ep.files[0].audio_streams = [];
      return Promise.resolve(ep);
    });
    await open();
    expect(screen.queryByTitle('Audio track')).toBeNull();
    expect(screen.getByTitle('Playback speed')).toBeTruthy();
  });
});

describe('video speed', () => {
  it('is the player alone on a direct play', async () => {
    const { video } = await open();
    await pickSpeed('1.5×');
    expect(video.playbackRate).toBe(1.5);
    expect(mockStart).not.toHaveBeenCalled();
  });

  it('restarts a conversion only when it has to be made faster', async () => {
    verdicts('directStream', 'directStream');
    const { video } = await open(); // a session at 1x: the start names no speed
    expect(extras(0).playbackRate).toBe(1);

    await pickSpeed('0.5×');
    expect(video.playbackRate).toBe(0.5);
    expect(mockStart).toHaveBeenCalledTimes(1);

    startEchoes({ playback_rate: 2 });
    await pickSpeed('2×');
    expect(mockStart).toHaveBeenCalledTimes(2);
    expect(extras(1).playbackRate).toBe(2);
    expect(mockToast.error).not.toHaveBeenCalled();

    await pickSpeed('1.25×');
    expect(video.playbackRate).toBe(1.25);
    expect(mockStart).toHaveBeenCalledTimes(2);
  });

  it('leaves a paused video paused, and a playing one playing', async () => {
    verdicts('directStream', 'directStream');
    const { video } = await open();
    startEchoes({ playback_rate: 2 });
    const play = vi.mocked(video.play);
    await fireEvent(video, new Event('pause'));
    play.mockClear();
    await pickSpeed('2×');
    await fireEvent(video, new Event('loadedmetadata'));
    expect(mockStart).toHaveBeenCalledTimes(2);
    expect(play).not.toHaveBeenCalled();

    await fireEvent(video, new Event('play'));
    startEchoes({ night_mode: true, playback_rate: 2 });
    await clickNightMode();
    await fireEvent(video, new Event('loadedmetadata'));
    expect(mockStart).toHaveBeenCalledTimes(3);
    expect(play).toHaveBeenCalled();
  });

  it('picked while the video is still loading, does not leave it paused', async () => {
    verdicts('directStream', 'directStream');
    const { video } = await openLoading();
    expect(video.paused).toBe(true); // says the element, because nothing has loaded
    startEchoes({ playback_rate: 2 });
    await pickSpeed('2×');
    expect(mockStart).toHaveBeenCalledTimes(2);
    const play = vi.mocked(video.play);
    play.mockClear();
    await fireEvent(video, new Event('loadedmetadata'));
    expect(play).toHaveBeenCalled();
  });

  it('goes back to normal and says so when the server does not keep up', async () => {
    verdicts('directStream', 'directStream');
    const { video } = await open();
    await pickSpeed('1.5×');
    expect(mockStart).toHaveBeenCalledTimes(2);
    expect(video.playbackRate).toBe(1);
    expect(mockToast.error).toHaveBeenCalledWith("This server can't play converted video faster than normal.");
  });

  it('carries into the next episode, not into any other title', async () => {
    const { video, container } = await open();
    await pickSpeed('1.5×');
    goTo('ep-2');
    await waitFor(() => expect(container.querySelector('video')?.getAttribute('src')).toBe('/media/stream/f-ep-2'));
    await fireEvent(container.querySelector('video')!, new Event('loadedmetadata'));
    expect(container.querySelector('video')!.playbackRate).toBe(1.5);

    goTo('ep-1');
    await waitFor(() => expect(container.querySelector('video')?.getAttribute('src')).toBe('/media/stream/f-ep-1'));
    await fireEvent(container.querySelector('video')!, new Event('loadedmetadata'));
    expect(container.querySelector('video')!.playbackRate).toBe(1);
    expect(video).toBeTruthy();
  });

  it('goes along through the Next episode button, which loads the page anew', async () => {
    const first = await open();
    await pickSpeed('1.5×');
    const link = screen.getByLabelText('Next episode');
    link.parentElement!.addEventListener('click', (e) => e.preventDefault(), { once: true }); // or happy-dom leaves
    await fireEvent.click(link);
    first.unmount();
    goTo('ep-2');
    const second = await open();
    expect(second.video.playbackRate).toBe(1.5);

    second.unmount(); // the same episode opened again starts at normal speed
    expect((await open()).video.playbackRate).toBe(1);
  });
});
