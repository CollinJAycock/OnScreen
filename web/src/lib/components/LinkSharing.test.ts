import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/svelte';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

const api = vi.hoisted(() => ({ sharing: vi.fn(), updateShares: vi.fn(), addLibrary: vi.fn() }));
vi.mock('#lib/api.ts', async (original) => ({ ...(await original<object>()), linksApi: api }));

import LinkSharing from './LinkSharing.svelte';

const view = () => ({
  play: { max_streams: 2, max_kbps: 0 },
  own: [
    { id: 'films', name: 'Films', type: 'movie', shared: true, max_rating: 'PG-13', blocked_labels: ['private'] },
    { id: 'music', name: 'Music', type: 'music', shared: false, max_rating: '', blocked_labels: [] },
  ],
  theirs: [
    { id: 't1', name: 'Kim films', type: 'movie', items: 12 },
    { id: 't2', name: 'Kim shows', type: 'show', items: 3, library_id: 'here', local_name: 'Shows from Kim', synced_at: '2026-12-24T00:00:00Z' },
  ],
});

describe('LinkSharing', () => {
  beforeEach(() => {
    api.sharing.mockResolvedValue(view());
    api.updateShares.mockImplementation(async (_id: string, libs: { library_id: string }[]) => ({
      ...view(), own: view().own.map((l) => ({ ...l, shared: libs.some((s) => s.library_id === l.id) })),
    }));
    api.addLibrary.mockResolvedValue({ library_id: 'new' });
  });
  afterEach(() => { cleanup(); vi.clearAllMocks(); });

  it('saves the whole list of shares, limits included', async () => {
    render(LinkSharing, { linkId: 'l1', name: 'Kim' });
    const save = await screen.findByRole('button', { name: 'Save' });
    expect((save as HTMLButtonElement).disabled).toBe(true);
    await fireEvent.click(screen.getByRole('checkbox', { name: 'Music' }));
    expect(screen.getAllByRole('combobox')).toHaveLength(1); // no ratings for music
    expect(screen.getAllByRole('textbox')).toHaveLength(2);
    expect((save as HTMLButtonElement).disabled).toBe(false);
    await fireEvent.click(save);
    expect(api.updateShares).toHaveBeenCalledWith('l1', [
      { library_id: 'films', max_rating: 'PG-13', blocked_labels: ['private'] },
      { library_id: 'music', max_rating: '', blocked_labels: [] },
    ], { max_streams: 2, max_kbps: 0 });
    await waitFor(() => expect((save as HTMLButtonElement).disabled).toBe(true));
  });

  it('limits what their viewers play from here', async () => {
    render(LinkSharing, { linkId: 'l1', name: 'Kim' });
    const save = await screen.findByRole('button', { name: 'Save' }) as HTMLButtonElement;
    const streams = screen.getByRole('spinbutton', { name: 'Watching at the same time' });
    const speed = screen.getByRole('spinbutton', { name: 'Speed limit in Mbit/s' }) as HTMLInputElement;
    expect(speed.value).toBe('');
    await fireEvent.input(speed, { target: { value: '0.1' } }); // nothing would play
    expect(save.disabled).toBe(true);
    await fireEvent.input(speed, { target: { value: '12.5' } });
    await fireEvent.input(streams, { target: { value: '0' } });
    await fireEvent.click(save);
    expect(api.updateShares).toHaveBeenCalledWith('l1', expect.anything(), { max_streams: 0, max_kbps: 12500 });
  });

  it('adds a library and says who can see it', async () => {
    render(LinkSharing, { linkId: 'l1', name: 'Kim' });
    expect((await screen.findByRole('link', { name: 'Shows from Kim' })).getAttribute('href')).toBe('/libraries/here');
    // Only the one that isn't here yet can be added.
    await fireEvent.click(screen.getByRole('button', { name: 'Add' }));
    expect(api.addLibrary).toHaveBeenCalledWith('l1', 't1');
    expect((await screen.findByText(/Only admins can see it/)).textContent).toMatch(/Users/);
  });
});
