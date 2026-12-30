// The artist page: what an admin can do there, and a long biography.
import { fireEvent, render, screen, waitFor } from '@testing-library/svelte';
import { readable } from 'svelte/store';

const mockGet = vi.hoisted(() => vi.fn());
const mockChildren = vi.hoisted(() => vi.fn());
const mockEdit = vi.hoisted(() => vi.fn());
const mockEnrich = vi.hoisted(() => vi.fn());

vi.mock('#lib/stores/page.svelte.ts', () => ({
  page: readable({ url: new URL('http://localhost/artists/a1'), params: { id: 'a1' }, state: {} }),
}));
vi.mock('#lib/api.ts', () => ({
  itemApi: { get: mockGet, children: mockChildren, editMetadata: mockEdit },
  mediaApi: { enrichItem: mockEnrich },
  musicApi: { similarArtists: async () => [], appearsOn: async () => [] },
  assetUrl: (p: string) => p,
}));

import Page from './+page.svelte';

const biography = 'Weezer is an American rock band. ' + 'They play guitars. '.repeat(100) + 'The end.';
const artist = {
  id: 'a1', library_id: 'lib', type: 'artist', title: 'Weezer', sort_title: 'weezer', genres: ['Rock'], summary: biography,
  view_offset_ms: 0, updated_at: 1, is_favorite: false, files: [],
};

function signIn(is_admin: boolean) {
  localStorage.setItem('onscreen_user', JSON.stringify({ user_id: 'u1', username: 'me', is_admin }));
}

beforeEach(() => {
  vi.clearAllMocks();
  mockGet.mockResolvedValue(artist);
  mockChildren.mockResolvedValue({ items: [{ id: 'al1', title: 'Pinkerton', type: 'album', year: 1996 }], total: 1 });
});

describe('Artist page', () => {
  it('lets an admin edit the artist, and shows the new values', async () => {
    signIn(true);
    mockEdit.mockResolvedValue({ id: 'a1', title: 'Weezer (US)', sort_title: 'weezer (us)', summary: 'A band.', genres: ['Rock'], locked_fields: ['summary', 'title'] });
    render(Page);
    await fireEvent.click(await screen.findByRole('button', { name: 'Edit metadata' }));
    await fireEvent.input(await screen.findByLabelText('Title'), { target: { value: 'Weezer (US)' } });
    expect(screen.queryByLabelText('Year')).toBeNull();
    await fireEvent.click(screen.getByRole('button', { name: 'Save' }));

    expect(await screen.findByRole('heading', { level: 1, name: 'Weezer (US)' })).toBeTruthy();
    expect(screen.getByText('A band.')).toBeTruthy();
    expect(screen.getByRole('link', { name: /Pinkerton/ })).toBeTruthy();
    expect(mockGet).toHaveBeenCalledTimes(2); // the page and the editor: nothing is loaded again
  });

  it('says that another artist has the name', async () => {
    signIn(true);
    mockEdit.mockRejectedValue(Object.assign(new Error('taken'), { status: 409 }));
    render(Page);
    await fireEvent.click(await screen.findByRole('button', { name: 'Edit metadata' }));
    await fireEvent.input(await screen.findByLabelText('Title'), { target: { value: 'Pixies' } });
    await fireEvent.click(screen.getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(screen.getByRole('alert').textContent).toMatch(/already has this title/));
    expect(screen.getByRole('heading', { level: 1 }).textContent).toBe('Weezer');
  });

  it('has nothing to edit for others', async () => {
    signIn(false);
    render(Page);
    expect(await screen.findByRole('button', { name: 'Instant mix' })).toBeTruthy();
    expect(screen.queryByRole('button', { name: 'Edit metadata' })).toBeNull();
    expect(screen.queryByRole('button', { name: 'Refresh metadata' })).toBeNull();
  });

  it('can be edited without an album, too', async () => {
    signIn(true);
    mockChildren.mockResolvedValue({ items: [], total: 0 });
    render(Page);
    expect(await screen.findByRole('button', { name: 'Refresh metadata' })).toBeTruthy();
    expect(screen.queryByRole('button', { name: 'Instant mix' })).toBeNull();
  });

  it('shows the beginning of a long biography', async () => {
    signIn(false);
    render(Page);
    await fireEvent.click(await screen.findByRole('button', { name: 'Show more' }));
    expect(screen.getByText(/The end\.$/)).toBeTruthy();
  });
});
