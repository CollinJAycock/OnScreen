import { fireEvent, render, waitFor } from '@testing-library/svelte';
import { tick } from 'svelte';
import type { Component } from 'svelte';
import { readable } from 'svelte/store';

// The lists that show posters put the version that the API gives into the address: a replaced
// poster has another one, and the browser needn't ask for all the others again.

vi.mock('$app/navigation', () => ({ goto: vi.fn(), replaceState: vi.fn(), afterNavigate: vi.fn(), beforeNavigate: vi.fn() }));
vi.mock('#lib/stores/page.svelte.ts', () => {
  const page = { url: new URL('http://localhost/x?q=film&tab=library'), params: { id: 'x' }, state: {} };
  return { page: { ...page, subscribe: (fn: (v: unknown) => void) => readable(page).subscribe(fn) } };
});

import AudioPlayer from '#lib/components/AudioPlayer.svelte';
import { audio } from '#lib/stores/audio.ts';
import Collection from './collections/[id]/+page.svelte';
import Favorites from './favorites/+page.svelte';
import History from './history/+page.svelte';
import Library from './libraries/[id]/+page.svelte';
import Person from './people/[id]/+page.svelte';
import Playlist from './playlists/[id]/+page.svelte';
import Search from './search/+page.svelte';
import Studio from './studios/[id]/+page.svelte';
import Watchlist from './watchlist/+page.svelte';

const version = 1767000000000;
const film = {
  id: 'f', item_id: 'f', media_id: 'f', library_id: 'l', title: 'Film', type: 'movie', role: 'cast', status: 'watching',
  watch_state: 'unwatched', position: 0, occurred_at: '2026-12-29T10:00:00Z', created_at: '2026-12-29T10:00:00Z',
  poster_path: 'Films/#1/poster.jpg', thumb_path: 'Films/#1/poster.jpg', updated_at: version,
};

// What the server answers, by the end of the path; everything else has nothing.
const lists = ['/items', '/favorites', '/history', '/filmography', '/search', '/watchlist'];
const things: Record<string, unknown> = {
  '/libraries/x': { id: 'x', name: 'Films', type: 'movie', scan_paths: [] },
  '/collections/x': { id: 'x', name: 'Collection', type: 'playlist', created_at: '' },
  '/playlists/x': { id: 'x', name: 'Playlist', type: 'playlist', created_at: '', updated_at: '' },
  '/people/x': { id: 'x', name: 'Person' },
  '/studios/x': { id: 'x', name: 'Studio', kind: 'studio', item_count: 1 },
  '/watchlist/counts': { total: 1, statuses: { watching: { total: 1, types: { movie: 1 } } } },
  '/playlists': [{ id: 'x', name: 'Playlist', type: 'playlist', created_at: '', updated_at: '' }],
};

beforeEach(() => {
  localStorage.setItem('onscreen_user', JSON.stringify({ user_id: 'u', username: 'u', is_admin: false }));
  vi.stubGlobal('fetch', vi.fn(async (url: string) => {
    const path = new URL(url, 'http://localhost').pathname.replace('/api/v1', '');
    const data = things[path] ?? (lists.some((l) => path.endsWith(l)) ? [film] : []);
    return { ok: true, status: 200, headers: new Headers(), json: async () => ({ data, meta: { total: 1 } }) };
  }));
});
afterEach(() => vi.unstubAllGlobals());

const pictures = () => [...document.querySelectorAll('img')].filter((i) => i.src.includes('/artwork/'));

describe('The version is in the address of the posters', () => {
  it.each<[string, Component]>([
    ['favourites', Favorites as Component],
    ['history', History as Component],
    ['a playlist', Playlist as Component],
    ['a collection', Collection as Component],
    ['a person', Person as Component],
    ['the search', Search as Component],
    ['a studio', Studio as Component],
    ['the watchlist', Watchlist as Component],
    ['a library', Library as Component],
  ])('of %s', async (_, Page) => {
    const { container } = render(Page);
    const box = container.querySelector('.search-box input');
    if (box) await fireEvent.input(box, { target: { value: 'film' } });
    await waitFor(() => expect(pictures().length).toBeGreaterThan(0));
    for (const picture of pictures()) {
      const addresses = [picture.src, ...(picture.getAttribute('srcset') ?? '').split(', ').filter(Boolean)];
      for (const address of addresses) expect(address).toContain(`v=${version}`);
    }
  });

  it('of the player', async () => {
    vi.spyOn(HTMLMediaElement.prototype, 'play').mockResolvedValue(undefined);
    vi.spyOn(HTMLMediaElement.prototype, 'load').mockImplementation(() => {});
    render(AudioPlayer);
    audio.play([{ id: 't', fileId: 'f', title: 'Song', posterPath: 'Artist/#1/cover.jpg', posterVersion: version }]);
    await tick();
    expect(pictures().map((p) => p.getAttribute('src'))).toEqual([`/artwork/Artist/%231/cover.jpg?v=${version}&w=120`]);
    audio.clear();
  });
});
