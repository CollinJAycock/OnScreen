import { fireEvent, render, screen, waitFor } from '@testing-library/svelte';
import Page from './+page.svelte';

// The real API client with a fake fetch: what this page got wrong was the form
// of the server's answer.
vi.mock('#lib/stores/toast.ts', () => ({ toast: { success: vi.fn(), error: vi.fn() } }));

const stored = {
  enabled: true, backend: 's3', endpoint: 's3.example', region: '', bucket: 'films', access_key: 'a', secret_key: '****',
  use_ssl: true, media_root: '', path_prefix: '', cdn_base_url: '', path_mappings: { '/mnt/a': '/data/a' },
};
const fetchMock = vi.fn();
const answer = (body: unknown) => new Response(JSON.stringify(body), { status: 200 });
const sentBack = () => JSON.parse(fetchMock.mock.calls.find(([, init]) => init.method === 'PUT')?.[1].body ?? 'null');

beforeEach(() => {
  fetchMock.mockReset();
  vi.stubGlobal('fetch', fetchMock);
});
afterEach(() => vi.unstubAllGlobals());

describe('Settings ▸ Storage', () => {
  it('opens with what is stored, and saving sends that back', async () => {
    fetchMock.mockImplementation(async (_url: string, init: RequestInit) =>
      init.method === 'PUT' ? new Response(null, { status: 204 }) : answer({ data: stored }));
    render(Page);
    expect(await screen.findByDisplayValue('films')).toBeTruthy();
    await fireEvent.click(screen.getByRole('button', { name: 'Save storage settings' }));
    await waitFor(() => expect(sentBack()).toEqual(stored));
  });

  it('starts with its own defaults where nothing is stored', async () => {
    fetchMock.mockImplementation(async (_url: string, init: RequestInit) => (init.method === 'PUT'
      ? new Response(null, { status: 204 })
      : answer({ data: {
        enabled: false, backend: '', endpoint: '', region: '', bucket: '', access_key: '', secret_key: '',
        use_ssl: false, media_root: '', path_prefix: '', cdn_base_url: '', path_mappings: null,
      } })));
    render(Page);
    await fireEvent.click(await screen.findByLabelText(/Enable object storage/));
    expect((screen.getByLabelText('Backend') as HTMLSelectElement).value).toBe('local');
    await fireEvent.click(screen.getByRole('button', { name: 'Save storage settings' }));
    await waitFor(() => expect(sentBack()).toMatchObject({ enabled: true, backend: 'local', use_ssl: true }));
  });

  it('drops the note when a save that ends in an error has replaced the old entry', async () => {
    let unreadable = true;
    fetchMock.mockImplementation(async (_url: string, init: RequestInit) => {
      if (init.method !== 'PUT') return answer({ data: { ...stored, secret_key: '', unreadable } });
      unreadable = false;
      return new Response(JSON.stringify({ error: { code: 'BAD_REQUEST', message: 'saved, but the backend failed' } }), { status: 400 });
    });
    render(Page);
    expect(await screen.findByRole('button', { name: 'Remove them' })).toBeTruthy();
    await fireEvent.click(screen.getByRole('button', { name: 'Save storage settings' }));
    await waitFor(() => expect(screen.queryByRole('button', { name: 'Remove them' })).toBeNull());
  });

  it('shows no form to save when it has no answer to show', async () => {
    fetchMock.mockResolvedValue(answer(stored)); // without "data", as servers before v3.3 sent it
    render(Page);
    expect(await screen.findByText('Failed to load storage settings')).toBeTruthy();
    expect(screen.queryByRole('button')).toBeNull();
  });
});
