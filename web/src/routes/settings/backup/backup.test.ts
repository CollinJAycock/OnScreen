import { fireEvent, render, screen, waitFor } from '@testing-library/svelte';
import { setLocale } from '#lib/i18n/index.svelte.ts';
import { syncLiveSession } from '#lib/stores/liveSession.ts';
import Page from './+page.svelte';

const toast = vi.hoisted(() => ({ success: vi.fn(), error: vi.fn() }));
const saveBlob = vi.hoisted(() => vi.fn());
const signedIn = vi.hoisted(() => vi.fn());

vi.mock('#lib/api.ts', () => ({ getApiBase: () => '/api/v1', getBearerToken: () => null, jobsApi: { get: signedIn } }));
vi.mock('#lib/stores/toast.ts', () => ({ toast }));
vi.mock('#lib/stores/notifications.ts', () => ({ initNotifications: () => {}, stopNotifications: () => {} }));
vi.mock('#lib/fileDownload.ts', () => ({ saveBlob }));

const fetchMock = vi.fn();

beforeEach(() => {
  vi.clearAllMocks();
  fetchMock.mockReset();
  signedIn.mockResolvedValue({});
  vi.stubGlobal('fetch', fetchMock);
});

afterEach(() => {
  vi.unstubAllGlobals();
});

function json(status: number, body: unknown): Response {
  return new Response(JSON.stringify(body), { status, headers: { 'Content-Type': 'application/json' } });
}

const passwordInputs = () => screen.getAllByPlaceholderText('Your account password') as HTMLInputElement[];

describe('Backup download', () => {
  // A dump holds every password hash, so the server hands one out only for a
  // one-time ticket the password step-up mints.
  it('steps up with the password, then downloads with the one-time ticket', async () => {
    fetchMock
      .mockResolvedValueOnce(json(200, { data: { ticket: 'tkt/1+', expires_at: '2026-12-21T00:01:00Z' } }))
      .mockResolvedValueOnce(
        new Response(new Blob(['PGDMP']), {
          status: 200,
          headers: {
            'Content-Disposition': 'attachment; filename="onscreen-backup-x-v68.dump"',
            'X-OnScreen-Schema-Version': '68',
          },
        }),
      );
    render(Page);
    await fireEvent.input(passwordInputs()[0], { target: { value: 'admin-pw' } });
    await fireEvent.click(screen.getByRole('button', { name: 'Download backup' }));

    await waitFor(() => expect(saveBlob).toHaveBeenCalled());
    const [ticketUrl, ticketInit] = fetchMock.mock.calls[0];
    expect(ticketUrl).toBe('/api/v1/admin/backup/ticket');
    expect(ticketInit.method).toBe('POST');
    expect(JSON.parse(ticketInit.body)).toEqual({ password: 'admin-pw', totp_code: '' });
    expect(fetchMock.mock.calls[1][0]).toBe('/api/v1/admin/backup?ticket=tkt%2F1%2B');
    expect(saveBlob.mock.calls[0][1]).toBe('onscreen-backup-x-v68.dump');
    // The password doesn't linger in the form.
    expect(passwordInputs()[0].value).toBe('');
  });

  it("shows the server's error for a refused step-up and downloads nothing", async () => {
    fetchMock.mockResolvedValueOnce(json(403, { error: { code: 'REAUTH_FAILED', message: 'password (or 2FA code) incorrect' } }));
    render(Page);
    await fireEvent.input(passwordInputs()[0], { target: { value: 'guess' } });
    await fireEvent.click(screen.getByRole('button', { name: 'Download backup' }));

    await waitFor(() => expect(toast.error).toHaveBeenCalledWith('password (or 2FA code) incorrect'));
    expect(fetchMock).toHaveBeenCalledTimes(1);
    expect(saveBlob).not.toHaveBeenCalled();
  });

  it("asks for messages in the language chosen in OnScreen, not the browser's", async () => {
    fetchMock.mockResolvedValueOnce(json(403, { error: { code: 'REAUTH_FAILED', message: 'contraseña incorrecta' } }));
    await setLocale('es');
    render(Page);
    await fireEvent.click(screen.getByRole('button', { name: 'Descargar copia' }));
    await setLocale('en');
    expect(fetchMock.mock.calls[0][1].headers.get('Accept-Language')).toBe('es');
  });
});

describe('Restore', () => {
  async function restore(backup = new File(['PGDMP'], 'x.dump')) {
    render(Page);
    const file = document.querySelector('input[type="file"]') as HTMLInputElement;
    Object.defineProperty(file, 'files', { value: [backup] });
    await fireEvent.change(file);
    await fireEvent.input(screen.getByPlaceholderText('RESTORE'), { target: { value: 'RESTORE' } });
    await fireEvent.input(passwordInputs()[1], { target: { value: 'admin-pw' } });
    await fireEvent.click(screen.getByRole('button', { name: 'Restore from backup' }));
  }

  it("keeps the server's reason on the page when nothing was changed", async () => {
    fetchMock.mockResolvedValueOnce(json(422, { error: { code: 'BACKUP_UNREADABLE', message: 'This file is damaged.' } }));
    await restore();
    expect((await screen.findByRole('alert')).textContent).toBe('This file is damaged.');
    expect(screen.queryByText(/Restore complete/)).toBeNull();
  });

  // The server doesn't stop when the page or a proxy does, so the page can't
  // call it a failure.
  it.each([
    ['the connection breaks', () => Promise.reject(new TypeError('Failed to fetch'))],
    ['a proxy stops waiting', () => Promise.resolve(new Response('<html>504</html>', { status: 504 }))],
    ['a proxy answers with its own sign-in page', () => Promise.resolve(new Response('<html>Sign in</html>'))],
  ])('says that the restore may still be running when %s', async (_, answer) => {
    fetchMock.mockImplementationOnce(answer);
    await restore();
    expect((await screen.findByRole('alert')).textContent).toMatch(/the restore may be going on without this page/);
  });

  // The API client has gone to the sign-in page then.
  it("doesn't send the file for someone who isn't signed in any more", async () => {
    signedIn.mockResolvedValue(undefined);
    await restore();
    await waitFor(() => expect(passwordInputs()[1].value).toBe(''));
    expect(fetchMock).not.toHaveBeenCalled();
    expect(screen.queryByRole('alert')).toBeNull();
  });

  it('sends it although the server fails to answer that question', async () => {
    signedIn.mockRejectedValue(new Error('internal server error'));
    fetchMock.mockResolvedValueOnce(json(200, { data: {} }));
    await restore();
    expect(await screen.findByText(/Restore complete/)).toBeTruthy();
  });

  it("doesn't send more than the server takes", async () => {
    const big = new File(['PGDMP'], 'x.dump');
    Object.defineProperty(big, 'size', { value: 3 * 2 ** 30 });
    await restore(big);
    expect((await screen.findByRole('alert')).textContent).toMatch(/larger than 2 GB/);
    expect(fetchMock).not.toHaveBeenCalled();
  });

  // The desktop app brings this page along, whatever the server's version.
  it("shows an older server's failed restore, which is a 200", async () => {
    fetchMock.mockResolvedValueOnce(json(200, { data: { exit_error: 'exit status 1', stderr: 'could not read from input file' } }));
    await restore();
    expect((await screen.findByRole('alert')).textContent).toMatch(/exit status 1 could not read/);
    expect(screen.queryByText(/Restore complete/)).toBeNull();
  });

  it('says that the migrations after it failed', async () => {
    fetchMock.mockResolvedValueOnce(json(200, { data: { migrated: false, migrate_error: 'division by zero' } }));
    await restore();
    expect(await screen.findByText('division by zero')).toBeTruthy();
    expect(toast.success).not.toHaveBeenCalled();
  });

  // Once the restore is through, the answer may be that nobody is signed in.
  it('stops polling, which could lead away from the result', async () => {
    vi.useFakeTimers();
    syncLiveSession('anna'); // as the layout does
    fetchMock.mockReturnValueOnce(new Promise(() => {}));
    await restore();
    signedIn.mockClear();
    await vi.advanceTimersByTimeAsync(60_000);
    vi.useRealTimers();
    expect(signedIn).not.toHaveBeenCalled();
  });

  it('says so when it is done', async () => {
    fetchMock.mockResolvedValueOnce(json(200, { data: { dump_version: 74, server_version: 75, migrated: true, migrate_error: '' } }));
    await restore();
    expect(await screen.findByText(/Restore complete/)).toBeTruthy();
    expect(screen.queryByRole('alert')).toBeNull();
    expect(passwordInputs()[1].value).toBe('');
  });
});
