// Converted (lower-quality) downloads: shared helpers for the Download menu
// on a title's page and the Downloads list on the Account page.
import { ApiRequestError, filenameFromDisposition, type DownloadJob } from '#lib/api.ts';
import { t } from '#lib/i18n/index.svelte.ts';

/** How often a page polls a job that is still being prepared. */
export const DOWNLOAD_POLL_MS = 2000;

/** queued / running: the server is still preparing the file. */
export function isPreparing(job: Pick<DownloadJob, 'status'>): boolean {
  return job.status === 'queued' || job.status === 'running';
}

/** Whole-percent progress, 0..100. */
export function progressPercent(job: Pick<DownloadJob, 'progress'>): number {
  const p = Number.isFinite(job.progress) ? job.progress : 0;
  return Math.max(0, Math.min(100, Math.floor(p * 100)));
}

/** One-line status for a job. */
export function downloadStatusText(job: Pick<DownloadJob, 'status' | 'progress' | 'error'>): string {
  switch (job.status) {
    case 'queued':
      return t('ui.downloads.status.queued');
    case 'running':
      return t('ui.downloads.status.running', { percent: progressPercent(job) });
    case 'ready':
      return t('ui.downloads.status.ready');
    case 'failed':
      return job.error ? t('ui.downloads.status.failedWith', { error: job.error }) : t('ui.downloads.status.failed');
    case 'expired':
      return t('ui.downloads.status.expired');
    default:
      return job.status;
  }
}

/** "1.4 GB", "730 MB", "12 KB". */
export function formatBytes(n: number | undefined | null): string {
  if (!n || n <= 0) return '';
  const units = ['B', 'KB', 'MB', 'GB', 'TB'];
  let v = n;
  let i = 0;
  while (v >= 1024 && i < units.length - 1) {
    v /= 1024;
    i++;
  }
  return `${v >= 10 || i === 0 ? Math.round(v) : v.toFixed(1)} ${units[i]}`;
}

/** A user-facing message for a failed create / fetch. */
export function downloadErrorMessage(err: unknown): string {
  if (err instanceof ApiRequestError) {
    switch (err.code) {
      case 'QUALITY_ABOVE_LIMIT':
        return t('ui.downloads.err.aboveLimit');
      case 'TOO_MANY_DOWNLOADS':
        return t('ui.downloads.err.tooMany');
      case 'DOWNLOADS_DISABLED':
        return t('ui.downloads.err.disabled');
      case 'NOT_CONVERTIBLE':
        return err.message || t('ui.downloads.err.notConvertible');
    }
    if (err.message) return err.message;
  }
  return err instanceof Error && err.message ? err.message : t('player.subsearch.downloadFailed');
}

/** File-name characters Windows refuses, each swapped for '_'. */
function safeFilename(name: string): string {
  return name.replace(/[\\/:*?"<>|]/g, '_');
}

/** Suggested file name for a converted download, for the desktop app's save
 *  dialog (the server sends the same name in Content-Disposition). Always an
 *  MP4. */
export function convertedFilename(title: string, qualityLabel: string): string {
  return `${safeFilename(title || 'download')} (${qualityLabel}).mp4`;
}

/** Suggested file name for the original file in the desktop app's save
 *  dialog, which opens before anything downloads: the name the server gives
 *  it in Content-Disposition (exposed to the app over CORS), read with a
 *  one-byte ranged GET. Falls back to the title plus the file's container,
 *  which can be wrong: ffprobe calls an MP4 "mov". */
export async function originalFilename(
  url: string,
  title: string,
  container: string | undefined,
  fetchFn: typeof fetch = fetch,
): Promise<string> {
  try {
    const r = await fetchFn(url, { headers: { Range: 'bytes=0-0' } });
    void r.body?.cancel().catch(() => {});
    if (r.ok) {
      const name = filenameFromDisposition(r.headers.get('Content-Disposition'));
      if (name) return safeFilename(name);
    }
  } catch {
    // Unreachable or refused: the fallback below.
  }
  return safeFilename(title || 'download') + (container ? '.' + container.toLowerCase() : '');
}

/** Start a browser download of url (already through assetUrl) with a plain
 *  link click: the server's Content-Disposition makes it a save-as. */
export function startBrowserDownload(url: string): void {
  const a = document.createElement('a');
  a.href = url;
  a.download = '';
  a.rel = 'noopener';
  a.style.display = 'none';
  document.body.appendChild(a);
  a.click();
  a.remove();
}
