<script lang="ts">
  import { authApi } from '#lib/api.ts';
  import { t, i18n } from '#lib/i18n/index.svelte.ts';

  let password = '';
  let confirmPassword = '';
  let resetting = false;
  let done = false;
  let error = '';

  // Extract token from URL query string.
  const params = new URLSearchParams(typeof window !== 'undefined' ? window.location.search : '');
  const token = params.get('token') || '';

  async function handleReset() {
    if (password !== confirmPassword) {
      error = t('resetPassword.mismatch');
      return;
    }
    if (password.length < 8) {
      error = t('resetPassword.tooShort');
      return;
    }
    error = '';
    resetting = true;
    try {
      await authApi.resetPassword(token, password);
      done = true;
    } catch (e: unknown) {
      error = e instanceof Error ? e.message : t('resetPassword.failed');
    } finally {
      resetting = false;
    }
  }
</script>

<svelte:head>
  <title>{$i18n('resetPassword.pageTitle')}</title>
</svelte:head>

<div class="container">
  <div class="card">
    <div class="logo">
      <img src="/favicon-96x96.png" alt="OnScreen" width="40" height="40" class="logo-icon" />
      <h1>OnScreen</h1>
    </div>

    {#if !token}
      <div class="error-section">
        <h2>{$i18n('resetPassword.invalidLink')}</h2>
        <p class="desc">{$i18n('resetPassword.invalidDesc')}</p>
        <a href="/forgot-password" class="btn-primary">{$i18n('resetPassword.requestNew')}</a>
      </div>
    {:else if done}
      <div class="success-section">
        <div class="success-icon">
          <svg width="48" height="48" viewBox="0 0 48 48" fill="none">
            <circle cx="24" cy="24" r="24" fill="var(--success-bg)"/>
            <path d="M15 24l6 6 12-12" stroke="var(--success)" stroke-width="3" stroke-linecap="round" stroke-linejoin="round"/>
          </svg>
        </div>
        <h2>{$i18n('resetPassword.doneTitle')}</h2>
        <p class="desc">{$i18n('resetPassword.doneDesc')}</p>
        <a href="/login" class="btn-primary">{$i18n('resetPassword.signIn')}</a>
      </div>
    {:else}
      <h2>{$i18n('resetPassword.title')}</h2>
      <p class="desc">{$i18n('resetPassword.desc')}</p>

      <form on:submit|preventDefault={handleReset}>
        <div class="field">
          <label for="rp-password">{$i18n('resetPassword.newPassword')}</label>
          <input id="rp-password" bind:value={password} type="password" required autocomplete="new-password" placeholder={$i18n('resetPassword.newPlaceholder')} />
        </div>
        <div class="field">
          <label for="rp-confirm">{$i18n('resetPassword.confirmPassword')}</label>
          <input id="rp-confirm" bind:value={confirmPassword} type="password" required autocomplete="new-password" placeholder={$i18n('resetPassword.confirmPlaceholder')} />
        </div>
        {#if error}
          <div class="error-banner">{error}</div>
        {/if}
        <button type="submit" disabled={resetting} class="btn-primary">
          {resetting ? $i18n('resetPassword.resetting') : $i18n('resetPassword.submit')}
        </button>
      </form>
    {/if}
  </div>
</div>

<style>
  .container {
    min-height: 100vh;
    display: flex;
    align-items: center;
    justify-content: center;
    background: var(--bg-primary);
    font-family: system-ui, -apple-system, sans-serif;
  }

  .card {
    background: var(--bg-elevated);
    border: 1px solid var(--border);
    border-radius: 16px;
    padding: 2.5rem;
    width: 100%;
    max-width: 380px;
    box-shadow: 0 24px 80px var(--shadow);
  }

  .logo {
    display: flex;
    align-items: center;
    justify-content: center;
    gap: 0.75rem;
    margin-bottom: 1.75rem;
  }

  .logo-icon { border-radius: 10px; }

  h1 {
    font-size: 1.5rem;
    font-weight: 700;
    color: var(--text-primary);
    margin: 0;
    letter-spacing: -0.02em;
  }

  h2 {
    font-size: 1.05rem;
    font-weight: 600;
    color: var(--text-primary);
    margin: 0 0 0.5rem;
  }

  .desc {
    color: var(--text-secondary);
    font-size: 0.82rem;
    margin: 0 0 1.5rem;
    line-height: 1.5;
  }

  .field { margin-bottom: 1.1rem; }

  label {
    display: block;
    font-size: 0.8rem;
    font-weight: 500;
    color: var(--text-secondary);
    margin-bottom: 0.4rem;
    letter-spacing: 0.02em;
  }

  input {
    width: 100%;
    padding: 0.7rem 0.85rem;
    background: var(--input-bg);
    border: 1px solid var(--border-strong);
    border-radius: 8px;
    font-size: 0.95rem;
    color: var(--text-primary);
    outline: none;
    transition: border-color 0.15s, box-shadow 0.15s;
    box-sizing: border-box;
  }

  /* Firefox fades a placeholder unless told not to. */
  input::placeholder { color: var(--text-secondary); opacity: 1; }

  input:focus {
    border-color: var(--accent);
    box-shadow: 0 0 0 3px var(--accent-bg);
  }

  .error-banner {
    background: var(--error-bg);
    border: 1px solid var(--error-bg);
    border-radius: 8px;
    padding: 0.55rem 0.8rem;
    color: var(--error);
    font-size: 0.82rem;
    margin-bottom: 1rem;
  }

  .btn-primary {
    display: block;
    width: 100%;
    padding: 0.75rem;
    background: var(--accent);
    color: #fff;
    border: none;
    border-radius: 8px;
    font-size: 0.95rem;
    font-weight: 600;
    cursor: pointer;
    transition: background 0.15s, transform 0.1s;
    text-align: center;
    text-decoration: none;
  }

  .btn-primary:hover:not(:disabled) { background: #6b5ce6; }
  .btn-primary:active:not(:disabled) { transform: scale(0.98); }
  .btn-primary:disabled { background: var(--accent-bg); color: var(--text-secondary); cursor: not-allowed; }

  .success-section, .error-section { text-align: center; padding: 1rem 0; }
  .success-icon { margin-bottom: 1rem; }
  .success-section h2, .error-section h2 { margin-bottom: 0.5rem; }
  .success-section .desc, .error-section .desc { margin: 0 0 1.5rem; }

  @media (max-width: 768px) {
    .card {
      max-width: 100%;
      padding: 2rem 1.5rem;
      margin: 0 1rem;
      border-radius: 14px;
    }
  }
</style>
