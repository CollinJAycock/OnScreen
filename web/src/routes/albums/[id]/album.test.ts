// The album page: what an admin can do there, and a long description.
import { fireEvent, render, screen } from '@testing-library/svelte';
import { readable } from 'svelte/store';

const mockGet = vi.hoisted(() => vi.fn());
const mockEdit = vi.hoisted(() => vi.fn());
const mockEnrich = vi.hoisted(() => vi.fn());

vi.mock('#lib/stores/page.svelte.ts', () => ({
  page: readable({ url: new URL('http://localhost/albums/al1'), params: { id: 'al1' }, state: {} }),
}));
vi.mock('#lib/api.ts', () => ({
  itemApi: {
    get: mockGet,
    children: async () => ({ items: [{ id: 't1', title: 'Tired of Sex', type: 'track', index: 1, duration_ms: 181_000 }], total: 1 }),
    editMetadata: mockEdit,
  },
  mediaApi: { enrichItem: mockEnrich },
  assetUrl: (p: string) => p,
}));

import Page from './+page.svelte';

const album = {
  id: 'al1', library_id: 'lib', parent_id: 'a1', type: 'album', title: 'Pinkerton', sort_title: 'pinkerton', year: 1995, genres: ['Rock'],
  summary: 'The second album. ' + 'It is loud. '.repeat(100) + 'The end.',
  view_offset_ms: 0, updated_at: 1, is_favorite: false, files: [],
};
const others: Record<string, unknown> = {
  a1: { ...album, id: 'a1', type: 'artist', title: 'Weezer', parent_id: undefined },
  t1: { ...album, id: 't1', type: 'track', title: 'Tired of Sex', files: [{ id: 'f1' }] },
};

function signIn(is_admin: boolean) {
  localStorage.setItem('onscreen_user', JSON.stringify({ user_id: 'u1', username: 'me', is_admin }));
}

beforeEach(() => {
  vi.clearAllMocks();
  mockGet.mockImplementation(async (id: string) => others[id] ?? album);
});

describe('Album page', () => {
  it("says which server a linked album is from, and offers no changes to it", async () => {
    signIn(true);
    mockGet.mockImplementation(async (id: string) => others[id] ?? { ...album, linked_from: { server: "Anna's server", online: true } });
    render(Page);
    expect(await screen.findByText(/Anna's server/)).toBeTruthy();
    expect(screen.queryByRole('button', { name: 'Edit metadata' })).toBeNull();
    expect(screen.queryByRole('button', { name: 'Change cover' })).toBeNull();
    expect(screen.queryByRole('button', { name: 'Refresh metadata' })).toBeNull();
  });

  it('lets an admin edit the album, and shows the new values', async () => {
    signIn(true);
    mockEdit.mockResolvedValue({ id: 'al1', title: 'Pinkerton', sort_title: 'pinkerton', summary: 'Loud.', year: 1996, genres: ['Rock'], locked_fields: ['summary', 'year'] });
    render(Page);
    await fireEvent.click(await screen.findByRole('button', { name: 'Edit metadata' }));
    await fireEvent.input(await screen.findByLabelText('Year'), { target: { value: '1996' } });
    await fireEvent.click(screen.getByRole('button', { name: 'Save' }));
    expect(await screen.findByText(/^\s*1996 ·/)).toBeTruthy();
    expect(mockEdit).toHaveBeenCalledWith('al1', { year: 1996 });
    expect(screen.getByText('Loud.')).toBeTruthy();
    expect(screen.queryByRole('button', { name: 'Show more' })).toBeNull();
  });

  it('has nothing to edit for others, and shows the beginning of a long text', async () => {
    signIn(false);
    render(Page);
    const more = await screen.findByRole('button', { name: 'Show more' });
    expect(screen.queryByRole('button', { name: 'Edit metadata' })).toBeNull();
    expect(screen.queryByRole('button', { name: 'Refresh metadata' })).toBeNull();
    expect(screen.queryByText(/The end\.$/)).toBeNull();
    await fireEvent.click(more);
    expect(screen.getByText(/The end\.$/)).toBeTruthy();
  });
});
