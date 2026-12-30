<script lang="ts">
  // A description, shortened if it is long, with "Show more". What isn't
  // shown isn't there: a screen reader doesn't have to read all of it
  // before it comes to the albums below, either.
  import { tick } from 'svelte';
  import { beginning } from '#lib/longText.ts';
  import { i18n } from '#lib/i18n/index.svelte.ts';

  let { text }: { text: string } = $props();

  const uid = $props.id();
  let box = $state<HTMLElement>();
  let openText = $state<string | null>(null); // another item's text is short again
  let short = $derived(beginning(text));
  let open = $derived(openText === text);

  async function toggle() {
    openText = open ? null : text;
    if (openText !== null) return;
    // The button was at the end of the text, perhaps many screens down.
    await tick();
    box?.scrollIntoView({ block: 'nearest' });
  }
</script>

<div class="long-text" bind:this={box}>
  <p id="long-text-{uid}">{short === null || open ? text : short}</p>
  {#if short !== null}
    <button type="button" aria-expanded={open} aria-controls="long-text-{uid}" onclick={toggle}>
      {open ? $i18n('browse.showLess') : $i18n('browse.showMore')}
    </button>
  {/if}
</div>

<style>
  .long-text {
    max-width: 70ch;
    scroll-margin-top: 5rem;
  }
  p {
    margin: 0;
    color: var(--text-secondary);
    line-height: 1.5;
    white-space: pre-line;
    overflow-wrap: anywhere;
  }
  button {
    margin-top: 0.35rem;
    padding: 0.2rem 0;
    background: none;
    border: 0;
    color: var(--accent-text);
    font: inherit;
    font-size: 0.85rem;
    font-weight: 600;
    cursor: pointer;
  }
  button:hover {
    text-decoration: underline;
  }
</style>
