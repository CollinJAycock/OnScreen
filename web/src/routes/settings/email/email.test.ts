import { fireEvent, render, screen, waitFor } from '@testing-library/svelte';
import Page from './+page.svelte';

const mockGet = vi.hoisted(() => vi.fn());
const mockUpdate = vi.hoisted(() => vi.fn());

vi.mock('#lib/api.ts', () => ({ settingsApi: { get: mockGet, update: mockUpdate } }));
vi.mock('#lib/stores/toast.ts', () => ({ toast: { success: vi.fn(), error: vi.fn() } }));
vi.mock('#lib/components/DigestSettings.svelte', () => ({ default: () => {} }));

const settings = (unreadable: string[]) => ({ smtp: { enabled: false, host: '', port: 0, username: '', password: '', from: '' }, unreadable });

// The server goes by this list to refuse a save from a form that is out of date.
it('says with each save what the form was filled from', async () => {
  mockGet.mockResolvedValueOnce(settings(['oidc', 'smtp']));
  mockGet.mockResolvedValue(settings([]));
  render(Page);
  const button = (await screen.findByRole('button', { name: 'Save email settings' })) as HTMLButtonElement;
  const save = async (n: number) => {
    await fireEvent.click(button);
    await waitFor(() => expect(mockUpdate).toHaveBeenCalledTimes(n));
    await waitFor(() => expect(button.disabled).toBe(false));
  };
  mockUpdate.mockRejectedValueOnce(new Error('reload the page'));
  await save(1);
  mockUpdate.mockResolvedValue(undefined);
  await save(2);
  await save(3);
  expect(mockUpdate.mock.calls.map(([body]) => body.unreadable)).toEqual([['smtp'], ['smtp'], []]);
});
