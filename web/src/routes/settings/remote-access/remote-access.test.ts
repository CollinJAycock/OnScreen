import { act, render, screen } from '@testing-library/svelte';
import Page from './+page.svelte';

const getRemoteAccess = vi.hoisted(() => vi.fn());
vi.mock('#lib/api.ts', () => ({
  settingsApi: { getRemoteAccess },
  authApi: { totp: { status: () => Promise.resolve({ enabled: true, recovery_codes_remaining: 8 }) } },
}));

afterEach(() => {
  vi.useRealTimers();
});

// The server can't say whether the port is open while its database is away. It
// may say so at once, or only when a later request has got its answer.
it.each([0, 15_000])('shows the setting once it can be read, without a reload (failing after %i ms)', async (ms) => {
  vi.useFakeTimers();
  getRemoteAccess.mockImplementationOnce(() => new Promise((_, fail) => {
    setTimeout(() => fail(new Error('an unexpected error occurred')), ms);
  }));
  getRemoteAccess.mockResolvedValue({
    map_port: true, external_port: 32400, protocol: 'TCP', listen_addr: ':7070', listen_port: 7070,
    loopback_only: false, https: true, status: { enabled: true, state: 'mapped', gateway_found: true },
  });
  render(Page);
  await act(() => vi.advanceTimersByTimeAsync(ms));
  expect(screen.getByText('an unexpected error occurred')).toBeTruthy();

  await act(() => vi.advanceTimersByTimeAsync(10_000));
  expect((screen.getByLabelText('Map a port on my router automatically') as HTMLInputElement).checked).toBe(true);
  expect(screen.queryByText('an unexpected error occurred')).toBeNull();
});
