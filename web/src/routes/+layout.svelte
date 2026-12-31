<script lang="ts">
  import { onMount } from 'svelte';
  import { goto } from '$app/navigation';
  import { page } from '#lib/stores/page.svelte.ts';
  import { api, authApi, userApi, setApiBase, setBearerToken, trackAuthBootstrap } from '#lib/api.ts';
  import type { SwitchableUser } from '#lib/api.ts';
  import {
    isTauri, setServerUrl, getStoredTokens, reloadApp, onOpenServerSettings,
    onCloseToTray, pauseVisibleVideos, homeKnown,
  } from '#lib/native.ts';
  import { atHome, followHome, leaveBox, startServer, withoutMain } from '#lib/home.ts';
  import OfflineWarning from '#lib/components/OfflineWarning.svelte';
  import { connectToServer, errorText, originOf, type ConnectResult } from '#lib/serverConnect.ts';
  import { rememberSetupDone, setupKnownDone } from '#lib/setupStatusCache.ts';
  import { isOutpost } from '#lib/outpost.ts';
  import ServerConnectForm from '#lib/components/ServerConnectForm.svelte';
  import { derived, writable } from 'svelte/store';
  import Logo from '#lib/components/Logo.svelte';
  import ToastContainer from '#lib/components/ToastContainer.svelte';
  import NotificationBell from '#lib/components/NotificationBell.svelte';
  import NotificationPanel from '#lib/components/NotificationPanel.svelte';
  import AudioPlayer from '#lib/components/AudioPlayer.svelte';
  import { theme } from '#lib/stores/theme.ts';
  import { playbackTransfers, liveNotifications } from '#lib/stores/notifications.ts';
  import { liveSessionUser, syncLiveSession } from '#lib/stores/liveSession.ts';
  import {
    pendingRequestCount,
    refreshPendingRequests,
    resetPendingRequests,
    changesPendingQueue,
    pendingBadgeText,
  } from '#lib/stores/pendingRequests.ts';
  import { capabilities, loadCapabilities } from '#lib/stores/capabilities.ts';
  import { requestQuota, loadRequestQuota, resetRequestQuota } from '#lib/stores/requestAccess.ts';
  import { liveTVNavVisible, requestsNavVisible } from '#lib/featureGates.ts';
  import JobsBanner from '#lib/components/JobsBanner.svelte';
  import { itemApi, getClientName } from '#lib/api.ts';
  import { audio } from '#lib/stores/audio.ts';
  import { currentTrack } from '#lib/stores/audio.ts';
  import { transferAction } from '#lib/playback-transfer.ts';
  import { applyAccountLocale, initLocale, t, i18n, type MessageKey } from '#lib/i18n/index.svelte.ts';

  $: hasAudio = $currentTrack !== null;

  let currentTheme: 'light' | 'dark' | 'system';
  theme.subscribe(v => { currentTheme = v; });

  let checking = true;

  // Desktop (Tauri) server state. All of it stays at its default in the
  // browser, where isTauri() is false.
  const desktop = isTauri();
  // No server saved yet: render the first-run "connect to your server"
  // screen instead of the app.
  let needsServerUrl = false;
  // The saved server didn't answer at startup: render a "can't connect"
  // screen (retry / change server) instead of a sign-in page whose every
  // request would fail. serverUrlForm swaps that screen for the address
  // field.
  let storedServerUrl: string | null = null;
  let serverUnreachable = '';
  let serverUrlForm = false;
  let retrying = false;

  // The server that the desktop app starts on says who is signed in there: maybe
  // nobody, whatever the last page has left behind.
  const started = writable(false);
  const isAuthPage = derived([page, started], ([$p]) =>
    $p.url.pathname === '/login' ||
    $p.url.pathname.startsWith('/setup') ||
    $p.url.pathname === '/privacy' ||
    $p.url.pathname === '/account-deletion' ||
    // The desktop server page is where a signed-out user changes the
    // server; signed out, it renders without the app's navigation.
    ($p.url.pathname.startsWith('/native/server') && !api.getUser())
  );

  // Admin "view as" impersonation state — per-tab via sessionStorage.
  // Refreshed on every route change so closing the tab or hitting Exit
  // immediately drops the banner.
  let viewAsTarget: { id: string; username: string } | null = null;
  $: if ($page) viewAsTarget = api.getViewAs();

  function exitViewAs() {
    api.setViewAs(null);
    // Hard reload so every cached fetch (hub rows, libraries list)
    // re-fires without view_as and the UI snaps back to the admin view.
    window.location.reload();
  }

  // User switcher state
  let currentUsername = '';
  let isAdmin = false;
  let switcherOpen = false;
  let switchableUsers: SwitchableUser[] = [];
  let switchTarget: SwitchableUser | null = null;
  let pinDigits = '';
  let pinError = '';
  let switching = false;
  let notifOpen = false;

  let stopFollowingHome = () => {};
  onMount(() => () => stopFollowingHome());

  onMount(async () => {
    theme.init();
    // Before anything renders past the splash: this device's language (its
    // saved choice, else the browser's), so no screen flashes in English.
    await initLocale();

    // Tauri first-run gate: every API call needs a server URL. If
    // the user hasn't picked one, render the setup screen and skip
    // the rest of bootstrap until they do. Same-origin browser
    // builds skip this entirely (isTauri() returns false).
    if (desktop) {
      // Tray menu "Change server…": reachable from any screen.
      void onOpenServerSettings(() => {
        if (needsServerUrl) return; // the address field is already showing
        if (serverUnreachable) { serverUrlForm = true; return; }
        goto('/native/server');
      });
      // Close button → hidden to the tray: stop a video, keep music going.
      void onCloseToTray(() => { pauseVisibleVideos(); });
      let stored: string | null = null;
      try {
        // The main server, or the box at home when there is one and it answers.
        stored = await startServer();
        started.set(true);
      } catch (e) {
        // An unreadable settings file must not leave the splash up forever.
        console.warn('reading the saved server URL failed', e);
      }
      if (!stored) {
        needsServerUrl = true;
        checking = false;
        return;
      }
      storedServerUrl = stored;
      setApiBase(stored.replace(/\/$/, '') + '/api/v1');
      // Hydrate the bearer cache so the very first authed request
      // (setupStatus / refresh / etc.) carries Authorization. If the
      // stored access token is expired the wrapper's auto-refresh
      // path picks up the stored refresh token and rotates both —
      // same flow as a 401 mid-session.
      const tokens = await getStoredTokens(stored);
      // A profile that was opened with its PIN has no refresh token: it is
      // signed in for the hour that its access token lasts.
      if (tokens.access_token) {
        setBearerToken(tokens.access_token, tokens.refresh_token, tokens.asset_token);
      }
      // From here on, whatever comes of the rest: the box may answer when the
      // main server doesn't.
      stopFollowingHome = followHome();
    }

    // Capabilities is public — kick off the fetch as soon as the API base
    // is known (in the desktop client that is only after the block above),
    // so feature-gated UI (Download button, etc.) has a value by the time it
    // renders. Non-blocking.
    void loadCapabilities();

    // A server whose setup this device has seen done renders at once; the
    // check runs in the background and still redirects (or, desktop, shows
    // the can't-connect screen) if it must. Otherwise the splash waits.
    const setupServer = desktop ? (storedServerUrl ?? '') : window.location.origin;
    const setupCheck = checkSetup(setupServer);
    if (!setupKnownDone(setupServer) && !(await setupCheck)) return;
    checking = false;

    // Auth-callback bootstrap: every SSO/SAML/OIDC handler sets httpOnly
    // auth cookies on the redirect, but the SPA's per-route auth gate
    // checks localStorage.onscreen_user (which can't be written from a
    // server response). On marker query params we hit /auth/refresh,
    // which validates the cookie and returns the user info we need.
    // Without this, the user signs in upstream, lands on /, the gate
    // sees no localStorage user, and bounces to /login — silent loop.
    // Through api.refreshSession, never a raw fetch: the refresh cookie is
    // shared by every tab, and a refresh racing another tab's is reuse,
    // which signs the user out on every device. A successful refresh stores
    // the user (api.setUser) — here or in the tab that beat us to it — and
    // the "Load current user info" step below picks it up. Registered with
    // trackAuthBootstrap so the home page's gate waits for exactly this
    // refresh, however long it queues behind another tab's.
    const authCallbackMarker =
      $page.url.searchParams.get('google_auth') === '1' ||
      $page.url.searchParams.get('oidc_auth') === '1' ||
      $page.url.searchParams.get('saml_auth') === '1';
    if (authCallbackMarker) {
      try {
        await trackAuthBootstrap(api.refreshSession());
      } catch { /* no verdict on the cookies: the gate sends the user to /login */ }
      // Strip every known marker so refresh doesn't re-trigger the loop.
      const url = new URL(window.location.href);
      url.searchParams.delete('google_auth');
      url.searchParams.delete('oidc_auth');
      url.searchParams.delete('saml_auth');
      window.history.replaceState({}, '', url.pathname + (url.search ? url.search : ''));
    }

    // Load current user info (after an SSO landing: whoever the refresh
    // above stored)
    liveFeedsReady = true;
    syncLiveFeeds();
    const user = api.getUser();
    if (user) {
      currentUsername = user.username;
      isAdmin = user.is_admin;
      // The account's interface language follows the user across devices.
      // Never blocks or breaks startup: any failure keeps the device's language.
      Promise.resolve()
        .then(() => userApi.getPreferences())
        .then((p) => applyAccountLocale(p.ui_language))
        .catch(() => {});
    }

    // Cross-device "play on this device" receiver. The originator
    // posts to /playback/transfer; the broker fans out per-user;
    // each connected client reaches this subscription. Filter on
    // target_client_name === own client name so only the chosen
    // device starts playback. Audio routes to the player at the sent
    // position (audio.play's startMS — the AudioPlayer seeks there once
    // the element has metadata); everything else navigates to
    // /watch/{id}?at=position so the watch page resumes at that offset.
    playbackTransfers.subscribe(async (evt) => {
      if (!evt) return;
      if (evt.targetClientName !== getClientName()) return;
      try {
        const detail = await itemApi.get(evt.itemId);
        const action = transferAction(detail, evt.positionMs);
        if (action.kind === 'audio') {
          audio.play([action.track], 0, action.startMS);
        } else {
          goto(action.href);
        }
      } catch (e) {
        console.warn('playback transfer: load item failed', e);
      }
    });
  });

  // GET /setup/status: false when the page has gone to /setup or to the
  // desktop's can't-connect screen, so startup stops there. Remembers the
  // answer for the next load (#lib/setupStatusCache).
  async function checkSetup(server: string): Promise<boolean> {
    try {
      const status = await authApi.setupStatus();
      rememberSetupDone(server, !status.setup_required);
      if (status.setup_required && !$page.url.pathname.startsWith('/setup')) {
        checking = false;
        // Setup ends signed in (an in-app goto): the feeds start then.
        liveFeedsReady = true;
        goto('/setup');
        return false;
      }
    } catch (e) {
      console.warn('setup status check failed', e);
      // Desktop: the saved server didn't answer. Find out why (down, wrong
      // address, CORS) and say so, rather than falling through to a sign-in
      // page that can never work and has no way back to the server setting.
      if (desktop && storedServerUrl) {
        try {
          await connectToServer(storedServerUrl);
        } catch (why) {
          // The box gave the shell its proof, but the page no answer: the main server.
          if ($atHome !== null && (await leaveBox())) return false;
          serverUnreachable = errorText(why);
          checking = false;
          return false;
        }
      }
    }
    return true;
  }

  // Admin nav badge: a new request landed in the approval queue (pushed over
  // the notification SSE stream) → re-read the pending count now.
  onMount(() =>
    liveNotifications.subscribe((n) => {
      if (n && isAdmin && changesPendingQueue(n.type)) refreshPendingRequests(true);
    })
  );

  async function openSwitcher() {
    switcherOpen = true;
    switchTarget = null;
    pinDigits = '';
    pinError = '';
    try {
      switchableUsers = await userApi.listSwitchable();
    } catch { switchableUsers = []; }
  }

  function closeSwitcher() {
    switcherOpen = false;
    switchTarget = null;
    pinDigits = '';
    pinError = '';
  }

  function selectUser(user: SwitchableUser) {
    if (!user.has_pin) return;
    switchTarget = user;
    pinDigits = '';
    pinError = '';
  }

  function handleSwitchPinInput(e: Event) {
    const input = e.target as HTMLInputElement;
    input.value = input.value.replace(/\D/g, '').slice(0, 4);
    pinDigits = input.value;
    if (pinDigits.length === 4) {
      submitPinSwitch();
    }
  }

  // On the box at home, while the main server gives no answer: the way back into
  // this account may be closed until it does. Asked then, and only then.
  let warning: { text: string; action: string; onanswer: (goOn: boolean) => void } | null = null;
  async function agreed(text: MessageKey, action: MessageKey): Promise<boolean> {
    if ($atHome === null || !(await withoutMain())) return true;
    const goOn = await new Promise<boolean>((onanswer) => (warning = { text: t(text), action: t(action), onanswer }));
    warning = null;
    return goOn;
  }

  async function submitPinSwitch() {
    if (!switchTarget || pinDigits.length !== 4) return;
    switching = true;
    pinError = '';
    if (!(await agreed('switcher.offline', 'switcher.anyway'))) {
      switching = false;
      closeSwitcher();
      return;
    }
    try {
      const pair = await userApi.pinSwitch(switchTarget.id, pinDigits);
      const newUser = { user_id: pair.user_id, username: pair.username, is_admin: pair.is_admin };
      api.setUser(newUser);
      currentUsername = newUser.username;
      isAdmin = newUser.is_admin;
      syncLiveFeeds();
      closeSwitcher();
      window.location.href = '/';
    } catch (e: unknown) {
      pinError = e instanceof Error ? e.message : t('switcher.invalidPin');
      pinDigits = '';
    } finally {
      switching = false;
    }
  }

  // A browser sign-out waits its turn behind any other tab's session refresh
  // (api.revokeSession), which can take a while. Show that it's under way
  // and ignore repeat clicks, but go to /login only once it finishes: a page
  // that looks signed out invites closing or reloading it, and unloading the
  // page aborts the logout request, leaving the session alive on the server.
  let signingOut = false;

  // A backstop, not the usual bound: api.revokeSession caps its own waits
  // and POSTs (cookie mode: at most a 35 s wait for its turn, then a 20 s
  // POST; bearer mode: 20 s per POST). Past this, something else hangs (a
  // refresh the window already had running, the native token store), and
  // the local sign-out goes ahead rather than leaving the button stuck on
  // "Signing out…" until a reload.
  const LOGOUT_SETTLE_CAP_MS = 60_000;

  let asking = false;
  async function logout() {
    if (signingOut || asking) return;
    if ($atHome !== null) {
      asking = true;
      const goOn = await agreed('shell.signOutOffline', 'shell.signOutAnyway');
      asking = false;
      if (!goOn) return;
    }
    signingOut = true;
    // Stopped now, not after the revoke; syncLiveFeeds leaves them stopped
    // while signingOut holds.
    syncLiveSession(null);
    resetPendingRequests();
    resetRequestQuota();
    let capTimer: ReturnType<typeof setTimeout> | undefined;
    await Promise.race([
      (async () => { try { await authApi.logout(); } catch { /* ignore */ } })(),
      new Promise<void>((resolve) => { capTimer = setTimeout(resolve, LOGOUT_SETTLE_CAP_MS); }),
    ]);
    clearTimeout(capTimer);
    api.setUser(null);
    // Signed out on both servers. Where to sign in next is decided anew: on the
    // main one, or on the box at home when that can't be reached.
    if (desktop && ($atHome !== null || (await homeKnown().catch(() => false)))) {
      reloadApp();
      return;
    }
    try {
      await goto('/login');
    } finally {
      // The layout outlives the sign-out: after the next sign-in the button
      // must work again.
      signingOut = false;
    }
  }

  // Click-outside to close the notification panel. Must ignore clicks inside
  // the bell/panel itself — otherwise the same click that opens the bell bubbles
  // to the window and closes it in the same event, so the panel never appears.
  function handleWindowClick(e: MouseEvent) {
    if (!notifOpen) return;
    const target = e.target as Node | null;
    const wrap = document.querySelector('.notif-wrapper');
    if (wrap && target && wrap.contains(target)) return;
    notifOpen = false;
  }

  // First-run / can't-connect screens: save the tested server and start the
  // app over against it. Reloading is cheaper than re-wiring every module
  // that cached the old (or missing) API base. On a change of server Rust
  // drops the stored tokens before saving, so nothing the old server issued
  // is sent to the new one; the old server's user goes too, or the app would
  // reopen as that user (admin links and all) against the new server. No
  // revoke: from the can't-connect screen the old server isn't answering.
  async function saveServerUrl(result: ConnectResult) {
    await setServerUrl(result.url);
    if (originOf(result.url) !== originOf(storedServerUrl)) api.setUser(null);
    reloadApp();
  }

  function retryServer() {
    retrying = true;
    window.location.reload();
  }

  $: path = $page.url.pathname;

  // The notifications stream and the jobs poll follow the signed-in user
  // (#lib/stores/liveSession), synced on every navigation below: a sign-in
  // (an in-app goto from /login, which doesn't remount this layout) starts
  // them, a sign-out stops them, a different user restarts them. Not before
  // onMount has set the API base (desktop) and stored any SSO landing's user,
  // and not while a sign-out is under way.
  let liveFeedsReady = false;
  function syncLiveFeeds() {
    if (!liveFeedsReady || signingOut) return;
    const u = api.getUser();
    const userId = u ? (u.user_id ?? u.username ?? '') : null;
    const prev = liveSessionUser();
    if (userId === prev) return;
    // The previous account's request badge and allowance don't carry over.
    if (prev !== null) {
      resetPendingRequests();
      resetRequestQuota();
    }
    syncLiveSession(userId);
  }

  // Re-read user info on every navigation so isAdmin updates after login.
  let signedIn = false;
  $: if (path || $started) {
    const u = api.getUser();
    if (u) {
      currentUsername = u.username;
      isAdmin = u.is_admin;
      signedIn = true;
    } else {
      isAdmin = false;
      signedIn = false;
    }
    syncLiveFeeds();
  }

  // The account's request allowance gates the Requests link: loaded once
  // signed in, and retried on a later navigation if it failed (null).
  $: if (!checking && path && signedIn && !$requestQuota) loadRequestQuota();

  // Optional sections only appear once the server says they apply (see
  // lib/featureGates): no Requests link for an account that can't request or
  // on a server without requests, no Live TV link without a tuner. Admins
  // keep both.
  $: showRequestsNav = requestsNavVisible($capabilities, $requestQuota, isAdmin);
  // This server is an outpost: it has a page about what it keeps.
  let onOutpost = false;
  $: if (!checking) void isOutpost().then((yes) => (onOutpost = yes));
  $: showLiveTVNav = liveTVNavVisible($capabilities, isAdmin);

  // Keep the admin's pending-requests badge fresh on load and on every
  // navigation (throttled in the store); clear it for non-admins.
  $: if (!checking && path && isAdmin) {
    refreshPendingRequests();
  } else if (!isAdmin) {
    resetPendingRequests();
  }
</script>

<svelte:window on:click={handleWindowClick} />
<ToastContainer />

{#if checking}
  <div class="splash">
    <Logo size="lg" wordmark={false} />
  </div>
{:else if needsServerUrl || (serverUnreachable && serverUrlForm)}
  <!-- Desktop: pick the OnScreen server before anything else (first run),
       or change it when the saved one can't be reached. -->
  <div class="server-setup">
    <div class="server-setup-card">
      <Logo size="lg" />
      <h1>{needsServerUrl ? $i18n('server.connectTitle') : $i18n('server.changeTitle')}</h1>
      <p class="server-setup-help">
        {#each $i18n.rich('server.help', {
          example1: '192.168.1.50:7070', example2: 'nas.local:7070',
          example3: 'https://onscreen.example.com', https: 'https://', http: 'http://',
        }) as seg}{#if seg.param}<code>{seg.text}</code>{:else}{seg.text}{/if}{/each}
      </p>
      <ServerConnectForm
        initial={needsServerUrl ? '' : (storedServerUrl ?? '')}
        autofocus
        onConnected={saveServerUrl}
      />
      {#if serverUnreachable}
        <button type="button" class="server-setup-link" on:click={() => { serverUrlForm = false; }}>
          {$i18n('common.back')}
        </button>
      {/if}
      <p class="server-setup-note">
        {#each $i18n.rich('server.savedNote', { changeServer: $i18n('login.changeServer'), server: $i18n('nav.server') }) as seg}{#if seg.param}<strong>{seg.text}</strong>{:else}{seg.text}{/if}{/each}
      </p>
    </div>
  </div>
{:else if serverUnreachable}
  <!-- Desktop: the saved server didn't answer at startup. -->
  <div class="server-setup">
    <div class="server-setup-card" role="alert">
      <Logo size="lg" />
      <h1>{$i18n('server.cantConnect')}</h1>
      <p class="server-setup-help">
        <code>{storedServerUrl}</code>
      </p>
      <div class="server-setup-error">{serverUnreachable}</div>
      <div class="server-setup-actions">
        <button type="button" class="server-setup-primary" disabled={retrying} on:click={retryServer}>
          {retrying ? $i18n('common.retrying') : $i18n('common.tryAgain')}
        </button>
        <button type="button" class="server-setup-secondary" on:click={() => { serverUrlForm = true; }}>
          {$i18n('server.change')}
        </button>
      </div>
    </div>
  </div>
{:else if $isAuthPage}
  <slot />
{:else}
  <div class="shell">
    <aside class="sidebar">
      <a href="/" class="brand">
        <Logo size="sm" />
      </a>

      <nav>
        <a href="/" class="nav-link" class:active={path === '/' || path.startsWith('/libraries')}>
          <svg viewBox="0 0 20 20" fill="currentColor" width="16" height="16">
            <path d="M10.707 2.293a1 1 0 00-1.414 0l-7 7a1 1 0 001.414 1.414L4 10.414V17a1 1 0 001 1h2a1 1 0 001-1v-2a1 1 0 011-1h2a1 1 0 011 1v2a1 1 0 001 1h2a1 1 0 001-1v-6.586l.293.293a1 1 0 001.414-1.414l-7-7z"/>
          </svg>
          {$i18n('nav.home')}
        </a>
        <a href="/search" class="nav-link" class:active={path.startsWith('/search')}>
          <svg viewBox="0 0 20 20" fill="currentColor" width="16" height="16">
            <path fill-rule="evenodd" d="M9 3.5a5.5 5.5 0 100 11 5.5 5.5 0 000-11zM2 9a7 7 0 1112.452 4.391l3.328 3.329a.75.75 0 11-1.06 1.06l-3.329-3.328A7 7 0 012 9z" clip-rule="evenodd"/>
          </svg>
          {$i18n('nav.search')}
        </a>
        {#if isAdmin}
          <a href="/analytics" class="nav-link" class:active={path.startsWith('/analytics')}>
            <svg viewBox="0 0 20 20" fill="currentColor" width="16" height="16">
              <path d="M15.5 2A1.5 1.5 0 0014 3.5v13a1.5 1.5 0 003 0v-13A1.5 1.5 0 0015.5 2zM9.5 6A1.5 1.5 0 008 7.5v9a1.5 1.5 0 003 0v-9A1.5 1.5 0 009.5 6zM3.5 10A1.5 1.5 0 002 11.5v5a1.5 1.5 0 003 0v-5A1.5 1.5 0 003.5 10z"/>
            </svg>
            {$i18n('nav.analytics')}
          </a>
        {/if}
        <a href="/collections" class="nav-link" class:active={path.startsWith('/collections')}>
          <svg viewBox="0 0 20 20" fill="currentColor" width="16" height="16">
            <path d="M2 4.75A.75.75 0 012.75 4h14.5a.75.75 0 010 1.5H2.75A.75.75 0 012 4.75zm0 10.5a.75.75 0 01.75-.75h7.5a.75.75 0 010 1.5h-7.5a.75.75 0 01-.75-.75zM2 10a.75.75 0 01.75-.75h14.5a.75.75 0 010 1.5H2.75A.75.75 0 012 10z"/>
          </svg>
          {$i18n('nav.collections')}
        </a>
        <a href="/history" class="nav-link" class:active={path.startsWith('/history')}>
          <svg viewBox="0 0 20 20" fill="currentColor" width="16" height="16">
            <path fill-rule="evenodd" d="M10 18a8 8 0 100-16 8 8 0 000 16zm.75-13a.75.75 0 00-1.5 0v5c0 .414.336.75.75.75h3a.75.75 0 000-1.5h-2.25V5z" clip-rule="evenodd"/>
          </svg>
          {$i18n('nav.history')}
        </a>
        <!-- The caller's own stats; admins' server-wide numbers are Analytics. -->
        <a href="/stats" class="nav-link" class:active={path.startsWith('/stats') || path.startsWith('/year/')}>
          <svg viewBox="0 0 20 20" fill="currentColor" width="16" height="16">
            <path d="M12 9a1 1 0 01-1-1V3c0-.553.45-1.008.997-.93a7.004 7.004 0 015.933 5.933c.078.547-.378.997-.93.997h-5z"/>
            <path d="M8.003 4.07C8.55 3.992 9 4.447 9 5v5a1 1 0 001 1h5c.552 0 1.008.45.93.997A7.001 7.001 0 012 11a7.002 7.002 0 016.003-6.93z"/>
          </svg>
          {$i18n('nav.myStats')}
        </a>
        {#if showRequestsNav}
          <a href="/requests" class="nav-link" class:active={path.startsWith('/requests')}>
            <svg viewBox="0 0 20 20" fill="currentColor" width="16" height="16">
              <path fill-rule="evenodd" d="M10 18a8 8 0 100-16 8 8 0 000 16zM10 7a1 1 0 011 1v2h2a1 1 0 110 2h-2v2a1 1 0 11-2 0v-2H7a1 1 0 110-2h2V8a1 1 0 011-1z" clip-rule="evenodd"/>
            </svg>
            {$i18n('nav.requests')}
            {#if isAdmin && $pendingRequestCount > 0}
              <span
                class="nav-badge"
                title={$i18n.n('nav.requestsWaiting', $pendingRequestCount)}
                aria-label={$i18n('nav.requestsPending', { count: $pendingRequestCount })}
              >{pendingBadgeText($pendingRequestCount)}</span>
            {/if}
          </a>
        {/if}
        <a href="/favorites" class="nav-link" class:active={path.startsWith('/favorites')}>
          <svg viewBox="0 0 20 20" fill="currentColor" width="16" height="16">
            <path d="M9.653 16.915l-.005-.003-.019-.01a20.759 20.759 0 01-1.162-.682 22.045 22.045 0 01-2.582-1.9C4.045 12.733 2 10.352 2 7.5a4.5 4.5 0 018-2.828A4.5 4.5 0 0118 7.5c0 2.852-2.044 5.233-3.885 6.82a22.049 22.049 0 01-3.744 2.582l-.019.01-.005.003h-.002a.739.739 0 01-.69.001l-.002-.001z"/>
          </svg>
          {$i18n('nav.favorites')}
        </a>
        <!-- The caller's watching statuses (Plan to Watch, Watching, …). -->
        <a href="/watchlist" class="nav-link" class:active={path.startsWith('/watchlist')}>
          <svg viewBox="0 0 20 20" fill="currentColor" width="16" height="16">
            <path fill-rule="evenodd" d="M10 2c-1.716 0-3.408.106-5.07.31C3.806 2.45 3 3.414 3 4.517V17.25a.75.75 0 001.075.676L10 15.082l5.925 2.844A.75.75 0 0017 17.25V4.517c0-1.103-.806-2.068-1.93-2.207A41.403 41.403 0 0010 2z" clip-rule="evenodd"/>
          </svg>
          {$i18n('nav.watchlist')}
        </a>
        <a href="/playlists" class="nav-link" class:active={path.startsWith('/playlists')}>
          <svg viewBox="0 0 20 20" fill="currentColor" width="16" height="16">
            <path d="M3 5.75A.75.75 0 013.75 5h9.5a.75.75 0 010 1.5h-9.5A.75.75 0 013 5.75zm0 4A.75.75 0 013.75 9h9.5a.75.75 0 010 1.5h-9.5A.75.75 0 013 9.75zm0 4a.75.75 0 01.75-.75h5.5a.75.75 0 010 1.5h-5.5a.75.75 0 01-.75-.75z"/>
            <path d="M12.5 12.53v4.94a.5.5 0 00.77.42l3.7-2.47a.5.5 0 000-.84l-3.7-2.47a.5.5 0 00-.77.42z"/>
          </svg>
          {$i18n('nav.playlists')}
        </a>
        {#if showLiveTVNav}
          <a href="/tv/guide" class="nav-link" class:active={path.startsWith('/tv')}>
            <svg viewBox="0 0 20 20" fill="currentColor" width="16" height="16">
              <path fill-rule="evenodd" d="M2 4.25A2.25 2.25 0 014.25 2h11.5A2.25 2.25 0 0118 4.25v8.5A2.25 2.25 0 0115.75 15h-3.105a3.501 3.501 0 001.1 1.677A.75.75 0 0113.26 18H6.74a.75.75 0 01-.484-1.323A3.501 3.501 0 007.355 15H4.25A2.25 2.25 0 012 12.75v-8.5z" clip-rule="evenodd"/>
            </svg>
            {$i18n('nav.liveTv')}
          </a>
        {/if}
        {#if isAdmin}
          <a href="/profiles" class="nav-link" class:active={path.startsWith('/profiles')}>
            <svg viewBox="0 0 20 20" fill="currentColor" width="16" height="16">
              <path d="M7 8a3 3 0 100-6 3 3 0 000 6zM14.5 9a2.5 2.5 0 100-5 2.5 2.5 0 000 5zM1.615 16.428a1.224 1.224 0 01-.569-1.175 6.002 6.002 0 0111.908 0c.058.467-.172.92-.57 1.174A9.953 9.953 0 017 18a9.953 9.953 0 01-5.385-1.572zM14.5 16h-.106c.07-.297.088-.611.048-.933a7.47 7.47 0 00-1.588-3.755 4.502 4.502 0 015.874 2.636.818.818 0 01-.36.98A7.465 7.465 0 0114.5 16z"/>
            </svg>
            {$i18n('nav.profiles')}
          </a>
        {/if}
        <!-- Audio settings (ReplayGain + preamp) — in every build: the
             browser player honours them too. The page itself gates the
             desktop-only native-engine / exclusive-output controls on
             isTauri(). Available to any signed-in user since the settings
             are per-device, not per-account. -->
        <a href="/native/audio" class="nav-link" class:active={path.startsWith('/native/audio')}>
          <svg viewBox="0 0 20 20" fill="currentColor" width="16" height="16">
            <path d="M10 3.75a2 2 0 10-4 0v10.5a2 2 0 104 0v-8.5a.75.75 0 011.5 0v6.5a2 2 0 104 0v-3.5a.75.75 0 011.5 0v1a.75.75 0 001.5 0v-1a2.25 2.25 0 00-4.5 0v3.5a.5.5 0 11-1 0v-6.5a2.25 2.25 0 00-4.5 0v8.5a.5.5 0 11-1 0V3.75z"/>
          </svg>
          {$i18n('nav.audio')}
        </a>
        <!-- Desktop only: which OnScreen server this device talks to — change
             it or disconnect. Every user, not just admins: it's a setting
             of this device, not of the server. -->
        {#if desktop}
          <a href="/native/server" class="nav-link" class:active={path.startsWith('/native/server')}>
            <svg viewBox="0 0 20 20" fill="currentColor" width="16" height="16">
              <path d="M4.632 3.533A2 2 0 016.577 2h6.846a2 2 0 011.945 1.533l1.976 8.234A3.489 3.489 0 0016 11.5H4c-.476 0-.93.095-1.344.267l1.976-8.234z"/>
              <path fill-rule="evenodd" d="M4 13a2 2 0 100 4h12a2 2 0 100-4H4zm11.24 2a.75.75 0 01.75-.75H16a.75.75 0 01.75.75v.01a.75.75 0 01-.75.75h-.01a.75.75 0 01-.75-.75V15zm-2.25-.75a.75.75 0 00-.75.75v.01c0 .414.336.75.75.75H13a.75.75 0 00.75-.75V15a.75.75 0 00-.75-.75h-.01z" clip-rule="evenodd"/>
            </svg>
            {$i18n('nav.server')}
          </a>
        {/if}
        {#if isAdmin}
          <a href="/settings" class="nav-link" class:active={path.startsWith('/settings')}>
            <svg viewBox="0 0 20 20" fill="currentColor" width="16" height="16">
              <path fill-rule="evenodd" d="M7.84 1.804A1 1 0 018.82 1h2.36a1 1 0 01.98.804l.331 1.652a6.993 6.993 0 011.929 1.115l1.598-.54a1 1 0 011.186.447l1.18 2.044a1 1 0 01-.205 1.251l-1.267 1.113a7.047 7.047 0 010 2.228l1.267 1.113a1 1 0 01.205 1.251l-1.18 2.044a1 1 0 01-1.186.447l-1.598-.54a6.993 6.993 0 01-1.929 1.115l-.33 1.652a1 1 0 01-.98.804H8.82a1 1 0 01-.98-.804l-.331-1.652a6.993 6.993 0 01-1.929-1.115l-1.598.54a1 1 0 01-1.186-.447l-1.18-2.044a1 1 0 01.205-1.251l1.267-1.113a7.047 7.047 0 010-2.228L1.808 8.465a1 1 0 01-.205-1.251l1.18-2.044a1 1 0 011.186-.447l1.598.54A6.993 6.993 0 017.51 3.456l.33-1.652zM10 13a3 3 0 100-6 3 3 0 000 6z" clip-rule="evenodd"/>
            </svg>
            {$i18n('nav.settings')}
          </a>
        {/if}
        {#if onOutpost}
          <!-- What this outpost keeps at home, for everybody who lives there. -->
          <a href="/outpost" class="nav-link" class:active={path.startsWith('/outpost')}>
            <svg viewBox="0 0 20 20" fill="currentColor" width="16" height="16">
              <path fill-rule="evenodd" d="M9.293 2.293a1 1 0 011.414 0l7 7A1 1 0 0117 11h-1v6a1 1 0 01-1 1h-2a1 1 0 01-1-1v-3a1 1 0 00-1-1H9a1 1 0 00-1 1v3a1 1 0 01-1 1H5a1 1 0 01-1-1v-6H3a1 1 0 01-.707-1.707l7-7z" clip-rule="evenodd"/>
            </svg>
            {$i18n('nav.outpost')}
          </a>
        {/if}
        <!-- Every user, admins included: the account page also holds the
             per-user digest email opt-in and the link to My stats. -->
        <a href="/account" class="nav-link" class:active={path.startsWith('/account')}>
          <svg viewBox="0 0 20 20" fill="currentColor" width="16" height="16">
            <path fill-rule="evenodd" d="M18 10a8 8 0 11-16 0 8 8 0 0116 0zm-5.5-2.5a2.5 2.5 0 11-5 0 2.5 2.5 0 015 0zM10 12a4.978 4.978 0 00-3.462 1.393A5.99 5.99 0 0010 15a5.99 5.99 0 003.462-1.607A4.978 4.978 0 0010 12z" clip-rule="evenodd"/>
          </svg>
          {$i18n('nav.account')}
        </a>
      </nav>

      <div class="sidebar-foot">
        <div class="notif-wrapper">
          <NotificationBell bind:open={notifOpen} />
          {#if notifOpen}
            <NotificationPanel on:close={() => { notifOpen = false; }} />
          {/if}
        </div>
        <button class="theme-toggle" aria-label={$i18n('shell.toggleTheme')} on:click={() => theme.toggle()}>
          {#if currentTheme === 'light' || (currentTheme === 'system' && typeof window !== 'undefined' && window.matchMedia('(prefers-color-scheme: light)').matches)}
            <svg viewBox="0 0 20 20" fill="currentColor" width="15" height="15"><path d="M17.293 13.293A8 8 0 016.707 2.707a8.001 8.001 0 1010.586 10.586z"/></svg>
            {$i18n('shell.darkMode')}
          {:else}
            <svg viewBox="0 0 20 20" fill="currentColor" width="15" height="15"><path fill-rule="evenodd" d="M10 2a1 1 0 011 1v1a1 1 0 11-2 0V3a1 1 0 011-1zm4 8a4 4 0 11-8 0 4 4 0 018 0zm-.464 4.95l.707.707a1 1 0 001.414-1.414l-.707-.707a1 1 0 00-1.414 1.414zm2.12-10.607a1 1 0 010 1.414l-.706.707a1 1 0 11-1.414-1.414l.707-.707a1 1 0 011.414 0zM17 11a1 1 0 100-2h-1a1 1 0 100 2h1zm-7 4a1 1 0 011 1v1a1 1 0 11-2 0v-1a1 1 0 011-1zM5.05 6.464A1 1 0 106.465 5.05l-.708-.707a1 1 0 00-1.414 1.414l.707.707zm1.414 8.486l-.707.707a1 1 0 01-1.414-1.414l.707-.707a1 1 0 011.414 1.414zM4 11a1 1 0 100-2H3a1 1 0 000 2h1z" clip-rule="evenodd"/></svg>
            {$i18n('shell.lightMode')}
          {/if}
        </button>
        <button class="user-switch-btn" aria-label={$i18n('shell.switchUser')} on:click={openSwitcher}>
          <svg viewBox="0 0 20 20" fill="currentColor" width="15" height="15">
            <path fill-rule="evenodd" d="M18 10a8 8 0 11-16 0 8 8 0 0116 0zm-5.5-2.5a2.5 2.5 0 11-5 0 2.5 2.5 0 015 0zM10 12a4.978 4.978 0 00-3.462 1.393A5.99 5.99 0 0010 15a5.99 5.99 0 003.462-1.607A4.978 4.978 0 0010 12z" clip-rule="evenodd"/>
          </svg>
          {currentUsername || $i18n('shell.userFallback')}
          <svg viewBox="0 0 20 20" fill="currentColor" width="12" height="12" class="chevron">
            <path fill-rule="evenodd" d="M5.23 7.21a.75.75 0 011.06.02L10 11.168l3.71-3.938a.75.75 0 111.08 1.04l-4.25 4.5a.75.75 0 01-1.08 0l-4.25-4.5a.75.75 0 01.02-1.06z" clip-rule="evenodd"/>
          </svg>
        </button>
        <button
          class="signout"
          aria-label={signingOut ? $i18n('shell.signingOut') : $i18n('shell.signOut')}
          aria-busy={signingOut}
          disabled={signingOut}
          on:click={logout}
        >
          <svg viewBox="0 0 20 20" fill="currentColor" width="15" height="15">
            <path fill-rule="evenodd" d="M3 4.25A2.25 2.25 0 015.25 2h5.5A2.25 2.25 0 0113 4.25v2a.75.75 0 01-1.5 0v-2a.75.75 0 00-.75-.75h-5.5a.75.75 0 00-.75.75v11.5c0 .414.336.75.75.75h5.5a.75.75 0 00.75-.75v-2a.75.75 0 011.5 0v2A2.25 2.25 0 0110.75 18h-5.5A2.25 2.25 0 013 15.75V4.25z" clip-rule="evenodd"/>
            <path fill-rule="evenodd" d="M6 10a.75.75 0 01.75-.75h9.546l-1.048-.943a.75.75 0 111.004-1.114l2.5 2.25a.75.75 0 010 1.114l-2.5 2.25a.75.75 0 11-1.004-1.114l1.048-.943H6.75A.75.75 0 016 10z" clip-rule="evenodd"/>
          </svg>
          {signingOut ? $i18n('shell.signingOut') : $i18n('shell.signOut')}
        </button>
      </div>
    </aside>

    <main class="main" class:has-audio={hasAudio} class:has-impersonation={viewAsTarget !== null}>
      {#if viewAsTarget}
        <div class="impersonation-banner" role="status">
          <span class="impersonation-label">
            {#each $i18n.rich('shell.viewingAs', { name: viewAsTarget.username }) as seg}{#if seg.param}<strong>{seg.text}</strong>{:else}{seg.text}{/if}{/each}
          </span>
          <button type="button" class="impersonation-exit" on:click={exitViewAs}>
            {$i18n('shell.exitViewAs')}
          </button>
        </div>
      {/if}
      <JobsBanner />
      <slot />
    </main>
    <AudioPlayer />
  </div>

  {#if warning}
    <OfflineWarning {...warning} />
  {/if}
  {#if switcherOpen}
    <!-- svelte-ignore a11y-click-events-have-key-events -- backdrop dismiss does not need keyboard equivalent; Escape is handled elsewhere -->
    <!-- svelte-ignore a11y-no-static-element-interactions -- backdrop is a click-to-dismiss overlay, not interactive content -->
    <div class="switcher-backdrop" on:click={closeSwitcher}>
      <!-- svelte-ignore a11y-click-events-have-key-events -- stopPropagation only, not a real click handler -->
      <!-- svelte-ignore a11y-no-static-element-interactions -- panel container, not an interactive element -->
      <div class="switcher-panel" on:click|stopPropagation>
        <div class="switcher-header">
          <span>{$i18n('switcher.title')}</span>
          <button class="switcher-close" aria-label={$i18n('switcher.close')} on:click={closeSwitcher}>
            <svg viewBox="0 0 20 20" fill="currentColor" width="16" height="16">
              <path d="M6.28 5.22a.75.75 0 00-1.06 1.06L8.94 10l-3.72 3.72a.75.75 0 101.06 1.06L10 11.06l3.72 3.72a.75.75 0 101.06-1.06L11.06 10l3.72-3.72a.75.75 0 00-1.06-1.06L10 8.94 6.28 5.22z"/>
            </svg>
          </button>
        </div>

        {#if !switchTarget}
          <div class="switcher-list">
            {#each switchableUsers as user}
              <button
                class="switcher-user"
                class:disabled={!user.has_pin}
                disabled={!user.has_pin}
                on:click={() => selectUser(user)}
              >
                <div class="switcher-avatar">
                  {user.username.charAt(0).toUpperCase()}
                </div>
                <div class="switcher-info">
                  <span class="switcher-name">{user.username}</span>
                  {#if user.is_admin}
                    <span class="switcher-badge">{$i18n('common.admin')}</span>
                  {/if}
                </div>
                {#if !user.has_pin}
                  <span class="switcher-no-pin">{$i18n('switcher.noPin')}</span>
                {/if}
              </button>
            {/each}
          </div>
        {:else}
          <div class="switcher-pin">
            <button class="switcher-back" on:click={() => { switchTarget = null; pinDigits = ''; pinError = ''; }}>
              <svg viewBox="0 0 20 20" fill="currentColor" width="14" height="14">
                <path fill-rule="evenodd" d="M17 10a.75.75 0 01-.75.75H5.612l4.158 3.96a.75.75 0 11-1.04 1.08l-5.5-5.25a.75.75 0 010-1.08l5.5-5.25a.75.75 0 011.04 1.08L5.612 9.25H16.25A.75.75 0 0117 10z" clip-rule="evenodd"/>
              </svg>
              {$i18n('common.back')}
            </button>
            <div class="switcher-pin-user">
              <div class="switcher-avatar lg">
                {switchTarget.username.charAt(0).toUpperCase()}
              </div>
              <span>{switchTarget.username}</span>
            </div>
            <label class="switcher-pin-label" for="switcher-pin-input">{$i18n('switcher.enterPin')}</label>
            <input
              id="switcher-pin-input"
              class="switcher-pin-input"
              type="password"
              inputmode="numeric"
              pattern={'\\d{4}'}
              maxlength="4"
              value={pinDigits}
              on:input={handleSwitchPinInput}
              placeholder="----"
              autocomplete="off"
              disabled={switching}
            />
            {#if pinError}
              <div class="switcher-pin-error">{pinError}</div>
            {/if}
            {#if switching}
              <div class="switcher-pin-loading">{$i18n('switcher.switching')}</div>
            {/if}
          </div>
        {/if}
      </div>
    </div>
  {/if}
{/if}

<style>
  :global(:root), :global([data-theme="dark"]) {
    /* Hint native form controls (select option lists, date/time pickers,
     * scrollbars, file input buttons) to render with the dark system
     * palette instead of the light default. Without this the options
     * popup on <select> kept coming back as white-on-dark-text, which
     * looked like a bug. */
    color-scheme: dark;

    --bg-primary: #07070d;
    --bg-secondary: #0c0c15;
    --bg-elevated: #111118;
    --bg-hover: rgba(255,255,255,0.05);
    --bg-subtle: rgba(255,255,255,0.03); /* table heads, inner panels, empty posters on a card */
    --poster-blank: linear-gradient(135deg, var(--bg-secondary), var(--bg-primary)); /* empty posters on Home, in the search and in a library */
    --text-primary: #eeeef8;
    --text-secondary: #8888aa;
    --text-muted: #55556a;
    --text-hint: #8888aa;     /* hints in empty fields */
    --accent: #7c6af7;
    --accent-hover: #8f7ef9;
    --accent-bg: rgba(124,106,247,0.12);
    --accent-text: #a89ffa;
    --accent-ink: #7c6af7;    /* text and icons in the violet of --accent */
    --border: rgba(255,255,255,0.055);
    --border-strong: rgba(255,255,255,0.12);
    --error: #fca5a5;
    --error-bg: rgba(248,113,113,0.12);
    --success: #86efac;
    --success-bg: rgba(52,211,153,0.12);
    --warning: #fcd34d;
    --warning-bg: rgba(251,191,36,0.12);
    --info: #93c5fd;
    --info-bg: rgba(96,165,250,0.12);
    --shadow: rgba(0,0,0,0.5);
    --input-bg: rgba(255,255,255,0.04);
    --switch-off: rgba(255,255,255,0.1);
    /* Charts, and chips in the same colors */
    --chart-sky: #3ab8f7;
    --chart-blue: #5b8cf7;
    --chart-violet: #7c6af7;
    --chart-orange: #f7a03a;
    --chart-yellow: #f7c948;
    --chart-green: #3af7a0;
    /* For color-mix(): how much a color for dark mode counts. The rest is the
       color for light mode. */
    --dark-share: 100%;
  }
  :global([data-theme="light"]) {
    color-scheme: light;

    /* Layered cool-grey ramp instead of a wall of #ffffff. The canvas (the
     * largest surface) is a soft grey that's easy on the eyes; surfaces step
     * UP toward white as they elevate (canvas → sidebar → card), mirroring the
     * dark theme's primary→secondary→elevated lightening. No surface is pure
     * white except form inputs, which we WANT to pop as fillable. */
    --bg-primary: #e7e8ee;    /* canvas — soft, no glare */
    --bg-secondary: #eef0f4;  /* sidebar / chrome */
    --bg-elevated: #fbfbfd;   /* cards / panels / modals — near-white */
    --bg-hover: rgba(20,22,50,0.05);
    --bg-subtle: rgba(20,22,50,0.04);
    --poster-blank: linear-gradient(135deg, var(--bg-elevated), var(--bg-secondary));
    --text-primary: #1b1b2c;
    --text-secondary: #3f3f56;  /* a clear step from the muted grey, many hover rules go from one to the other */
    --text-muted: #5f5f78;    /* dark enough to read on the canvas, also on --bg-hover */
    --text-hint: #5f5f78;     /* paler than typed text */
    --accent: #6c5ce7;
    --accent-hover: #5a4bd6;
    --accent-bg: rgba(108,92,231,0.10);
    --accent-text: #4d3fc2;   /* darker than --accent for AA on light surfaces and accent tints */
    --accent-ink: #4d3fc2;    /* --accent itself is too light for small text */
    /* Borders/shadows carry a faint cool tint (not flat black) and are a touch
     * stronger so the lighter cards still separate from the greyer canvas. */
    --border: rgba(20,22,50,0.10);
    --border-strong: rgba(20,22,50,0.16);
    --error: #b91c1c;         /* dark enough to read on --error-bg */
    --error-bg: rgba(220,38,38,0.10);
    --success: #166534;       /* dark enough to read on --success-bg */
    --success-bg: rgba(22,163,74,0.10);
    --warning: #92400e;       /* dark enough to read on --warning-bg */
    --warning-bg: rgba(217,119,6,0.12);
    --info: #1d4ed8;          /* dark enough to read on --info-bg */
    --info-bg: rgba(37,99,235,0.10);
    --shadow: rgba(20,22,50,0.14);
    --input-bg: #ffffff;
    --switch-off: #818298;    /* 3 to 1 against the page and the white knob */
    /* Darker than in the dark theme, so that they can be read as text. */
    --chart-sky: #0369a1;
    --chart-blue: #1d4ed8;
    --chart-violet: #5b21b6;
    --chart-orange: #9a3412;
    --chart-yellow: #92400e;
    --chart-green: #166534;
    --dark-share: 25%;
  }
  /* The card of something switched off is dimmed, and its switch with it. */
  :global([data-theme="light"] .disabled-card) { --switch-off: #3b3c54; }

  /* Belt-and-suspenders for Firefox, which doesn't fully style native
   * <option> elements via color-scheme on older versions. Chrome 125+
   * respects color-scheme so these rules are a no-op there. */
  :global(select) {
    background-color: var(--input-bg);
    color: var(--text-primary);
  }
  :global(option) {
    background-color: var(--bg-elevated);
    color: var(--text-primary);
  }

  :global(*, *::before, *::after) { box-sizing: border-box; margin: 0; padding: 0; }
  /* The reset above also zeroes <dialog>'s auto margin, which is what centres
     a modal dialog in the viewport; without it every showModal() dialog
     (metadata editor, report a problem, season picker) sat in the top-left. */
  :global(dialog) { margin: auto; }
  :global(body) {
    font-family: -apple-system, BlinkMacSystemFont, 'Inter', 'Segoe UI', sans-serif;
    background: var(--bg-primary);
    color: var(--text-primary);
    -webkit-font-smoothing: antialiased;
  }
  :global(a) { color: inherit; }

  .splash {
    display: flex;
    align-items: center;
    justify-content: center;
    height: 100vh;
    background: var(--bg-primary);
  }
  .splash :global(.logo-icon) {
    animation: pulse 1.8s ease-in-out infinite;
  }
  @keyframes pulse { 0%,100% { opacity: 1; } 50% { opacity: 0.35; } }

  /* Tauri first-run server-URL setup. */
  .server-setup {
    min-height: 100vh; display: flex; align-items: center; justify-content: center;
    background: var(--bg-primary); padding: 2rem;
  }
  .server-setup-card {
    width: 100%; max-width: 480px;
    background: var(--bg-elevated); border: 1px solid var(--border-strong);
    border-radius: 12px; padding: 2.5rem; box-shadow: 0 24px 48px var(--shadow);
    display: flex; flex-direction: column; gap: 1rem;
  }
  .server-setup-card h1 {
    font-size: 1.25rem; font-weight: 700; color: var(--text-primary); margin: 0;
  }
  .server-setup-help, .server-setup-note {
    font-size: 0.82rem; color: var(--text-muted); line-height: 1.55; margin: 0;
  }
  .server-setup-help code {
    background: var(--bg-hover); padding: 0.1rem 0.35rem; border-radius: 4px; font-size: 0.78rem;
    overflow-wrap: anywhere;
  }
  .server-setup-error {
    background: var(--error-bg); color: var(--error);
    border: 1px solid var(--error-bg);
    padding: 0.55rem 0.8rem; border-radius: 7px; font-size: 0.8rem;
    line-height: 1.5; overflow-wrap: anywhere;
  }
  .server-setup-actions { display: flex; gap: 0.6rem; flex-wrap: wrap; }
  .server-setup-primary, .server-setup-secondary {
    flex: 1 1 10rem; padding: 0.6rem 1rem; border-radius: 8px;
    font-size: 0.9rem; font-weight: 600; cursor: pointer; transition: background 0.15s;
  }
  .server-setup-primary { background: var(--accent); border: none; color: #fff; }
  .server-setup-primary:hover { background: var(--accent-hover); }
  .server-setup-primary:disabled { opacity: 0.55; cursor: not-allowed; }
  .server-setup-secondary {
    background: transparent; border: 1px solid var(--border-strong); color: var(--text-primary);
  }
  .server-setup-secondary:hover { background: var(--bg-hover); }
  .server-setup-link {
    align-self: flex-start; background: none; border: none; padding: 0;
    color: var(--text-secondary); font-size: 0.82rem; cursor: pointer; text-decoration: underline;
  }

  .shell { display: flex; height: 100vh; overflow: hidden; }

  .sidebar {
    width: 216px;
    flex-shrink: 0;
    background: var(--bg-secondary);
    border-right: 1px solid var(--border);
    display: flex;
    flex-direction: column;
    padding: 0;
  }

  .brand {
    display: flex;
    align-items: center;
    padding: 1.1rem 1.1rem 0.9rem;
    text-decoration: none;
    border-bottom: 1px solid var(--border);
    margin-bottom: 0.5rem;
  }

  nav { padding: 0 0.6rem; flex: 1; }

  .nav-link {
    display: flex;
    align-items: center;
    gap: 0.6rem;
    padding: 0.5rem 0.65rem;
    border-radius: 7px;
    color: var(--text-muted);
    text-decoration: none;
    font-size: 0.82rem;
    font-weight: 500;
    transition: background 0.12s, color 0.12s;
  }
  .nav-link:hover { background: var(--bg-hover); color: var(--text-secondary); }
  .nav-link.active { background: var(--accent-bg); color: var(--accent-text); }

  /* Admin: requests waiting for approval */
  .nav-badge {
    margin-left: auto;
    min-width: 18px;
    height: 18px;
    padding: 0 5px;
    border-radius: 9px;
    background: var(--accent);
    color: #fff;
    font-size: 0.64rem;
    font-weight: 700;
    line-height: 18px;
    text-align: center;
    box-sizing: border-box;
  }

  .sidebar-foot {
    padding: 0.6rem;
    border-top: 1px solid var(--border);
  }
  .signout {
    display: flex;
    align-items: center;
    gap: 0.5rem;
    width: 100%;
    padding: 0.45rem 0.65rem;
    background: none;
    border: none;
    border-radius: 7px;
    color: var(--text-muted);
    font-size: 0.78rem;
    cursor: pointer;
    transition: background 0.12s, color 0.12s;
  }
  .signout:hover:not(:disabled) { background: var(--bg-hover); color: var(--text-secondary); }
  .signout:disabled { cursor: progress; opacity: 0.7; }

  .notif-wrapper {
    position: relative;
    margin-bottom: 0.25rem;
  }

  .theme-toggle {
    display: flex;
    align-items: center;
    gap: 0.5rem;
    width: 100%;
    padding: 0.45rem 0.65rem;
    background: none;
    border: none;
    border-radius: 7px;
    color: var(--text-muted);
    font-size: 0.78rem;
    cursor: pointer;
    transition: background 0.12s, color 0.12s;
    margin-bottom: 0.25rem;
  }
  .theme-toggle:hover { background: var(--bg-hover); color: var(--text-secondary); }

  .user-switch-btn {
    display: flex;
    align-items: center;
    gap: 0.5rem;
    width: 100%;
    padding: 0.45rem 0.65rem;
    background: none;
    border: none;
    border-radius: 7px;
    color: var(--text-secondary);
    font-size: 0.78rem;
    font-weight: 500;
    cursor: pointer;
    transition: background 0.12s, color 0.12s;
    margin-bottom: 0.25rem;
  }
  .user-switch-btn:hover { background: var(--bg-hover); color: var(--text-primary); }
  .user-switch-btn .chevron { margin-left: auto; opacity: 0.5; }

  .main {
    flex: 1;
    overflow-y: auto;
    background: var(--bg-primary);
  }
  .main.has-audio { padding-bottom: 76px; }

  .impersonation-banner {
    position: sticky; top: 0; z-index: 50;
    display: flex; align-items: center; justify-content: space-between;
    gap: 1rem; padding: 0.55rem 1rem;
    background: linear-gradient(90deg, #f59e0b 0%, #f97316 100%);
    color: #1a1a1a; font-size: 0.78rem; font-weight: 600;
    border-bottom: 1px solid rgba(0, 0, 0, 0.15);
    box-shadow: 0 2px 8px rgba(0, 0, 0, 0.1);
  }
  .impersonation-label { line-height: 1.3; }
  .impersonation-label strong { font-weight: 800; }
  .impersonation-exit {
    flex-shrink: 0; padding: 0.3rem 0.7rem;
    background: rgba(0, 0, 0, 0.18); border: 1px solid rgba(0, 0, 0, 0.28);
    border-radius: 6px; color: #1a1a1a; font-size: 0.74rem; font-weight: 700;
    cursor: pointer; transition: background 0.12s;
  }
  .impersonation-exit:hover { background: rgba(0, 0, 0, 0.28); }

  /* User switcher overlay */
  .switcher-backdrop {
    position: fixed;
    inset: 0;
    background: rgba(0,0,0,0.6);
    display: flex;
    align-items: center;
    justify-content: center;
    z-index: 1000;
    animation: fadeIn 0.12s ease-out;
  }
  @keyframes fadeIn { from { opacity: 0; } to { opacity: 1; } }

  .switcher-panel {
    background: var(--bg-elevated);
    border: 1px solid var(--border-strong);
    border-radius: 14px;
    width: 320px;
    max-height: 420px;
    overflow-y: auto;
    box-shadow: 0 20px 60px var(--shadow);
    animation: slideUp 0.15s ease-out;
  }
  @keyframes slideUp { from { opacity: 0; transform: translateY(10px); } to { opacity: 1; transform: none; } }

  .switcher-header {
    display: flex;
    align-items: center;
    justify-content: space-between;
    padding: 0.9rem 1rem 0.6rem;
    border-bottom: 1px solid var(--border);
    font-size: 0.82rem;
    font-weight: 600;
    color: var(--text-primary);
  }
  .switcher-close {
    background: none; border: none; color: var(--text-muted); cursor: pointer;
    padding: 0.2rem; border-radius: 5px; transition: color 0.12s;
  }
  .switcher-close:hover { color: var(--text-secondary); }

  .switcher-list {
    padding: 0.4rem;
  }
  .switcher-user {
    display: flex;
    align-items: center;
    gap: 0.7rem;
    width: 100%;
    padding: 0.55rem 0.7rem;
    background: none;
    border: none;
    border-radius: 8px;
    color: var(--text-primary);
    font-size: 0.82rem;
    cursor: pointer;
    transition: background 0.12s;
    text-align: left;
  }
  .switcher-user:hover:not(.disabled) { background: var(--bg-hover); }
  .switcher-user.disabled {
    opacity: 0.4;
    cursor: not-allowed;
  }

  .switcher-avatar {
    width: 32px; height: 32px;
    border-radius: 50%;
    background: var(--accent-bg);
    color: var(--accent-text);
    display: flex;
    align-items: center;
    justify-content: center;
    font-size: 0.78rem;
    font-weight: 700;
    flex-shrink: 0;
  }
  .switcher-avatar.lg {
    width: 48px; height: 48px;
    font-size: 1.1rem;
  }

  .switcher-info {
    display: flex;
    align-items: center;
    gap: 0.4rem;
    flex: 1;
    min-width: 0;
  }
  .switcher-name {
    font-weight: 500;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }
  .switcher-badge {
    font-size: 0.62rem;
    font-weight: 600;
    text-transform: uppercase;
    letter-spacing: 0.05em;
    color: var(--accent-ink);
    background: var(--accent-bg);
    padding: 0.12rem 0.4rem;
    border-radius: 4px;
  }
  .switcher-no-pin {
    font-size: 0.7rem;
    color: var(--text-muted);
    margin-left: auto;
    white-space: nowrap;
  }

  .switcher-pin {
    padding: 1rem;
    display: flex;
    flex-direction: column;
    align-items: center;
    gap: 0.8rem;
  }
  .switcher-back {
    display: flex;
    align-items: center;
    gap: 0.35rem;
    align-self: flex-start;
    background: none;
    border: none;
    color: var(--text-muted);
    font-size: 0.75rem;
    cursor: pointer;
    padding: 0.2rem 0;
    transition: color 0.12s;
  }
  .switcher-back:hover { color: var(--text-secondary); }

  .switcher-pin-user {
    display: flex;
    flex-direction: column;
    align-items: center;
    gap: 0.4rem;
    color: var(--text-primary);
    font-size: 0.88rem;
    font-weight: 500;
    margin: 0.3rem 0;
  }
  .switcher-pin-label {
    font-size: 0.72rem;
    color: var(--text-muted);
  }
  .switcher-pin-input {
    width: 140px;
    text-align: center;
    letter-spacing: 0.5em;
    font-size: 1.4rem;
    padding: 0.6rem;
    background: var(--input-bg);
    border: 1px solid var(--border-strong);
    border-radius: 10px;
    color: var(--text-primary);
    font-family: monospace;
    outline: none;
    transition: border-color 0.15s;
  }
  .switcher-pin-input:focus {
    border-color: var(--accent);
    box-shadow: 0 0 0 3px var(--accent-bg);
  }
  .switcher-pin-input::placeholder { color: var(--text-muted); opacity: 1; letter-spacing: 0.4em; }
  .switcher-pin-error {
    font-size: 0.75rem;
    color: var(--error);
  }
  .switcher-pin-loading {
    font-size: 0.75rem;
    color: var(--accent-ink);
  }

  /* ── Mobile: bottom tab bar ────────────────────────────────────────────── */
  @media (max-width: 768px) {
    .shell { flex-direction: column; }

    .sidebar {
      position: fixed;
      bottom: 0;
      left: 0;
      right: 0;
      width: 100%;
      height: auto;
      flex-direction: row;
      border-right: none;
      border-top: 1px solid var(--border);
      z-index: 900;
      padding: 0;
    }

    .brand { display: none; }
    .sidebar-foot { display: none; }

    nav {
      display: flex;
      flex-direction: row;
      justify-content: space-around;
      align-items: center;
      width: 100%;
      padding: 0;
      flex: unset;
    }

    .nav-link {
      flex-direction: column;
      gap: 0.2rem;
      padding: 0.5rem 0.3rem 0.45rem;
      font-size: 0.6rem;
      border-radius: 0;
      flex: 1;
      justify-content: center;
      text-align: center;
    }
    .nav-link svg { width: 20px; height: 20px; }
    .nav-link { position: relative; }
    .nav-badge {
      position: absolute;
      top: 3px;
      left: calc(50% + 4px);
      margin-left: 0;
      min-width: 15px;
      height: 15px;
      padding: 0 4px;
      font-size: 0.56rem;
      line-height: 15px;
    }

    .main {
      padding-bottom: 60px;
      width: 100%;
    }
    .main.has-audio { padding-bottom: 160px; }

    .switcher-panel {
      width: calc(100% - 2rem);
      max-width: 320px;
    }
  }
</style>
