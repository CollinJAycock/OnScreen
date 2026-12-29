import { describe, it, expect, vi, beforeEach } from 'vitest';
import { render, screen, fireEvent, waitFor } from '@testing-library/svelte';
import Page from './+page.svelte';
// The mocked module re-exports the REAL class, so the page's instanceof holds.
import { ApiRequestError } from '#lib/api.ts';

const mockPendingPair = vi.hoisted(() => vi.fn());
const mockClaimPair = vi.hoisted(() => vi.fn());

vi.mock('#lib/api.ts', async () => {
  const actual = await vi.importActual<typeof import('#lib/api.ts')>('#lib/api.ts');
  return {
    ApiRequestError: actual.ApiRequestError,
    authApi: { pendingPair: mockPendingPair, claimPair: mockClaimPair },
    api: { getUser: () => ({ user_id: 'u1', username: 'alice' }) },
  };
});

// The claim must not go through until the server has confirmed the code is
// live and the page is showing what requested it (IP, client). A mistyped
// PIN — or one of the codes an attacker is holding — otherwise authorised a
// stranger's device with nothing on screen to give it away.
describe('Pair page', () => {
  beforeEach(() => {
    vi.clearAllMocks();
    window.history.replaceState(null, '', '/pair');
  });

  it('keeps Authorise disabled and says so when the code is not recognised', async () => {
    mockPendingPair.mockRejectedValue(new ApiRequestError('not found', 404, 'NOT_FOUND'));
    render(Page);
    const input = screen.getByLabelText(/pairing code/i);
    await fireEvent.input(input, { target: { value: '123456' } });
    await waitFor(() => expect(mockPendingPair).toHaveBeenCalledWith('123456'));
    await waitFor(() => expect(screen.getByText(/isn.t recognised/i)).toBeInTheDocument());
    const button = screen.getByRole('button', { name: /authorise device/i });
    expect(button).toBeDisabled();
    await fireEvent.click(button);
    expect(mockClaimPair).not.toHaveBeenCalled();
  });

  // The lookup shares nothing with the code's validity when it is refused for
  // another reason: a 429 (too many lookups) or a server failure used to show
  // "isn't recognised" for a perfectly good code.
  it.each([
    [429, /too many codes checked/i],
    [503, /couldn.t check that code/i],
  ])('a %i lookup says to check again, not that the code is unknown', async (status, message) => {
    mockPendingPair.mockRejectedValueOnce(new ApiRequestError('nope', status, status === 429 ? 'RATE_LIMITED' : 'INTERNAL'));
    mockPendingPair.mockResolvedValueOnce({ ip: '203.0.113.9' });
    render(Page);
    await fireEvent.input(screen.getByLabelText(/pairing code/i), { target: { value: '123456' } });
    await waitFor(() => expect(screen.getByText(message)).toBeInTheDocument());
    expect(screen.queryByText(/isn.t recognised/i)).toBeNull();
    expect(screen.getByRole('button', { name: /authorise device/i })).toBeDisabled();

    await fireEvent.click(screen.getByRole('button', { name: /check again/i }));
    await waitFor(() => expect(screen.getByText('203.0.113.9')).toBeInTheDocument());
    expect(mockPendingPair).toHaveBeenCalledTimes(2);
    expect(screen.queryByText(message)).toBeNull();
    expect(screen.getByRole('button', { name: /authorise device/i })).not.toBeDisabled();
  });

  it('enables Authorise once the requesting device is shown', async () => {
    let answer: (v: unknown) => void = () => {};
    mockPendingPair.mockReturnValue(new Promise((resolve) => { answer = resolve; }));
    mockClaimPair.mockResolvedValue({ status: 'claimed', device_name: '' });
    render(Page);
    const button = screen.getByRole('button', { name: /authorise device/i });
    const input = screen.getByLabelText(/pairing code/i);
    await fireEvent.input(input, { target: { value: '654321' } });
    expect(button).toBeDisabled(); // not until the details are on screen
    answer({ ip: '203.0.113.9', user_agent: 'LivingRoomTV/1.2' });
    await waitFor(() => expect(screen.getByText('203.0.113.9')).toBeInTheDocument());
    expect(button).not.toBeDisabled();
    await fireEvent.click(button);
    await waitFor(() => expect(mockClaimPair).toHaveBeenCalledWith('654321', undefined));
  });

  // Kodi shows the PIN as "1 2 3 4 5 6", and so it gets typed. A key that changes
  // nothing doesn't look it up again: the server answers ten lookups a minute.
  it('takes a PIN with blanks, and no seventh digit', async () => {
    mockPendingPair.mockResolvedValue({ ip: '203.0.113.9' });
    render(Page);
    const input = screen.getByLabelText(/pairing code/i) as HTMLInputElement;
    const type = async (text: string) => {
      for (const key of text) await fireEvent.input(input, { target: { value: input.value + key } });
    };
    await type('1 2 3 4 5 ');
    expect(input.value).toBe('12345');
    await type('67');
    expect(input.value).toBe('123456');
    await waitFor(() => expect(screen.getByRole('button', { name: /authorise device/i })).not.toBeDisabled());
    expect(mockPendingPair.mock.calls).toEqual([['123456']]);
  });

  it('looks up a PIN pre-filled from the deep link', async () => {
    window.history.replaceState(null, '', '/pair?pin=112233');
    mockPendingPair.mockResolvedValue({ ip: '198.51.100.4' });
    render(Page);
    await waitFor(() => expect(mockPendingPair).toHaveBeenCalledWith('112233'));
    await waitFor(() => expect(screen.getByText('198.51.100.4')).toBeInTheDocument());
    expect(screen.getByRole('button', { name: /authorise device/i })).not.toBeDisabled();
  });
});
