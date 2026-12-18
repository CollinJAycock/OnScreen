<script lang="ts">
  import '../app.css';
  import { onMount, tick } from 'svelte';
  import { goto } from '$app/navigation';
  import { page } from '$app/state';
  import { focusManager } from '#lib/focus/manager.ts';
  import { api, type NotificationEvent, type SignOutReason } from '#lib/api/index.ts';
  import { closeApp, isEntryRoute, liveWebosVersion, platformBackFn, rootBackHandler } from '#lib/appExit.ts';
  import { fitScale, setCanvasScale } from '#lib/canvasScale.ts';
  import ExitPopup from '#lib/components/ExitPopup.svelte';
  import { clientName } from '#lib/device.ts';
  import {
    PLAYBACK_TRANSFER_EVENT,
    events,
    isTransferForMe,
    parseTransfer,
    shouldRedialAfterHidden,
    streamWanted,
  } from '#lib/events.ts';
  import { forgetHistory, goBack, playItem, resetStack } from '#lib/nav.ts';
  import { ensureNavGates } from '#lib/navGates.ts';
  import { forgetSearch } from '#lib/searchMemory.ts';
  import { ensureFreshAssetToken, type AssetTokenDeps } from '#lib/assetToken.ts';
  import { initLocale } from '#lib/i18n/index.svelte.ts';

  let { children } = $props();

  // The first screen waits for a stale asset token to be renewed (lib/
  // assetToken): every poster on it carries that token, and an expired one
  // (a TV signed in more than a day ago) left them all broken. Capped, and
  // immediate when the token is fresh.
  const assetTokenDeps: AssetTokenDeps = {
    accessToken: () => api.getToken(),
    assetToken: () => api.getAssetToken(),
    issuedAt: () => api.getAssetTokenIssuedAt(),
    now: () => Date.now(),
    refresh: () => api.refreshTokensOutcome(),
    online: () => navigator.onLine,
  };
  let booted = $state(false);

  // Back that no screen took (lib/appExit): the previous page, or on a
  // first screen (Home, Setup, Sign in) the exit popup, or on webOS TV 23
  // and later platformBack() for the TV's Home (unverified there, see
  // lib/appExit). The popup puts the ring back where it was when cancelled.
  let exitOpen = $state(false);
  let exitReturn: HTMLElement | null = null;

  const onRootBack = rootBackHandler({
    routeId: () => page.route.id,
    version: () => liveWebosVersion(),
    platformBack: () => platformBackFn(),
    goBack: () => goBack(),
    openExitPopup: () => {
      if (exitOpen) return;
      exitReturn = focusManager.currentElement();
      exitOpen = true;
    },
  });

  async function cancelExit() {
    exitOpen = false;
    const back = exitReturn;
    exitReturn = null;
    await tick();
    // What the page put the ring on behind the popup (a Back restore of the
    // hub that finished while it was up) when nothing had it before.
    const behind = focusManager.takeBehindModal();
    if (back && document.body.contains(back)) focusManager.focus(back);
    else if (behind) focusManager.focus(behind);
    // Nothing had the ring when the popup opened: the page is still placing
    // it (the hub restoring after a Back). refocus() would put it on the
    // Home pill and end that restore (RestoreGuard); the D-pad brings the
    // ring up meanwhile.
    else if (!back) return;
    else focusManager.refocus();
  }

  // Exit: LG's window.close(). Where that does nothing (a desktop browser)
  // the popup goes as Cancel would, rather than stay up on Exit.
  function exitApp() {
    closeApp();
    void cancelExit();
  }

  // Off the first screens (a "play on this TV" opening the player under
  // it), the popup goes: Back there is the page's again.
  $effect(() => {
    if (exitOpen && !isEntryRoute(page.route.id)) {
      exitOpen = false;
      exitReturn = null;
    }
  });

  // The app's one event stream (#lib/events) follows the route: open on every
  // signed-in screen, closed on login / setup / pairing, where sign-out,
  // forgetting the server and every Unauthorized in the app end up. It used
  // to be the player's, so "play on this TV" sent to a TV on the hub (the
  // usual case) went nowhere.
  $effect(() => {
    if (streamWanted(page.route.id, !!api.getToken())) events.start();
    else events.stop();
  });

  // "Play on this TV" from another of the user's devices (POST
  // /playback/transfer). The event reaches every app of the user; this TV
  // acts only when it is the one named (isTransferForMe). Like Android's
  // showPlayback: the back stack starts over at the hub, and the item plays
  // from the sender's position, from anywhere in the app. An open player
  // gives way to it (another item's route remounts the player, and its
  // cleanup reports and ends the old session; the same item gets a fresh
  // player through playerEpoch). Not into a TV in the background (Home, or
  // another app up): it would start a stream nobody sees, as Android's
  // stopped activity drops it too.
  function onTransfer(evt: NotificationEvent) {
    if (document.hidden || !isTransferForMe(evt, clientName())) return;
    const t = parseTransfer(evt);
    if (!t) return;
    resetStack('#/hub');
    playItem(t.itemId, t.positionMs, { push: false });
  }

  // Back from standby or another app after a while, or the network back:
  // the connection from before may be half-open and silent for good, so
  // dial a fresh one (see REDIAL_AFTER_HIDDEN_MS). The top-nav pills are
  // asked again too when their answers failed or have aged (a page's own
  // bar asks only when it mounts).
  let hiddenAt = 0;
  function onVisibilityChange() {
    if (document.hidden) {
      hiddenAt = Date.now();
      return;
    }
    if (hiddenAt && shouldRedialAfterHidden(Date.now() - hiddenAt)) events.restart();
    hiddenAt = 0;
    // A day in the background outlives the asset token: renewed now, so the
    // next images load (the event stream's reconnect would only renew it
    // after a failed dial).
    void ensureFreshAssetToken(assetTokenDeps);
    void ensureNavGates();
  }
  function onOnline() {
    events.restart();
    void ensureNavGates();
  }

  // A refresh came back as the server's verdict that this sign-in is dead
  // (revoked, expired, signed out everywhere): to sign-in, where every
  // Unauthorized in the app goes. Whoever found out: the stream's reconnect
  // on a TV idle on the hub, or a heartbeat mid-film, whose failures the
  // player otherwise swallows while the film plays on unsaved. Not over a
  // sign-in made since (its tokens replaced the dead ones), nor from a
  // signed-out screen.
  function onSessionRejected() {
    if (!api.getToken() && streamWanted(page.route.id, true)) goto('#/login');
  }

  // The stored sign-in was cleared, however: close the stream at once,
  // before the route even changes, and drop what belonged to that user
  // (Back history, focus notes, the last search; after Change server those
  // would also point into the old server). Which top-nav pills apply is
  // dropped by lib/navGates itself, on the same signal.
  function onSignedOut(reason: SignOutReason) {
    events.stop();
    forgetHistory();
    forgetSearch();
    if (reason === 'rejected') onSessionRejected();
  }

  // The 1920x1080 canvas scaled to the window: two thirds on the 1280x720
  // graphics plane LG gives Full HD models, 1 on UHD ones. A transform, not
  // a resize (see #lib/canvasScale).
  const initialScale = fitScale(window.innerWidth, window.innerHeight);
  let scale = $state(initialScale);
  setCanvasScale(initialScale);
  function fitCanvas() {
    scale = fitScale(window.innerWidth, window.innerHeight);
    setCanvasScale(scale);
  }

  onMount(() => {
    // The first screen also waits for its language: this TV's saved choice,
    // else the TV's own (lib/i18n), so nothing shows in English first.
    // The account's choice follows with the first preferences read.
    void Promise.all([ensureFreshAssetToken(assetTokenDeps).catch(() => {}), initLocale()]).finally(
      () => (booted = true),
    );
    focusManager.init();
    const offRootBack = focusManager.setRootBack(onRootBack);
    const offTransfer = events.subscribe(PLAYBACK_TRANSFER_EVENT, onTransfer);
    const offSignedOut = api.onSignedOut(onSignedOut);
    const offRejected = events.onRejected(onSessionRejected);
    document.addEventListener('visibilitychange', onVisibilityChange);
    window.addEventListener('online', onOnline);
    window.addEventListener('resize', fitCanvas);
    return () => {
      window.removeEventListener('resize', fitCanvas);
      offRootBack();
      offTransfer();
      offSignedOut();
      offRejected();
      document.removeEventListener('visibilitychange', onVisibilityChange);
      window.removeEventListener('online', onOnline);
      events.stop();
      focusManager.destroy();
    };
  });
</script>

<main class="tv-root" style:transform={scale < 1 ? `scale(${scale})` : null}>
  {#if booted}
    {@render children()}
  {/if}
  {#if exitOpen}
    <ExitPopup onexit={exitApp} oncancel={() => void cancelExit()} />
  {/if}
</main>

<style>
  /* Always the 1920x1080 canvas; a smaller window scales it (style:transform
     above, #lib/canvasScale) instead of re-laying it out. The transform also
     makes this the containing block for fixed-position overlays, so they
     scale with it. */
  .tv-root {
    width: 1920px;
    height: 1080px;
    position: relative;
    overflow: hidden;
    transform-origin: top left;
    background: var(--bg-primary);
    color: var(--text-primary);
  }
</style>
