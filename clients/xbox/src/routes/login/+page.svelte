<script lang="ts">
  import { onMount } from 'svelte';
  import { goto } from '$app/navigation'; // navigation to pairing screen
  import { afterForgetServer } from '#lib/shell.ts';
  import { api, ApiError } from '#lib/api/index.ts';
  import OnScreenKeyboard from '#lib/components/OnScreenKeyboard.svelte';
  import { focusable } from '#lib/focus/focusable.ts';
  import { focusManager } from '#lib/focus/manager.ts';
  import { signInBegun } from '#lib/home.ts';
  import { backTarget, goBack } from '#lib/nav.ts';
  import { i18n, t } from '#lib/i18n/index.svelte.ts';

  let step = $state<'username' | 'password' | 'totp'>('username');
  let username = $state('');
  let password = $state('');
  let totpCode = $state('');
  let challengeToken = $state('');
  let error = $state('');
  let submitting = $state(false);

  // On the box at home this screen gives way to the main server's when that can
  // be reached again, but not under somebody's hands.
  $effect(() => {
    signInBegun(step !== 'username' || username !== '');
    return () => signInBegun(false);
  });

  // The on-screen "back" / "change user" buttons, as the steps' own Back
  // (LG: a UI back button acts as the remote's). On the first step Back
  // returns to Setup when Setup opened Sign in this session (it pushes its
  // route, lib/nav: a wrong but reachable server otherwise left the user
  // stuck here), and is otherwise the app's (lib/appExit): Sign in as the
  // launch screen offers to exit. Mid sign-in neither moves (Back is still
  // taken): the reply picks the step, the code step or the hub, and would
  // overtake one changed under it. A different user starts without the
  // last one's password.
  function backToTotpStep() {
    if (submitting) return;
    step = 'password';
    totpCode = '';
    error = '';
  }
  function backToUsernameStep() {
    if (submitting) return;
    step = 'username';
    password = '';
    error = '';
  }
  onMount(() =>
    focusManager.pushBack(() => {
      if (step === 'totp') backToTotpStep();
      else if (step === 'password') backToUsernameStep();
      else {
        if (backTarget() === '#/setup') {
          goBack('#/setup');
          return true;
        }
        return false;
      }
      return true;
    }),
  );

  // Another server, from the first step: as the hub's Change server (the
  // address forgotten, then Setup), with no confirm, since there's no
  // sign-in to lose. Whether or not Setup opened this screen.
  let changingServer = $state(false);
  async function changeServer() {
    if (changingServer || submitting) return;
    changingServer = true;
    await api.forgetServer();
    const next = afterForgetServer();
    if (next) goto(next);
  }

  async function submit() {
    if (step === 'username') {
      if (!username.trim()) return;
      step = 'password';
      return;
    }
    if (step === 'totp') {
      if (!totpCode.trim()) return;
      error = '';
      submitting = true;
      try {
        await api.totpVerify(challengeToken, totpCode.trim());
        goto('#/hub');
      } catch (e) {
        // Past the server's daily 2FA cap even the right code is refused
        // (401 TOTP_LOCKED): say what still works, a recovery code (this
        // field takes one) or an admin's reset.
        error =
          e instanceof ApiError && e.code === 'TOTP_LOCKED'
            ? t('login.totpLocked')
            : e instanceof ApiError
              ? e.message
              : t('login.verificationFailed');
        totpCode = '';
      } finally {
        submitting = false;
      }
      return;
    }
    error = '';
    submitting = true;
    try {
      const pair = await api.login(username.trim(), password);
      if (pair.totp_required) {
        // Password OK, second factor owed — show the code step.
        challengeToken = pair.login_challenge_token ?? '';
        password = '';
        step = 'totp';
        return;
      }
      goto('#/hub');
    } catch (e) {
      error = e instanceof ApiError ? e.message : t('login.failed');
      password = '';
    } finally {
      submitting = false;
    }
  }
</script>

<div class="page">
  <h1>{$i18n('login.title')}</h1>

  {#if step === 'username'}
    <div class="label">{$i18n('login.username')}</div>
    <OnScreenKeyboard bind:value={username} onchange={(v) => (username = v)} onsubmit={submit} exitable />
    <button use:focusable class="back-btn" onclick={() => void changeServer()}>
      {$i18n('login.changeServer')}
    </button>
  {:else if step === 'totp'}
    <div class="label">{$i18n('login.totpPrompt')}</div>
    <!-- Masked like the password (Android masks this step too): a code
         read off the TV by the room is good for the rest of its window. -->
    <OnScreenKeyboard bind:value={totpCode} onchange={(v) => (totpCode = v)} onsubmit={submit} masked exitable />
    <button use:focusable class="back-btn" onclick={backToTotpStep}>
      {$i18n('login.back')}
    </button>
  {:else}
    <div class="label">
      {#each $i18n.rich('login.passwordFor', { username }) as seg}
        {#if seg.param}<strong>{seg.text}</strong>{:else}{seg.text}{/if}
      {/each}
    </div>
    <OnScreenKeyboard bind:value={password} onchange={(v) => (password = v)} onsubmit={submit} masked exitable />
    <button use:focusable class="back-btn" onclick={backToUsernameStep}>
      {$i18n('login.changeUser')}
    </button>
  {/if}

  {#if submitting}
    <p class="status">{$i18n('login.signingIn')}</p>
  {:else if error}
    <p class="error">{error}</p>
  {/if}

  <!-- Pair-with-another-device alternative. Covers OIDC / OAuth /
       SAML / LDAP flows that need a real browser by punting them to
       the user's phone. The TV displays a PIN, the user signs in on
       the phone, the TV polls until tokens land. -->
  <button use:focusable class="pair-btn" onclick={() => goto('#/pair')}>
    {$i18n('login.otherDevice')}
  </button>
</div>

<style>
  /* A one-column grid rather than a flex column: grid `gap` works on
     webOS 6's Chromium 79, flexbox `gap` needs Chrome 84. Buttons keep
     their own width (justify-self) as align-self did in the flex column. */
  .page {
    padding: var(--page-pad);
    display: grid;
    grid-template-columns: minmax(0, 1fr);
    align-content: start;
    row-gap: 24px;
  }

  h1 {
    font-size: var(--font-2xl);
    margin: 0;
  }

  .label {
    font-size: var(--font-md);
    color: var(--text-secondary);
  }

  strong {
    color: var(--text-primary);
  }

  .back-btn {
    justify-self: start;
    margin-top: 12px;
    padding: 12px 24px;
    font-size: var(--font-sm);
    font-family: inherit;
    background: var(--bg-elevated);
    color: var(--text-primary);
    border: 2px solid var(--border);
    border-radius: 8px;
    cursor: pointer;
  }

  .status, .error { font-size: var(--font-md); margin: 0; }
  .error { color: #fca5a5; }

  .pair-btn {
    justify-self: start;
    margin-top: 32px;
    padding: 14px 28px;
    font-size: var(--font-sm);
    font-family: inherit;
    background: transparent;
    color: var(--text-primary);
    border: 2px solid var(--border);
    border-radius: 8px;
    cursor: pointer;
  }
  .pair-btn:focus {
    border-color: var(--accent, #7c6af7);
    outline: none;
  }
</style>
