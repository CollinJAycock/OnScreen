import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/svelte';
import { afterEach, describe, expect, it, vi } from 'vitest';

const api = vi.hoisted(() => ({
  shelf: vi.fn(), setRules: vi.fn(), takeOff: vi.fn(), takeOffRest: vi.fn(), unpinPlaylist: vi.fn(), labelDevice: vi.fn(), forgetDevice: vi.fn(), setMain: vi.fn(), disconnect: vi.fn(), newDisk: vi.fn(),
}));
vi.mock('#lib/api.ts', async (original) => ({ ...(await original<object>()), outpostApi: api }));

import OutpostShelf from './OutpostShelf.svelte';
import { duration, fromTime, toTime } from '#lib/outpost.ts';

const GB = 1024 ** 3;
const film = (id: string, title: string, over = {}) => ({ id, title, type: 'movie', year: 1995, size: 2 * GB, done: 2 * GB, ...over });
const shelf = (over = {}) => ({
  kept: [film('m1', 'Heat'), { ...film('e1', 'Pilot'), type: 'episode', parent: 'Lost', season: 1, number: 1, year: undefined, watched: true }],
  waiting: [], left: [], hidden: 0, hidden_bytes: 0, titles: 2, bytes: 4 * GB, room: 100 * GB, waiting_count: 0, waiting_bytes: 0, left_count: 0, unpicked: 0, unpicked_bytes: 0, active: false, speed: 0,
  paused: false, rules: { bytes: null, from: null, until: null, kbps: null }, offline: false, locked: false, lock_days: 60, devices: [], caretaker: false, main: 'Main',
  picks: null, ...over,
});
const start = (over = {}) => {
  api.shelf.mockResolvedValue(shelf(over));
  render(OutpostShelf);
};

describe('OutpostShelf', () => {
  afterEach(() => { cleanup(); vi.resetAllMocks(); });

  it('shows what is kept, and neither settings nor picks to who does not look after the box', async () => {
    start();
    expect(await screen.findByText('2 titles, 4.0 GB of 100 GB')).toBeTruthy();
    expect(screen.getByRole('link', { name: 'Heat (1995)' }).getAttribute('href')).toBe('/watch/m1');
    expect(screen.getByRole('link', { name: 'Lost S1 E1: Pilot' })).toBeTruthy();
    expect(screen.getByText('Watched')).toBeTruthy();
    expect(screen.getByText('The person who looks after this box picks what it keeps.')).toBeTruthy();
    expect(screen.queryByText('Looking after this box')).toBeNull();
    expect(screen.queryByText('What you picked')).toBeNull();
  });

  it('lists what the caretaker picked, and takes it off', async () => {
    start({ caretaker: true, picks: [
      { id: 's1', title: 'Lost', type: 'show', year: 2004, total: 9, kept: 3 }, { id: 'm1', title: 'Heat', type: 'movie', year: 1995, total: 1, kept: 1 },
      { id: 'm2', title: 'Ronin', type: 'movie', total: 1, kept: 0 }, { id: 'p1', title: 'Trip', type: 'playlist', total: 0, kept: 0 },
      { id: 'x1', title: '', type: '', total: 0, kept: 0 },
    ] });
    expect(await screen.findByText('3 of 9 on this box')).toBeTruthy();
    expect(screen.getByText('On this box')).toBeTruthy();
    expect(screen.getByText('Being copied to this box')).toBeTruthy();
    expect(screen.queryByRole('link', { name: 'Trip' })).toBeNull();
    expect(screen.getByRole('button', { name: "Remove A title that isn't available right now from this box" })).toBeTruthy();
    await fireEvent.click(screen.getByRole('button', { name: 'Remove Lost (2004) from this box' }));
    expect(api.takeOff).toHaveBeenCalledWith('s1');
    await waitFor(() => expect((screen.getByRole('button', { name: 'Remove Trip from this box' }) as HTMLButtonElement).disabled).toBe(false));
    await fireEvent.click(screen.getByRole('button', { name: 'Remove Trip from this box' }));
    expect(api.unpinPlaylist).toHaveBeenCalledWith('p1');
  });

  it('leaves what is not picked any more, until the caretaker says so', async () => {
    start({ caretaker: true, picks: [], unpicked: 2, unpicked_bytes: 4 * GB, kept: [film('m1', 'Heat', { unpicked: true, watched: true })] });
    expect(await screen.findByText(/2 titles here aren't picked any more \(4\.0 GB\)/)).toBeTruthy();
    expect(screen.getByText('Not picked any more')).toBeTruthy();
    expect(api.takeOffRest).not.toHaveBeenCalled();
    await fireEvent.click(screen.getByRole('button', { name: "Remove what isn't picked" }));
    expect(api.takeOffRest).toHaveBeenCalled();
  });

  it('tells the caretaker where devices reach the box, and which could not', async () => {
    const tv = { id: 'd1', name: 'Chrome on Windows', label: '', platform: 'web', address: '', seen_at: '', fails: [] };
    start({ caretaker: true, picks: [], devices: [tv], home: { addresses: ['http://192.168.1.20:7070'], misses: [] } });
    expect(await screen.findByText(/reach it at http:\/\/192\.168\.1\.20:7070/)).toBeTruthy();
    expect(screen.getByText(/No other device has used this box yet.*open http:\/\/192\.168\.1\.20:7070 on your phone/)).toBeTruthy();
    cleanup();
    start({ caretaker: true, picks: [], devices: [tv, { ...tv, id: 'd2' }], home: { addresses: ['http://192.168.1.20:7070'], misses: [{ device: 'LG TV', address: 'http://192.168.1.20:7070', at: '2026-12-31T19:40:00Z' }] } });
    expect(await screen.findByText(/^LG TV, last tried/)).toBeTruthy();
    expect(screen.getByText(/allow port 7070 for devices in your home/)).toBeTruthy();
    expect(screen.queryByText(/No other device has used/)).toBeNull();
    cleanup();
    start({ caretaker: true, picks: [], home: { addresses: [], misses: [] } });
    expect(await screen.findByText(/It isn't known yet where devices/)).toBeTruthy();
    cleanup();
    start({ caretaker: true, picks: [], home: { addresses: [], secure: true, misses: [] } });
    expect(await screen.findByText(/This box speaks HTTPS/)).toBeTruthy();
  });

  it('says how to pick something, and when the list cannot be asked for', async () => {
    start({ caretaker: true, picks: [], kept: [], titles: 0, bytes: 0 });
    expect(await screen.findByText(/Only that is copied, and it stays until you remove it/)).toBeTruthy();
    cleanup();
    start({ caretaker: true, picks: null, offline: true });
    expect(await screen.findByText(/this list can't be shown or changed right now/)).toBeTruthy();
  });

  it('says what is being copied, and how long the rest takes', async () => {
    start({ active: true, speed: 5e6, copying: film('m2', 'Ronin', { size: 10 * GB, done: 5 * GB }), waiting_count: 4, waiting_bytes: 60 * GB, left_count: 1, hidden: 3, hidden_bytes: GB });
    expect(await screen.findByText(/Copying Ronin \(1995\): 50%/)).toBeTruthy();
    expect(screen.getByText('About 3 h 35 min until all of it is here (60 GB).')).toBeTruthy();
    expect(screen.getByText(/no room for 1 title\./)).toBeTruthy();
    expect(screen.getByText(/And 3 titles for others here/)).toBeTruthy();
  });

  it('says that the connection is gone, and what does not play without it', async () => {
    start({ offline: true, since: '2026-12-30T19:40:00Z', waiting_count: 2, waiting_bytes: GB,
      devices: [{ id: 'd1', name: 'LG TV', label: 'Bedroom', platform: 'webos', address: '', seen_at: '', fails: [film('m3', 'Dune')] }] });
    expect(await screen.findByText(/Main can't be reached since/)).toBeTruthy();
    expect(screen.getByText(/2 more titles come when the connection is back/)).toBeTruthy();
    expect(screen.queryByText('Dune (1995)')).toBeNull();
    await fireEvent.click(screen.getByRole('button', { name: "1 title won't play without internet" }));
    expect(screen.getByText('Dune (1995)')).toBeTruthy();
    expect(screen.queryByRole('button', { name: 'Forget' })).toBeNull();
  });

  it('lets the caretaker set limits, name a TV and disconnect the box', async () => {
    start({ caretaker: true, addresses: ['tv.example.com:7369'], devices: [{ id: 'd1', name: 'LG TV', label: '', platform: 'webos', address: '192.168.1.7', seen_at: '', fails: [] }] });
    await fireEvent.input(await screen.findByLabelText(/Use at most/), { target: { value: '500' } });
    await fireEvent.input(screen.getByLabelText(/Copy at most/), { target: { value: '20' } });
    await fireEvent.click(screen.getByRole('checkbox', { name: 'Copy only at certain hours' }));
    await fireEvent.click(screen.getAllByRole('button', { name: 'Save' })[0]);
    expect(api.setRules).toHaveBeenCalledWith({ bytes: 500 * GB, from: 60, until: 420, kbps: 20000 });

    await waitFor(() => expect((screen.getByRole('button', { name: 'Rename' }) as HTMLButtonElement).disabled).toBe(false));
    await fireEvent.click(screen.getByRole('button', { name: 'Rename' }));
    await fireEvent.input(screen.getByLabelText('Name of this device'), { target: { value: 'Bedroom' } });
    await fireEvent.submit(screen.getByLabelText('Name of this device').closest('form')!);
    expect(api.labelDevice).toHaveBeenCalledWith('d1', 'Bedroom');

    await waitFor(() => expect(screen.queryByLabelText('Name of this device')).toBeNull());
    await fireEvent.click(screen.getByRole('button', { name: 'Disconnect this box' }));
    expect(api.disconnect).not.toHaveBeenCalled();
    await fireEvent.click(screen.getByRole('button', { name: 'Disconnect this box' }));
    expect(api.disconnect).toHaveBeenCalled();
    expect(await screen.findByText(/This box is disconnected/)).toBeTruthy();
  });

  it('asks for the disk back, and never starts over by itself', async () => {
    start({ problem: 'disk_missing', caretaker: true, locked: true });
    expect(await screen.findByText(/The disk with the kept titles isn't there/)).toBeTruthy();
    expect(screen.getByText(/more than 60 days/)).toBeTruthy();
    expect(api.newDisk).not.toHaveBeenCalled();
    await fireEvent.click(screen.getByRole('button', { name: 'Start over with this disk' }));
    expect(api.newDisk).toHaveBeenCalled();
  });

  it('counts time', () => {
    const unit = (n: number, u: string) => `${n}${u[0]}`;
    expect([duration(60, 1, unit), duration(3600 * 26, 1, unit), duration(3600, 1, unit), duration(5, 0, unit), duration(1, 5, unit)]).toEqual(['1m', '1d 2h', '1h', '', '1m']);
    expect([toTime(61), toTime(null), fromTime('23:59'), fromTime('x')]).toEqual(['01:01', '', 1439, null]);
  });
});
