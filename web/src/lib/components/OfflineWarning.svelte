<script lang="ts">
  // On the box at home, while the main server gives no answer: what may not
  // come back once it is done (lib/home.ts, withoutMain). Whoever presses Enter,
  // Escape or beside it hasn't agreed.
  import { i18n } from '#lib/i18n/index.svelte.ts';

  interface Props {
    text: string;
    /** What the button that goes on says. */
    action: string;
    onanswer: (goOn: boolean) => void;
  }
  let { text, action, onanswer }: Props = $props();

  let cancel = $state<HTMLButtonElement>();
  $effect(() => cancel?.focus());
</script>

<svelte:window onkeydown={(e) => e.key === 'Escape' && onanswer(false)} />

<!-- svelte-ignore a11y_click_events_have_key_events -- Escape does the same -->
<!-- svelte-ignore a11y_no_static_element_interactions -- a click beside the dialog closes it -->
<div class="backdrop" onclick={(e) => e.target === e.currentTarget && onanswer(false)}>
  <div class="panel" role="alertdialog" aria-modal="true" aria-labelledby="offline-title" aria-describedby="offline-text">
    <h2 id="offline-title">{$i18n('server.cantConnect')}</h2>
    <p id="offline-text">{text}</p>
    <div class="row">
      <button type="button" class="go-on" onclick={() => onanswer(true)}>{action}</button>
      <button type="button" class="cancel" bind:this={cancel} onclick={() => onanswer(false)}>{$i18n('player.cancel')}</button>
    </div>
  </div>
</div>

<style>
  .backdrop {
    position: fixed; inset: 0; z-index: 1100;
    display: flex; align-items: center; justify-content: center;
    background: rgba(0, 0, 0, 0.6);
  }
  .panel {
    width: min(420px, calc(100vw - 2rem)); padding: 1.1rem 1.25rem;
    background: var(--bg-elevated); color: var(--text-primary);
    border: 1px solid var(--border-strong); border-radius: 14px;
    box-shadow: 0 20px 60px var(--shadow);
  }
  h2 { margin: 0 0 0.6rem; font-size: 0.95rem; }
  p { margin: 0 0 1rem; font-size: 0.85rem; line-height: 1.5; color: var(--text-secondary); }
  .row { display: flex; flex-wrap: wrap; justify-content: flex-end; gap: 0.5rem; }
  button { padding: 0.45rem 0.9rem; border-radius: 7px; font-size: 0.8rem; cursor: pointer; }
  .go-on { background: none; border: 1px solid var(--border-strong); color: var(--text-primary); }
  .cancel { background: var(--accent); border: 1px solid var(--accent); color: #fff; }
</style>
