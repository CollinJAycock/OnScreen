<script lang="ts">
  // Admin dialog that gives an album or an artist another picture: a file, one from the web, or
  // again the one from the music files.
  //
  // Native <dialog> + showModal(), like ItemMetadataEditor. Controlled by the bindable `open`.
  import { onDestroy } from 'svelte';
  import { artworkUrl, itemApi, type ItemDetail } from '#lib/api.ts';
  import { fitCoverImage } from '#lib/coverImage.ts';
  import { toast } from '#lib/stores/toast.ts';
  import { t, i18n } from '#lib/i18n/index.svelte.ts';

  interface Props {
    /** An album or an artist. */
    item: ItemDetail;
    open?: boolean;
    /** Called with the item as it is with the other picture. */
    onchange: (item: ItemDetail) => void;
  }

  let { item, open = $bindable(false), onchange }: Props = $props();

  const uid = Math.random().toString(36).slice(2, 8);

  let dialogEl = $state<HTMLDialogElement>();
  let fileInput = $state<HTMLInputElement>();
  let address = $state('');
  let error = $state('');
  let busy = $state(false);
  let isAlbum = $derived(item.type === 'album');
  let gone = false;
  onDestroy(() => (gone = true));

  $effect(() => {
    const el = dialogEl;
    if (!el || !open) return;
    error = '';
    if (!el.open) {
      if (typeof el.showModal === 'function') el.showModal();
      else el.setAttribute('open', '');
    }
    // The player binds keys on the window.
    const stop = (e: Event) => e.stopPropagation();
    el.addEventListener('keydown', stop);
    return () => el.removeEventListener('keydown', stop);
  });

  function close() {
    open = false;
    if (dialogEl?.open) dialogEl.close();
  }

  async function change(how: (id: string) => Promise<void>) {
    if (busy) return;
    const { id } = item;
    const left = () => gone || item.id !== id;
    busy = true;
    error = '';
    try {
      await how(id);
      const fresh = await itemApi.get(id);
      if (left()) return;
      onchange(fresh);
      toast.success(t(isAlbum ? 'ui.picture.changedAlbum' : 'ui.picture.changedArtist'));
      address = '';
      close();
    } catch (e) {
      if (!left()) error = e instanceof Error && e.message ? e.message : t('ui.picture.failed');
    } finally {
      busy = false;
    }
  }

  function upload(e: Event) {
    const input = e.currentTarget as HTMLInputElement;
    const file = input.files?.[0];
    input.value = ''; // or the same file couldn't be picked again
    if (!file) return;
    void change(async (id) => {
      const picture = await fitCoverImage(file).catch(() => {
        throw new Error(t('ui.picture.unreadable'));
      });
      await itemApi.uploadPoster(id, picture);
    });
  }

  function useAddress(e: SubmitEvent) {
    e.preventDefault();
    if (address) void change((id) => itemApi.applyPoster(id, address));
  }
</script>

<!-- svelte-ignore a11y_no_noninteractive_element_interactions -->
<dialog
  bind:this={dialogEl}
  class="pe-dialog"
  aria-labelledby="pe-heading-{uid}"
  onclose={() => (open = false)}
  onclick={(e) => { if (e.target === dialogEl) close(); }}
>
  {#if open}
    <div class="pe-body" aria-busy={busy}>
      <h2 id="pe-heading-{uid}">{$i18n(isAlbum ? 'ui.picture.titleAlbum' : 'ui.picture.titleArtist')}</h2>
      <p class="pe-subject">{item.title}</p>

      <div class="pe-now">
        {#if item.poster_path}
          <img src={artworkUrl(item.poster_path, item.updated_at, 300)} alt="" />
        {:else}
          <div class="pe-none" aria-hidden="true">♪</div>
        {/if}
        <div class="pe-ways">
          <button type="button" class="pe-primary" disabled={busy} onclick={() => fileInput?.click()}>
            {$i18n('ui.picture.upload')}
          </button>
          <input bind:this={fileInput} type="file" accept="image/*" hidden onchange={upload} />
          <button type="button" class="pe-secondary" disabled={busy} aria-describedby="pe-files-{uid}"
                  onclick={() => change((id) => itemApi.resetPoster(id))}>
            {$i18n('ui.picture.fromFiles')}
          </button>
          <p class="pe-muted" id="pe-files-{uid}">
            {$i18n(isAlbum ? 'ui.picture.fromFilesAlbum' : 'ui.picture.fromFilesArtist')}
          </p>
        </div>
      </div>

      <form onsubmit={useAddress}>
        <label for="pe-address-{uid}">{$i18n('player.poster.pasteHeading')}</label>
        <div class="pe-row">
          <input id="pe-address-{uid}" type="url" placeholder="https://example.com/cover.jpg"
                 aria-describedby="pe-hint-{uid}" bind:value={address} />
          <button type="submit" class="pe-secondary" disabled={busy || !address}>
            {$i18n('player.poster.apply')}
          </button>
        </div>
        <p class="pe-muted" id="pe-hint-{uid}">{$i18n('player.poster.pasteHint')}</p>
      </form>

      {#if error}<p class="pe-error" role="alert">{error}</p>{/if}
      <div class="pe-actions">
        <p class="pe-muted" role="status">{busy ? $i18n('player.poster.applying') : $i18n('ui.picture.intro')}</p>
        <button type="button" class="pe-secondary" onclick={close}>{$i18n('common.close')}</button>
      </div>
    </div>
  {/if}
</dialog>

<style>
  .pe-dialog {
    width: min(480px, calc(100vw - 2rem));
    max-height: calc(100vh - 2rem);
    padding: 0;
    border: 1px solid var(--border);
    border-radius: 10px;
    background: var(--bg-elevated);
    color: var(--text-primary);
    box-shadow: 0 12px 40px var(--shadow);
  }
  .pe-dialog::backdrop {
    background: rgba(0, 0, 0, 0.55);
  }
  .pe-body {
    padding: 1.1rem 1.2rem 1rem;
    display: flex;
    flex-direction: column;
    gap: 0.9rem;
    text-align: left;
  }
  h2 {
    margin: 0;
    font-size: 1.05rem;
    font-weight: 600;
  }
  .pe-subject {
    margin: -0.7rem 0 0;
    font-size: 0.8rem;
    color: var(--text-muted);
  }
  .pe-now {
    display: flex;
    gap: 1rem;
    align-items: flex-start;
  }
  .pe-now img,
  .pe-none {
    width: 120px;
    height: 120px;
    flex: none;
    object-fit: cover;
    border-radius: 7px;
    background: var(--bg-hover); /* the dialog itself has --bg-elevated */
  }
  .pe-none {
    display: grid;
    place-items: center;
    font-size: 2rem;
    color: var(--text-muted);
  }
  .pe-ways {
    display: flex;
    flex-direction: column;
    align-items: flex-start;
    gap: 0.5rem;
    min-width: 0;
  }
  form {
    display: flex;
    flex-direction: column;
    gap: 0.35rem;
  }
  .pe-row {
    display: flex;
    gap: 0.5rem;
  }
  label {
    font-size: 0.8rem;
    font-weight: 600;
    color: var(--text-secondary);
  }
  .pe-row input {
    flex: 1;
    min-width: 0;
    background: var(--input-bg, var(--bg-hover));
    border: 1px solid var(--border-strong);
    border-radius: 7px;
    padding: 0.45rem 0.6rem;
    color: var(--text-primary);
    font: inherit;
    font-size: 0.85rem;
  }
  .pe-row input:focus {
    outline: none;
    border-color: var(--accent);
  }
  .pe-muted {
    margin: 0;
    font-size: 0.75rem;
    color: var(--text-muted);
  }
  .pe-error {
    margin: 0;
    font-size: 0.8rem;
    color: var(--error);
  }
  .pe-actions {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 1rem;
  }
  .pe-primary,
  .pe-secondary {
    flex: none;
    padding: 0.45rem 1rem;
    border-radius: 7px;
    font-size: 0.8rem;
    font-weight: 600;
    cursor: pointer;
    border: 1px solid transparent;
  }
  .pe-secondary {
    background: var(--bg-hover);
    color: var(--text-secondary);
    border-color: var(--border-strong);
  }
  .pe-primary {
    background: var(--accent);
    color: #fff;
  }
  .pe-primary:disabled,
  .pe-secondary:disabled {
    opacity: 0.5;
    cursor: not-allowed;
  }
</style>
