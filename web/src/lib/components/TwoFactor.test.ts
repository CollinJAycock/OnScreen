import { render, screen, fireEvent, waitFor } from '@testing-library/svelte';
import TwoFactor from './TwoFactor.svelte';

const totp = vi.hoisted(() => ({
  status: vi.fn(),
  setup: vi.fn(),
  activate: vi.fn(),
  disable: vi.fn(),
}));
const toast = vi.hoisted(() => ({ success: vi.fn(), error: vi.fn() }));

vi.mock('#lib/api.ts', () => ({ authApi: { totp } }));
vi.mock('#lib/stores/toast.ts', () => ({ toast }));
vi.mock('#lib/fileDownload.ts', () => ({ saveBlob: vi.fn() }));
vi.mock('qrcode', () => ({ default: { toDataURL: vi.fn().mockResolvedValue('data:image/png;base64,') } }));

beforeEach(() => {
  vi.clearAllMocks();
  totp.status.mockResolvedValue({ enabled: false, recovery_codes_remaining: 0 });
});

const enableButton = () => screen.getByRole('button', { name: /enable 2fa/i }) as HTMLButtonElement;

describe('TwoFactor enrolment', () => {
  // The server refuses a setup without the account's current password (a
  // session alone must not be able to enrol its own authenticator), so the
  // form asks for it first.
  it('asks for the current password before setup and sends it', async () => {
    totp.setup.mockResolvedValue({ otpauth_url: 'otpauth://totp/x', secret: 'SECRETKEY' });
    render(TwoFactor);
    const pw = (await screen.findByLabelText('Current password')) as HTMLInputElement;
    expect(pw.type).toBe('password');
    expect(enableButton().disabled).toBe(true);

    await fireEvent.input(pw, { target: { value: 'correct horse' } });
    expect(enableButton().disabled).toBe(false);
    await fireEvent.click(enableButton());

    await waitFor(() => expect(totp.setup).toHaveBeenCalledWith('correct horse'));
    await waitFor(() => expect(screen.getByText('SECRETKEY')).toBeTruthy());
  });

  it("shows the server's error for a wrong password and stays on the form", async () => {
    totp.setup.mockRejectedValue(new Error('password incorrect'));
    render(TwoFactor);
    await fireEvent.input(await screen.findByLabelText('Current password'), { target: { value: 'guess' } });
    await fireEvent.click(enableButton());

    await waitFor(() => expect(screen.getByText('password incorrect')).toBeTruthy());
    expect(screen.getByLabelText('Current password')).toBeTruthy();
  });
});
