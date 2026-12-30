import { describe, it, expect, vi, afterEach } from 'vitest';
import { itemApi } from './api';

describe('itemApi pictures', () => {
  afterEach(() => vi.unstubAllGlobals());

  function mockFetch(status: number, body?: unknown) {
    const fetch = vi.fn().mockResolvedValue({ ok: status < 300, status, json: () => Promise.resolve(body) });
    vi.stubGlobal('fetch', fetch);
    return fetch;
  }

  it('sends a file as it is, with its type', async () => {
    const fetch = mockFetch(204);
    const picture = new Blob(['a picture'], { type: 'image/jpeg' });
    await itemApi.uploadPoster('a1', picture);
    const [url, init] = fetch.mock.calls[0];
    expect(url).toBe('/api/v1/items/a1/poster');
    expect(init.method).toBe('POST');
    expect(init.body).toBe(picture);
    expect(init.headers['Content-Type']).toBe('image/jpeg');
  });

  it('asks for the picture in the files, and passes on that there is none', async () => {
    let fetch = mockFetch(204);
    await itemApi.resetPoster('a1');
    expect(fetch).toHaveBeenCalledWith('/api/v1/items/a1/poster', expect.objectContaining({ method: 'DELETE' }));
    fetch = mockFetch(409, { error: { code: 'NO_PICTURE_IN_FILES', message: 'There is no picture in the songs.' } });
    await expect(itemApi.resetPoster('a1')).rejects.toMatchObject({ status: 409, message: 'There is no picture in the songs.' });
  });
});
