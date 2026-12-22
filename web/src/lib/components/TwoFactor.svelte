<script lang="ts">
  // Two-factor sign-in (TOTP) for the signed-in user's own account: enrol with
  // an authenticator app, save recovery codes, turn it off. Renders a card's
  // heading and body; the Account page (everyone) and Settings ▸ Security
  // (admins) wrap it in their card.
  import { onMount } from 'svelte';
  import { authApi } from '#lib/api.ts';
  import { saveBlob } from '#lib/fileDownload.ts';
  import { toast } from '#lib/stores/toast.ts';
  import { t, i18n } from '#lib/i18n/index.svelte.ts';

  type View = 'loading' | 'disabled' | 'enrolling' | 'recovery' | 'enabled';

  let view: View = 'loading';
  let recoveryRemaining = 0;
  let busy = false;
  let error = '';

  // Enrolment state. The current password is asked before setup: enrolling
  // decides how the account signs in, so a session alone must not do it.
  let enrolPassword = '';
  let otpauthUrl = '';
  let secret = '';
  let qrDataUrl = '';
  let enrollCode = '';
  let recoveryCodes: string[] = [];

  // Disable state.
  let disableCode = '';

  onMount(loadStatus);

  async function loadStatus() {
    error = '';
    try {
      const s = await authApi.totp.status();
      recoveryRemaining = s.recovery_codes_remaining;
      view = s.enabled ? 'enabled' : 'disabled';
    } catch (e) {
      error = e instanceof Error ? e.message : t('ui.twoFactor.loadFailed');
      view = 'disabled';
    }
  }

  async function startEnrol() {
    if (!enrolPassword) return;
    error = '';
    busy = true;
    try {
      const s = await authApi.totp.setup(enrolPassword);
      enrolPassword = '';
      otpauthUrl = s.otpauth_url;
      secret = s.secret;
      // Render the otpauth URI to a QR the authenticator app can scan.
      // Dynamic import keeps qrcode out of the SSR/prerender path.
      const QRCode = (await import('qrcode')).default;
      qrDataUrl = await QRCode.toDataURL(otpauthUrl, { margin: 1, width: 200 });
      enrollCode = '';
      view = 'enrolling';
    } catch (e) {
      error = e instanceof Error ? e.message : t('ui.twoFactor.setupFailed');
    } finally {
      busy = false;
    }
  }

  async function confirmEnrol() {
    error = '';
    busy = true;
    try {
      const r = await authApi.totp.activate(enrollCode.trim());
      recoveryCodes = r.recovery_codes;
      view = 'recovery';
    } catch (e) {
      error = e instanceof Error ? e.message : t('ui.twoFactor.codeMismatch');
      enrollCode = '';
    } finally {
      busy = false;
    }
  }

  async function finishEnrol() {
    recoveryCodes = [];
    secret = '';
    otpauthUrl = '';
    qrDataUrl = '';
    await loadStatus();
  }

  async function disable() {
    error = '';
    busy = true;
    try {
      await authApi.totp.disable(disableCode.trim());
      disableCode = '';
      toast.success(t('ui.twoFactor.disabledToast'));
      await loadStatus();
    } catch (e) {
      error = e instanceof Error ? e.message : t('ui.twoFactor.codeMismatch');
      disableCode = '';
    } finally {
      busy = false;
    }
  }

  function copyRecovery() {
    navigator.clipboard?.writeText(recoveryCodes.join('\n')).then(
      () => toast.success(t('ui.twoFactor.copied')),
      () => toast.error(t('ui.twoFactor.copyFailed')),
    );
  }

  function downloadRecovery() {
    const blob = new Blob(
      [
        t('ui.twoFactor.fileHeading') + '\n',
        t('ui.twoFactor.fileNote') + '\n\n',
        recoveryCodes.join('\n'),
        '\n',
      ],
      { type: 'text/plain' },
    );
    // Revokes the object URL after the download has started, not as
    // click() returns (some browsers start it later).
    saveBlob(blob, 'onscreen-recovery-codes.txt');
  }
</script>

<div class="card-head">
  <div>
    <h2>{$i18n('ui.twoFactor.title')}</h2>
    <p class="sub">
      {$i18n('ui.twoFactor.intro')}
    </p>
  </div>
  {#if view === 'enabled'}
    <span class="badge on">{$i18n('ui.twoFactor.on')}</span>
  {:else if view === 'disabled'}
    <span class="badge off">{$i18n('player.off')}</span>
  {/if}
</div>

{#if error}
  <div class="banner error">{error}</div>
{/if}

{#if view === 'loading'}
  <div class="skeleton-block"></div>

{:else if view === 'disabled'}
  <form on:submit|preventDefault={startEnrol}>
    <label class="pw-label" for="totp-enrol-password">{$i18n('ui.twoFactor.passwordLabel')}</label>
    <div class="code-row">
      <input
        id="totp-enrol-password"
        bind:value={enrolPassword}
        type="password"
        autocomplete="current-password"
      />
      <button class="btn-primary" type="submit" disabled={busy || !enrolPassword}>
        {busy ? $i18n('ui.twoFactor.starting') : $i18n('ui.twoFactor.enable')}
      </button>
    </div>
    <p class="hint">{$i18n('ui.twoFactor.passwordHint')}</p>
  </form>

{:else if view === 'enrolling'}
  <ol class="steps">
    <li>
      {#each $i18n.rich('ui.twoFactor.step1', { scan: $i18n('ui.twoFactor.step1Strong') }) as seg}{#if seg.param}<strong>{seg.text}</strong>{:else}{seg.text}{/if}{/each}
      {#if qrDataUrl}
        <img class="qr" src={qrDataUrl} alt={$i18n('ui.twoFactor.qrAlt')} width="200" height="200" />
      {/if}
      <code class="secret">{secret}</code>
    </li>
    <li>
      {#each $i18n.rich('ui.twoFactor.step2', { enter: $i18n('ui.twoFactor.step2Strong') }) as seg}{#if seg.param}<strong>{seg.text}</strong>{:else}{seg.text}{/if}{/each}
      <form on:submit|preventDefault={confirmEnrol} class="code-row">
        <input
          bind:value={enrollCode}
          type="text"
          inputmode="numeric"
          autocomplete="one-time-code"
          placeholder="123456"
          maxlength="6"
        />
        <button class="btn-primary" type="submit" disabled={busy || !enrollCode.trim()}>
          {busy ? $i18n('ui.twoFactor.verifying') : $i18n('ui.twoFactor.confirm')}
        </button>
      </form>
    </li>
  </ol>
  <button class="link" on:click={finishEnrol} disabled={busy}>{$i18n('player.cancel')}</button>

{:else if view === 'recovery'}
  <div class="banner ok">
    {#each $i18n.rich('ui.twoFactor.saveCodes', { codes: $i18n('ui.twoFactor.saveCodesStrong') }) as seg}{#if seg.param}<strong>{seg.text}</strong>{:else}{seg.text}{/if}{/each}
  </div>
  <ul class="codes">
    {#each recoveryCodes as c}<li>{c}</li>{/each}
  </ul>
  <div class="code-actions">
    <button class="btn-secondary" on:click={copyRecovery}>{$i18n('ui.twoFactor.copy')}</button>
    <button class="btn-secondary" on:click={downloadRecovery}>{$i18n('player.detail.download')}</button>
    <button class="btn-primary" on:click={finishEnrol}>{$i18n('ui.twoFactor.saved')}</button>
  </div>

{:else if view === 'enabled'}
  <p class="muted">
    {$i18n('ui.twoFactor.isOn')}
    {$i18n.n('ui.twoFactor.remaining', recoveryRemaining)}
  </p>
  <form on:submit|preventDefault={disable} class="code-row">
    <input
      bind:value={disableCode}
      type="text"
      inputmode="text"
      autocomplete="one-time-code"
      placeholder={$i18n('ui.twoFactor.disablePlaceholder')}
    />
    <button class="btn-danger" type="submit" disabled={busy || !disableCode.trim()}>
      {busy ? $i18n('ui.twoFactor.disabling') : $i18n('ui.twoFactor.disable')}
    </button>
  </form>
  <p class="hint">{$i18n('ui.twoFactor.disableHint')}</p>
{/if}

<style>
  .card-head { display: flex; justify-content: space-between; align-items: flex-start; gap: 1rem; }
  h2 { font-size: 1rem; font-weight: 600; color: var(--text-primary); margin: 0 0 0.3rem; }
  .sub { color: var(--text-muted); font-size: 0.82rem; margin: 0 0 1rem; line-height: 1.45; max-width: 46ch; }
  .badge { font-size: 0.7rem; font-weight: 700; padding: 0.2rem 0.5rem; border-radius: 999px; text-transform: uppercase; letter-spacing: 0.04em; white-space: nowrap; }
  .badge.on { background: var(--success-bg); color: var(--success); }
  .badge.off { background: var(--bg-hover); color: var(--text-muted); }
  .muted { color: var(--text-muted); font-size: 0.85rem; }
  .hint { color: var(--text-muted); font-size: 0.74rem; margin: 0.5rem 0 0; }
  .pw-label { display: block; color: var(--text-secondary); font-size: 0.8rem; font-weight: 500; }
  .steps { margin: 0; padding-left: 1.2rem; color: var(--text-primary); font-size: 0.88rem; }
  .steps li { margin-bottom: 1.1rem; line-height: 1.5; }
  /* QR background kept #fff for scan contrast (documented literal). */
  .qr { display: block; margin: 0.7rem 0; border-radius: 8px; background: #fff; padding: 6px; }
  .secret {
    display: inline-block; font-family: ui-monospace, monospace; font-size: 0.85rem;
    letter-spacing: 0.1em; background: var(--bg-hover); border: 1px solid var(--border);
    border-radius: 4px; padding: 0.35rem 0.6rem; color: var(--text-primary); word-break: break-all;
  }
  .code-row { display: flex; gap: 0.5rem; margin-top: 0.6rem; }
  .code-row input {
    flex: 1; min-width: 0; padding: 0.48rem 0.7rem; background: var(--input-bg); border: 1px solid var(--border-strong);
    border-radius: 7px; color: var(--text-primary); font-size: 0.85rem; outline: none;
  }
  .code-row input:focus { border-color: var(--accent); box-shadow: 0 0 0 3px var(--accent-bg); }
  .codes {
    list-style: none; margin: 0.8rem 0; padding: 0.8rem 1rem; display: grid;
    grid-template-columns: 1fr 1fr; gap: 0.4rem 1.5rem; background: var(--bg-hover);
    border: 1px solid var(--border); border-radius: 10px;
    font-family: ui-monospace, monospace; font-size: 0.9rem; letter-spacing: 0.08em; color: var(--text-primary);
  }
  .code-actions { display: flex; gap: 0.5rem; flex-wrap: wrap; }
  .banner { border-radius: 7px; padding: 0.6rem 0.85rem; font-size: 0.82rem; margin-bottom: 1rem; line-height: 1.45; }
  .banner.error { background: var(--error-bg); color: var(--error); }
  .banner.ok { background: var(--success-bg); color: var(--success); }
  .skeleton-block {
    height: 120px; border-radius: 10px;
    background: linear-gradient(90deg, var(--bg-elevated) 25%, var(--bg-hover) 50%, var(--bg-elevated) 75%);
    background-size: 200% 100%; animation: shimmer 1.4s infinite;
  }
  @keyframes shimmer { 0% { background-position: 200% 0; } 100% { background-position: -200% 0; } }
  .btn-primary { padding: 0.45rem 0.9rem; background: var(--accent); color: #fff; border: none; border-radius: 7px; font-size: 0.8rem; font-weight: 600; cursor: pointer; transition: background .15s, border-color .15s, color .15s; }
  .btn-primary:hover { background: var(--accent-hover); }
  .btn-primary:disabled { opacity: 0.5; cursor: not-allowed; }
  .btn-secondary { padding: 0.45rem 0.9rem; background: transparent; color: var(--text-secondary); border: 1px solid var(--border-strong); border-radius: 7px; font-size: 0.78rem; font-weight: 500; cursor: pointer; transition: background .15s, border-color .15s, color .15s; }
  .btn-secondary:hover { background: var(--bg-hover); border-color: var(--text-muted); }
  .btn-danger { padding: 0.45rem 0.9rem; background: var(--error-bg); color: var(--error); border: 1px solid var(--error); border-radius: 7px; font-size: 0.8rem; font-weight: 600; cursor: pointer; transition: background .15s, border-color .15s, color .15s; }
  .btn-danger:disabled { opacity: 0.5; cursor: not-allowed; }
  .link { background: none; border: none; color: var(--text-muted); font-size: 0.78rem; cursor: pointer; margin-top: 0.75rem; padding: 0; }
  .link:hover { color: var(--text-primary); }
</style>
