import { cleanup, fireEvent, render, screen } from '@testing-library/svelte';
import { afterEach, describe, expect, it, vi } from 'vitest';

const box = vi.hoisted(() => ({ title: vi.fn(), pin: vi.fn() }));
const mine = vi.hoisted(() => ({ list: vi.fn(), pin: vi.fn() }));
const outpost = vi.hoisted(() => ({ isOutpost: vi.fn() }));
vi.mock('#lib/api.ts', async (original) => ({ ...(await original<object>()), outpostApi: box, myOutpostsApi: mine }));
vi.mock('#lib/outpost.ts', () => outpost);

import OutpostPin from './OutpostPin.svelte';

describe('OutpostPin', () => {
  afterEach(() => { cleanup(); vi.resetAllMocks(); });

  it('picks a show on the outpost, and says how much of it is there', async () => {
    outpost.isOutpost.mockResolvedValue(true);
    box.title.mockResolvedValue({ total: 10, kept: 3, waiting: false, pinned: false, can_pin: true, size: 45 * 1024 ** 3 });
    box.pin.mockResolvedValue({ total: 10, kept: 3, waiting: true, pinned: true, can_pin: true });
    render(OutpostPin, { kind: 'item', id: 's1' });
    const button = await screen.findByRole('button', { name: 'Keep at home (45 GB)' });
    expect(button.getAttribute('aria-pressed')).toBe('false');
    expect(screen.getByText('3 of 10 on this box')).toBeTruthy();
    await fireEvent.click(button);
    expect(box.pin).toHaveBeenCalledWith('s1', true);
    expect((await screen.findByRole('button', { name: 'Kept at home' })).getAttribute('aria-pressed')).toBe('true');
    expect(mine.list).not.toHaveBeenCalled();
  });

  it('has no button for others, or while the main server is away', async () => {
    outpost.isOutpost.mockResolvedValue(true);
    box.title.mockResolvedValue({ total: 1, kept: 1, waiting: false, pinned: false, can_pin: false });
    render(OutpostPin, { kind: 'item', id: 'm1' });
    expect(await screen.findByText('On this box')).toBeTruthy();
    expect(screen.queryByRole('button')).toBeNull();
  });

  it('on the main server, has one for each outpost that the account looks after', async () => {
    outpost.isOutpost.mockResolvedValue(false);
    mine.list.mockResolvedValue([{ id: 'o1', name: 'Cabin', pinned: false }, { id: 'o2', name: 'Lake', pinned: true }]);
    render(OutpostPin, { kind: 'playlist', id: 'p1' });
    expect(await screen.findByRole('button', { name: 'Kept on Lake' })).toBeTruthy();
    await fireEvent.click(screen.getByRole('button', { name: 'Keep on Cabin' }));
    expect(mine.pin).toHaveBeenCalledWith('o1', 'playlist', 'p1', true);
    expect(await screen.findByRole('button', { name: 'Kept on Cabin' })).toBeTruthy();
    expect(mine.list).toHaveBeenCalledWith('playlist', 'p1');
  });

  it('shows nothing to somebody without an outpost', async () => {
    outpost.isOutpost.mockResolvedValue(false);
    mine.list.mockResolvedValue([]);
    const { container } = render(OutpostPin, { kind: 'item', id: 'm1' });
    await vi.waitFor(() => expect(mine.list).toHaveBeenCalled());
    expect(container.textContent?.trim()).toBe('');
  });
});
