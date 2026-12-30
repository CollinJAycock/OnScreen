<script lang="ts">
  // Signing in on an outpost with a code that is approved on the main server: for
  // accounts without a password there, which sign in through Google or the like.
  import { onDestroy, onMount } from 'svelte';
  import { authApi, outpostApi, type TokenPair } from '#lib/api.ts';
  import { i18n } from '#lib/i18n/index.svelte.ts';

  let { onsignedin }: { onsignedin: (pair: TokenPair) => void } = $props();

  let main = $state('');
  let pin = $state('');
  let onMain = $state(false);
  let failed = $state(false);
  let timer: ReturnType<typeof setTimeout> | undefined;
  let gone = false;

  async function start() {
    failed = false;
    try {
      const c = await authApi.startPair();
      if (gone) return;
      pin = c.pin;
      onMain = !!c.on_main;
      wait(c.device_token, Math.max(2, c.poll_after || 2) * 1000);
    } catch {
      pin = '';
      failed = true;
    }
  }

  function wait(token: string, every: number) {
    timer = setTimeout(async () => {
      try {
        const pair = await authApi.pollPair(token);
        if (gone) return;
        if (pair) return onsignedin(pair);
      } catch (e) {
        if (gone) return;
        if ((e as { code?: string }).code === 'PAIR_EXPIRED') return void start();
        // Anything else passes: ask again.
      }
      wait(token, every);
    }, every);
  }

  onMount(() => {
    outpostApi.status().then((s) => { main = s.main ?? ''; }).catch(() => {});
    void start();
  });
  onDestroy(() => {
    gone = true;
    clearTimeout(timer);
  });
</script>

{#if failed}
  <p class="error" role="alert">{$i18n('login.codeFailed')}</p>
  <button type="button" onclick={start}>{$i18n('common.tryAgain')}</button>
{:else if pin}
  <p>{#each $i18n.rich(onMain ? 'login.codeOnMain' : 'login.codeHereOnly', { main, path: '/pair' }) as seg}{#if seg.param}<strong>{seg.text}</strong>{:else}{seg.text}{/if}{/each}</p>
  <p class="pin" aria-label={pin.split('').join(' ')}>{pin.slice(0, 3)} {pin.slice(3)}</p>
  <p class="wait" role="status">{$i18n('login.codeWaiting')}</p>
{/if}

<style>
  p { margin: 0 0 0.9rem; font-size: 0.88rem; line-height: 1.5; color: var(--text-secondary); text-align: center; }
  strong { color: var(--text-primary); }
  .pin { font-size: 2.1rem; font-weight: 700; letter-spacing: 0.12em; color: var(--text-primary); font-variant-numeric: tabular-nums; }
  .wait { font-size: 0.8rem; color: var(--text-muted); }
  .error { color: var(--error); }
  button { display: block; margin: 0 auto; padding: 0.5rem 1rem; border: 1px solid var(--border-strong); border-radius: 8px; background: none; color: var(--text-primary); cursor: pointer; }
</style>
