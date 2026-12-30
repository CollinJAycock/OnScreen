<script lang="ts">
  // Marks a library or title that a linked server shares, and says when that
  // server can't be reached.
  import type { LinkedInfo } from '#lib/api.ts';
  import { i18n } from '#lib/i18n/index.svelte.ts';
  import { linkedFromText } from '#lib/linkedServers.ts';

  let { info }: { info: LinkedInfo } = $props();
  const off = $derived(!info.online || info.state === 'withdrawn');
</script>

<span class={['linked-from', { off }]}>
  <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" width="12" height="12" aria-hidden="true">
    <path d="M10 13a5 5 0 0 0 7.5.5l3-3a5 5 0 0 0-7-7l-1.7 1.7" /><path d="M14 11a5 5 0 0 0-7.5-.5l-3 3a5 5 0 0 0 7 7l1.7-1.7" />
  </svg>
  {linkedFromText(info, $i18n)}
</span>

<style>
  .linked-from { display: inline-flex; align-items: center; gap: 0.35rem; font-size: 0.78rem; color: var(--text-secondary); }
  .linked-from svg { flex: none; }
  .off { color: var(--warning); }
</style>
