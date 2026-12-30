<script lang="ts">
  import { page } from '#lib/stores/page.svelte.ts';
  import { i18n } from '#lib/i18n/index.svelte.ts';
</script>

<svelte:head><title>{$i18n('error.pageTitle', { status: $page.status })}</title></svelte:head>

<div class="error-page">
  <div class="error-code">{$page.status}</div>
  <div class="error-message">
    {#if $page.status === 404}
      {$i18n('error.notFound')}
    {:else}
      {$i18n('error.somethingWrong')}
    {/if}
  </div>
  {#if $page.error?.message}
    <p class="error-detail">{$page.error.message}</p>
  {/if}
  <a href="/" class="back-link">{$i18n('error.backHome')}</a>
</div>

<style>
  .error-page {
    display: flex;
    flex-direction: column;
    align-items: center;
    justify-content: center;
    min-height: 100vh;
    padding: 2rem;
    text-align: center;
    background: var(--bg-primary);
    color: var(--text-primary);
  }
  .error-code {
    font-size: 5rem;
    font-weight: 900;
    color: var(--accent-ink);
    line-height: 1;
    margin-bottom: 0.5rem;
  }
  .error-message {
    font-size: 1.3rem;
    font-weight: 600;
    color: var(--text-secondary);
    margin-bottom: 1rem;
  }
  .error-detail {
    font-size: 0.85rem;
    color: var(--text-secondary);
    max-width: 400px;
    margin-bottom: 2rem;
  }
  .back-link {
    padding: 0.5rem 1.2rem;
    background: var(--bg-elevated);
    border: 1px solid rgba(124,106,247,0.25);
    border-radius: 8px;
    color: var(--accent-text);
    font-size: 0.85rem;
    font-weight: 600;
    text-decoration: none;
    transition: border-color 0.15s;
  }
  .back-link:hover { border-color: var(--accent); }
</style>
