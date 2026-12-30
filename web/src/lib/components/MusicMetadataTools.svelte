<script lang="ts">
  // What an admin can do about the metadata of an artist or album: edit it,
  // set another picture, or have it looked up again.
  import { onDestroy } from 'svelte';
  import { itemApi, mediaApi, type ItemDetail } from '#lib/api.ts';
  import ItemMetadataEditor from '#lib/components/ItemMetadataEditor.svelte';
  import PictureEditor from '#lib/components/PictureEditor.svelte';
  import {
    MUSIC_POLL_ATTEMPTS,
    pollForItemChange,
    refreshNoChangeMsg,
    refreshUpdatedMsg,
    updatedSince,
  } from '#lib/itemRefresh.ts';
  import { withSavedMetadata } from '#lib/metadataEdit.ts';
  import { toast } from '#lib/stores/toast.ts';
  import { t, i18n } from '#lib/i18n/index.svelte.ts';

  interface Props {
    item: ItemDetail;
    /** Called with the item as it is after an edit, with another picture, or after a refresh. */
    onchange: (item: ItemDetail) => void;
  }

  let { item, onchange }: Props = $props();

  let editing = $state(false);
  let picturing = $state(false);
  let refreshed = $state<string | null>(null); // the ID of the item that is looked up now
  let busy = $derived(refreshed === item.id);
  let gone = false;
  onDestroy(() => (gone = true));

  async function refresh() {
    const id = item.id;
    refreshed = id;
    const left = () => gone || item.id !== id;
    try {
      // An edit since the page was loaded isn't the answer.
      const before = await itemApi.get(id);
      await mediaApi.enrichItem(id);
      const fresh = await pollForItemChange(() => itemApi.get(id), updatedSince(before.updated_at), {
        attempts: MUSIC_POLL_ATTEMPTS,
        cancelled: left,
      });
      if (left()) return;
      if (fresh) {
        onchange(fresh);
        toast.success(refreshUpdatedMsg());
      } else {
        toast.info(refreshNoChangeMsg(), 8000);
      }
    } catch (e) {
      if (!left()) toast.error(e instanceof Error ? e.message : t('player.refreshFailed'));
    } finally {
      if (refreshed === id) refreshed = null;
    }
  }
</script>

<button type="button" class="tool" onclick={() => (editing = true)}>
  <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" width="14" height="14" aria-hidden="true"><path d="M12 20h9"/><path d="M16.5 3.5a2.121 2.121 0 0 1 3 3L7 19l-4 1 1-4Z"/></svg>
  {$i18n('ui.metadata.title')}
</button>
<button type="button" class="tool" onclick={() => (picturing = true)}>
  <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" width="14" height="14" aria-hidden="true"><rect x="3" y="3" width="18" height="18" rx="2"/><circle cx="8.5" cy="8.5" r="1.5"/><path d="m21 15-5-5L5 21"/></svg>
  {$i18n(item.type === 'album' ? 'ui.picture.titleAlbum' : 'ui.picture.titleArtist')}
</button>
<button type="button" class={['tool', { busy }]} disabled={busy} onclick={refresh} title={$i18n('ui.metadata.refreshMusicTitle')}>
  <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" width="14" height="14" aria-hidden="true"><polyline points="23 4 23 10 17 10"/><polyline points="1 20 1 14 7 14"/><path d="M3.51 9a9 9 0 0 1 14.85-3.36L23 10M1 14l4.64 4.36A9 9 0 0 0 20.49 15"/></svg>
  {busy ? $i18n('player.detail.refreshing') : $i18n('ui.metadata.refresh')}
</button>

<ItemMetadataEditor itemId={item.id} bind:open={editing} onsaved={(saved) => onchange(withSavedMetadata(item, saved))} />
<PictureEditor {item} bind:open={picturing} {onchange} />

<style>
  .tool {
    display: inline-flex;
    align-items: center;
    gap: 0.35rem;
    height: 2rem;
    padding: 0 0.8rem;
    background: var(--input-bg);
    border: 1px solid var(--border-strong);
    border-radius: 999px;
    color: var(--text-secondary);
    font-size: 0.8rem;
    font-weight: 500;
    cursor: pointer;
  }
  .tool:hover:not(:disabled) {
    color: var(--text-primary);
    background: var(--bg-hover);
  }
  .tool:disabled {
    opacity: 0.6;
    cursor: default;
  }
  .busy svg {
    animation: spin 1s linear infinite;
  }
  @keyframes spin {
    to { transform: rotate(360deg); }
  }
  @media (prefers-reduced-motion: reduce) {
    .busy svg { animation: none; }
  }
</style>
