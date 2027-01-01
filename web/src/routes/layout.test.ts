import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/svelte';
import { tick } from 'svelte';
import { writable, type Writable } from 'svelte/store';
import { page } from '#lib/stores/page.svelte.ts';
import { api, authApi, userApi, type CapabilitiesResponse, type RequestQuota, type UserMeta } from '#lib/api.ts';
import { atHome } from '#lib/home.ts';
import { getStoredTokens } from '#lib/native.ts';
import { audio } from '#lib/stores/audio.ts';
import { initNotifications, playbackTransfers, stopNotifications } from '#lib/stores/notifications.ts';
import { startJobsPolling, stopJobsPolling } from '#lib/stores/jobs.ts';
import { syncLiveSession } from '#lib/stores/liveSession.ts';
import Layout from './+layout.svelte';

const ALICE: UserMeta = { user_id: 'u1', username: 'alice', is_admin: false };

const mockGoto = vi.hoisted(() => vi.fn());
const mockItemGet = vi.hoisted(() => vi.fn());
const mockIsTauri = vi.hoisted(() => vi.fn(() => false));
const mockGetUser = vi.hoisted(() => vi.fn());
const mockRefreshSession = vi.hoisted(() => vi.fn());
const mockTrackAuthBootstrap = vi.hoisted(() => vi.fn(<T>(refresh: Promise<T>) => refresh));
const mockStartServer = vi.hoisted(() => vi.fn());
const mockHomeKnown = vi.hoisted(() => vi.fn(async () => false));
const mockWithoutMain = vi.hoisted(() => vi.fn(async () => false));
const mockLeaveBox = vi.hoisted(() => vi.fn());
const mockStopFollowing = vi.hoisted(() => vi.fn());
const mockSetServerUrl = vi.hoisted(() => vi.fn());
const mockReloadApp = vi.hoisted(() => vi.fn());
const mockConnect = vi.hoisted(() => vi.fn());
const mockOnOpenServerSettings = vi.hoisted(() => vi.fn());
const mockOnCloseToTray = vi.hoisted(() => vi.fn());
const mockPauseVisibleVideos = vi.hoisted(() => vi.fn());

// Svelte 5 components are plain functions; a no-op one stands in for the
// heavy children (player, notification bell, jobs banner) this test doesn't
// exercise.
const Stub = vi.hoisted(() => () => {});

vi.mock('$app/navigation', () => ({ goto: mockGoto }));
// Writable, so a test can land the layout on an SSO-callback URL.
vi.mock('#lib/stores/page.svelte.ts', async () => {
  const { writable } = await import('svelte/store');
  return {
    page: writable({ url: new URL('http://localhost/'), params: {}, route: { id: null }, status: 200, error: null, data: {}, form: null, state: {} }),
    navigating: writable(null),
    updated: { subscribe: writable(false).subscribe, check: () => Promise.resolve(false) },
  };
});
vi.mock('#lib/api.ts', () => ({
  api: {
    getUser: mockGetUser,
    setUser: vi.fn(),
    getViewAs: () => null,
    setViewAs: vi.fn(),
    refreshSession: mockRefreshSession,
  },
  authApi: { setupStatus: vi.fn().mockResolvedValue({ setup_required: false }), logout: vi.fn() },
  userApi: { listSwitchable: vi.fn().mockResolvedValue([]), pinSwitch: vi.fn() },
  setApiBase: vi.fn(),
  setBearerToken: vi.fn(),
  trackAuthBootstrap: mockTrackAuthBootstrap,
  itemApi: { get: mockItemGet },
  getClientName: () => 'This Browser',
}));
vi.mock('#lib/native.ts', () => ({
  isTauri: mockIsTauri,
  setServerUrl: mockSetServerUrl,
  getStoredTokens: vi.fn().mockResolvedValue({}),
  reloadApp: mockReloadApp,
  homeKnown: mockHomeKnown,
  onOpenServerSettings: mockOnOpenServerSettings,
  onCloseToTray: mockOnCloseToTray,
  pauseVisibleVideos: mockPauseVisibleVideos,
}));
// Which server it is, and when it changes, is covered by #lib/home's own suite.
vi.mock('#lib/home.ts', async () => {
  const { writable } = await import('svelte/store');
  return { atHome: writable(null), startServer: mockStartServer, followHome: () => mockStopFollowing, leaveBox: mockLeaveBox, withoutMain: mockWithoutMain };
});
// The probing itself is covered by #lib/serverConnect's own suite.
vi.mock('#lib/serverConnect.ts', async () => {
  const actual = await vi.importActual<typeof import('#lib/serverConnect.ts')>('#lib/serverConnect.ts');
  return { ...actual, connectToServer: mockConnect };
});
vi.mock('#lib/stores/notifications.ts', () => ({
  initNotifications: vi.fn(),
  stopNotifications: vi.fn(),
  playbackTransfers: writable(null),
  liveNotifications: writable(null),
}));
vi.mock('#lib/stores/pendingRequests.ts', () => ({
  pendingRequestCount: writable(0),
  refreshPendingRequests: vi.fn(),
  resetPendingRequests: vi.fn(),
  changesPendingQueue: () => false,
  pendingBadgeText: (n: number) => String(n),
}));
vi.mock('#lib/stores/jobs.ts', () => ({ startJobsPolling: vi.fn(), stopJobsPolling: vi.fn() }));
// Writable, so a test can set what the server advertises / allows.
const gateStores = vi.hoisted(() => ({}) as {
  capabilities: Writable<CapabilitiesResponse | null>;
  requestQuota: Writable<RequestQuota | null | undefined>;
});
vi.mock('#lib/stores/capabilities.ts', async () => {
  const { writable } = await import('svelte/store');
  gateStores.capabilities = writable(null);
  return { capabilities: gateStores.capabilities, loadCapabilities: vi.fn().mockResolvedValue(undefined) };
});
const mockLoadQuota = vi.hoisted(() => vi.fn());
vi.mock('#lib/stores/requestAccess.ts', async () => {
  const { writable } = await import('svelte/store');
  gateStores.requestQuota = writable(undefined);
  return { requestQuota: gateStores.requestQuota, loadRequestQuota: mockLoadQuota, resetRequestQuota: vi.fn() };
});
vi.mock('#lib/components/AudioPlayer.svelte', () => ({ default: Stub }));
vi.mock('#lib/components/NotificationBell.svelte', () => ({ default: Stub }));
vi.mock('#lib/components/NotificationPanel.svelte', () => ({ default: Stub }));
vi.mock('#lib/components/JobsBanner.svelte', () => ({ default: Stub }));

beforeEach(() => {
  // The live feeds' owner is module state: each test starts signed out.
  syncLiveSession(null);
  // And with this server's setup not yet seen done (the splash waits).
  localStorage.removeItem('onscreen_setup_done');
  vi.clearAllMocks();
  mockIsTauri.mockReturnValue(false);
  mockGetUser.mockImplementation(() => ALICE);
  mockRefreshSession.mockReset();
  playbackTransfers.set(null);
  gateStores.capabilities.set(null);
  gateStores.requestQuota.set(undefined);
});

async function renderShell() {
  render(Layout);
  // The shell (and the transfer subscription) come up once setup status resolves.
  return screen.findByRole('link', { name: /Audio/ });
}

const caps = (features: Partial<CapabilitiesResponse['features']>) =>
  ({ features: { requests: false, live_tv: true, dvr: true, ...features } }) as CapabilitiesResponse;
const quota = (can_request: boolean): RequestQuota => ({
  can_request,
  window_days: 7,
  movies: { limit: 0, used: 0, remaining: null },
  tv: { limit: 0, used: 0, remaining: null },
});

describe('layout sidebar', () => {
  it('links the Audio settings page in browsers, not only the desktop app', async () => {
    const link = await renderShell();
    expect(link.getAttribute('href')).toBe('/native/audio');
  });

  // The playlists page had no way in: nothing linked to it.
  it('links Playlists for every user', async () => {
    await renderShell();
    expect(screen.getByRole('link', { name: /Playlists/ }).getAttribute('href')).toBe('/playlists');
  });

  it('links the Watchlist for every user', async () => {
    await renderShell();
    expect(screen.getByRole('link', { name: /Watchlist/ }).getAttribute('href')).toBe('/watchlist');
  });

  // The store-review server: no TMDB key, no tuners, a reviewer that can't
  // request. Neither link may show, nor flash up while things load.
  it('hides Requests and Live TV from a non-admin until the server says they apply', async () => {
    await renderShell();
    expect(screen.queryByRole('link', { name: /Requests/ })).toBeNull();
    expect(screen.queryByRole('link', { name: /Live TV/ })).toBeNull();
    expect(mockLoadQuota).toHaveBeenCalled();

    gateStores.capabilities.set(caps({ requests: false, live_tv_configured: false }));
    gateStores.requestQuota.set(quota(false));
    await tick();
    expect(screen.queryByRole('link', { name: /Requests/ })).toBeNull();
    expect(screen.queryByRole('link', { name: /Live TV/ })).toBeNull();

    // Requests on, but this account may not request: still hidden.
    gateStores.capabilities.set(caps({ requests: true, live_tv_configured: false }));
    await tick();
    expect(screen.queryByRole('link', { name: /Requests/ })).toBeNull();

    gateStores.requestQuota.set(quota(true));
    gateStores.capabilities.set(caps({ requests: true, live_tv_configured: true }));
    await tick();
    expect(screen.getByRole('link', { name: /Requests/ }).getAttribute('href')).toBe('/requests');
    expect(screen.getByRole('link', { name: /Live TV/ }).getAttribute('href')).toBe('/tv/guide');
  });

  it('falls back to live_tv on a server older than live_tv_configured', async () => {
    gateStores.capabilities.set(caps({ live_tv: true }));
    await renderShell();
    expect(screen.getByRole('link', { name: /Live TV/ })).toBeTruthy();
  });

  it('keeps both links for an admin', async () => {
    mockGetUser.mockImplementation(() => ({ ...ALICE, is_admin: true }));
    gateStores.capabilities.set(caps({ requests: false, live_tv_configured: false }));
    await renderShell();
    expect(screen.getByRole('link', { name: /Requests/ })).toBeTruthy();
    expect(screen.getByRole('link', { name: /Live TV/ })).toBeTruthy();
  });
});

describe('"Play on…" receiver', () => {
  it('starts transferred audio at the sent position', async () => {
    const play = vi.spyOn(audio, 'play').mockImplementation(() => {});
    mockItemGet.mockResolvedValue({
      id: 't1', type: 'track', title: 'Song', duration_ms: 240_000, files: [{ id: 'f1' }],
    });
    await renderShell();

    playbackTransfers.set({ itemId: 't1', positionMs: 93_500, targetClientName: 'This Browser' });

    // (The root layout never unsubscribes — it lives as long as the app — so
    // layouts rendered by earlier tests may answer too; every call must agree.)
    await waitFor(() => expect(play).toHaveBeenCalled());
    for (const [queue, index, startMS] of play.mock.calls) {
      expect(queue).toEqual([expect.objectContaining({ id: 't1', fileId: 'f1', title: 'Song' })]);
      expect(index).toBe(0);
      expect(startMS).toBe(93_500);
    }
    expect(mockGoto).not.toHaveBeenCalled();
    play.mockRestore();
  });

  it('opens video on the watch page at the sent position', async () => {
    mockItemGet.mockResolvedValue({ id: 'm1', type: 'movie', title: 'Film', files: [] });
    await renderShell();

    playbackTransfers.set({ itemId: 'm1', positionMs: 61_000, targetClientName: 'This Browser' });

    await waitFor(() => expect(mockGoto).toHaveBeenCalledWith('/watch/m1?at=61000'));
  });

  it('ignores transfers aimed at another device', async () => {
    await renderShell();
    playbackTransfers.set({ itemId: 'm1', positionMs: 5, targetClientName: 'Living Room TV' });
    await new Promise((r) => setTimeout(r, 20));
    expect(mockItemGet).not.toHaveBeenCalled();
  });
});

// SSO/SAML/OIDC callbacks land on "/?<x>_auth=1" with fresh cookies but no
// stored user; the layout learns who signed in through api.refreshSession
// (never a raw fetch — see +layout.svelte).
describe('SSO-callback bootstrap', () => {
  function land(search: string) {
    window.history.replaceState({}, '', '/' + search);
    (page as unknown as Writable<{ url: URL }>).update((p) => ({ ...p, url: new URL('http://localhost/' + search) }));
  }

  afterEach(() => land(''));

  const switchUserButton = () => screen.getByRole('button', { name: 'Switch user' });

  it('refreshes once, registers it for the home gate, and shows whoever it stored', async () => {
    land('?oidc_auth=1&keep=1');
    let stored: UserMeta | null = null;
    mockGetUser.mockImplementation(() => stored);
    mockRefreshSession.mockImplementation(async () => {
      stored = { user_id: 'u2', username: 'carol', is_admin: true };
      return true;
    });

    render(Layout);

    await waitFor(() => expect(switchUserButton().textContent).toContain('carol'));
    expect(screen.getByRole('link', { name: 'Settings' })).toBeTruthy();
    expect(mockRefreshSession).toHaveBeenCalledTimes(1);
    expect(mockTrackAuthBootstrap).toHaveBeenCalledWith(mockRefreshSession.mock.results[0].value);
    expect(initNotifications).toHaveBeenCalledTimes(1);
    expect(startJobsPolling).toHaveBeenCalledTimes(1);
    // Markers stripped (so a reload doesn't bootstrap again); the rest kept.
    expect(window.location.search).toBe('?keep=1');
  });

  it.each([
    ['resolves false', () => mockRefreshSession.mockResolvedValue(false)],
    ['rejects', () => mockRefreshSession.mockRejectedValue(new Error('auth refresh: timed out waiting for another tab'))],
  ])('sets nothing when the refresh %s, and still strips the markers', async (_name, arrange) => {
    land('?saml_auth=1&google_auth=1');
    mockGetUser.mockReturnValue(null);
    arrange();

    render(Layout);

    await waitFor(() => expect(window.location.search).toBe(''));
    expect(mockRefreshSession).toHaveBeenCalledTimes(1);
    expect(switchUserButton().textContent?.trim()).toBe('User');
    expect(screen.queryByRole('link', { name: 'Settings' })).toBeNull();
    expect(initNotifications).not.toHaveBeenCalled();
    expect(startJobsPolling).not.toHaveBeenCalled();
  });

  it('does not refresh on an ordinary load', async () => {
    await renderShell();
    expect(mockRefreshSession).not.toHaveBeenCalled();
    expect(mockTrackAuthBootstrap).not.toHaveBeenCalled();
  });
});

// A browser sign-out queues behind other tabs' session refreshes
// (api.revokeSession) and can take a while.
describe('Sign out', () => {
  it('shows "Signing out…" and ignores repeat clicks until the logout finishes, then goes to /login', async () => {
    let finish!: () => void;
    vi.mocked(authApi.logout).mockImplementationOnce(() => new Promise<void>((resolve) => { finish = resolve; }));
    await renderShell();
    const button = screen.getByRole('button', { name: 'Sign out' }) as HTMLButtonElement;

    // A second click straight after the first. Svelte has disabled the button
    // by then, and the DOM drops a click on a disabled button — that, not the
    // handler's `signingOut` guard, is what ignores it (the guard has its own
    // test below).
    void fireEvent.click(button);
    await fireEvent.click(button);

    expect(button.textContent?.trim()).toBe('Signing out…');
    expect(button.getAttribute('aria-label')).toBe('Signing out…');
    expect(button.disabled).toBe(true);
    expect(authApi.logout).toHaveBeenCalledTimes(1);
    expect(stopNotifications).toHaveBeenCalledTimes(1);
    // Still on the page, still signed in locally, while the logout runs.
    expect(mockGoto).not.toHaveBeenCalled();
    expect(api.setUser).not.toHaveBeenCalled();

    finish();
    await waitFor(() => expect(mockGoto).toHaveBeenCalledWith('/login'));
    expect(api.setUser).toHaveBeenCalledWith(null);
    // Usable again for the next session (the layout outlives the sign-out).
    await waitFor(() => expect(button.disabled).toBe(false));
    expect(button.textContent?.trim()).toBe('Sign out');
  });

  it('a click that gets past the disabled button anyway is ignored while the logout runs', async () => {
    let finish!: () => void;
    vi.mocked(authApi.logout).mockImplementationOnce(() => new Promise<void>((resolve) => { finish = resolve; }));
    await renderShell();
    const button = screen.getByRole('button', { name: 'Sign out' }) as HTMLButtonElement;

    await fireEvent.click(button);
    expect(button.disabled).toBe(true);
    // The attribute stripped behind Svelte's back (devtools, an extension):
    // the click now reaches the handler, and its own guard must hold.
    button.disabled = false;
    await fireEvent.click(button);

    expect(authApi.logout).toHaveBeenCalledTimes(1);
    expect(stopNotifications).toHaveBeenCalledTimes(1);
    expect(mockGoto).not.toHaveBeenCalled();

    finish();
    await waitFor(() => expect(mockGoto).toHaveBeenCalledTimes(1));
  });

  it('a logout that fails still signs out locally and goes to /login', async () => {
    vi.mocked(authApi.logout).mockRejectedValueOnce(new Error('Failed to fetch'));
    await renderShell();

    await fireEvent.click(screen.getByRole('button', { name: 'Sign out' }));

    await waitFor(() => expect(mockGoto).toHaveBeenCalledWith('/login'));
    expect(api.setUser).toHaveBeenCalledWith(null);
    expect(authApi.logout).toHaveBeenCalledTimes(1);
  });

  it('a logout that never settles is given up after 60 s: signs out locally, goes to /login, button usable again', async () => {
    vi.mocked(authApi.logout).mockImplementationOnce(() => new Promise<void>(() => {}));
    await renderShell();
    const button = screen.getByRole('button', { name: 'Sign out' }) as HTMLButtonElement;
    vi.useFakeTimers();
    try {
      await fireEvent.click(button);
      await vi.advanceTimersByTimeAsync(59_000);
      expect(button.disabled).toBe(true);
      expect(api.setUser).not.toHaveBeenCalled();
      expect(mockGoto).not.toHaveBeenCalled();

      await vi.advanceTimersByTimeAsync(1_000);
      expect(api.setUser).toHaveBeenCalledWith(null);
      expect(mockGoto).toHaveBeenCalledWith('/login');
      expect(button.disabled).toBe(false);
      expect(button.textContent?.trim()).toBe('Sign out');
    } finally {
      vi.useRealTimers();
    }
  });
});

// Desktop (Tauri) client: choosing the server, and getting out of a server
// that doesn't work. Before, a bare host was blocked by type="url"
// validation, a saved server that never answered dropped the user on a
// sign-in page with no way back, and nothing linked the server page.
// The box alone can only check a password that was typed on it before, so these
// may have no way back until the main server answers.
describe('on the box at home', () => {
  const button = (name: string) => screen.getByRole('button', { name });
  const question = () => screen.findByRole('alertdialog', { name: "Can't connect to your server" });
  beforeEach(() => atHome.set('Cabin'));
  afterEach(() => atHome.set(null));

  it('asks before signing out while the main server gives no answer, and Cancel is what Enter presses', async () => {
    mockWithoutMain.mockResolvedValue(true);
    await renderShell();
    await fireEvent.click(button('Sign out'));
    expect((await question()).textContent).toContain('you may not be able to sign in here again');
    expect(document.activeElement).toBe(button('Cancel'));
    await fireEvent.click(button('Cancel'));
    await waitFor(() => expect(screen.queryByRole('alertdialog')).toBeNull());
    await fireEvent.click(button('Sign out'));
    await question();
    await fireEvent.keyDown(window, { key: 'Escape' });
    await waitFor(() => expect(screen.queryByRole('alertdialog')).toBeNull());
    expect(authApi.logout).not.toHaveBeenCalled();
    await fireEvent.click(button('Sign out'));
    await question();
    await fireEvent.click(button('Sign out anyway'));
    await waitFor(() => expect(authApi.logout).toHaveBeenCalledTimes(1));
  });

  it('and before a switch to a profile, whose session ends after an hour', async () => {
    mockWithoutMain.mockResolvedValue(true);
    vi.mocked(userApi.listSwitchable).mockResolvedValue([{ id: 'kid', username: 'kid', is_admin: false, has_pin: true }] as never);
    await renderShell();
    const switchTo = async () => {
      await fireEvent.click(button('Switch user'));
      await fireEvent.click(await screen.findByRole('button', { name: /kid/ }));
      await fireEvent.input(screen.getByLabelText('Enter 4-digit PIN'), { target: { value: '1234' } });
      expect((await question()).textContent).toContain('ends after an hour');
    };
    await switchTo();
    await fireEvent.click(button('Cancel'));
    await waitFor(() => expect(screen.queryByRole('alertdialog')).toBeNull());
    expect(userApi.pinSwitch).not.toHaveBeenCalled();
    vi.mocked(userApi.pinSwitch).mockRejectedValue(new Error('no'));
    await switchTo();
    await fireEvent.click(button('Switch anyway'));
    await waitFor(() => expect(userApi.pinSwitch).toHaveBeenCalledWith('kid', '1234'));
  });

  it('asks nothing while the main server answers, nor on the main server', async () => {
    mockWithoutMain.mockResolvedValue(false);
    await renderShell();
    await fireEvent.click(button('Sign out'));
    await waitFor(() => expect(authApi.logout).toHaveBeenCalledTimes(1));
    expect(screen.queryByRole('alertdialog')).toBeNull();
    cleanup();
    atHome.set(null);
    mockWithoutMain.mockClear();
    await renderShell();
    await fireEvent.click(button('Sign out'));
    await waitFor(() => expect(authApi.logout).toHaveBeenCalledTimes(2));
    expect(mockWithoutMain).not.toHaveBeenCalled();
  });
});

describe('desktop server setup', () => {
  // The tray menu's "Change server…" handler the layout registered.
  let trayChangeServer: (() => void) | undefined;
  // The handler for the close button hiding the app to the tray.
  let closedToTray: (() => void) | undefined;

  beforeEach(() => {
    mockIsTauri.mockReturnValue(true);
    trayChangeServer = undefined;
    closedToTray = undefined;
    mockOnOpenServerSettings.mockImplementation(async (h: () => void) => {
      trayChangeServer = h;
      return () => {};
    });
    mockOnCloseToTray.mockImplementation(async (h: () => void) => {
      closedToTray = h;
      return () => {};
    });
    mockPauseVisibleVideos.mockReset();
    mockStartServer.mockResolvedValue(null);
    mockSetServerUrl.mockResolvedValue(undefined);
    mockConnect.mockReset();
  });

  it('first run takes a bare address, tests it, saves what answered and restarts the app', async () => {
    mockConnect.mockResolvedValue({ url: 'http://10.0.0.66:7070', cleartext: true });
    render(Layout);

    expect(await screen.findByRole('heading', { name: 'Connect to your OnScreen server' })).toBeTruthy();
    const field = screen.getByRole('textbox', { name: 'Server address' }) as HTMLInputElement;
    // A text field: type="url" refused "10.0.0.66:7070" before any code ran.
    expect(field.type).toBe('text');
    await fireEvent.input(field, { target: { value: '10.0.0.66:7070' } });
    await fireEvent.click(screen.getByRole('button', { name: 'Connect' }));

    await waitFor(() => expect(mockReloadApp).toHaveBeenCalled());
    expect(mockConnect).toHaveBeenCalledWith('10.0.0.66:7070', expect.anything());
    expect(mockSetServerUrl).toHaveBeenCalledWith('http://10.0.0.66:7070');
  });

  it('first run shows why a server was refused and saves nothing', async () => {
    mockConnect.mockRejectedValue(
      "OnScreen only connects over plain http:// to servers on your local network, and example.com isn't one",
    );
    render(Layout);

    await fireEvent.input(await screen.findByRole('textbox', { name: 'Server address' }), {
      target: { value: 'http://example.com' },
    });
    await fireEvent.click(screen.getByRole('button', { name: 'Connect' }));

    expect(await screen.findByRole('alert')).toHaveTextContent(/only connects over plain http:\/\/ to servers on your local network/);
    expect(mockSetServerUrl).not.toHaveBeenCalled();
    expect(mockReloadApp).not.toHaveBeenCalled();
  });

  it("a saved server that doesn't answer says why, with Try again and Change server", async () => {
    mockStartServer.mockResolvedValue('https://onscreen.example.com');
    vi.mocked(authApi.setupStatus).mockRejectedValueOnce(new TypeError('Failed to fetch'));
    mockConnect.mockRejectedValue(new Error('The OnScreen server at https://onscreen.example.com is running, but … CORS …'));
    render(Layout);

    expect(await screen.findByRole('heading', { name: "Can't connect to your server" })).toBeTruthy();
    expect(screen.getByText(/is running, but … CORS/)).toBeTruthy();
    expect(mockConnect).toHaveBeenCalledWith('https://onscreen.example.com');
    expect(screen.queryByRole('link', { name: /Audio/ })).toBeNull();

    await fireEvent.click(screen.getByRole('button', { name: 'Change server' }));
    const field = screen.getByRole('textbox', { name: 'Server address' }) as HTMLInputElement;
    expect(field.value).toBe('https://onscreen.example.com');
    expect(screen.getByRole('heading', { name: 'Change server' })).toBeTruthy();
  });

  // Rust drops the old server's tokens on a change of server; the user it
  // signed in must go too, or the app reopens as them (admin links and
  // all) against the new server until the first 401.
  it("switching servers from the can't-connect screen forgets the old server's user", async () => {
    mockStartServer.mockResolvedValue('https://old.example.com');
    vi.mocked(authApi.setupStatus).mockRejectedValueOnce(new TypeError('Failed to fetch'));
    mockConnect
      .mockRejectedValueOnce(new Error("Couldn't connect to the server."))
      .mockResolvedValueOnce({ url: 'http://10.0.0.66:7070', cleartext: true });
    render(Layout);

    await fireEvent.click(await screen.findByRole('button', { name: 'Change server' }));
    await fireEvent.input(screen.getByRole('textbox', { name: 'Server address' }), {
      target: { value: '10.0.0.66:7070' },
    });
    await fireEvent.click(screen.getByRole('button', { name: 'Connect' }));

    await waitFor(() => expect(mockReloadApp).toHaveBeenCalled());
    expect(mockSetServerUrl).toHaveBeenCalledWith('http://10.0.0.66:7070');
    expect(api.setUser).toHaveBeenCalledWith(null);
  });

  it("Try again's address, saved unchanged, keeps the signed-in user", async () => {
    mockStartServer.mockResolvedValue('http://10.0.0.66:7070');
    vi.mocked(authApi.setupStatus).mockRejectedValueOnce(new TypeError('Failed to fetch'));
    mockConnect
      .mockRejectedValueOnce(new Error("Couldn't connect to the server."))
      .mockResolvedValueOnce({ url: 'http://10.0.0.66:7070', cleartext: true });
    render(Layout);

    await fireEvent.click(await screen.findByRole('button', { name: 'Change server' }));
    await fireEvent.click(screen.getByRole('button', { name: 'Connect' }));

    await waitFor(() => expect(mockReloadApp).toHaveBeenCalled());
    expect(api.setUser).not.toHaveBeenCalled();
  });

  it('a saved server that answers loads the app, with a Server link in the sidebar', async () => {
    mockStartServer.mockResolvedValue('http://10.0.0.66:7070');
    await renderShell();

    expect(screen.getByRole('link', { name: 'Server' }).getAttribute('href')).toBe('/native/server');
    expect(mockConnect).not.toHaveBeenCalled();
  });

  it("the tray's Change server… opens the server page, or the address field when the server is down", async () => {
    mockStartServer.mockResolvedValue('http://10.0.0.66:7070');
    await renderShell();
    trayChangeServer!();
    expect(mockGoto).toHaveBeenCalledWith('/native/server');
  });

  it("the tray's Change server… on the can't-connect screen shows the address field", async () => {
    mockStartServer.mockResolvedValue('http://10.0.0.66:7070');
    vi.mocked(authApi.setupStatus).mockRejectedValueOnce(new TypeError('Failed to fetch'));
    mockConnect.mockRejectedValue(new Error("Couldn't connect to the server."));
    render(Layout);
    await screen.findByRole('heading', { name: "Can't connect to your server" });

    trayChangeServer!();
    expect(await screen.findByRole('heading', { name: 'Change server' })).toBeTruthy();
    expect(mockGoto).not.toHaveBeenCalled();
  });

  it('starts over after a sign-out when there is a box at home, which may be the only server there', async () => {
    mockStartServer.mockResolvedValue('http://10.0.0.66:7070');
    mockHomeKnown.mockResolvedValueOnce(true);
    await renderShell();
    await fireEvent.click(screen.getByRole('button', { name: 'Sign out' }));
    await waitFor(() => expect(mockReloadApp).toHaveBeenCalled());
    expect(mockGoto).not.toHaveBeenCalled();
  });

  it('asks for nothing as the last user when nobody is signed in on the server that it starts on', async () => {
    // The box at home without internet, or the server screen of TV mode.
    mockStartServer.mockImplementation(async () => {
      mockGetUser.mockImplementation(() => null);
      return 'http://192.168.1.20:7070';
    });
    render(Layout);
    await waitFor(() => expect(authApi.setupStatus).toHaveBeenCalled());
    await new Promise((r) => setTimeout(r, 50));
    expect(mockLoadQuota).not.toHaveBeenCalled(); // its 401 would lead to the sign-in page
  });

  it('asks for the tokens of the server that it talks to', async () => {
    mockStartServer.mockResolvedValue('http://192.168.1.20:7070');
    await renderShell();
    expect(vi.mocked(getStoredTokens)).toHaveBeenCalledWith('http://192.168.1.20:7070');
  });

  it('closing the window to the tray pauses a playing video', async () => {
    mockStartServer.mockResolvedValue('http://10.0.0.66:7070');
    await renderShell();
    expect(mockPauseVisibleVideos).not.toHaveBeenCalled();
    closedToTray!();
    expect(mockPauseVisibleVideos).toHaveBeenCalledTimes(1);
  });

  it('browsers get no Server link', async () => {
    mockIsTauri.mockReturnValue(false);
    await renderShell();
    expect(screen.queryByRole('link', { name: 'Server' })).toBeNull();
  });
});

// A password / LDAP / TOTP sign-in is an in-app goto from /login: the layout
// doesn't remount, so the feeds must start from navigation, not onMount.
describe('live feeds (notifications stream, jobs poll)', () => {
  function navigate(path: string) {
    (page as unknown as Writable<{ url: URL }>).update((p) => ({ ...p, url: new URL('http://localhost' + path) }));
  }
  afterEach(() => navigate('/'));

  it('start on an in-app sign-in, once, and stop on sign-out', async () => {
    let user: UserMeta | null = null;
    mockGetUser.mockImplementation(() => user);
    navigate('/login');
    render(Layout);
    await waitFor(() => expect(authApi.setupStatus).toHaveBeenCalled());
    await tick();
    expect(initNotifications).not.toHaveBeenCalled();

    user = ALICE; // what the login page stores before its goto('/')
    navigate('/');
    await waitFor(() => expect(initNotifications).toHaveBeenCalledTimes(1));
    expect(startJobsPolling).toHaveBeenCalledTimes(1);
    navigate('/search');
    await tick();
    expect(initNotifications).toHaveBeenCalledTimes(1);

    await fireEvent.click(await screen.findByRole('button', { name: 'Sign out' }));
    await waitFor(() => expect(mockGoto).toHaveBeenCalledWith('/login'));
    expect(stopNotifications).toHaveBeenCalledTimes(1);
    expect(stopJobsPolling).toHaveBeenCalledTimes(1);
  });

  it('start once on a load that is already signed in', async () => {
    await renderShell();
    await tick();
    expect(initNotifications).toHaveBeenCalledTimes(1);
    expect(startJobsPolling).toHaveBeenCalledTimes(1);
  });

  it('restart for a different user', async () => {
    let user: UserMeta | null = ALICE;
    mockGetUser.mockImplementation(() => user);
    await renderShell();
    await waitFor(() => expect(initNotifications).toHaveBeenCalledTimes(1));
    user = { user_id: 'u2', username: 'bob', is_admin: false };
    navigate('/history');
    await waitFor(() => expect(initNotifications).toHaveBeenCalledTimes(2));
    expect(stopNotifications).toHaveBeenCalledTimes(1);
  });
});

// Every load used to hold the splash for GET /setup/status before any page
// mounted. Once a load has seen setup done, the next renders at once.
describe('setup status', () => {
  const pending = () => {
    let answer!: (v: { setup_required: boolean }) => void;
    vi.mocked(authApi.setupStatus).mockImplementationOnce(() => new Promise((resolve) => { answer = resolve; }));
    return (v: { setup_required: boolean }) => answer(v);
  };

  it('waits for it on a first load, then remembers setup is done', async () => {
    const answer = pending();
    render(Layout);
    await waitFor(() => expect(authApi.setupStatus).toHaveBeenCalled());
    await tick();
    expect(screen.queryByRole('link', { name: /Audio/ })).toBeNull();
    answer({ setup_required: false });
    expect(await screen.findByRole('link', { name: /Audio/ })).toBeTruthy();
    expect(localStorage.getItem('onscreen_setup_done')).toBe(window.location.origin);
  });

  it('renders at once when setup is known done, still checking in the background', async () => {
    localStorage.setItem('onscreen_setup_done', window.location.origin);
    const answer = pending();
    render(Layout);
    expect(await screen.findByRole('link', { name: /Audio/ })).toBeTruthy();
    expect(authApi.setupStatus).toHaveBeenCalledTimes(1);
    answer({ setup_required: false });
    await tick();
    expect(mockGoto).not.toHaveBeenCalledWith('/setup');
  });

  it('still goes to /setup when the background check says setup is needed', async () => {
    localStorage.setItem('onscreen_setup_done', window.location.origin);
    const answer = pending();
    render(Layout);
    await screen.findByRole('link', { name: /Audio/ });
    answer({ setup_required: true });
    await waitFor(() => expect(mockGoto).toHaveBeenCalledWith('/setup'));
    expect(localStorage.getItem('onscreen_setup_done')).toBeNull();
  });
});
