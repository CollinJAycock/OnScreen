<script lang="ts">
  // "Keep at home": pick a title or a playlist for an outpost. On the outpost itself it
  // picks there; on the main server there is one for each outpost that the account looks
  // after. Everybody else only sees, on the outpost, whether a title is there.
  import { myOutpostsApi, outpostApi, type KeptState, type MyOutpost } from '#lib/api.ts';
  import { isOutpost } from '#lib/outpost.ts';
  import { formatBytes } from '#lib/downloads.ts';
  import { toast } from '#lib/stores/toast.ts';
  import { i18n, t } from '#lib/i18n/index.svelte.ts';

  interface Props {
    kind: 'item' | 'playlist';
    id: string;
  }
  let { kind, id }: Props = $props();

  let here = $state<KeptState | null>(null);
  let mine = $state<MyOutpost[]>([]);
  let busy = $state(false);

  async function load(kind: Props['kind'], id: string) {
    here = null;
    mine = [];
    try {
      if (await isOutpost()) {
        if (kind === 'item') here = await outpostApi.title(id);
      } else {
        mine = await myOutpostsApi.list(kind, id);
      }
    } catch {
      // The page works without it.
    }
  }
  $effect(() => {
    void load(kind, id);
  });

  async function change(run: () => Promise<void>) {
    busy = true;
    try {
      await run();
    } catch (e) {
      toast.error(e instanceof Error && e.message ? e.message : t('outpost.pin.failed'));
    } finally {
      busy = false;
    }
  }

  const label = (s: KeptState) =>
    s.kept && s.kept === s.total ? t('outpost.pin.kept') : s.kept ? t('outpost.pin.keptSome', { kept: s.kept, total: s.total }) : s.waiting ? t('outpost.pin.waiting') : '';
</script>

{#snippet pin(on: boolean, name: string, toggle: () => Promise<void>)}
  <button class="pin" class:on aria-pressed={on} disabled={busy} onclick={() => change(toggle)}>
    <svg viewBox="0 0 24 24" fill={on ? 'currentColor' : 'none'} stroke="currentColor" stroke-width="2" stroke-linejoin="round" width="14" height="14" aria-hidden="true"><path d="M3 11.5 12 4l9 7.5V20a1 1 0 0 1-1 1h-5v-6H9v6H4a1 1 0 0 1-1-1z" /></svg>
    {name}
  </button>
{/snippet}

{#if here}
  {#if here.can_pin}
    {@render pin(here.pinned, here.pinned ? $i18n('outpost.pin.on') : here.size ? $i18n('outpost.pin.offSize', { size: formatBytes(here.size) }) : $i18n('outpost.pin.off'), async () => {
      here = await outpostApi.pin(id, !here?.pinned);
    })}
  {/if}
  {#if label(here)}<span class="state">{label(here)}</span>{/if}
{/if}
{#each mine as o (o.id)}
  {@render pin(o.pinned, $i18n(o.pinned ? 'outpost.pin.onAt' : 'outpost.pin.offAt', { name: o.name }), async () => {
    await myOutpostsApi.pin(o.id, kind, id, !o.pinned);
    o.pinned = !o.pinned;
  })}
{/each}

<style>
  .pin {
    display: inline-flex; align-items: center; gap: 0.4rem; padding: 0.5rem 0.9rem; border-radius: 7px; border: 1px solid var(--border-strong);
    background: transparent; color: var(--text-secondary); font-size: 0.82rem; cursor: pointer;
  }
  .pin:hover:not(:disabled) { background: var(--bg-hover); color: var(--text-primary); }
  .pin:disabled { opacity: 0.5; cursor: default; }
  .pin.on { color: var(--accent-ink); border-color: var(--accent); }
  .state { align-self: center; font-size: 0.78rem; color: var(--text-muted); }
</style>
