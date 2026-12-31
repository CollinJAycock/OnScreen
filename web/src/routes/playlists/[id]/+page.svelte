<script lang="ts">
  import OutpostPin from '#lib/components/OutpostPin.svelte';
  import { onMount } from 'svelte';
  import { page } from '#lib/stores/page.svelte.ts';
  import { goto } from '$app/navigation';
  import { playlistApi, artworkUrl, type Playlist, type PlaylistItem } from '#lib/api.ts';
  import { confirmAction } from '#lib/native.ts';
  import { saveBlob } from '#lib/fileDownload.ts';
  import { itemHref } from '#lib/itemHref.ts';
  import { t, i18n, type Translator } from '#lib/i18n/index.svelte.ts';

  let playlist: Playlist | null = null;
  let items: PlaylistItem[] = [];
  let loading = true;
  let error = '';

  let editing = false;
  let editName = '';
  let editDescription = '';
  let saving = false;

  let reorderPending = false;

  // Export as .m3u8: paths relative to the library root by default (for a
  // player that mounts the library elsewhere), or the server's own paths.
  let exportAbsolute = false;
  let exporting = false;

  async function exportPlaylist() {
    exporting = true;
    error = '';
    try {
      const { blob, filename } = await playlistApi.exportM3U(id, exportAbsolute);
      saveBlob(blob, filename);
    } catch (e: unknown) {
      error = e instanceof Error ? e.message : t('playlist.exportFailed');
    } finally {
      exporting = false;
    }
  }

  $: id = $page.params.id!;

  onMount(async () => {
    if (!localStorage.getItem('onscreen_user')) { goto('/login'); return; }
    await load();
  });

  async function load() {
    loading = true;
    try {
      const list = await playlistApi.list();
      playlist = list.find(p => p.id === id) ?? null;
      if (!playlist) {
        error = t('playlist.notFound');
        return;
      }
      const res = await playlistApi.items(id);
      items = res.items.sort((a, b) => a.position - b.position);
    } catch (e: unknown) {
      error = e instanceof Error ? e.message : t('playlist.failed');
    } finally {
      loading = false;
    }
  }

  function startEdit() {
    if (!playlist) return;
    editName = playlist.name;
    editDescription = playlist.description ?? '';
    editing = true;
  }

  async function saveEdit() {
    if (!playlist || !editName.trim()) return;
    saving = true;
    try {
      playlist = await playlistApi.update(id, editName.trim(), editDescription.trim() || undefined);
      editing = false;
    } catch (e: unknown) {
      error = e instanceof Error ? e.message : t('playlist.failed');
    } finally {
      saving = false;
    }
  }

  async function deletePlaylist() {
    if (!(await confirmAction(t('playlist.deleteConfirm')))) return;
    try {
      await playlistApi.delete(id);
      goto('/playlists');
    } catch (e: unknown) {
      error = e instanceof Error ? e.message : t('playlist.failed');
    }
  }

  async function removeItem(itemId: string) {
    try {
      await playlistApi.removeItem(id, itemId);
      items = items.filter(i => i.id !== itemId);
    } catch (e: unknown) {
      error = e instanceof Error ? e.message : t('playlist.failed');
    }
  }

  async function move(index: number, delta: number) {
    const target = index + delta;
    if (target < 0 || target >= items.length || reorderPending) return;
    const next = items.slice();
    [next[index], next[target]] = [next[target], next[index]];
    items = next;
    await persistOrder();
  }

  async function persistOrder() {
    if (!playlist) return;
    reorderPending = true;
    try {
      await playlistApi.reorder(id, items.map(i => i.id));
    } catch (e: unknown) {
      error = e instanceof Error ? e.message : t('playlist.failed');
      await load();
    } finally {
      reorderPending = false;
    }
  }

  function fmt(ms: number, tx: Translator): string {
    const m = Math.floor(ms / 60000);
    if (m < 60) return tx('playlist.durMin', { min: m });
    const h = Math.floor(m / 60);
    return tx('playlist.durHoursMin', { hours: h, min: m % 60 });
  }
</script>

<svelte:head>
  <title>{playlist?.name ? $i18n('playlist.pageTitle', { name: playlist.name }) : $i18n('playlist.pageTitleDefault')}</title>
</svelte:head>

<div class="page">
  {#if loading}
    <div class="loading">{$i18n('browse.loading')}</div>
  {:else if !playlist}
    <div class="empty"><p>{error || $i18n('playlist.notFoundDot')}</p></div>
  {:else}
    <div class="header">
      <button class="back" on:click={() => goto('/playlists')} aria-label={$i18n('common.back')}>&larr;</button>
      {#if editing}
        <form class="edit-form" on:submit|preventDefault={saveEdit}>
          <input bind:value={editName} placeholder={$i18n('playlist.namePlaceholder')} autofocus />
          <input bind:value={editDescription} placeholder={$i18n('playlist.descPlaceholder')} />
          <button type="submit" class="btn-save" disabled={saving || !editName.trim()}>{$i18n('browse.save')}</button>
          <button type="button" class="btn-cancel" on:click={() => (editing = false)}>{$i18n('browse.cancel')}</button>
        </form>
      {:else}
        <div class="title-block">
          <h1>{playlist.name}</h1>
          {#if playlist.description}<p class="description">{playlist.description}</p>{/if}
        </div>
        <button class="btn-edit" on:click={startEdit}>{$i18n('browse.edit')}</button>
        <button class="btn-edit" on:click={exportPlaylist} disabled={exporting}
          title={$i18n('playlist.exportTitle')}>
          {exporting ? $i18n('playlist.exporting') : $i18n('playlist.export')}
        </button>
        <label class="abs-toggle" title={$i18n('playlist.absTitle')}>
          <input type="checkbox" bind:checked={exportAbsolute} />
          {$i18n('playlist.fullPaths')}
        </label>
        <OutpostPin kind="playlist" {id} />
        <button class="btn-delete" on:click={deletePlaylist}>{$i18n('browse.delete')}</button>
      {/if}
      <span class="count">{$i18n.n('browse.items', items.length)}</span>
    </div>

    {#if error}<div class="error-bar">{error}</div>{/if}

    {#if items.length === 0}
      <div class="empty">
        <p>{$i18n('playlist.empty')}</p>
        <p class="empty-sub">{$i18n('playlist.emptySub')}</p>
      </div>
    {:else}
      <ol class="list">
        {#each items as item, i (item.id)}
          <li class="row">
            <div class="reorder">
              <button
                class="arrow"
                title={$i18n('playlist.moveUp')}
                aria-label={$i18n('playlist.moveUp')}
                disabled={i === 0 || reorderPending}
                on:click={() => move(i, -1)}
              >&uarr;</button>
              <button
                class="arrow"
                title={$i18n('playlist.moveDown')}
                aria-label={$i18n('playlist.moveDown')}
                disabled={i === items.length - 1 || reorderPending}
                on:click={() => move(i, 1)}
              >&darr;</button>
            </div>

            <a class="card" href={itemHref(item.type, item.id)}>
              {#if item.poster_path}
                <img
                  class="poster"
                  src={artworkUrl(item.poster_path, item.updated_at, 150)}
                  alt={item.title}
                  loading="lazy"
                />
              {:else}
                <div class="poster placeholder">
                  <span>{item.type === 'movie' ? '🎬' : '📺'}</span>
                </div>
              {/if}
              <div class="meta">
                <div class="row-title">{item.title}</div>
                <div class="sub">
                  {#if item.year}{item.year}{/if}
                  {#if item.rating}<span class="dot">·</span>{item.rating.toFixed(1)}{/if}
                  {#if item.duration_ms}<span class="dot">·</span>{fmt(item.duration_ms, $i18n)}{/if}
                </div>
              </div>
            </a>

            <button class="remove" title={$i18n('browse.remove')} aria-label={$i18n('browse.remove')} on:click={() => removeItem(item.id)}>×</button>
          </li>
        {/each}
      </ol>
    {/if}
  {/if}
</div>

<style>
  .page { padding: 2.5rem; max-width: 900px; margin: 0 auto; }
  .header { display: flex; align-items: center; gap: 0.75rem; margin-bottom: 2rem; flex-wrap: wrap; }
  .back { background: none; border: none; color: var(--text-muted); font-size: 1.2rem; cursor: pointer; padding: 0; }
  .back:hover { color: var(--text-primary); }
  .title-block { display: flex; flex-direction: column; gap: 0.2rem; }
  h1 { font-size: 1.4rem; font-weight: 800; color: var(--text-primary); margin: 0; }
  .description { font-size: 0.82rem; color: var(--text-muted); margin: 0; }
  .count { font-size: 0.78rem; color: var(--text-muted); margin-left: auto; }

  .btn-edit, .btn-delete {
    padding: 0.3rem 0.65rem;
    background: var(--bg-hover);
    border: 1px solid var(--border-strong);
    border-radius: 6px;
    color: var(--text-muted);
    font-size: 0.72rem;
    cursor: pointer;
  }
  .btn-edit:hover { color: var(--text-secondary); }
  .btn-edit:disabled { opacity: 0.5; cursor: default; }
  .abs-toggle {
    display: inline-flex; align-items: center; gap: 0.3rem;
    font-size: 0.72rem; color: var(--text-muted); cursor: pointer;
  }
  .abs-toggle input { width: auto; margin: 0; }
  .btn-delete:hover { color: var(--error); border-color: rgba(248,113,113,0.3); }

  .edit-form { display: flex; gap: 0.5rem; align-items: center; flex: 1; flex-wrap: wrap; }
  .edit-form input {
    background: var(--bg-hover);
    border: 1px solid var(--border-strong);
    border-radius: 7px;
    padding: 0.42rem 0.75rem;
    color: var(--text-primary);
    font-size: 0.85rem;
    flex: 1;
    min-width: 140px;
  }
  .edit-form input:focus { outline: none; border-color: var(--accent); }
  .btn-save {
    padding: 0.35rem 0.7rem; background: var(--accent); border: none; border-radius: 6px;
    color: #fff; font-size: 0.75rem; font-weight: 600; cursor: pointer;
  }
  .btn-save:disabled { opacity: 0.5; cursor: not-allowed; }
  .btn-cancel {
    padding: 0.35rem 0.7rem; background: var(--bg-hover); border: 1px solid var(--border-strong); border-radius: 6px;
    color: var(--text-muted); font-size: 0.75rem; cursor: pointer;
  }

  .list { list-style: none; margin: 0; padding: 0; display: flex; flex-direction: column; gap: 0.6rem; }

  .row {
    display: grid;
    grid-template-columns: auto 1fr auto;
    align-items: center;
    gap: 0.8rem;
    background: var(--input-bg);
    border: 1px solid var(--border);
    border-radius: 10px;
    padding: 0.6rem;
  }
  .row:hover { border-color: rgba(124,106,247,0.3); }

  .reorder { display: flex; flex-direction: column; gap: 0.15rem; }
  .arrow {
    width: 1.8rem; height: 1.4rem;
    background: var(--bg-hover);
    border: 1px solid var(--border-strong);
    border-radius: 5px;
    color: var(--text-muted);
    font-size: 0.75rem;
    cursor: pointer;
    padding: 0;
    display: flex; align-items: center; justify-content: center;
  }
  .arrow:hover:not(:disabled) { color: var(--text-primary); border-color: var(--accent); }
  .arrow:disabled { opacity: 0.3; cursor: not-allowed; }

  .card {
    display: grid;
    grid-template-columns: 60px 1fr;
    align-items: center;
    gap: 0.75rem;
    text-decoration: none;
    color: inherit;
    min-width: 0;
  }
  .poster { width: 60px; height: 90px; object-fit: cover; border-radius: 6px; display: block; }
  .poster.placeholder {
    display: flex; align-items: center; justify-content: center;
    background: var(--bg-subtle);
    font-size: 1.5rem;
  }
  .meta { min-width: 0; }
  .row-title { font-size: 0.88rem; font-weight: 600; color: var(--text-primary); white-space: nowrap; overflow: hidden; text-overflow: ellipsis; }
  .sub { font-size: 0.72rem; color: var(--text-muted); margin-top: 0.2rem; }
  .dot { margin: 0 0.25rem; }

  .remove {
    width: 1.8rem; height: 1.8rem;
    background: var(--bg-hover);
    border: 1px solid var(--border-strong);
    border-radius: 5px;
    color: var(--text-muted);
    font-size: 1rem;
    cursor: pointer;
    display: flex; align-items: center; justify-content: center;
  }
  .remove:hover { color: var(--error); border-color: rgba(248,113,113,0.3); }

  .error-bar {
    background: var(--error-bg); border: 1px solid var(--error-bg); color: var(--error);
    padding: 0.6rem 0.9rem; border-radius: 8px; font-size: 0.8rem; margin-bottom: 1.5rem;
  }
  .loading { color: var(--text-muted); font-size: 0.85rem; }
  .empty { text-align: center; padding: 4rem 2rem; color: var(--text-muted); }
  .empty-sub { font-size: 0.8rem; color: var(--text-muted); margin-top: 0.5rem; }
</style>
