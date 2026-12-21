import { describe, it, expect, vi, beforeEach } from 'vitest';
import { render, screen, fireEvent, waitFor } from '@testing-library/svelte';
import Page from './+page.svelte';

const mockPendingPair = vi.hoisted(() => vi.fn());
const mockClaimPair = vi.hoisted(() => vi.fn());

vi.mock('#lib/api.ts', () => ({
  authApi: { pendingPair: mockPendingPair, claimPair: mockClaimPair },
  api: { getUser: () => ({ user_id: 'u1', username: 'alice' }) },
}));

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
    mockPendingPair.mockRejectedValue(new Error('not found'));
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

  it('looks up a PIN pre-filled from the deep link', async () => {
    window.history.replaceState(null, '', '/pair?pin=112233');
    mockPendingPair.mockResolvedValue({ ip: '198.51.100.4' });
    render(Page);
    await waitFor(() => expect(mockPendingPair).toHaveBeenCalledWith('112233'));
    await waitFor(() => expect(screen.getByText('198.51.100.4')).toBeInTheDocument());
    expect(screen.getByRole('button', { name: /authorise device/i })).not.toBeDisabled();
  });
});
