import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest';
import { render, screen, fireEvent, waitFor } from '@testing-library/svelte';
import Page from './+page.svelte';
// Resolves to the mocked module below, which re-exports the REAL class via
// importActual — so `new ApiRequestError(...)` here is the same constructor
// the page checks with `instanceof`.
import { ApiRequestError } from '#lib/api.ts';

// vi.mock is hoisted to top of file — use vi.hoisted() so vars are ready.
const mockGoto = vi.hoisted(() => vi.fn());
const mockLogin = vi.hoisted(() => vi.fn());
const mockSetUser = vi.hoisted(() => vi.fn());

vi.mock('$app/navigation', () => ({ goto: mockGoto }));
const mockSetupStatus = vi.hoisted(() => vi.fn());
const mockOidcEnabled = vi.hoisted(() => vi.fn());
const mockLdapEnabled = vi.hoisted(() => vi.fn());
const mockSamlEnabled = vi.hoisted(() => vi.fn());
const mockForgotEnabled = vi.hoisted(() => vi.fn());
const mockTotpVerify = vi.hoisted(() => vi.fn());

vi.mock('#lib/api.ts', async () => {
  // Pull the real module so we can re-export the genuine ApiRequestError
  // class — the page's 401 branch does `e instanceof ApiRequestError`, which
  // would throw on an undefined import if the mock omitted it.
  const actual = await vi.importActual<typeof import('#lib/api.ts')>('#lib/api.ts');
  return {
    ApiRequestError: actual.ApiRequestError,
    takeAuthNotice: actual.takeAuthNotice,
    userApi: { getPreferences: vi.fn().mockResolvedValue({ ui_language: null }), setUILanguage: vi.fn() },
    authApi: {
      login: mockLogin,
      setupStatus: mockSetupStatus,
      oidcEnabled: mockOidcEnabled,
      ldapEnabled: mockLdapEnabled,
      samlEnabled: mockSamlEnabled,
      forgotPasswordEnabled: mockForgotEnabled,
      totp: { verify: mockTotpVerify },
    },
    api: { setUser: mockSetUser },
    outpostApi: { status: () => Promise.resolve({ state: 'ready', main: "Kim's server" }) },
  };
});

describe('Login page', () => {
  beforeEach(() => {
    vi.clearAllMocks();
    localStorage.clear();
    sessionStorage.clear();
    mockSetupStatus.mockResolvedValue({ setup_required: false });
    mockOidcEnabled.mockResolvedValue({ enabled: false, display_name: '' });
    mockLdapEnabled.mockResolvedValue({ enabled: false, display_name: '' });
    mockSamlEnabled.mockResolvedValue({ enabled: false, display_name: '' });
    mockForgotEnabled.mockResolvedValue({ enabled: false });
  });

  afterEach(() => {
    vi.restoreAllMocks();
  });

  it('offers a code on an outpost only', async () => {
    const { unmount } = render(Page);
    await waitFor(() => expect(mockForgotEnabled).toHaveBeenCalled());
    expect(screen.queryByText('Sign in with a code')).toBeNull();
    unmount();
    mockSetupStatus.mockResolvedValue({ setup_required: false, outpost: true });
    render(Page);
    expect(await screen.findByText('Sign in with a code')).toBeInTheDocument();
    expect(await screen.findByText("An outpost of Kim's server")).toBeInTheDocument();
  });

  it('renders username and password fields', () => {
    render(Page);
    expect(screen.getByRole('textbox', { name: /username/i })).toBeInTheDocument();
    // password input is not a textbox role — find by label text
    expect(screen.getByLabelText(/password/i)).toBeInTheDocument();
  });

  // The page is a legacy (non-runes) component: a bare {t('…')} would render
  // once and never follow a language change. Templates use $i18n for this.
  it('re-renders in the new language when it changes', async () => {
    const { setLocale } = await import('#lib/i18n/index.svelte.ts');
    render(Page);
    expect(screen.getByRole('button', { name: 'Sign in' })).toBeInTheDocument();
    await setLocale('es');
    try {
      await waitFor(() => expect(screen.getByRole('button', { name: 'Iniciar sesión' })).toBeInTheDocument());
      expect(screen.getByLabelText('Contraseña')).toBeInTheDocument();
    } finally {
      await setLocale('en');
    }
  });

  it('renders the Sign In button', () => {
    render(Page);
    expect(screen.getByRole('button', { name: /sign in/i })).toBeInTheDocument();
  });

  it('renders setup link when setup is required', async () => {
    mockSetupStatus.mockResolvedValue({ setup_required: true });
    render(Page);
    await waitFor(() => expect(screen.getByText(/set up onscreen/i)).toBeInTheDocument());
  });

  it('calls login with entered credentials', async () => {
    mockLogin.mockResolvedValue({
      access_token: 'tok', refresh_token: 'ref',
      expires_at: '', user_id: '1', username: 'admin', is_admin: true
    });
    render(Page);

    await fireEvent.input(screen.getByLabelText(/^username/i), { target: { value: 'admin' } });
    await fireEvent.input(screen.getByLabelText(/password/i), { target: { value: 'secret' } });
    await fireEvent.submit(screen.getByRole('button', { name: /sign in/i }).closest('form')!);

    await waitFor(() => expect(mockLogin).toHaveBeenCalledWith('admin', 'secret'));
  });

  it('navigates to / on successful login', async () => {
    mockLogin.mockResolvedValue({
      access_token: 'tok', refresh_token: 'ref',
      expires_at: '', user_id: '1', username: 'admin', is_admin: true
    });
    render(Page);
    await fireEvent.submit(screen.getByRole('button', { name: /sign in/i }).closest('form')!);
    await waitFor(() => expect(mockGoto).toHaveBeenCalledWith('/'));
  });

  it('stores user metadata in localStorage on success', async () => {
    mockLogin.mockResolvedValue({
      access_token: 'tok', refresh_token: 'my-refresh',
      expires_at: '', user_id: '1', username: 'admin', is_admin: true
    });
    render(Page);
    await fireEvent.submit(screen.getByRole('button', { name: /sign in/i }).closest('form')!);
    await waitFor(() => expect(mockSetUser).toHaveBeenCalledWith({
      user_id: '1', username: 'admin', is_admin: true
    }));
  });

  it('shows error message on failed login', async () => {
    mockLogin.mockRejectedValue(new Error('Invalid credentials'));
    render(Page);
    await fireEvent.submit(screen.getByRole('button', { name: /sign in/i }).closest('form')!);
    await waitFor(() => expect(screen.getByText('Invalid credentials')).toBeInTheDocument());
  });

  it('maps a 401 ApiRequestError to a friendly, non-leaky message', async () => {
    mockLogin.mockRejectedValue(new ApiRequestError('unauthorized', 401, 'INVALID_CREDENTIALS'));
    render(Page);
    await fireEvent.submit(screen.getByRole('button', { name: /sign in/i }).closest('form')!);
    await waitFor(() =>
      expect(screen.getByText('Incorrect username or password.')).toBeInTheDocument(),
    );
  });

  it('shows generic error when non-Error thrown', async () => {
    mockLogin.mockRejectedValue('unexpected');
    render(Page);
    await fireEvent.submit(screen.getByRole('button', { name: /sign in/i }).closest('form')!);
    await waitFor(() => expect(screen.getByText('Sign-in failed.')).toBeInTheDocument());
  });

  it('does not navigate on failed login', async () => {
    mockLogin.mockRejectedValue(new Error('bad'));
    render(Page);
    await fireEvent.submit(screen.getByRole('button', { name: /sign in/i }).closest('form')!);
    await waitFor(() => screen.getByText('bad'));
    expect(mockGoto).not.toHaveBeenCalled();
  });

  // Past the daily cap the server refuses every authenticator code, the right
  // one included. It used to answer like a wrong code, so the owner kept
  // retyping theirs; TOTP_LOCKED now says what still works, and the form
  // switches to the recovery-code entry.
  it('says to use a recovery code once the daily 2FA cap is hit', async () => {
    mockLogin.mockResolvedValue({ totp_required: true, login_challenge_token: 'c' });
    mockTotpVerify.mockRejectedValue(new ApiRequestError('locked', 401, 'TOTP_LOCKED'));
    render(Page);
    await fireEvent.submit(screen.getByRole('button', { name: /sign in/i }).closest('form')!);
    const code = await screen.findByLabelText(/authentication code/i);
    await fireEvent.input(code, { target: { value: '123456' } });
    await fireEvent.submit(screen.getByRole('button', { name: /^verify$/i }).closest('form')!);
    await waitFor(() => expect(screen.getByText(/recovery codes, or ask an admin/i)).toBeInTheDocument());
    expect(screen.getByLabelText(/recovery code/i)).toBeInTheDocument();
    expect(mockTotpVerify).toHaveBeenCalledWith('c', '123456');
  });

  // The server can't open the account's stored secret (its SECRET_KEY changed,
  // or a backup came from another server): the right authenticator code is
  // refused there too, and a recovery code still signs in.
  it('switches to the recovery code when the server cannot check authenticator codes', async () => {
    mockLogin.mockResolvedValue({ totp_required: true, login_challenge_token: 'c' });
    mockTotpVerify.mockRejectedValueOnce(new ApiRequestError('unreadable', 401, 'TOTP_SECRET_UNREADABLE'));
    render(Page);
    await fireEvent.submit(screen.getByRole('button', { name: /sign in/i }).closest('form')!);
    await fireEvent.input(await screen.findByLabelText(/authentication code/i), { target: { value: '123456' } });
    await fireEvent.submit(screen.getByRole('button', { name: /^verify$/i }).closest('form')!);
    expect(await screen.findByText(/can't check the codes from your authenticator app/i)).toBeInTheDocument();

    // The field is empty, takes letters, and the challenge is still good.
    const recovery = screen.getByLabelText(/recovery code/i);
    expect(recovery).toHaveValue('');
    expect(recovery).toHaveAttribute('inputmode', 'text');
    mockTotpVerify.mockResolvedValueOnce({ user_id: '1', username: 'admin', is_admin: true });
    await fireEvent.input(recovery, { target: { value: 'ABCDE-FGHJK' } });
    await fireEvent.submit(screen.getByRole('button', { name: /^verify$/i }).closest('form')!);
    await waitFor(() => expect(mockGoto).toHaveBeenCalledWith('/'));
    expect(mockTotpVerify).toHaveBeenLastCalledWith('c', 'ABCDE-FGHJK');
  });

  // Five minutes after the password the server refuses every code, a good
  // recovery code too, with the same "invalid code" as a wrong one. The page
  // knows how old the password step is, so it asks for the password again.
  it('asks for the password again when the code comes too late', async () => {
    const start = 1_800_000_000_000;
    const now = vi.spyOn(Date, 'now').mockReturnValue(start);
    mockLogin.mockResolvedValue({ totp_required: true, login_challenge_token: 'c' });
    mockTotpVerify.mockRejectedValue(new ApiRequestError('invalid code', 401, 'UNAUTHORIZED'));
    render(Page);
    const submitCode = async (code: string) => {
      await fireEvent.input(await screen.findByLabelText(/recovery code/i), { target: { value: code } });
      await fireEvent.submit(screen.getByRole('button', { name: /^verify$/i }).closest('form')!);
    };
    await fireEvent.submit(screen.getByRole('button', { name: /sign in/i }).closest('form')!);
    await fireEvent.click(await screen.findByRole('button', { name: /use a recovery code/i }));

    // In time: a wrong code is a wrong code.
    now.mockReturnValue(start + 5 * 60 * 1000 - 1);
    await submitCode('ZZZZZ-ZZZZZ');
    expect(await screen.findByText('invalid code')).toBeInTheDocument();

    // Too late: back to the password.
    now.mockReturnValue(start + 5 * 60 * 1000);
    await submitCode('ABCDE-FGHJK');
    expect(await screen.findByText(/longer than five minutes/i)).toBeInTheDocument();
    expect(screen.getByLabelText(/^password/i)).toHaveValue('');
    expect(screen.queryByLabelText(/recovery code/i)).not.toBeInTheDocument();

    // The password again leads straight to the recovery code, on a new clock.
    mockLogin.mockResolvedValue({ totp_required: true, login_challenge_token: 'd' });
    await fireEvent.submit(screen.getByRole('button', { name: /^sign in$/i }).closest('form')!);
    await submitCode('ABCDE-FGHJK');
    expect(await screen.findByText('invalid code')).toBeInTheDocument();
    expect(mockTotpVerify).toHaveBeenLastCalledWith('d', 'ABCDE-FGHJK');
  });

  // A server that can't be reached is not an expired sign-in, however late.
  it('keeps the code step when the request itself fails', async () => {
    const now = vi.spyOn(Date, 'now').mockReturnValue(1_800_000_000_000);
    mockLogin.mockResolvedValue({ totp_required: true, login_challenge_token: 'c' });
    mockTotpVerify.mockRejectedValue(new Error('Failed to fetch'));
    render(Page);
    await fireEvent.submit(screen.getByRole('button', { name: /sign in/i }).closest('form')!);
    now.mockReturnValue(1_800_000_000_000 + 60 * 60 * 1000);
    await fireEvent.input(await screen.findByLabelText(/authentication code/i), { target: { value: '123456' } });
    await fireEvent.submit(screen.getByRole('button', { name: /^verify$/i }).closest('form')!);
    expect(await screen.findByText('Failed to fetch')).toBeInTheDocument();
    expect(screen.getByLabelText(/authentication code/i)).toBeInTheDocument();
  });

  it('shows the server message for an ordinary wrong code', async () => {
    mockLogin.mockResolvedValue({ totp_required: true, login_challenge_token: 'c' });
    mockTotpVerify.mockRejectedValue(new ApiRequestError('invalid code', 401, 'UNAUTHORIZED'));
    render(Page);
    await fireEvent.submit(screen.getByRole('button', { name: /sign in/i }).closest('form')!);
    const code = await screen.findByLabelText(/authentication code/i);
    await fireEvent.input(code, { target: { value: '000000' } });
    await fireEvent.submit(screen.getByRole('button', { name: /^verify$/i }).closest('form')!);
    await waitFor(() => expect(screen.getByText('invalid code')).toBeInTheDocument());
    expect(screen.getByLabelText(/authentication code/i)).toBeInTheDocument();
  });

  // The refresh found the sign-in cookie twice (400 AUTH_COOKIE_CONFLICT) and
  // signed the tab out; the sign-in page says to clear the site's cookies,
  // once.
  it("says to clear the site's cookies after a cookie-conflict sign-out", async () => {
    sessionStorage.setItem('onscreen_auth_notice', 'cookie_conflict');
    render(Page);
    expect(await screen.findByText(/clear this site.s cookies/i)).toBeInTheDocument();
    expect(sessionStorage.getItem('onscreen_auth_notice')).toBeNull();
  });

  // Regression guard for the bug where SAML was configured server-side
  // (admin form, /auth/saml/enabled returning true) but the login page
  // never queried it — leaving users with no way to start the flow.
  it('renders the SAML button when /auth/saml/enabled returns enabled', async () => {
    mockSamlEnabled.mockResolvedValue({ enabled: true, display_name: 'Company SAML' });
    render(Page);
    await waitFor(() =>
      expect(screen.getByRole('button', { name: /company saml/i })).toBeInTheDocument(),
    );
  });

  it('does not render the SAML button when disabled', async () => {
    render(Page);
    // Wait for the enabled-fetches to settle, then assert no SAML button.
    await waitFor(() => expect(mockSamlEnabled).toHaveBeenCalled());
    expect(screen.queryByRole('button', { name: /saml/i })).toBeNull();
  });
});
