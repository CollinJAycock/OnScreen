import { cleanup, render, screen, waitFor } from '@testing-library/svelte';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

const auth = vi.hoisted(() => ({ startPair: vi.fn(), pollPair: vi.fn() }));
const status = vi.hoisted(() => vi.fn());
vi.mock('#lib/api.ts', async (original) => ({ ...(await original<object>()), authApi: auth, outpostApi: { status } }));

import { ApiRequestError } from '#lib/api.ts';
import CodeSignIn from './CodeSignIn.svelte';

describe('CodeSignIn', () => {
  beforeEach(() => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    status.mockResolvedValue({ state: 'ready', main: 'Main' });
  });
  afterEach(() => { cleanup(); vi.useRealTimers(); vi.resetAllMocks(); });

  it('shows the code, waits, takes a new one when it runs out, and signs in', async () => {
    auth.startPair.mockResolvedValueOnce({ pin: '481920', device_token: 'one', poll_after: 2, on_main: true })
      .mockResolvedValueOnce({ pin: '555000', device_token: 'two', poll_after: 2, on_main: false });
    auth.pollPair.mockResolvedValueOnce(null).mockRejectedValueOnce(new Error('network')).mockRejectedValueOnce(new ApiRequestError('over', 410, 'PAIR_EXPIRED'));
    const onsignedin = vi.fn();
    const { container } = render(CodeSignIn, { onsignedin });
    expect(await screen.findByText('481 920')).toBeTruthy();
    await waitFor(() => expect(container.textContent).toContain('Open /pair on Main while signed in there'));
    await vi.advanceTimersByTimeAsync(6100);
    expect(auth.pollPair.mock.calls.map((c) => c[0])).toEqual(['one', 'one', 'one']);
    expect(await screen.findByText('555 000')).toBeTruthy();
    expect(container.textContent).toContain("Main can't be reached right now");
    const pair = { user_id: 'u', username: 'anna', is_admin: false, access_token: 'at' };
    auth.pollPair.mockResolvedValueOnce(pair);
    await vi.advanceTimersByTimeAsync(2100);
    expect(onsignedin).toHaveBeenCalledWith(pair);
    await vi.advanceTimersByTimeAsync(10000);
    expect(auth.pollPair).toHaveBeenCalledTimes(4);
  });

  it('stops asking when the page is left', async () => {
    auth.startPair.mockResolvedValue({ pin: '481920', device_token: 'one', poll_after: 2, on_main: true });
    auth.pollPair.mockResolvedValue(null);
    render(CodeSignIn, { onsignedin: vi.fn() });
    await screen.findByText('481 920');
    cleanup();
    await vi.advanceTimersByTimeAsync(10000);
    expect(auth.pollPair).not.toHaveBeenCalled();
  });
});
