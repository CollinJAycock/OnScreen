import { get } from 'svelte/store';
import type { ChildItem, PodcastEpisode } from '#lib/api.ts';
import { i18n, type Translator } from '#lib/i18n/index.svelte.ts';

/**
 * Orders a podcast's episodes newest first: by release date (a subscribed
 * episode's publish date), then by index, then by title descending — which
 * keeps date-stamped file names ("2024-04-01 - Title") of hand-added
 * episodes in publication order too. Undated episodes sort after dated ones.
 */
export function sortPodcastEpisodes(items: ChildItem[]): ChildItem[] {
  return items.slice().sort((a, b) => {
    const ad = a.originally_available_at ?? '';
    const bd = b.originally_available_at ?? '';
    if (ad !== bd) {
      if (!ad) return 1;
      if (!bd) return -1;
      return bd.localeCompare(ad);
    }
    const ai = a.index ?? 0;
    const bi = b.index ?? 0;
    if (ai !== bi) return bi - ai;
    return b.title.localeCompare(a.title);
  });
}

/** What a feed episode's status means to an admin. Pass $i18n from a
 *  template so it follows a language change. */
export function episodeStatusLabel(ep: PodcastEpisode, tx: Translator = get(i18n)): string {
  switch (ep.status) {
    case 'available': return tx('lib.podcasts.notDownloaded');
    case 'downloading': return tx('lib.podcasts.downloading');
    case 'downloaded': return tx('requests.upcoming.downloaded');
    case 'failed': return tx('player.subsearch.downloadFailed');
    case 'removed': return tx('lib.podcasts.deleted');
  }
}

/** Whether the admin can start a download of the episode. */
export function canDownload(ep: PodcastEpisode): boolean {
  return ep.status === 'available' || ep.status === 'failed' || ep.status === 'removed';
}

/** "1.2 GB" / "54 MB" for an enclosure length in bytes; "" when unknown. */
export function formatBytes(n?: number): string {
  if (!n || n <= 0) return '';
  if (n >= 1e9) return `${(n / 1e9).toFixed(1)} GB`;
  if (n >= 1e6) return `${Math.round(n / 1e6)} MB`;
  return `${Math.max(1, Math.round(n / 1e3))} KB`;
}
