import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/svelte';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

const api = vi.hoisted(() => ({ get: vi.fn(), createCode: vi.fn(), withdrawCode: vi.fn(), update: vi.fn(), remove: vi.fn(), setSpeed: vi.fn() }));
vi.mock('#lib/api.ts', async (original) => ({ ...(await original<object>()), outpostsApi: api }));

import Outposts from './Outposts.svelte';

const anna = { id: 'u1', username: 'anna', profiles: 2, caretaker: true };
const cabin = {
  id: 'o1', name: 'Cabin', label: '', peer_name: 'Cabin', fingerprint: 'aa', status: 'active', version: '3.3.0', addresses: [], learned_addresses: [],
  created_at: '2026-12-30T00:00:00Z', connected: true, outbound: false, lock_days: 60, withheld: ['l2'], report: {}, accounts: [anna, { id: 'u2', username: 'ben', profiles: 0, caretaker: false }],
};
const people = ['anna', 'ben', 'cleo'].map((username, i) => ({ id: `u${i + 1}`, username, profiles: 0, caretaker: false }));
const libraries = [{ id: 'l1', name: 'Films', type: 'movie' }, { id: 'l2', name: 'Private', type: 'movie' }];
const view = (over = {}) => ({ ready: true, outposts: [cabin], codes: [], people, libraries, kbps: 0, ...over });

describe('Outposts', () => {
  beforeEach(() => {
    api.get.mockResolvedValue(view());
  });
  afterEach(() => { cleanup(); vi.resetAllMocks(); });

  it('makes a setup code for the people who live there', async () => {
    api.createCode.mockResolvedValue({ id: 'c1', code: 'osl1-abc', created_at: '2026-12-30T00:00:00Z', expires_at: '2026-12-31T00:00:00Z' });
    render(Outposts);
    const create = await screen.findByRole('button', { name: 'Create a setup code' });
    expect((create as HTMLButtonElement).disabled).toBe(true);
    expect(screen.queryByRole('combobox')).toBeNull(); // nobody to look after it yet
    await fireEvent.click(screen.getByRole('checkbox', { name: 'ben' }));
    await fireEvent.click(screen.getByRole('checkbox', { name: 'cleo' }));
    await fireEvent.change(screen.getByRole('combobox'), { target: { value: 'u3' } });
    api.get.mockResolvedValue(view({ codes: [{ id: 'c1', created_at: '', expires_at: '2026-12-31T00:00:00Z', accounts: [{ ...anna, username: 'ben' }] }] }));
    await fireEvent.click(create);
    expect(api.createCode).toHaveBeenCalledWith({ accounts: ['u2', 'u3'], caretaker: 'u3' });
    expect(((await screen.findByLabelText('Setup code')) as HTMLTextAreaElement).value).toBe('osl1-abc');
    expect(screen.getByText(/Not used yet, for ben/)).toBeTruthy();
  });

  it('changes who an outpost is for, and drops a caretaker who is taken off', async () => {
    api.update.mockResolvedValue(cabin);
    render(Outposts);
    expect(await screen.findByText(/For anna, ben/)).toBeTruthy();
    expect(screen.getByText(/anna looks after it/)).toBeTruthy();
    await fireEvent.click(screen.getByRole('button', { name: 'Change' }));
    expect((screen.getByRole('checkbox', { name: 'anna' }) as HTMLInputElement).checked).toBe(true);
    await fireEvent.click(screen.getByRole('checkbox', { name: 'anna' }));
    await fireEvent.click(screen.getAllByRole('button', { name: 'Save' })[0]);
    expect(api.update).toHaveBeenCalledWith('o1', { label: '', accounts: ['u2'], caretaker: null, lock_days: 60, withheld: ['l2'] });
    await waitFor(() => expect(screen.queryByRole('button', { name: 'Cancel' })).toBeNull());
  });

  it('sets what it may keep, when it locks and how fast files are copied', async () => {
    api.update.mockResolvedValue(cabin);
    render(Outposts);
    await fireEvent.click(await screen.findByRole('button', { name: 'Change' }));
    expect((screen.getByRole('checkbox', { name: 'Private' }) as HTMLInputElement).checked).toBe(false);
    await fireEvent.click(screen.getByRole('checkbox', { name: 'Private' }));
    await fireEvent.click(screen.getByRole('checkbox', { name: 'Films' }));
    await fireEvent.input(screen.getByLabelText(/Lock after/), { target: { value: '30' } });
    await fireEvent.click(screen.getAllByRole('button', { name: 'Save' })[0]);
    expect(api.update).toHaveBeenCalledWith('o1', { label: '', accounts: ['u1', 'u2'], caretaker: 'u1', lock_days: 30, withheld: ['l1'] });
    await waitFor(() => expect(screen.getAllByRole('button', { name: 'Save' })).toHaveLength(1));
    await fireEvent.input(screen.getByLabelText(/Copy to all outposts/), { target: { value: '12.5' } });
    await fireEvent.click(screen.getByRole('button', { name: 'Save' }));
    expect(api.setSpeed).toHaveBeenCalledWith(12500);
  });

  it('shows how an outpost is doing', async () => {
    api.get.mockResolvedValue(view({ outposts: [{ ...cabin, report: { titles: 12, bytes: 5e9, room: 1e12, waiting: 1, waiting_bytes: 2e9, problem: 'keep the household: x' } }] }));
    render(Outposts);
    expect(await screen.findByText(/12 titles, 4.7 GB of 931 GB/)).toBeTruthy();
    expect(screen.getByText(/1 still to copy \(1.9 GB\)/)).toBeTruthy();
    expect(screen.getByText(/couldn't take over the latest changes: keep the household/)).toBeTruthy();
  });

  it('warns before an admin is put on a box in another home', async () => {
    api.get.mockResolvedValue(view({ outposts: [], people: people.map((p) => ({ ...p, admin: p.username === 'cleo' })) }));
    render(Outposts);
    await fireEvent.click(await screen.findByRole('checkbox', { name: 'ben' }));
    expect(screen.queryByText(/an admin here/)).toBeNull();
    await fireEvent.click(screen.getByRole('checkbox', { name: 'cleo' }));
    expect(screen.getByText(/cleo: an admin here/)).toBeTruthy();
  });

  it('asks before it removes one', async () => {
    api.remove.mockResolvedValue(undefined);
    render(Outposts);
    await fireEvent.click(await screen.findByRole('button', { name: 'Remove' }));
    expect(api.remove).not.toHaveBeenCalled();
    expect(screen.getByRole('alertdialog').textContent).toContain('Cabin');
    api.get.mockResolvedValue(view({ outposts: [] }));
    await fireEvent.click(screen.getByRole('button', { name: 'Remove' }));
    await waitFor(() => expect(screen.queryByText('Cabin')).toBeNull());
    expect(api.remove).toHaveBeenCalledWith('o1');
  });

  it('says what is missing while no outpost can reach this server', async () => {
    api.get.mockResolvedValue(view({ ready: false, outposts: [] }));
    render(Outposts);
    expect(await screen.findByText(/can't reach this server yet/)).toBeTruthy();
    expect(screen.queryByRole('button', { name: 'Create a setup code' })).toBeNull();
  });
});
