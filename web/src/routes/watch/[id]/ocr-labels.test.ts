// The subtitle menu's "Convert … to text (OCR)" actions name their tracks the
// way the rows above them do. Transformers: Rise of the Beasts on QA has four
// untitled Spanish PGS tracks: the rows read "Spanish (burned in)" through
// "Spanish 4 (burned in)", but every OCR action read "Convert Spanish to text
// (OCR)", so there was no telling which track a click would convert.
import { fireEvent, render, screen, within } from '@testing-library/svelte';
import { readable } from 'svelte/store';

const mockGet = vi.hoisted(() => vi.fn());

vi.mock('$app/navigation', () => ({ goto: vi.fn() }));
vi.mock('#lib/stores/page.svelte.ts', () => ({
  page: {
    subscribe: (fn: (v: unknown) => void) =>
      readable({ url: new URL('http://localhost/watch/m-1'), params: { id: 'm-1' }, state: {} }).subscribe(fn),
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
  // Direct play, so the player (and its subtitle menu) mounts at once.
  transcodeApi: {
    decide: vi.fn().mockResolvedValue({ file_id: 'f-1', decision: 'directPlay' }),
    start: vi.fn(),
    stop: vi.fn().mockResolvedValue(undefined),
  },
  subtitleApi: {},
  assetUrl: (p: string) => p,
  apiBeacon: vi.fn(),
  ApiRequestError: class ApiRequestError extends Error {},
}));
vi.mock('#lib/stores/toast.ts', () => ({ toast: { success: vi.fn(), error: vi.fn(), info: vi.fn() } }));

import Page from './+page.svelte';

const pgs = (index: number, language: string, title = '') => ({
  index, codec: 'hdmv_pgs_subtitle', language, title, forced: false,
});

// An episode goes straight to the player (a film opens its detail page until
// Play); the menu is the same for both.
const episode = {
  id: 'm-1', library_id: 'lib', title: 'Pilot', type: 'episode', genres: [],
  view_offset_ms: 0, updated_at: 1, is_favorite: false, duration_ms: 7_000_000,
  files: [{
    id: 'f-1', stream_url: '/media/stream/f-1', container: 'mp4', video_codec: 'h264',
    audio_codec: 'aac', resolution_w: 1920, resolution_h: 1080, duration_ms: 7_000_000,
    faststart: true,
    subtitle_streams: [
      pgs(3, 'eng'), pgs(4, 'eng'),
      pgs(5, 'spa'), pgs(6, 'spa'), pgs(7, 'spa'),
      pgs(8, ''),
    ],
  }],
};

beforeEach(() => {
  vi.clearAllMocks();
  localStorage.setItem('onscreen_user', JSON.stringify({ id: 'u1', username: 'viewer' }));
  mockGet.mockResolvedValue(structuredClone(episode));
});

async function openSubtitleMenu() {
  render(Page);
  const button = await screen.findByTitle('Subtitles');
  await fireEvent.click(button);
  return within(await screen.findByRole('menu', { name: /subtitle/i }));
}

describe('the subtitle menu OCR actions', () => {
  it('name each track like its row, numbering same-language tracks', async () => {
    const menu = await openSubtitleMenu();
    const ocr = menu.getAllByRole('menuitem')
      .map((b) => b.textContent!.replace(/\s+/g, ' ').trim())
      .filter((s) => s.includes('(OCR)'));
    expect(ocr).toEqual([
      'Convert English to text (OCR)',
      'Convert English 2 to text (OCR)',
      'Convert Spanish to text (OCR)',
      'Convert Spanish 2 to text (OCR)',
      'Convert Spanish 3 to text (OCR)',
      'Convert track 8 to text (OCR)',
    ]);
  });

  it('match the burned-in rows above them', async () => {
    const menu = await openSubtitleMenu();
    const rows = menu.getAllByRole('menuitem').map((b) => b.textContent!.replace(/\s+/g, ' ').trim());
    const burned = rows.filter((s) => s.endsWith('(burned in)')).map((s) => s.replace(' (burned in)', ''));
    const ocr = rows.filter((s) => s.includes('(OCR)') && !s.includes('track 8'))
      .map((s) => s.replace(/^Convert (.*) to text \(OCR\)$/, '$1'));
    expect(ocr).toEqual(burned.filter((s) => s !== 'Track 8'));
  });
});
