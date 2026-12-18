import { describe, expect, it, vi } from 'vitest';
import { ApiRequestError } from '#lib/api.ts';
import {
  convertedFilename,
  downloadErrorMessage,
  downloadStatusText,
  formatBytes,
  isPreparing,
  originalFilename,
  progressPercent,
} from './downloads';

describe('downloads helpers', () => {
  it('reads queued and running as preparing', () => {
    expect(isPreparing({ status: 'queued' })).toBe(true);
    expect(isPreparing({ status: 'running' })).toBe(true);
    expect(isPreparing({ status: 'ready' })).toBe(false);
    expect(isPreparing({ status: 'failed' })).toBe(false);
  });

  it('clamps progress to whole percent', () => {
    expect(progressPercent({ progress: 0.426 })).toBe(42);
    expect(progressPercent({ progress: 1.4 })).toBe(100);
    expect(progressPercent({ progress: -1 })).toBe(0);
    expect(progressPercent({ progress: NaN })).toBe(0);
  });

  it('describes each status', () => {
    expect(downloadStatusText({ status: 'queued', progress: 0 })).toBe('Waiting to start');
    expect(downloadStatusText({ status: 'running', progress: 0.5 })).toBe('Preparing · 50%');
    expect(downloadStatusText({ status: 'ready', progress: 1 })).toBe('Ready');
    expect(downloadStatusText({ status: 'failed', progress: 0, error: 'ffmpeg: boom' })).toBe('Failed: ffmpeg: boom');
    expect(downloadStatusText({ status: 'expired', progress: 1 })).toMatch(/^Expired/);
  });

  it('formats sizes', () => {
    expect(formatBytes(0)).toBe('');
    expect(formatBytes(undefined)).toBe('');
    expect(formatBytes(512)).toBe('512 B');
    expect(formatBytes(1536)).toBe('1.5 KB');
    expect(formatBytes(730 * 1024 * 1024)).toBe('730 MB');
    expect(formatBytes(1.4 * 1024 ** 3)).toBe('1.4 GB');
  });

  it('maps server error codes to plain messages', () => {
    expect(downloadErrorMessage(new ApiRequestError('x', 403, 'QUALITY_ABOVE_LIMIT'))).toMatch(/streaming limit/);
    expect(downloadErrorMessage(new ApiRequestError('x', 429, 'TOO_MANY_DOWNLOADS'))).toMatch(/already have downloads/);
    expect(downloadErrorMessage(new ApiRequestError('x', 403, 'DOWNLOADS_DISABLED'))).toMatch(/turned off/);
    expect(downloadErrorMessage(new ApiRequestError('server says no', 500, 'INTERNAL'))).toBe('server says no');
    expect(downloadErrorMessage('weird')).toBe('Download failed');
  });

  it('builds a safe file name', () => {
    expect(convertedFilename('Alien: Covenant', '720p · 4 Mbps')).toBe('Alien_ Covenant (720p · 4 Mbps).mp4');
    expect(convertedFilename('', '480p · 1 Mbps')).toBe('download (480p · 1 Mbps).mp4');
  });
});

describe('originalFilename (the desktop save dialog)', () => {
  const URL_ = 'http://nas:7070/media/download/f1?token=t';
  const reply = (status: number, disposition: string | null) =>
    vi.fn().mockResolvedValue(
      new Response(status === 206 ? 'x' : null, {
        status,
        headers: disposition ? { 'Content-Disposition': disposition } : {},
      }),
    );

  it("uses the server's name, so an MP4 whose container reads mov stays .mp4", async () => {
    const f = reply(206, `attachment; filename="English Direct.mp4"; filename*=UTF-8''English%20Direct.mp4`);
    expect(await originalFilename(URL_, 'English Direct', 'mov', f)).toBe('English Direct.mp4');
    expect(f).toHaveBeenCalledWith(URL_, { headers: { Range: 'bytes=0-0' } });
  });

  it("keeps the UTF-8 name and makes it safe for Windows", async () => {
    const f = reply(206, `attachment; filename="Amelie.mkv"; filename*=UTF-8''Am%C3%A9lie%3A%20Le%20film.mkv`);
    expect(await originalFilename(URL_, 'Amélie', 'matroska', f)).toBe('Amélie_ Le film.mkv');
  });

  it('falls back to title + container when the server gives no name or the request fails', async () => {
    expect(await originalFilename(URL_, 'Alien: Covenant', 'MKV', reply(206, null))).toBe('Alien_ Covenant.mkv');
    expect(await originalFilename(URL_, 'Alien', 'mkv', reply(403, 'attachment; filename="x.mkv"'))).toBe('Alien.mkv');
    const offline = vi.fn().mockRejectedValue(new TypeError('Failed to fetch'));
    expect(await originalFilename(URL_, '', undefined, offline)).toBe('download');
  });
});
