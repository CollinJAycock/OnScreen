import { fireEvent, render, screen, waitFor } from '@testing-library/svelte';
import MusicMetadataTools from './MusicMetadataTools.svelte';
import type { ItemDetail } from '#lib/api.ts';

const mockGet = vi.hoisted(() => vi.fn());
const mockEdit = vi.hoisted(() => vi.fn());
const mockEnrich = vi.hoisted(() => vi.fn());
const mockReset = vi.hoisted(() => vi.fn());
const mockToast = vi.hoisted(() => ({ success: vi.fn(), error: vi.fn(), info: vi.fn() }));

vi.mock('#lib/api.ts', () => ({
  itemApi: { get: mockGet, editMetadata: mockEdit, resetPoster: mockReset },
  mediaApi: { enrichItem: mockEnrich },
}));
vi.mock('#lib/stores/toast.ts', () => ({ toast: mockToast }));

const weezer = {
  id: 'a1', library_id: 'lib', type: 'artist', title: 'Weezer', sort_title: 'weezer', genres: ['Rock'],
  view_offset_ms: 0, updated_at: 1000, is_favorite: false, files: [],
} as unknown as ItemDetail;

const refreshButton = () => screen.getByRole('button', { name: /^Refresh/ }) as HTMLButtonElement;

beforeEach(() => {
  vi.clearAllMocks();
  vi.useFakeTimers({ shouldAdvanceTime: true });
  mockEnrich.mockResolvedValue(undefined);
});
afterEach(() => vi.useRealTimers());

describe('MusicMetadataTools', () => {
  it('edits the item, and hands over what the server has saved', async () => {
    const onchange = vi.fn();
    mockGet.mockResolvedValue(weezer);
    mockEdit.mockResolvedValue({
      id: 'a1', title: 'Weezer (US)', sort_title: 'weezer us', summary: null, year: null, genres: ['Rock'], locked_fields: ['title'],
    });
    render(MusicMetadataTools, { item: { ...weezer, summary: 'A band.' }, onchange });
    await fireEvent.click(screen.getByRole('button', { name: 'Edit metadata' }));

    await fireEvent.input(await screen.findByLabelText('Title'), { target: { value: 'Weezer (US)' } });
    await fireEvent.click(screen.getByRole('button', { name: 'Save' }));
    await waitFor(() => expect(onchange).toHaveBeenCalledOnce());
    expect(mockEdit).toHaveBeenCalledWith('a1', { title: 'Weezer (US)' });
    expect(onchange.mock.calls[0][0]).toMatchObject({ id: 'a1', type: 'artist', title: 'Weezer (US)', summary: undefined, locked_fields: ['title'], updated_at: 1000 });
  });

  it('sets another picture, and hands over the item with it', async () => {
    const onchange = vi.fn();
    const fresh = { ...weezer, updated_at: 2000 };
    mockGet.mockResolvedValue(fresh);
    mockReset.mockResolvedValue(undefined);
    render(MusicMetadataTools, { item: weezer, onchange });
    await fireEvent.click(screen.getByRole('button', { name: 'Change picture' }));
    await fireEvent.click(await screen.findByRole('button', { name: 'Use the one from the files' }));
    await waitFor(() => expect(onchange).toHaveBeenCalledExactlyOnceWith(fresh));
    expect(mockReset).toHaveBeenCalledWith('a1');
  });

  it('waits until the item has been looked up again', async () => {
    const onchange = vi.fn();
    const edited = { ...weezer, updated_at: 2000 }; // since the page was loaded
    const fresh = { ...weezer, updated_at: 3000, summary: 'A band.' };
    mockGet.mockResolvedValueOnce(edited).mockResolvedValueOnce(edited).mockResolvedValueOnce(edited).mockResolvedValue(fresh);
    render(MusicMetadataTools, { item: weezer, onchange });

    await fireEvent.click(refreshButton());
    await waitFor(() => expect(mockEnrich).toHaveBeenCalledWith('a1'));
    expect(refreshButton().disabled).toBe(true);
    expect(refreshButton().textContent).toContain('Refreshing');
    await fireEvent.click(refreshButton());
    await vi.advanceTimersByTimeAsync(4000);
    expect(onchange).not.toHaveBeenCalled();
    await vi.advanceTimersByTimeAsync(2000);
    expect(onchange).toHaveBeenCalledExactlyOnceWith(fresh);
    expect(mockToast.success).toHaveBeenCalledWith('Metadata refreshed');
    expect(mockEnrich).toHaveBeenCalledOnce();
    expect(refreshButton().disabled).toBe(false);
  });

  it('waits for more than a minute before it says that there is nothing new', async () => {
    const onchange = vi.fn();
    mockGet.mockResolvedValue(weezer);
    render(MusicMetadataTools, { item: weezer, onchange });
    await fireEvent.click(refreshButton());
    await vi.advanceTimersByTimeAsync(65_000);
    expect(mockToast.info).not.toHaveBeenCalled();
    await vi.advanceTimersByTimeAsync(20_000);
    expect(mockToast.info).toHaveBeenCalledOnce();
    expect(onchange).not.toHaveBeenCalled();
    expect(refreshButton().disabled).toBe(false);
  });

  it('says that the server refused', async () => {
    mockGet.mockResolvedValue(weezer);
    mockEnrich.mockRejectedValue(new Error('no metadata agent'));
    render(MusicMetadataTools, { item: weezer, onchange: vi.fn() });
    await fireEvent.click(refreshButton());
    await waitFor(() => expect(mockToast.error).toHaveBeenCalledWith('no metadata agent'));
    expect(refreshButton().disabled).toBe(false);
  });

  it('forgets an item that is no longer shown', async () => {
    const onchange = vi.fn();
    mockGet.mockImplementation(async (id: string) => ({ ...weezer, id, updated_at: Date.now() }));
    const { rerender, unmount } = render(MusicMetadataTools, { item: weezer, onchange });
    await fireEvent.click(refreshButton());
    await waitFor(() => expect(mockEnrich).toHaveBeenCalled());
    await rerender({ item: { ...weezer, id: 'a2' }, onchange });
    expect(refreshButton().disabled).toBe(false); // for the other artist
    await vi.advanceTimersByTimeAsync(10_000);
    expect(onchange).not.toHaveBeenCalled();

    await fireEvent.click(refreshButton());
    await waitFor(() => expect(mockEnrich).toHaveBeenCalledWith('a2'));
    unmount();
    const asked = mockGet.mock.calls.length;
    await vi.advanceTimersByTimeAsync(10_000);
    expect(mockGet.mock.calls.length).toBe(asked);
    expect(onchange).not.toHaveBeenCalled();
    expect(mockToast.success).not.toHaveBeenCalled();
  });
});
