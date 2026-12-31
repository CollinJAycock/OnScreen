import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/svelte';
import { readable } from 'svelte/store';

const listItems = vi.hoisted(() => vi.fn());
const pin = vi.hoisted(() => vi.fn());
const picks = vi.hoisted(() => vi.fn());
const toast = vi.hoisted(() => ({ success: vi.fn(), error: vi.fn() }));

vi.mock('$app/navigation', () => ({ goto: vi.fn(), replaceState: vi.fn() }));
vi.mock('#lib/stores/page.svelte.ts', () => ({
  page: {
    subscribe: (fn: (v: unknown) => void) =>
      readable({ url: new URL('http://localhost/libraries/lib-1'), params: { id: 'lib-1' }, state: {} }).subscribe(fn),
  },
}));
vi.mock('#lib/api.ts', () => ({
  libraryApi: { get: vi.fn().mockResolvedValue({ id: 'lib-1', name: 'Movies', type: 'movie', scan_paths: [] }), scan: vi.fn() },
  mediaApi: { listItems, genres: vi.fn().mockResolvedValue([]), randomItem: vi.fn(), eventCollections: vi.fn().mockResolvedValue([]), enrichItem: vi.fn() },
  itemApi: { markWatched: vi.fn(), markUnwatched: vi.fn() },
  collectionApi: { list: vi.fn().mockResolvedValue([]), forLibrary: vi.fn().mockResolvedValue([]) },
  outpostApi: { pin },
  assetUrl: (p: string) => p,
}));
vi.mock('#lib/outpost.ts', () => ({ picksHere: picks, pickable: (type: string) => type === 'movie' }));
vi.mock('#lib/stores/toast.ts', () => ({ toast }));

import Page from './+page.svelte';

beforeEach(() => {
  vi.clearAllMocks();
  localStorage.clear();
  localStorage.setItem('onscreen_user', JSON.stringify({ user_id: '1', username: 'u', is_admin: false }));
  listItems.mockResolvedValue({ items: [{ id: 'm-1', title: 'Alien', type: 'movie', created_at: '', updated_at: '1' }, { id: 'm-2', title: 'Brazil', type: 'movie', created_at: '', updated_at: '1' }], total: 2 });
});
afterEach(() => { cleanup(); localStorage.clear(); });

// On an outpost, the one who looks after it picks from the menu on a poster.
describe('Library grid on an outpost', () => {
  const open = async (title: string) => fireEvent.click(await screen.findByRole('button', { name: `More actions for ${title}` }));

  it('picks a title, and takes one off', async () => {
    picks.mockResolvedValue(new Set(['m-2']));
    pin.mockResolvedValue({ total: 1, kept: 0, waiting: true, pinned: true, can_pin: true, size: 8 * 1024 ** 3 });
    render(Page);
    await waitFor(async () => { await open('Alien'); expect(screen.getByRole('menuitem', { name: 'Keep at home' })).toBeTruthy(); });
    await fireEvent.click(screen.getByRole('menuitem', { name: 'Keep at home' }));
    expect(pin).toHaveBeenCalledWith('m-1', true);
    await waitFor(() => expect(toast.success).toHaveBeenCalledWith('Alien is being copied to this box (8.0 GB).'));
    await open('Alien');
    expect(screen.getByRole('menuitem', { name: 'Remove from this box' })).toBeTruthy();
    await open('Brazil');
    await fireEvent.click(screen.getByRole('menuitem', { name: 'Remove from this box' }));
    expect(pin).toHaveBeenLastCalledWith('m-2', false);
  });

  it('has nothing of that for anybody else', async () => {
    picks.mockResolvedValue(null);
    render(Page);
    await open('Alien');
    expect(screen.queryByRole('menuitem', { name: 'Keep at home' })).toBeNull();
    expect(screen.getByRole('menuitem', { name: 'Mark watched' })).toBeTruthy();
  });
});
