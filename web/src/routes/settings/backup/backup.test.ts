import { fireEvent, render, screen, waitFor } from '@testing-library/svelte';
import Page from './+page.svelte';

const toast = vi.hoisted(() => ({ success: vi.fn(), error: vi.fn() }));
const saveBlob = vi.hoisted(() => vi.fn());

vi.mock('#lib/api.ts', () => ({ getApiBase: () => '/api/v1', getBearerToken: () => null }));
vi.mock('#lib/stores/toast.ts', () => ({ toast }));
vi.mock('#lib/fileDownload.ts', () => ({ saveBlob }));

const fetchMock = vi.fn();

beforeEach(() => {
  vi.clearAllMocks();
  fetchMock.mockReset();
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
});
