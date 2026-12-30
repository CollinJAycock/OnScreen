import { fireEvent, render, screen, waitFor } from '@testing-library/svelte';
import PictureEditor from './PictureEditor.svelte';
import type { ItemDetail } from '#lib/api.ts';

const items = vi.hoisted(() => ({ get: vi.fn(), applyPoster: vi.fn(), uploadPoster: vi.fn(), resetPoster: vi.fn() }));
const mockFit = vi.hoisted(() => vi.fn());
const mockToast = vi.hoisted(() => ({ success: vi.fn(), error: vi.fn(), info: vi.fn() }));

vi.mock('#lib/api.ts', async (original) => ({
  artworkUrl: (await original<typeof import('#lib/api.ts')>()).artworkUrl,
  itemApi: items,
}));
vi.mock('#lib/coverImage.ts', () => ({ fitCoverImage: mockFit }));
vi.mock('#lib/stores/toast.ts', () => ({ toast: mockToast }));

const album = {
  id: 'a1', library_id: 'lib', type: 'album', title: 'Blue Moves', poster_path: 'Elton John/Blue Moves/a1-poster.jpg',
  updated_at: 1000, genres: [], files: [],
} as unknown as ItemDetail;
const artist = { ...album, id: 'b1', type: 'artist', title: 'Elton John', poster_path: undefined } as ItemDetail;
const fresh = { ...album, updated_at: 2000 };

const button = (name: RegExp | string) => screen.getByRole('button', { name }) as HTMLButtonElement;
const address = () => screen.getByLabelText(/paste a direct image URL/) as HTMLInputElement;
const picker = () => document.querySelector('input[type=file]') as HTMLInputElement;

async function pick(file: File) {
  Object.defineProperty(picker(), 'files', { value: [file], configurable: true });
  await fireEvent.change(picker());
}

function show(item = album) {
  const onchange = vi.fn();
  return { onchange, ...render(PictureEditor, { item, open: true, onchange }) };
}

beforeEach(() => {
  vi.clearAllMocks();
  items.get.mockResolvedValue(fresh);
  for (const call of [items.applyPoster, items.uploadPoster, items.resetPoster]) call.mockResolvedValue(undefined);
});

describe('PictureEditor', () => {
  it('uploads a file, made smaller, and hands over the item with the new picture', async () => {
    const { onchange } = show();
    const file = new File(['a big photo'], 'cover.png', { type: 'image/png' });
    const small = new Blob(['a small one'], { type: 'image/jpeg' });
    mockFit.mockResolvedValue(small);
    await pick(file);
    await waitFor(() => expect(onchange).toHaveBeenCalledExactlyOnceWith(fresh));
    expect(mockFit).toHaveBeenCalledExactlyOnceWith(file);
    expect(items.uploadPoster).toHaveBeenCalledExactlyOnceWith('a1', small);
    expect(mockToast.success).toHaveBeenCalledWith('Cover changed');
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull());
  });

  it('takes the address of a picture', async () => {
    const { onchange } = show();
    expect(button('Apply').disabled).toBe(true);
    await fireEvent.input(address(), { target: { value: ' https://pictures.test/1.jpg ' } });
    await fireEvent.click(button('Apply'));
    await waitFor(() => expect(onchange).toHaveBeenCalledExactlyOnceWith(fresh));
    expect(items.applyPoster).toHaveBeenCalledExactlyOnceWith('a1', 'https://pictures.test/1.jpg');
  });

  it('goes back to the picture in the files', async () => {
    const { onchange } = show();
    await fireEvent.click(button('Use the one from the files'));
    await waitFor(() => expect(onchange).toHaveBeenCalledExactlyOnceWith(fresh));
    expect(items.resetPoster).toHaveBeenCalledExactlyOnceWith('a1');
  });

  it('says what went wrong, and stays for another try', async () => {
    const { onchange } = show();
    items.resetPoster.mockRejectedValue(new Error('There is no picture in the songs.'));
    await fireEvent.click(button('Use the one from the files'));
    expect((await screen.findByRole('alert')).textContent).toBe('There is no picture in the songs.');
    expect(onchange).not.toHaveBeenCalled();
    expect(items.get).not.toHaveBeenCalled();

    await fireEvent.input(address(), { target: { value: 'https://pictures.test/1.jpg' } });
    await fireEvent.click(button('Apply'));
    await waitFor(() => expect(onchange).toHaveBeenCalledOnce());
  });

  it("doesn't send a file that is no picture", async () => {
    show();
    mockFit.mockRejectedValue(new DOMException('The source image could not be decoded.'));
    await pick(new File(['text'], 'notes.txt'));
    expect((await screen.findByRole('alert')).textContent).toBe("This file can't be read as a picture.");
    expect(items.uploadPoster).not.toHaveBeenCalled();
  });

  it('does one thing at a time', async () => {
    const { onchange } = show();
    let loaded = () => {};
    items.applyPoster.mockReturnValue(new Promise<void>((resolve) => (loaded = resolve)));
    await fireEvent.input(address(), { target: { value: 'https://pictures.test/slow.jpg' } });
    await fireEvent.click(button('Apply'));
    expect(screen.getByRole('status').textContent).toBe('Applying…');
    for (const name of ['Apply', 'Upload a picture', 'Use the one from the files']) expect(button(name).disabled).toBe(true);
    await fireEvent.submit(address().form!);
    expect(items.applyPoster).toHaveBeenCalledOnce();
    loaded();
    await waitFor(() => expect(onchange).toHaveBeenCalledOnce());
  });

  it('forgets an item that is no longer shown', async () => {
    let done = () => {};
    items.resetPoster.mockReturnValue(new Promise<void>((resolve) => (done = resolve)));
    const { onchange, unmount } = show();
    await fireEvent.click(button('Use the one from the files'));
    unmount();
    done();
    await waitFor(() => expect(items.get).toHaveBeenCalled());
    await Promise.resolve();
    expect(onchange).not.toHaveBeenCalled();
    expect(mockToast.success).not.toHaveBeenCalled();
  });

  it('shows the present picture, and says where the files have theirs', () => {
    const { unmount } = show();
    expect(screen.getByRole('dialog', { name: 'Change cover' })).toBeTruthy();
    expect(document.querySelector('dialog img')!.getAttribute('src')).toContain('/artwork/Elton%20John/Blue%20Moves/a1-poster.jpg?v=1000&w=300');
    expect(screen.getByText(/cover\.jpg/)).toBeTruthy();
    unmount();

    show(artist);
    expect(screen.getByRole('dialog', { name: 'Change picture' })).toBeTruthy();
    expect(document.querySelector('dialog img')).toBeNull();
    expect(screen.getByText(/artist\.jpg/)).toBeTruthy();
  });
});
