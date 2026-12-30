import { fireEvent, render, screen, waitFor } from '@testing-library/svelte';
import UnreadableSettings from './UnreadableSettings.svelte';

const mockUpdate = vi.hoisted(() => vi.fn());
const mockConfirm = vi.hoisted(() => vi.fn());
const mockToast = vi.hoisted(() => ({ success: vi.fn(), error: vi.fn() }));

vi.mock('#lib/api.ts', () => ({ settingsApi: { update: mockUpdate } }));
vi.mock('#lib/native.ts', () => ({ confirmAction: mockConfirm }));
vi.mock('#lib/stores/toast.ts', () => ({ toast: mockToast }));

beforeEach(() => {
  vi.clearAllMocks();
  mockConfirm.mockResolvedValue(true);
  mockUpdate.mockResolvedValue(undefined);
});

describe('UnreadableSettings', () => {
  it('shows nothing when everything can be read', () => {
    const { container } = render(UnreadableSettings, { names: [] });
    expect(container.textContent?.trim()).toBe('');
  });

  it('names the entries and leads to where they are entered', () => {
    render(UnreadableSettings, { names: ['tmdb_api_key', 'oidc', 'smtp', 'storage', 'tls', 'later_addition'] });
    const href = (name: string) => screen.getByRole('link', { name }).getAttribute('href');
    expect(href('TMDB')).toBe('/settings');
    expect(href('OpenID Connect')).toBe('/settings/sso');
    expect(href('SMTP')).toBe('/settings/email');
    expect(href('Media storage')).toBe('/settings/storage');
    expect(href('HTTPS / TLS certificate')).toBe('/settings/security');
    expect(href('later_addition')).toBe('/settings');
    expect(href('What to do')).toContain('/docs/key-rotation.md#');
  });

  it('removes only what it names, and only after a yes', async () => {
    render(UnreadableSettings, { names: ['oidc', 'ldap'] });
    mockConfirm.mockResolvedValueOnce(false);
    await fireEvent.click(screen.getByRole('button', { name: 'Remove them' }));
    expect(mockConfirm).toHaveBeenCalledWith(expect.stringContaining('OpenID Connect, LDAP'));
    expect(mockUpdate).not.toHaveBeenCalled();

    await fireEvent.click(screen.getByRole('button', { name: 'Remove them' }));
    await waitFor(() => expect(screen.queryByRole('button')).toBeNull());
    expect(mockUpdate).toHaveBeenCalledExactlyOnceWith({ forget_unreadable: ['oidc', 'ldap'] });
    expect(mockToast.success).toHaveBeenCalled();
  });

  it('stays if removing fails', async () => {
    mockUpdate.mockRejectedValue(new Error('boom'));
    render(UnreadableSettings, { names: ['oidc'] });
    await fireEvent.click(screen.getByRole('button', { name: 'Remove them' }));
    await waitFor(() => expect(mockToast.error).toHaveBeenCalledWith('boom'));
    expect(screen.getByRole('button', { name: 'Remove them' })).toBeTruthy();
  });
});
