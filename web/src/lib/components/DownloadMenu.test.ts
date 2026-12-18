import { fireEvent, render, screen, waitFor } from '@testing-library/svelte';
import DownloadMenu from './DownloadMenu.svelte';

const mockOptions = vi.hoisted(() => vi.fn());
const mockCreate = vi.hoisted(() => vi.fn());
const mockGet = vi.hoisted(() => vi.fn());
const mockToast = vi.hoisted(() => ({ success: vi.fn(), error: vi.fn() }));
const mockStart = vi.hoisted(() => vi.fn());
const mockIsTauri = vi.hoisted(() => vi.fn(() => false));
const mockNativeDownload = vi.hoisted(() => vi.fn());

vi.mock('#lib/api.ts', async (orig) => ({
  assetUrl: (p: string) => p,
  filenameFromDisposition: (await orig<typeof import('#lib/api.ts')>()).filenameFromDisposition,
  downloadsApi: { options: mockOptions, create: mockCreate, get: mockGet },
  ApiRequestError: class extends Error {
    constructor(message: string, readonly status: number, readonly code: string) {
      super(message);
    }
  },
}));
vi.mock('#lib/stores/toast.ts', () => ({ toast: mockToast }));
vi.mock('#lib/native.ts', () => ({ isTauri: mockIsTauri, nativeDownload: mockNativeDownload }));
vi.mock('#lib/downloads.ts', async (orig) => ({
  ...(await orig<typeof import('#lib/downloads.ts')>()),
  DOWNLOAD_POLL_MS: 5,
  startBrowserDownload: mockStart,
}));

const props = { itemId: 'item-1', title: 'Heat', fileId: 'file-1', streamToken: 'tok', container: 'mkv' };

const qualities = [
  { id: '1080p_8mbps', label: '1080p · 8 Mbps', bitrate_kbps: 8000, max_height: 1080, allowed: false },
  { id: '720p_4mbps', label: '720p · 4 Mbps', bitrate_kbps: 4000, max_height: 720, allowed: true },
];

const job = (over: Record<string, unknown>) => ({
  id: 'job-1', item_id: 'item-1', file_id: 'file-1', title: 'Heat', item_type: 'movie',
  quality: '720p_4mbps', quality_label: '720p · 4 Mbps', status: 'queued', progress: 0,
  created_at: new Date().toISOString(), ...over,
});

beforeEach(() => {
  vi.clearAllMocks();
  mockIsTauri.mockReturnValue(false);
  mockOptions.mockResolvedValue({ file_id: 'file-1', qualities });
});

afterEach(() => {
  vi.unstubAllGlobals();
});

async function openMenu() {
  await fireEvent.click(screen.getByRole('button', { name: /Download/ }));
  await waitFor(() => expect(mockOptions).toHaveBeenCalledWith('item-1', 'file-1'));
}

describe('DownloadMenu', () => {
  it('offers the original and the converted qualities, disabling those above the limit', async () => {
    render(DownloadMenu, props);
    await openMenu();
    const original = screen.getByRole('menuitem', { name: /Original/ }) as HTMLAnchorElement;
    expect(original.getAttribute('href')).toBe('/media/download/file-1?token=tok');
    const hd = await screen.findByRole('menuitem', { name: /1080p · 8 Mbps/ });
    expect((hd as HTMLButtonElement).disabled).toBe(true);
    expect(hd.textContent).toMatch(/above your limit/);
    expect((screen.getByRole('menuitem', { name: /720p · 4 Mbps/ }) as HTMLButtonElement).disabled).toBe(false);
  });

  it('creates a job, follows its progress, then starts the download', async () => {
    mockCreate.mockResolvedValue(job({ status: 'running', progress: 0.25 }));
    mockGet
      .mockResolvedValueOnce(job({ status: 'running', progress: 0.6 }))
      .mockResolvedValueOnce(job({ status: 'ready', progress: 1, file_url: '/api/v1/downloads/job-1/file' }));
    render(DownloadMenu, props);
    await openMenu();
    await fireEvent.click(await screen.findByRole('menuitem', { name: /720p · 4 Mbps/ }));
    expect(mockCreate).toHaveBeenCalledWith('item-1', '720p_4mbps', 'file-1');
    await waitFor(() => expect(mockStart).toHaveBeenCalledWith('/api/v1/downloads/job-1/file'));
    expect(mockGet).toHaveBeenCalledWith('job-1');
    await waitFor(() => expect(screen.getByRole('button', { name: /^\s*Download/ })).toBeTruthy());
  });

  it('starts a ready shared file straight away', async () => {
    mockCreate.mockResolvedValue(job({ status: 'ready', progress: 1, file_url: '/api/v1/downloads/job-1/file' }));
    render(DownloadMenu, props);
    await openMenu();
    await fireEvent.click(await screen.findByRole('menuitem', { name: /720p · 4 Mbps/ }));
    await waitFor(() => expect(mockStart).toHaveBeenCalledTimes(1));
    expect(mockGet).not.toHaveBeenCalled();
  });

  it('reports a failed conversion', async () => {
    mockCreate.mockResolvedValue(job({ status: 'failed', error: 'the file is damaged' }));
    render(DownloadMenu, props);
    await openMenu();
    await fireEvent.click(await screen.findByRole('menuitem', { name: /720p · 4 Mbps/ }));
    await waitFor(() => expect(mockToast.error).toHaveBeenCalledWith(expect.stringMatching(/damaged/)));
    expect(mockStart).not.toHaveBeenCalled();
  });
});

describe('DownloadMenu in the desktop app', () => {
  // The webview's <a download> doesn't open a save dialog, so the app asks
  // where to save first (nativeDownload) and needs the file name up front.
  const serverReply = (disposition: string | null) =>
    vi.fn().mockResolvedValue(
      new Response('x', { status: 206, headers: disposition ? { 'Content-Disposition': disposition } : {} }),
    );

  beforeEach(() => {
    mockIsTauri.mockReturnValue(true);
    mockNativeDownload.mockResolvedValue('C:\Users\me\Downloads\Heat.mp4');
  });

  it("saves the original under the server's file name, not the container's", async () => {
    const fetchSpy = serverReply(`attachment; filename="Heat.mp4"; filename*=UTF-8''Heat.mp4`);
    vi.stubGlobal('fetch', fetchSpy);
    // ffprobe reports an MP4's container as "mov".
    render(DownloadMenu, { ...props, container: 'mov' });
    await openMenu();
    await fireEvent.click(screen.getByRole('menuitem', { name: /Original/ }));

    await waitFor(() => expect(mockNativeDownload).toHaveBeenCalledWith('/media/download/file-1?token=tok', 'Heat.mp4'));
    expect(fetchSpy).toHaveBeenCalledWith('/media/download/file-1?token=tok', { headers: { Range: 'bytes=0-0' } });
    await waitFor(() => expect(mockToast.success).toHaveBeenCalledWith(expect.stringMatching(/Heat\.mp4/)));
  });

  it('falls back to the title and container when the server cannot be asked', async () => {
    vi.stubGlobal('fetch', vi.fn().mockRejectedValue(new TypeError('Failed to fetch')));
    render(DownloadMenu, props);
    await openMenu();
    await fireEvent.click(screen.getByRole('menuitem', { name: /Original/ }));
    await waitFor(() => expect(mockNativeDownload).toHaveBeenCalledWith('/media/download/file-1?token=tok', 'Heat.mkv'));
  });

  it('a cancelled save dialog shows nothing; a failed download says why', async () => {
    vi.stubGlobal('fetch', serverReply(null));
    mockNativeDownload.mockResolvedValueOnce(null).mockRejectedValueOnce(new Error('download HTTP status 403'));
    render(DownloadMenu, props);
    await openMenu();
    await fireEvent.click(screen.getByRole('menuitem', { name: /Original/ }));
    await waitFor(() => expect(mockNativeDownload).toHaveBeenCalledTimes(1));
    expect(mockToast.success).not.toHaveBeenCalled();
    expect(mockToast.error).not.toHaveBeenCalled();

    await openMenu();
    await fireEvent.click(screen.getByRole('menuitem', { name: /Original/ }));
    await waitFor(() => expect(mockToast.error).toHaveBeenCalledWith('download HTTP status 403'));
  });

  it('saves a converted copy as an MP4 named after its quality', async () => {
    mockCreate.mockResolvedValue(job({ status: 'ready', progress: 1, file_url: '/api/v1/downloads/job-1/file' }));
    render(DownloadMenu, props);
    await openMenu();
    await fireEvent.click(await screen.findByRole('menuitem', { name: /720p · 4 Mbps/ }));
    await waitFor(() =>
      expect(mockNativeDownload).toHaveBeenCalledWith('/api/v1/downloads/job-1/file', 'Heat (720p · 4 Mbps).mp4'),
    );
    expect(mockStart).not.toHaveBeenCalled();
  });

  it('a browser leaves the original to the link and asks nothing first', async () => {
    mockIsTauri.mockReturnValue(false);
    const fetchSpy = vi.fn();
    vi.stubGlobal('fetch', fetchSpy);
    render(DownloadMenu, props);
    await openMenu();
    await fireEvent.click(screen.getByRole('menuitem', { name: /Original/ }));
    expect(fetchSpy).not.toHaveBeenCalled();
    expect(mockNativeDownload).not.toHaveBeenCalled();
  });
});
