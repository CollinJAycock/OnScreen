import { fireEvent, render, screen, waitFor } from '@testing-library/svelte';
import Page from './+page.svelte';

const mockGet = vi.hoisted(() => vi.fn());
const mockUpdate = vi.hoisted(() => vi.fn());

vi.mock('#lib/api.ts', () => ({ settingsApi: { get: mockGet, update: mockUpdate } }));
vi.mock('#lib/stores/toast.ts', () => ({ toast: { success: vi.fn(), error: vi.fn() } }));

const settings = (unreadable: string[]) => ({ oidc: { issuer_url: '' }, ldap: { host: '' }, saml: { entity_id: '' }, unreadable });

beforeEach(() => {
  vi.clearAllMocks();
  mockUpdate.mockResolvedValue(undefined);
});

// Three forms on one page, each filled when it was loaded or last saved. The server
// goes by this list to refuse a save from a form that is out of date.
it('says with each save what that form was filled from', async () => {
  mockGet.mockResolvedValueOnce(settings(['ldap', 'oidc', 'smtp'])); // the last one has a page of its own
  render(Page);
  expect(await screen.findByRole('button', { name: 'Remove them' })).toBeTruthy();
  const save = async (name: string) => {
    const n = mockUpdate.mock.calls.length;
    const button = screen.getByRole('button', { name }) as HTMLButtonElement;
    await fireEvent.click(button);
    await waitFor(() => expect(mockUpdate).toHaveBeenCalledTimes(n + 1));
    await waitFor(() => expect(button.disabled).toBe(false));
    return mockUpdate.mock.calls[n][0];
  };
  // What the server can't read changes meanwhile, but only the saved form is filled
  // anew.
  mockGet.mockResolvedValue(settings(['saml']));
  expect(await save('Save LDAP settings')).toMatchObject({ ldap: { host: '' }, unreadable: ['ldap', 'oidc'] });
  expect(await save('Save SAML settings')).toMatchObject({ saml: { entity_id: '' }, unreadable: ['oidc'] });
  mockGet.mockResolvedValue(settings([]));
  expect(await save('Save OIDC settings')).toMatchObject({ oidc: { issuer_url: '' }, unreadable: ['oidc', 'saml'] });

  // A refused save leaves the form and the list as they are.
  mockUpdate.mockRejectedValue(new Error('reload the page'));
  expect((await save('Save SAML settings')).unreadable).toEqual(['saml']);
  expect((await save('Save SAML settings')).unreadable).toEqual(['saml']);
});
