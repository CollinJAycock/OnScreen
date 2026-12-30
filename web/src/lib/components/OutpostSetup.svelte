<script lang="ts">
  // The first page of an outpost: a code from the admin of the main server, in place
  // of an admin account. Then it waits until somebody can sign in.
  import { onDestroy, onMount } from 'svelte';
  import { outpostApi, type OutpostStatus } from '#lib/api.ts';
  import { i18n, t } from '#lib/i18n/index.svelte.ts';
  import { linkProblemReason } from '#lib/linkedServers.ts';

  let { onready }: { onready: () => void } = $props();

  let status = $state<OutpostStatus | null>(null);
  let code = $state('');
  let name = $state('');
  let address = $state('');
  let error = $state('');
  let busy = $state(false);
  let timer: ReturnType<typeof setInterval> | null = null;

  async function look() {
    try {
      status = await outpostApi.status();
      if (status.state === 'ready') onready();
    } catch {
      // The next one tries again.
    }
  }

  onMount(() => {
    void look();
    timer = setInterval(() => status?.state !== 'new' && void look(), 2000);
  });
  onDestroy(() => {
    if (timer) clearInterval(timer);
  });

  async function connect(e: SubmitEvent) {
    e.preventDefault();
    error = '';
    busy = true;
    try {
      status = await outpostApi.connect({ code, name: name.trim() || undefined, address: address.trim() || undefined });
    } catch (err) {
      error = err instanceof Error && err.message ? err.message : t('setup.outpost.failed');
    } finally {
      busy = false;
    }
  }
</script>

<h2>{$i18n('setup.outpost.title')}</h2>
{#if status && status.state !== 'new'}
  <div class="wait" role="status">
    <span class="spinner" aria-hidden="true"></span>
    <p>{status.state === 'connecting' && status.problem ? $i18n('setup.outpost.unreachable', { main: status.main ?? '' }) : $i18n('setup.outpost.waiting', { main: status.main ?? '' })}</p>
    <p class="hint">{status.state === 'connecting' && status.problem ? linkProblemReason(status.problem, $i18n) : $i18n('setup.outpost.waitingHint')}</p>
  </div>
{:else if status}
  <p class="hint">{status.ended ? $i18n('setup.outpost.ended', { main: status.ended }) : $i18n('setup.outpost.intro')}</p>
  <form onsubmit={connect}>
    <label>{$i18n('setup.outpost.code')}<textarea rows="4" bind:value={code} required spellcheck="false" autocomplete="off" placeholder="osl1-…" disabled={busy}></textarea></label>
    <label>{$i18n('setup.outpost.name')}<input type="text" maxlength="64" bind:value={name} placeholder={$i18n('setup.outpost.namePlaceholder')} disabled={busy} /></label>
    <details>
      <summary>{$i18n('setup.outpost.address')}</summary>
      <input type="text" bind:value={address} aria-label={$i18n('setup.outpost.address')} placeholder="192.168.1.20" disabled={busy} />
      <p class="hint">{$i18n('setup.outpost.addressHint')}</p>
    </details>
    {#if error}<p class="error" role="alert">{error}</p>{/if}
    <button type="submit" disabled={busy || !code.trim()}>{busy ? $i18n('setup.outpost.connecting') : $i18n('setup.outpost.connect')}</button>
  </form>
{/if}

<style>
  h2 { font-size: 1.1rem; font-weight: 600; color: var(--text-primary); margin: 0 0 0.6rem; }
  .hint { font-size: 0.8rem; line-height: 1.5; color: var(--text-muted); margin: 0.3rem 0 0; }
  label { display: block; margin-top: 1rem; font-size: 0.8rem; color: var(--text-secondary); }
  textarea, input {
    display: block; width: 100%; box-sizing: border-box; margin-top: 0.35rem; padding: 0.6rem 0.75rem; border-radius: 8px;
    border: 1px solid var(--border-strong); background: var(--input-bg); color: var(--text-primary); font: inherit; font-size: 0.9rem;
  }
  textarea { font-family: monospace; font-size: 0.78rem; resize: vertical; }
  textarea:focus, input:focus { outline: none; border-color: var(--accent); box-shadow: 0 0 0 3px var(--accent-bg); }
  details { margin-top: 0.9rem; font-size: 0.8rem; color: var(--text-secondary); }
  summary { cursor: pointer; }
  .error { margin: 1rem 0 0; padding: 0.6rem 0.75rem; border-radius: 8px; font-size: 0.82rem; color: var(--error); background: var(--error-bg); }
  button { width: 100%; margin-top: 1.25rem; padding: 0.7rem; border: 0; border-radius: 8px; background: var(--accent); color: #fff; font-size: 0.9rem; font-weight: 600; cursor: pointer; }
  button:hover:not(:disabled) { background: var(--accent-hover); }
  button:disabled { opacity: 0.6; cursor: not-allowed; }
  .wait { text-align: center; padding: 1rem 0; color: var(--text-primary); font-size: 0.9rem; }
  .spinner { display: inline-block; width: 28px; height: 28px; margin-bottom: 0.8rem; border: 3px solid var(--border-strong); border-top-color: var(--accent); border-radius: 50%; animation: spin 1s linear infinite; }
  @keyframes spin { to { transform: rotate(360deg); } }
  @media (prefers-reduced-motion: reduce) { .spinner { animation-duration: 4s; } }
</style>
