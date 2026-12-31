import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/svelte';
import { afterEach, describe, expect, it, vi } from 'vitest';

const api = vi.hoisted(() => ({ status: vi.fn(), connect: vi.fn() }));
vi.mock('#lib/api.ts', async (original) => ({ ...(await original<object>()), outpostApi: api }));

import OutpostSetup from './OutpostSetup.svelte';

describe('OutpostSetup', () => {
  afterEach(() => { cleanup(); vi.useRealTimers(); vi.resetAllMocks(); });

  it('takes the code, waits for the titles, and hands over to signing in', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    api.status.mockResolvedValue({ state: 'new' });
    api.connect.mockResolvedValue({ state: 'connecting', main: 'Main' });
    const onready = vi.fn();
    render(OutpostSetup, { onready });
    const button = (await screen.findByRole('button', { name: 'Connect' })) as HTMLButtonElement;
    expect(button.disabled).toBe(true);
    await fireEvent.input(screen.getByLabelText('Setup code'), { target: { value: 'osl1-abc' } });
    await fireEvent.input(screen.getByLabelText('Name of this box'), { target: { value: ' Cabin ' } });
    await fireEvent.click(button);
    expect(api.connect).toHaveBeenCalledWith({ code: 'osl1-abc', name: 'Cabin', address: undefined });
    expect(await screen.findByText(/Connected to Main/)).toBeTruthy();

    api.status.mockResolvedValue({ state: 'connecting', main: 'Main', problem: 'unreachable' });
    await vi.advanceTimersByTimeAsync(2100);
    expect(await screen.findByText(/Waiting for Main/)).toBeTruthy();
    expect(onready).not.toHaveBeenCalled();
    api.status.mockResolvedValue({ state: 'ready', main: 'Main' });
    await vi.advanceTimersByTimeAsync(2100);
    await waitFor(() => expect(onready).toHaveBeenCalled());
  });

  it('says who removed it', async () => {
    api.status.mockResolvedValue({ state: 'new', ended: 'Main' });
    render(OutpostSetup, { onready: vi.fn() });
    expect(await screen.findByText(/Main has removed this outpost/)).toBeTruthy();
  });

  it('says what is wrong with a code, and keeps it', async () => {
    api.status.mockResolvedValue({ state: 'new' });
    api.connect.mockRejectedValue(new Error('This invite has expired. Ask for a new one.'));
    render(OutpostSetup, { onready: vi.fn() });
    await fireEvent.input(await screen.findByLabelText('Setup code'), { target: { value: 'osl1-old' } });
    await fireEvent.click(screen.getByRole('button', { name: 'Connect' }));
    expect((await screen.findByRole('alert')).textContent).toContain('expired');
    expect((screen.getByLabelText('Setup code') as HTMLTextAreaElement).value).toBe('osl1-old');
  });
});
