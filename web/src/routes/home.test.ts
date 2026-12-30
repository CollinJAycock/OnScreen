import { render, screen, waitFor, fireEvent } from '@testing-library/svelte';
import { trackAuthBootstrap, resetAuthBootstrap } from '#lib/api.ts';
import Page from './+page.svelte';

const mockGoto = vi.hoisted(() => vi.fn());
const mockListLibraries = vi.hoisted(() => vi.fn());
const mockHubGet = vi.hoisted(() => vi.fn());
const mockScan = vi.hoisted(() => vi.fn());
const mockDel = vi.hoisted(() => vi.fn());
const mockGetPreferences = vi.hoisted(() => vi.fn());
const mockSetHubLayout = vi.hoisted(() => vi.fn());
const mockToastSuccess = vi.hoisted(() => vi.fn());
const mockToastError = vi.hoisted(() => vi.fn());
const mockDismissCW = vi.hoisted(() => vi.fn());
const mockMemories = vi.hoisted(() => vi.fn());

vi.mock('$app/navigation', () => ({ goto: mockGoto }));
vi.mock('#lib/api.ts', async (importOriginal) => {
  // The SSO-bootstrap handshake between layout and gate is the real one.
  const { trackAuthBootstrap, waitForAuthBootstrap, resetAuthBootstrap } =
    await importOriginal<typeof import('#lib/api.ts')>();
  return {
    libraryApi: {
      list: mockListLibraries,
      scan: mockScan,
      del: mockDel,
    },
    hubApi: { get: mockHubGet },
    userApi: { getPreferences: mockGetPreferences, setHubLayout: mockSetHubLayout },
    itemApi: { dismissContinueWatching: mockDismissCW },
    memoriesApi: { get: mockMemories },
    assetUrl: (p: string) => p,
    trackAuthBootstrap,
    waitForAuthBootstrap,
    resetAuthBootstrap,
  };
});
vi.mock('#lib/stores/toast.ts', () => ({
  toast: { success: mockToastSuccess, error: mockToastError },
}));

beforeEach(() => {
  vi.clearAllMocks();
  localStorage.clear();
  // Default: user has never customized the hub layout.
  mockGetPreferences.mockResolvedValue({});
});

describe('Home page', () => {
  describe('auth guard', () => {
    it('redirects to /login when not authenticated', () => {
      render(Page);
      expect(mockGoto).toHaveBeenCalledWith('/login');
    });

    // Regression guard: every SSO/SAML/OIDC callback redirects to "/?{x}_auth=1"
    // and the layout's onMount races the page's auth gate to bootstrap
    // localStorage from /api/v1/auth/refresh. If the gate fires synchronously
    // before localStorage is populated, the user gets bounced to /login
    // even though they just successfully signed in upstream.
    it.each([['oidc_auth'], ['saml_auth'], ['google_auth']])(
      'waits for localStorage hydration when ?%s=1 marker is present',
      async (marker) => {
        const url = new URL(window.location.href);
        url.searchParams.set(marker, '1');
        window.history.replaceState({}, '', url.toString());
        try {
          mockListLibraries.mockResolvedValue([]);
          mockHubGet.mockResolvedValue({ continue_watching: [], recently_added: [] });

          render(Page);
          // Simulate the layout's bootstrap landing during the poll window.
          setTimeout(() => {
            localStorage.setItem('onscreen_user', JSON.stringify({ id: '1', username: 'sso-user' }));
          }, 250);

          // Give the home-page poll loop time to detect the hydration.
          await new Promise((r) => setTimeout(r, 600));
          expect(mockGoto).not.toHaveBeenCalledWith('/login');
        } finally {
          url.searchParams.delete(marker);
          window.history.replaceState({}, '', url.pathname);
        }
      },
    );

    it('still redirects when marker present but layout never hydrates', async () => {
      const url = new URL(window.location.href);
      url.searchParams.set('oidc_auth', '1');
      window.history.replaceState({}, '', url.toString());
      try {
        render(Page);
        // Poll window is 30 × 100ms = 3s. Allow generous slack for the
        // happy-dom/vitest scheduler so the assertion isn't flaky.
        await waitFor(() => expect(mockGoto).toHaveBeenCalledWith('/login'), {
          timeout: 5000,
        });
      } finally {
        url.searchParams.delete('oidc_auth');
        window.history.replaceState({}, '', url.pathname);
      }
    }, 7000);

    // The layout registers its bootstrap refresh (trackAuthBootstrap), which
    // can queue behind another tab's refresh for far longer than 3 s.
    describe('with the layout\'s bootstrap refresh registered', () => {
      let url: URL;
      beforeEach(() => {
        vi.useFakeTimers();
        url = new URL(window.location.href);
        url.searchParams.set('oidc_auth', '1');
        window.history.replaceState({}, '', url.toString());
      });
      afterEach(() => {
        vi.useRealTimers();
        resetAuthBootstrap();
        url.searchParams.delete('oidc_auth');
        window.history.replaceState({}, '', url.pathname);
      });

      it('waits for it however long it queues, then loads', async () => {
        mockListLibraries.mockResolvedValue([]);
        mockHubGet.mockResolvedValue({ continue_watching: [], recently_added: [] });
        let finish!: (ok: boolean) => void;
        trackAuthBootstrap(new Promise<boolean>((resolve) => { finish = resolve; }));

        render(Page);
        await vi.advanceTimersByTimeAsync(30_000);
        expect(mockGoto).not.toHaveBeenCalled();

        localStorage.setItem('onscreen_user', JSON.stringify({ id: '1', username: 'sso-user' }));
        finish(true);
        await vi.advanceTimersByTimeAsync(0);

        expect(mockListLibraries).toHaveBeenCalled();
        expect(mockGoto).not.toHaveBeenCalledWith('/login');
      });

      it('goes to /login as soon as it settles without a user', async () => {
        let finish!: (ok: boolean) => void;
        trackAuthBootstrap(new Promise<boolean>((resolve) => { finish = resolve; }));

        render(Page);
        await vi.advanceTimersByTimeAsync(500);
        expect(mockGoto).not.toHaveBeenCalled();

        finish(false);
        await vi.advanceTimersByTimeAsync(0);
        expect(mockGoto).toHaveBeenCalledWith('/login');
      });

      it('gives up after a minute on one that never settles', async () => {
        trackAuthBootstrap(new Promise(() => {}));

        render(Page);
        await vi.advanceTimersByTimeAsync(59_000);
        expect(mockGoto).not.toHaveBeenCalled();
        await vi.advanceTimersByTimeAsync(2_000);
        expect(mockGoto).toHaveBeenCalledWith('/login');
      });
    });
  });

  describe('authenticated', () => {
    beforeEach(() => {
      localStorage.setItem('onscreen_user', JSON.stringify({ id: '1', username: 'admin', is_admin: true }));
    });

    it('shows libraries after loading', async () => {
      mockListLibraries.mockResolvedValue([
        { id: 'lib-1', name: 'Movies', type: 'movie', scan_paths: ['/media/movies'] },
      ]);
      mockHubGet.mockResolvedValue({ continue_watching: [], recently_added: [] });

      render(Page);
      await waitFor(() => {
        expect(screen.getByText('/media/movies')).toBeTruthy();
      });
    });

    it('shows empty state when no libraries', async () => {
      mockListLibraries.mockResolvedValue([]);
      mockHubGet.mockResolvedValue({ continue_watching: [], recently_added: [] });

      render(Page);
      await waitFor(() => {
        expect(screen.getByText('No libraries')).toBeTruthy();
      });
    });

    it('shows continue watching hub', async () => {
      mockListLibraries.mockResolvedValue([]);
      mockHubGet.mockResolvedValue({
        continue_watching: [
          { id: 'item-1', title: 'The Matrix', year: 1999, view_offset_ms: 3600000, duration_ms: 7200000, updated_at: '2026-01-01' },
        ],
        recently_added: [],
      });

      render(Page);
      await waitFor(() => {
        expect(screen.getByText('Continue Watching')).toBeTruthy();
        expect(screen.getByText('The Matrix')).toBeTruthy();
      });
    });

    it('shows per-library "Recently Added" row', async () => {
      mockListLibraries.mockResolvedValue([]);
      mockHubGet.mockResolvedValue({
        continue_watching: [],
        recently_added: [],
        recently_added_by_library: [
          {
            library_id: 'lib-movies',
            library_name: 'Movies',
            library_type: 'movie',
            items: [
              { id: 'item-2', title: 'Inception', year: 2010, updated_at: '2026-01-01' },
            ],
          },
        ],
      });

      render(Page);
      await waitFor(() => {
        expect(screen.getByText(/Recently Added to Movies/)).toBeTruthy();
        expect(screen.getByText('Inception')).toBeTruthy();
      });
    });

    it('shows error banner on load failure', async () => {
      mockListLibraries.mockRejectedValue(new Error('Network error'));
      mockHubGet.mockResolvedValue({ continue_watching: [], recently_added: [] });

      render(Page);
      await waitFor(() => {
        expect(screen.getByText('Network error')).toBeTruthy();
      });
    });

    it('has a link to create new library', async () => {
      mockListLibraries.mockResolvedValue([]);
      mockHubGet.mockResolvedValue({ continue_watching: [], recently_added: [] });

      render(Page);
      await waitFor(() => {
        const links = screen.getAllByText('New Library');
        expect(links.length).toBeGreaterThan(0);
      });
    });

    it('offers it to admins only', async () => {
      localStorage.setItem('onscreen_user', JSON.stringify({ id: '2', username: 'anna', is_admin: false }));
      mockListLibraries.mockResolvedValue([]);
      mockHubGet.mockResolvedValue({ continue_watching: [], recently_added: [] });

      render(Page);
      await waitFor(() => expect(screen.getByText('No libraries')).toBeTruthy());
      expect(screen.queryByText('New Library')).toBeNull();
      expect(screen.queryByText(/Add a library/)).toBeNull();
    });
  });
});

describe('Hub layout customization', () => {
  beforeEach(() => {
    localStorage.setItem('onscreen_user', JSON.stringify({ id: '1', username: 'admin', is_admin: true }));
    mockListLibraries.mockResolvedValue([]);
    mockHubGet.mockResolvedValue({
      continue_watching: [],
      recently_added: [],
      trending: [
        { id: 't1', title: 'Trending Thing', updated_at: '2026-01-01' },
      ],
      recently_added_by_library: [
        { library_id: 'lib-movies', library_name: 'Movies', library_type: 'movie',
          items: [{ id: 'm1', title: 'Inception', updated_at: '2026-01-01' }] },
      ],
    });
  });

  it('hides rows the saved layout disables', async () => {
    mockGetPreferences.mockResolvedValue({
      hub_layout: [{ key: 'trending', enabled: false }],
    });
    render(Page);
    await waitFor(() => expect(screen.getByText(/Recently Added to Movies/)).toBeTruthy());
    expect(screen.queryByText('Trending this week')).toBeNull();
  });

  it('orders rows per the saved layout', async () => {
    mockGetPreferences.mockResolvedValue({
      hub_layout: [
        { key: 'library:lib-movies', enabled: true },
        { key: 'trending', enabled: true },
      ],
    });
    render(Page);
    await waitFor(() => expect(screen.getByText('Trending this week')).toBeTruthy());
    const titles = Array.from(document.querySelectorAll('.hub-title')).map((el) => el.textContent?.trim());
    const libIdx = titles.findIndex((t) => t?.includes('Recently Added to Movies'));
    const trendIdx = titles.findIndex((t) => t?.includes('Trending this week'));
    expect(libIdx).toBeGreaterThanOrEqual(0);
    expect(trendIdx).toBeGreaterThan(libIdx);
  });

  it('saves the edited layout', async () => {
    mockGetPreferences.mockResolvedValue({});
    mockSetHubLayout.mockResolvedValue(undefined);
    render(Page);
    await waitFor(() => expect(screen.getByText('Customize rows')).toBeTruthy());
    await fireEvent.click(screen.getByText('Customize rows'));
    await waitFor(() => expect(screen.getByText('Hub rows')).toBeTruthy());
    await fireEvent.click(screen.getByText('Save'));
    await waitFor(() => expect(mockSetHubLayout).toHaveBeenCalledTimes(1));
    const rows = mockSetHubLayout.mock.calls[0][0];
    expect(rows.map((r: { key: string }) => r.key)).toContain('trending');
    expect(rows.map((r: { key: string }) => r.key)).toContain('library:lib-movies');
  });

  // #49: rows can be dragged into place as well as moved with the arrows.
  it('reorders rows by drag and drop', async () => {
    mockGetPreferences.mockResolvedValue({});
    mockSetHubLayout.mockResolvedValue(undefined);
    render(Page);
    await waitFor(() => expect(screen.getByText('Customize rows')).toBeTruthy());
    await fireEvent.click(screen.getByText('Customize rows'));
    await waitFor(() => expect(screen.getByText('Hub rows')).toBeTruthy());
    const rowKeys = () => Array.from(document.querySelectorAll('.edit-name'))
      .map((el) => el.firstChild?.textContent?.trim() ?? '');
    const before = rowKeys();
    const from = before.indexOf('Recently Added to Movies');
    expect(from).toBeGreaterThan(0);
    const rows = document.querySelectorAll('.edit-row');
    await fireEvent.dragStart(rows[from]);
    await fireEvent.dragOver(rows[0]);
    await fireEvent.drop(rows[0]);
    await fireEvent.dragEnd(rows[from]);
    expect(rowKeys()[0]).toBe('Recently Added to Movies');
    expect(rowKeys().slice(1)).toEqual(before.filter((_, i) => i !== from));
    await fireEvent.click(screen.getByText('Save'));
    await waitFor(() => expect(mockSetHubLayout).toHaveBeenCalledTimes(1));
    expect(mockSetHubLayout.mock.calls[0][0][0].key).toBe('library:lib-movies');
  });

  // A music library's Recently Added row is albums, so its header opens the
  // albums index newest first; other libraries keep their plain sorted link.
  it('links a music library row to its albums, newest first', async () => {
    mockHubGet.mockResolvedValue({
      continue_watching: [],
      recently_added: [],
      recently_added_by_library: [
        { library_id: 'lib-movies', library_name: 'Movies', library_type: 'movie',
          items: [{ id: 'm1', title: 'Inception', updated_at: '2026-01-01' }] },
        { library_id: 'lib-music', library_name: 'Music', library_type: 'music',
          items: [{ id: 'al1', title: 'Revolver', type: 'album', updated_at: '2026-01-01' }] },
      ],
    });
    render(Page);
    const music = await screen.findByRole('link', { name: 'Recently Added to Music' });
    expect(music.getAttribute('href')).toBe('/libraries/lib-music?view=albums&sort=created_at&sort_dir=desc');
    expect(screen.getByRole('link', { name: 'Recently Added to Movies' }).getAttribute('href'))
      .toBe('/libraries/lib-movies?sort=created_at&sort_dir=desc');
  });
});

describe('Libraries section in hub layout', () => {
  beforeEach(() => {
    localStorage.setItem('onscreen_user', JSON.stringify({ id: '1', username: 'admin', is_admin: true }));
    mockListLibraries.mockResolvedValue([
      { id: 'lib-1', name: 'Movies', type: 'movie', scan_paths: ['/media/movies'] },
    ]);
    mockHubGet.mockResolvedValue({
      continue_watching: [],
      recently_added: [],
      trending: [{ id: 't1', title: 'Trending Thing', updated_at: '2026-01-01' }],
    });
  });

  it('pins Libraries above other rows when the layout puts it first', async () => {
    mockGetPreferences.mockResolvedValue({
      hub_layout: [
        { key: 'libraries', enabled: true },
        { key: 'trending', enabled: true },
      ],
    });
    render(Page);
    await waitFor(() => expect(screen.getByText('Trending this week')).toBeTruthy());
    const sections = Array.from(document.querySelectorAll('.hub-section'));
    const libIdx = sections.findIndex((s) => s.querySelector('h1')?.textContent === 'Libraries');
    const trendIdx = sections.findIndex((s) => s.textContent?.includes('Trending this week'));
    expect(libIdx).toBe(0);
    expect(trendIdx).toBeGreaterThan(libIdx);
  });

  it('hides the Libraries grid when disabled', async () => {
    mockGetPreferences.mockResolvedValue({
      hub_layout: [{ key: 'libraries', enabled: false }],
    });
    render(Page);
    await waitFor(() => expect(screen.getByText('Trending this week')).toBeTruthy());
    expect(screen.queryByText('New Library')).toBeNull();
  });
});

describe('Next Up and Plan to Watch rows', () => {
  beforeEach(() => {
    localStorage.setItem('onscreen_user', JSON.stringify({ id: '1', username: 'admin', is_admin: true }));
    mockListLibraries.mockResolvedValue([]);
  });

  it('renders Next Up episode tiles with show title and S·E label, linking to playback', async () => {
    mockHubGet.mockResolvedValue({
      continue_watching: [],
      recently_added: [],
      next_up: [
        { id: 'ep-25', title: 'The Wedding', show_title: 'Friends', type: 'episode',
          season_number: 2, episode_number: 5, show_id: 'show-1', updated_at: 1 },
      ],
    });
    render(Page);
    await waitFor(() => expect(screen.getByText('Next Up')).toBeTruthy());
    expect(screen.getByText('Friends')).toBeTruthy();
    expect(screen.getByText('S2 · E5 — The Wedding')).toBeTruthy();
    const link = screen.getByText('Friends').closest('a');
    expect(link?.getAttribute('href')).toBe('/watch/ep-25');
  });

  it('renders Plan to Watch and hides both rows when empty', async () => {
    mockHubGet.mockResolvedValue({
      continue_watching: [],
      recently_added: [],
      next_up: [],
      plan_to_watch: [{ id: 'm-1', title: 'Dune', type: 'movie', year: 2021, updated_at: 1 }],
    });
    render(Page);
    await waitFor(() => expect(screen.getByText('Plan to Watch')).toBeTruthy());
    expect(screen.getByText('Dune')).toBeTruthy();
    expect(screen.queryByText('Next Up')).toBeNull();
  });

  it('tolerates a hub without the new rows', async () => {
    mockHubGet.mockResolvedValue({ continue_watching: [], recently_added: [] });
    render(Page);
    await waitFor(() => expect(screen.getByText('Customize rows')).toBeTruthy());
    expect(screen.queryByText('Next Up')).toBeNull();
    expect(screen.queryByText('Plan to Watch')).toBeNull();
  });

  it('orders the new rows by the saved layout and lists them in the editor', async () => {
    mockHubGet.mockResolvedValue({
      continue_watching: [],
      recently_added: [],
      trending: [{ id: 't1', title: 'Trending Thing', updated_at: 1 }],
      next_up: [{ id: 'e1', title: 'Ep', show_title: 'Show A', type: 'episode', season_number: 1, episode_number: 2, updated_at: 1 }],
      plan_to_watch: [{ id: 'p1', title: 'Planned', type: 'movie', updated_at: 1 }],
    });
    mockGetPreferences.mockResolvedValue({
      hub_layout: [
        { key: 'plan_to_watch', enabled: true },
        { key: 'trending', enabled: true },
        { key: 'next_up', enabled: false },
      ],
    });
    render(Page);
    await waitFor(() => expect(screen.getByText('Plan to Watch')).toBeTruthy());
    expect(screen.queryByText('Next Up')).toBeNull();
    const titles = Array.from(document.querySelectorAll('.hub-title')).map((el) => el.textContent?.trim());
    expect(titles.indexOf('Plan to Watch')).toBeLessThan(titles.indexOf('Trending this week'));

    await fireEvent.click(screen.getByText('Customize rows'));
    await waitFor(() => expect(screen.getByText('Hub rows')).toBeTruthy());
    const names = Array.from(document.querySelectorAll('.edit-name')).map((el) => el.textContent?.trim() ?? '');
    expect(names.some((n) => n.startsWith('Next Up'))).toBe(true);
    expect(names.some((n) => n.startsWith('Plan to Watch'))).toBe(true);
  });

  it('renders promoted collections as rows linking to the collection, ordered by the layout', async () => {
    mockHubGet.mockResolvedValue({
      continue_watching: [],
      recently_added: [],
      trending: [{ id: 't1', title: 'Trending Thing', updated_at: 1 }],
      collection_rows: [
        { collection_id: 'c-1', name: 'Spooky Season', items: [{ id: 'm-1', title: 'Halloween', type: 'movie', updated_at: 1 }] },
        { collection_id: 'c-2', name: 'Hidden One', items: [{ id: 'm-2', title: 'Nope', type: 'movie', updated_at: 1 }] },
        { collection_id: 'c-3', name: 'Empty One', items: [] },
      ],
    });
    mockGetPreferences.mockResolvedValue({
      hub_layout: [
        { key: 'trending', enabled: true },
        { key: 'collection:c-1', enabled: true },
        { key: 'collection:c-2', enabled: false },
      ],
    });
    render(Page);
    await waitFor(() => expect(screen.getByText('Spooky Season')).toBeTruthy());
    expect(screen.getByText('Spooky Season').closest('a')?.getAttribute('href')).toBe('/collections/c-1');
    expect(screen.getByText('Halloween')).toBeTruthy();
    expect(screen.queryByText('Hidden One')).toBeNull();
    expect(screen.queryByText('Empty One')).toBeNull();
    const titles = Array.from(document.querySelectorAll('.hub-title')).map((el) => el.textContent?.trim());
    expect(titles.indexOf('Trending this week')).toBeLessThan(titles.indexOf('Spooky Season'));

    // The editor lists them, so a user can hide or move them.
    await fireEvent.click(screen.getByText('Customize rows'));
    await waitFor(() => expect(screen.getByText('Hub rows')).toBeTruthy());
    const names = Array.from(document.querySelectorAll('.edit-name')).map((el) => el.textContent?.trim() ?? '');
    expect(names.some((n) => n.startsWith('Spooky Season'))).toBe(true);
    expect(names.some((n) => n.startsWith('Hidden One'))).toBe(true);
  });
});

describe('Continue Watching remove', () => {
  const cw = [
    { id: 'm-1', title: 'The Matrix', type: 'movie', view_offset_ms: 1000, duration_ms: 4000, updated_at: 1 },
    { id: 'm-2', title: 'Heat', type: 'movie', view_offset_ms: 1000, duration_ms: 4000, updated_at: 1 },
  ];

  beforeEach(() => {
    localStorage.setItem('onscreen_user', JSON.stringify({ id: '1', username: 'admin', is_admin: true }));
    mockListLibraries.mockResolvedValue([]);
    mockHubGet.mockResolvedValue({
      continue_watching: cw,
      continue_watching_movies: cw,
      continue_watching_tv: [],
      continue_watching_other: [],
      recently_added: [],
    });
  });

  it('removes the tile at once and calls the API', async () => {
    let resolve: () => void = () => {};
    mockDismissCW.mockReturnValue(new Promise<void>((r) => { resolve = r; }));
    render(Page);
    const btn = await screen.findByRole('button', { name: 'Remove The Matrix from Continue Watching' });
    await fireEvent.click(btn);
    // Gone before the server answers.
    await waitFor(() => expect(screen.queryByText('The Matrix')).toBeNull());
    expect(mockDismissCW).toHaveBeenCalledWith('m-1');
    expect(screen.getByText('Heat')).toBeTruthy();
    resolve();
    await new Promise((r) => setTimeout(r, 0));
    expect(screen.queryByText('The Matrix')).toBeNull();
    expect(mockToastError).not.toHaveBeenCalled();
  });

  it('puts the tile back in place when the call fails', async () => {
    mockDismissCW.mockRejectedValue(new Error('boom'));
    render(Page);
    const btn = await screen.findByRole('button', { name: 'Remove The Matrix from Continue Watching' });
    await fireEvent.click(btn);
    await waitFor(() => expect(mockToastError).toHaveBeenCalledWith('boom'));
    await waitFor(() => expect(screen.getByText('The Matrix')).toBeTruthy());
    const labels = Array.from(document.querySelectorAll('.hub-label')).map((el) => el.textContent);
    expect(labels).toEqual(['The Matrix', 'Heat']);
  });

  it('only continue rows get the remove button', async () => {
    mockHubGet.mockResolvedValue({
      continue_watching: [],
      recently_added: [],
      trending: [{ id: 't1', title: 'Trending Thing', updated_at: 1 }],
    });
    render(Page);
    await waitFor(() => expect(screen.getByText('Trending Thing')).toBeTruthy());
    expect(screen.queryByRole('button', { name: /from Continue Watching/ })).toBeNull();
  });
});

describe('Memories row', () => {
  const photoLib = { id: 'lib-p', name: 'Photos', type: 'photo', scan_paths: ['/p'] };
  const group = {
    kind: 'on_this_day', year: 2023, years_ago: 3, title: '3 years ago today', total: 12,
    cover: { id: 'p-1', library_id: 'lib-p', title: 'IMG 1', poster_path: '2023/IMG_1.jpg', taken_at: '2023-10-14T10:00:00Z', updated_at: '1' },
    items: [],
  };

  beforeEach(() => {
    localStorage.setItem('onscreen_user', JSON.stringify({ id: '1', username: 'u' }));
    mockHubGet.mockResolvedValue({ continue_watching: [], recently_added: [] });
  });

  it('shows memories when the user has a photo library and there are some', async () => {
    mockListLibraries.mockResolvedValue([photoLib]);
    mockMemories.mockResolvedValue({ date: '2026-10-14', groups: [group] });
    render(Page);
    await waitFor(() => expect(screen.getByText('3 years ago today')).toBeTruthy());
    expect(screen.getByText('12 photos')).toBeTruthy();
    const link = screen.getByText('3 years ago today').closest('a');
    expect(link?.getAttribute('href')).toMatch(/^\/photos\/memories\?date=\d{4}-\d{2}-\d{2}#m0$/);
    expect(mockMemories).toHaveBeenCalledWith(expect.stringMatching(/^\d{4}-\d{2}-\d{2}$/));
  });

  it('skips the request without a photo library', async () => {
    mockListLibraries.mockResolvedValue([{ id: 'lib-m', name: 'Movies', type: 'movie', scan_paths: ['/m'] }]);
    render(Page);
    await waitFor(() => expect(screen.getByText('Customize rows')).toBeTruthy());
    expect(mockMemories).not.toHaveBeenCalled();
    expect(screen.queryByText('3 years ago today')).toBeNull();
  });

  it('hides the row when there is nothing to show', async () => {
    mockListLibraries.mockResolvedValue([photoLib]);
    mockMemories.mockResolvedValue({ date: '2026-10-14', groups: [] });
    render(Page);
    await waitFor(() => expect(mockMemories).toHaveBeenCalled());
    expect(screen.queryByRole('link', { name: 'Memories' })).toBeNull();
  });
});

describe('Home hub refresh', () => {
  let visibility: DocumentVisibilityState = 'visible';
  beforeEach(() => {
    vi.useFakeTimers();
    visibility = 'visible';
    Object.defineProperty(document, 'visibilityState', { configurable: true, get: () => visibility });
    localStorage.setItem('onscreen_user', JSON.stringify({ id: '1', username: 'u' }));
    mockListLibraries.mockResolvedValue([]);
    mockMemories.mockResolvedValue({ groups: [] });
  });
  afterEach(() => {
    visibility = 'visible';
    vi.useRealTimers();
  });

  it('polls every 30 s, skipping ticks while the tab is hidden', async () => {
    mockHubGet.mockResolvedValue({ continue_watching: [], recently_added: [] });
    const { unmount } = render(Page);
    await vi.advanceTimersByTimeAsync(0);
    expect(mockHubGet).toHaveBeenCalledTimes(1);
    await vi.advanceTimersByTimeAsync(30_000);
    expect(mockHubGet).toHaveBeenCalledTimes(2);
    visibility = 'hidden';
    await vi.advanceTimersByTimeAsync(90_000);
    expect(mockHubGet).toHaveBeenCalledTimes(2);
    unmount();
  });

  it('starts no poll when the page is left before the hub answers', async () => {
    let answer!: (v: unknown) => void;
    mockHubGet.mockReturnValueOnce(new Promise((resolve) => { answer = resolve; }));
    mockHubGet.mockResolvedValue({ continue_watching: [], recently_added: [] });
    const { unmount } = render(Page);
    await vi.advanceTimersByTimeAsync(0);
    unmount();
    answer({ continue_watching: [], recently_added: [] });
    await vi.advanceTimersByTimeAsync(120_000);
    expect(mockHubGet).toHaveBeenCalledTimes(1);
  });
});
