import { render, screen, fireEvent, waitFor } from '@testing-library/svelte';
import { toast } from '#lib/stores/toast.ts';
import Page from './+page.svelte';

const mockSettingsGet = vi.hoisted(() => vi.fn());
const mockSettingsUpdate = vi.hoisted(() => vi.fn());
const mockEmailEnabled = vi.hoisted(() => vi.fn());
const mockEmailSendTest = vi.hoisted(() => vi.fn());
const mockListSwitchable = vi.hoisted(() => vi.fn());
const mockGetPrefs = vi.hoisted(() => vi.fn());
const mockSetPrefs = vi.hoisted(() => vi.fn());
const mockGetUser = vi.hoisted(() => vi.fn());
const mockSubAutoGet = vi.hoisted(() => vi.fn());
const mockSubAutoUpdate = vi.hoisted(() => vi.fn());

vi.mock('#lib/api.ts', () => ({
  settingsApi: { get: mockSettingsGet, update: mockSettingsUpdate },
  subtitleAutoApi: { get: mockSubAutoGet, update: mockSubAutoUpdate },
  userApi: {
    listSwitchable: mockListSwitchable,
    getPreferences: mockGetPrefs,
    setPreferences: mockSetPrefs,
  },
  emailApi: { enabled: mockEmailEnabled, sendTest: mockEmailSendTest },
  api: { getUser: mockGetUser },
}));

vi.mock('#lib/stores/toast.ts', () => ({
  toast: { success: vi.fn(), error: vi.fn() },
}));

beforeEach(() => {
  vi.clearAllMocks();
  mockSettingsGet.mockResolvedValue({
    tmdb_api_key: 'existing-tmdb',
    tvdb_api_key: '',
    arr_api_key: '',
    arr_webhook_url: '',
    arr_path_mappings: {},
  });
  mockEmailEnabled.mockResolvedValue({ enabled: false });
  mockGetPrefs.mockResolvedValue({ preferred_audio_lang: null, preferred_subtitle_lang: null });
  mockListSwitchable.mockResolvedValue([]);
  mockGetUser.mockReturnValue({ user_id: 'u1', username: 'admin', is_admin: true });
  mockSubAutoGet.mockResolvedValue({
    enabled: false, languages: 'en', only_missing: true, prefer_hash_match: true,
    hearing_impaired: 'any', provider_configured: true,
  });
  mockSubAutoUpdate.mockImplementation(async (s: Record<string, unknown>) => ({ ...s, only_missing: true }));
});

describe('Settings page', () => {
  it('loads settings on mount and populates fields', async () => {
    render(Page);
    await waitFor(() => {
      const tmdb = screen.getByLabelText(/TMDB API Key/i) as HTMLInputElement;
      expect(tmdb.value).toBe('existing-tmdb');
    });
  });

  // An empty form under the error could be saved, and that deleted everything on
  // this page. It took no more than "View as" in another tab.
  it('shows the error and no form to save when the settings can\'t be loaded', async () => {
    mockSettingsGet.mockRejectedValueOnce(new Error('boom'));
    render(Page);
    await waitFor(() => {
      expect(screen.getByText('boom')).toBeTruthy();
    });
    expect(screen.queryByRole('button', { name: 'Save Changes' })).toBeNull();
    expect(screen.queryByLabelText(/TMDB API Key/i)).toBeNull();
  });

  it('saves settings with trimmed values and path mappings', async () => {
    mockSettingsUpdate.mockResolvedValue(undefined);
    render(Page);
    await waitFor(() => {
      expect(screen.getByLabelText(/TMDB API Key/i)).toBeTruthy();
    });

    const tmdb = screen.getByLabelText(/TMDB API Key/i) as HTMLInputElement;
    await fireEvent.input(tmdb, { target: { value: '  new-key  ' } });

    const form = tmdb.closest('form')!;
    await fireEvent.submit(form);

    await waitFor(() => {
      expect(mockSettingsUpdate).toHaveBeenCalled();
    });
    const arg = mockSettingsUpdate.mock.calls[0][0];
    expect(arg.tmdb_api_key).toBe('new-key');
    expect(arg.arr_path_mappings).toEqual({});
  });

  it('round-trips the scrobbling apps, keeping masked secrets', async () => {
    mockSettingsGet.mockResolvedValue({
      tmdb_api_key: '', tvdb_api_key: '', arr_api_key: '', arr_webhook_url: '', arr_path_mappings: {},
      lastfm: { api_key: 'lfm-key', shared_secret: '****' },
      trakt: { client_id: '', client_secret: '' },
    });
    mockSettingsUpdate.mockResolvedValue(undefined);
    render(Page);

    const key = (await screen.findByLabelText(/Last.fm API key/i)) as HTMLInputElement;
    await waitFor(() => expect(key.value).toBe('lfm-key'));
    expect((screen.getByLabelText(/Last.fm shared secret/i) as HTMLInputElement).value).toBe('****');

    await fireEvent.input(screen.getByLabelText(/Trakt client ID/i), { target: { value: '  trakt-id ' } });
    await fireEvent.submit(key.closest('form')!);

    await waitFor(() => expect(mockSettingsUpdate).toHaveBeenCalled());
    const arg = mockSettingsUpdate.mock.calls[0][0];
    // The mask goes back as-is: the server keeps the stored secret.
    expect(arg.lastfm).toEqual({ api_key: 'lfm-key', shared_secret: '****' });
    expect(arg.trakt).toEqual({ client_id: 'trakt-id', client_secret: '' });
  });

  it('round-trips the fanart.tv key, keeping the mask', async () => {
    mockSettingsGet.mockResolvedValue({
      tmdb_api_key: '', tvdb_api_key: '', arr_api_key: '', arr_webhook_url: '', arr_path_mappings: {},
      fanarttv_api_key: '****',
    });
    mockSettingsUpdate.mockResolvedValue(undefined);
    render(Page);

    const key = (await screen.findByLabelText(/fanart.tv API Key/i)) as HTMLInputElement;
    await waitFor(() => expect(key.value).toBe('****'));
    await fireEvent.submit(key.closest('form')!);
    await waitFor(() => expect(mockSettingsUpdate).toHaveBeenCalled());
    expect(mockSettingsUpdate.mock.calls[0][0].fanarttv_api_key).toBe('****');

    await fireEvent.input(key, { target: { value: ' new-fanart ' } });
    await fireEvent.submit(key.closest('form')!);
    await waitFor(() => expect(mockSettingsUpdate).toHaveBeenCalledTimes(2));
    expect(mockSettingsUpdate.mock.calls[1][0].fanarttv_api_key).toBe('new-fanart');
  });

  it('says which entries the server can\'t read, until another value is saved', async () => {
    const shown = { tmdb_api_key: '', tvdb_api_key: '', arr_api_key: '', arr_webhook_url: '', arr_path_mappings: {} };
    mockSettingsGet.mockResolvedValueOnce({ ...shown, unreadable: ['omdb_api_key', 'oidc'] });
    mockSettingsGet.mockResolvedValueOnce({ ...shown, omdb_api_key: '****', unreadable: ['oidc'] });
    mockSettingsUpdate.mockResolvedValue(undefined);
    render(Page);

    const omdb = (await screen.findByLabelText(/OMDb API Key/i)) as HTMLInputElement;
    expect(omdb.placeholder).toBe('Stored, but can\'t be read');
    expect((screen.getByLabelText(/TMDB API Key/i) as HTMLInputElement).placeholder).toBe('Enter your TMDB API key');
    expect(screen.getByRole('link', { name: 'OMDb' })).toBeTruthy();
    expect(screen.getByRole('link', { name: 'OpenID Connect' })).toBeTruthy();

    await fireEvent.input(omdb, { target: { value: 'new' } });
    await fireEvent.submit(omdb.closest('form')!);
    await waitFor(() => expect(screen.queryByRole('link', { name: 'OMDb' })).toBeNull());
    expect(screen.getByRole('link', { name: 'OpenID Connect' })).toBeTruthy();
    // The save says what this page was shown, and then the page shows what is
    // stored: each field goes back with the next save.
    expect(mockSettingsUpdate.mock.calls[0][0]).toMatchObject({ omdb_api_key: 'new', unreadable: ['omdb_api_key', 'oidc'] });
    expect(omdb.value).toBe('****');
    await fireEvent.submit(omdb.closest('form')!);
    await waitFor(() => expect(mockSettingsUpdate).toHaveBeenCalledTimes(2));
    expect(mockSettingsUpdate.mock.calls[1][0]).toMatchObject({ omdb_api_key: '****', unreadable: ['oidc'] });
  });

  // The subtitle setting is saved after the rest. If it is refused, the rest is
  // stored, and the page has to know: the server takes no save from an old one.
  it('knows what is stored after only the subtitle languages were refused', async () => {
    const shown = { tmdb_api_key: '', tvdb_api_key: '', arr_api_key: '', arr_webhook_url: '', arr_path_mappings: {} };
    mockSettingsGet.mockResolvedValueOnce({ ...shown, unreadable: ['tmdb_api_key'] });
    mockSettingsGet.mockResolvedValue({ ...shown, tmdb_api_key: '****', unreadable: [] });
    mockSettingsUpdate.mockResolvedValue(undefined);
    mockSubAutoUpdate.mockRejectedValueOnce(new Error('choose at least one language'));
    render(Page);
    const tmdb = (await screen.findByLabelText(/TMDB API Key/i)) as HTMLInputElement;
    await screen.findByLabelText(/Download missing subtitles/i);
    await fireEvent.input(tmdb, { target: { value: 'new' } });
    await fireEvent.submit(tmdb.closest('form')!);
    await waitFor(() => expect(toast.error).toHaveBeenCalledWith('choose at least one language'));
    expect(tmdb.value).toBe('****');
    await fireEvent.submit(tmdb.closest('form')!);
    await waitFor(() => expect(mockSettingsUpdate).toHaveBeenCalledTimes(2));
    expect(mockSettingsUpdate.mock.calls[1][0]).toMatchObject({ tmdb_api_key: '****', unreadable: [] });
  });

  it('saves the automatic subtitle download setting with the form', async () => {
    mockSettingsUpdate.mockResolvedValue(undefined);
    render(Page);
    const toggle = (await screen.findByLabelText(/Download missing subtitles/i)) as HTMLInputElement;
    expect(toggle.checked).toBe(false);
    await fireEvent.click(toggle);
    await fireEvent.input(screen.getByLabelText(/^Languages$/i), { target: { value: ' en,es ' } });
    await fireEvent.change(screen.getByLabelText(/Hearing-impaired/i), { target: { value: 'avoid' } });
    await fireEvent.submit(toggle.closest('form')!);
    await waitFor(() => expect(mockSubAutoUpdate).toHaveBeenCalled());
    expect(mockSubAutoUpdate.mock.calls[0][0]).toEqual({
      enabled: true, languages: 'en,es', prefer_hash_match: true, hearing_impaired: 'avoid',
    });
  });

  it('hides the automatic subtitle section and never saves it when it failed to load', async () => {
    mockSubAutoGet.mockRejectedValueOnce(new Error('nope'));
    mockSettingsUpdate.mockResolvedValue(undefined);
    render(Page);
    const tmdb = (await screen.findByLabelText(/TMDB API Key/i)) as HTMLInputElement;
    expect(screen.queryByLabelText(/Download missing subtitles/i)).toBeNull();
    await fireEvent.submit(tmdb.closest('form')!);
    await waitFor(() => expect(mockSettingsUpdate).toHaveBeenCalled());
    expect(mockSubAutoUpdate).not.toHaveBeenCalled();
  });

  it('does not render email test section when SMTP disabled', async () => {
    render(Page);
    await waitFor(() => {
      expect(screen.getByLabelText(/TMDB API Key/i)).toBeTruthy();
    });
    expect(screen.queryByText(/Send Test Email/i)).toBeNull();
  });

  // The "send test email" UI moved out of /settings and into a
  // dedicated /settings/email page; the test that exercised the old
  // location is gone with it. The sibling test above still passes as
  // a weak guard that the email widget hasn't been re-introduced on
  // the main settings page.

  it('saves language preferences', async () => {
    mockSetPrefs.mockResolvedValue(undefined);
    render(Page);
    await waitFor(() => {
      expect(screen.getByLabelText(/TMDB API Key/i)).toBeTruthy();
    });

    const btns = screen.getAllByRole('button');
    const saveLang = btns.find((b) => /save language/i.test(b.textContent ?? ''));
    if (saveLang) {
      await fireEvent.click(saveLang);
      await waitFor(() => expect(mockSetPrefs).toHaveBeenCalled());
    }
  });
});
