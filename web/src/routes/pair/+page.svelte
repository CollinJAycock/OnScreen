<script lang="ts">
  import { onMount } from 'svelte';
  import { authApi, api, ApiRequestError } from '#lib/api.ts';
  import { t, i18n } from '#lib/i18n/index.svelte.ts';

  let pin = '';
  let deviceName = '';
  let error = '';
  let success = false;
  let submittedDevice = '';
  let loading = false;
  // Device name passed in the deep link by the requesting client. A hint
  // only — it is attacker-controllable in the same way the PIN is, so it is
  // labelled as "claims to be" rather than presented as verified fact.
  let hintedDevice = '';
  // Server-attested facts about the device that asked for this PIN, fetched
  // from /auth/pair/pending. This is the part the user can actually trust.
  // Authorise stays disabled until they are on screen: a mistyped PIN (or one
  // of the codes someone else is holding) would otherwise authorise a
  // stranger's device with nothing shown to give it away.
  let pending: { ip?: string; user_agent?: string; requested_at?: string; outpost?: string } | null = null;
  // The PIN that /auth/pair/pending answered 404 for, so the page can say so.
  let unknownPin = '';
  // The PIN whose lookup failed for any other reason (rate limited, server
  // trouble), and what to tell the user: the code may be fine, so it is not
  // "not recognised", and checking again can work.
  let lookupFailedPin = '';
  let lookupErrorKey: 'pair.lookupRateLimited' | 'pair.lookupFailed' = 'pair.lookupFailed';

  // Pre-fill the PIN from a query param so a TV-app QR code can deep-link
  // straight to the pre-filled form.
  onMount(async () => {
    if (!api.getUser()) {
      const next = encodeURIComponent(window.location.pathname + window.location.search);
      window.location.href = `/login?next=${next}`;
      return;
    }
    const params = new URLSearchParams(window.location.search);
    const seed = params.get('pin') ?? params.get('code') ?? '';
    pin = seed.replace(/\D/g, '').slice(0, 6);
    // The device name the requesting client passed along, shown on the
    // Authorise button so the user can see what they are approving.
    const dn = (params.get('device_name') ?? '').trim();
    if (dn) hintedDevice = dn.slice(0, 64);
    // A pre-filled code still needs its requesting device shown before the
    // user can authorise it. Fetching is a read, not the consent.
    if (pin.length === 6) void loadPending(pin);
    // NO AUTO-CLAIM. There used to be an `auto=1` branch here that called
    // submit() straight from onMount, on the reasoning that a signed-in user
    // with a 6-digit PIN already present had no reason to tap "Authorize".
    //
    // That tap IS the consent, and it was the only thing standing between a
    // legitimate pairing and an attacker-supplied one. POST /auth/pair/code
    // needs no credential, so anyone can mint a PIN; the session cookie is
    // SameSite=Lax, so it rides along on a top-level GET navigation; and the
    // poll endpoint hands the code's creator a full token pair including a
    // 30-day refresh token and the account's is_admin flag. One forced
    // navigation to /pair?code=NNNNNN&auto=1 therefore converted a victim's
    // live session into a durable attacker session for their account, with no
    // click, no dialog, and no audit row. Being signed out did not help — the
    // redirect above returns the user right back here after login.
    //
    // It also broke the invariant internal/api/middleware/auth.go states for
    // the whole product: no top-level GET may have side effects. The server
    // route is correctly a POST; this page was turning a Lax-permitted
    // navigation into exactly the side effect that invariant exists to stop.
    //
    // The native flow still works: the user lands on a pre-filled form and
    // taps once. Do not reintroduce a parameter that skips the tap.
  });

  function onPinInput(e: Event) {
    const input = e.target as HTMLInputElement;
    const v = input.value.replace(/\D/g, '').slice(0, 6);
    const cut = input.value !== v;
    input.value = v; // Kodi shows "1 2 3 4 5 6"; a blank isn't one of the six
    if (cut && v === pin) return; // only a blank or a seventh digit
    pin = v;
    if (error) error = '';
    pending = null;
    unknownPin = '';
    lookupFailedPin = '';
    if (v.length === 6) void loadPending(v);
  }

  /** Fetch what the server knows about the device that requested this PIN, so
   *  the user is approving something described rather than a bare number.
   *  Authorise needs this to have succeeded. Only a 404 means the code is
   *  wrong, spent or expired; a 429 (too many lookups) or a server failure
   *  says nothing about the code, so the page says to wait and check again
   *  instead of calling a good code unrecognised. */
  async function loadPending(code: string) {
    lookupFailedPin = '';
    try {
      const p = await authApi.pendingPair(code);
      if (pin === code) pending = p;
    } catch (e: unknown) {
      if (pin !== code) return;
      pending = null;
      if (e instanceof ApiRequestError && e.status === 404) {
        unknownPin = code;
        return;
      }
      lookupFailedPin = code;
      lookupErrorKey = e instanceof ApiRequestError && e.status === 429 ? 'pair.lookupRateLimited' : 'pair.lookupFailed';
    }
  }

  async function submit() {
    error = '';
    success = false;
    if (pin.length !== 6) {
      error = t('pair.enterCode');
      return;
    }
    if (!pending) return;
    loading = true;
    try {
      const res = await authApi.claimPair(pin, deviceName.trim() || undefined);
      submittedDevice = res.device_name || deviceName.trim() || '';
      success = true;
      pin = '';
      deviceName = '';
      pending = null;
    } catch (e: unknown) {
      error = e instanceof Error ? e.message : t('pair.failed');
    } finally {
      loading = false;
    }
  }
</script>

<svelte:head>
  <title>{$i18n('pair.pageTitle')}</title>
</svelte:head>

<div class="container">
  <div class="card">
    <h1>{$i18n('pair.title')}</h1>
    <p class="subtitle">{$i18n('pair.subtitle')}</p>

    {#if success}
      <div class="success">
        <strong>{$i18n('pair.authorised')}</strong>
        <p>{submittedDevice ? $i18n('pair.signInSoon', { device: submittedDevice }) : $i18n('pair.signInSoonGeneric')}</p>
        <button type="button" class="btn-secondary" on:click={() => { success = false; }}>
          {$i18n('pair.pairAnother')}
        </button>
      </div>
    {:else}
      <form on:submit|preventDefault={submit}>
        <div class="field">
          <label for="pin">{$i18n('pair.code')}</label>
          <input
            id="pin"
            type="text"
            inputmode="numeric"
            autocomplete="one-time-code"
            placeholder="000000"
            value={pin}
            on:input={onPinInput}
            class="pin-input"
            autofocus
          />
        </div>
        <div class="field">
          <label for="device-name">{$i18n('pair.deviceName')}</label>
          <input
            id="device-name"
            bind:value={deviceName}
            type="text"
            placeholder={$i18n('pair.deviceNamePlaceholder')}
            maxlength="64"
          />
        </div>
        {#if pending}
          <div class="attest">
            <strong>{$i18n('pair.aboutTo')}</strong>
            <dl>
              {#if pending.outpost}
                <dt>{$i18n('pair.onOutpost')}</dt><dd>{pending.outpost}</dd>
              {/if}
              {#if hintedDevice}
                <dt>{$i18n('pair.claimsToBe')}</dt><dd>{hintedDevice}</dd>
              {/if}
              {#if pending.ip}
                <dt>{$i18n('pair.requestedFrom')}</dt><dd>{pending.ip}</dd>
              {/if}
              {#if pending.user_agent}
                <dt>{$i18n('pair.device')}</dt><dd>{pending.user_agent}</dd>
              {/if}
            </dl>
            <p class="attest-warn">{$i18n('pair.warn')}</p>
          </div>
        {/if}
        {#if unknownPin && unknownPin === pin}
          <div class="error-banner">{$i18n('pair.notRecognised')}</div>
        {/if}
        {#if lookupFailedPin && lookupFailedPin === pin}
          <div class="error-banner">
            {$i18n(lookupErrorKey)}
            <button type="button" class="btn-link" on:click={() => loadPending(pin)}>
              {$i18n('pair.checkAgain')}
            </button>
          </div>
        {/if}
        {#if error}
          <div class="error-banner">{error}</div>
        {/if}
        <button type="submit" disabled={loading || pin.length !== 6 || !pending} class="btn-primary">
          {loading ? $i18n('pair.authorising') : $i18n('pair.authorise')}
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
    padding: 2rem 1rem;
    font-family: system-ui, -apple-system, sans-serif;
  }

  .card {
    background: var(--bg-elevated);
    border: 1px solid var(--border);
    border-radius: 16px;
    padding: 2.5rem;
    width: 100%;
    max-width: 420px;
    box-shadow: 0 24px 80px var(--shadow);
  }

  h1 {
    font-size: 1.5rem;
    font-weight: 700;
    color: var(--text-primary);
    margin: 0 0 0.5rem;
    letter-spacing: -0.02em;
  }

  .subtitle {
    color: var(--text-secondary);
    font-size: 0.9rem;
    margin: 0 0 1.75rem;
    line-height: 1.5;
  }

  .field {
    margin-bottom: 1.1rem;
  }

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
    border: 1px solid var(--border);
    border-radius: 8px;
    font-size: 0.95rem;
    color: var(--text-primary);
    outline: none;
    transition: border-color 0.15s;
  }

  /* Firefox fades a placeholder unless told not to. */
  input::placeholder { color: var(--text-hint); opacity: 1; }

  input:focus {
    border-color: var(--accent);
  }

  .pin-input {
    font-family: 'SF Mono', ui-monospace, Menlo, Consolas, monospace;
    font-size: 1.6rem;
    letter-spacing: 0.6em;
    padding-left: 1.1rem;
    text-align: center;
  }
  /* Six zeros, not a code that somebody has already typed. */
  .pin-input::placeholder { opacity: 0.8; }

  .error-banner {
    background: var(--error-bg);
    border: 1px solid rgba(239, 68, 68, 0.3);
    color: var(--error);
    border-radius: 8px;
    padding: 0.6rem 0.85rem;
    font-size: 0.85rem;
    margin-bottom: 1rem;
  }

  .btn-primary {
    width: 100%;
    padding: 0.75rem;
    background: var(--accent);
    color: white;
    border: none;
    border-radius: 8px;
    font-size: 0.95rem;
    font-weight: 600;
    cursor: pointer;
    transition: filter 0.15s, transform 0.05s;
  }

  .btn-primary:hover:not(:disabled) {
    filter: brightness(0.9);
  }

  .btn-primary:active:not(:disabled) {
    transform: translateY(1px);
  }

  .btn-primary:disabled {
    background: var(--accent-bg);
    color: var(--text-secondary);
    cursor: not-allowed;
  }

  .btn-link {
    display: inline;
    margin-left: 0.35rem;
    padding: 0;
    background: none;
    border: none;
    color: inherit;
    font: inherit;
    text-decoration: underline;
    cursor: pointer;
  }

  .btn-secondary {
    margin-top: 1rem;
    padding: 0.55rem 0.9rem;
    background: transparent;
    color: var(--text-primary);
    border: 1px solid var(--border);
    border-radius: 8px;
    font-size: 0.85rem;
    cursor: pointer;
  }

  .btn-secondary:hover {
    background: var(--bg-hover);
  }

  .success {
    background: var(--success-bg);
    border: 1px solid rgba(34, 197, 94, 0.3);
    color: var(--success);
    border-radius: 8px;
    padding: 1rem;
    text-align: center;
  }

  .success p {
    margin: 0.4rem 0 0;
    color: var(--text-primary);
    font-size: 0.85rem;
  }

  .attest {
    background: var(--bg-secondary);
    border: 1px solid var(--border);
    border-left: 3px solid var(--accent);
    border-radius: 6px;
    padding: 0.85rem 1rem;
    margin-bottom: 1rem;
    font-size: 0.88rem;
    color: var(--text-primary);
  }
  .attest strong { display: block; margin-bottom: 0.5rem; }
  .attest dl {
    display: grid;
    grid-template-columns: auto 1fr;
    gap: 0.25rem 0.75rem;
    margin: 0;
  }
  .attest dt { color: var(--text-secondary); }
  .attest dd { margin: 0; word-break: break-word; }
  .attest-warn {
    margin: 0.65rem 0 0;
    color: var(--text-secondary);
    font-size: 0.82rem;
    line-height: 1.45;
  }
</style>
