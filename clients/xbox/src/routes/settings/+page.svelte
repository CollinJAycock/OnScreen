<script lang="ts">
  // Account / app settings. Two destructive actions:
  //   - Sign out: clears tokens, keeps the server URL so the user
  //     just re-enters their password.
  //   - Forget server: clears everything (origin + tokens + user)
  //     and routes back through the URL prompt — used when switching
  //     to a different OnScreen deployment.
  // Both confirm before firing because the remote's OK button is
  // easy to mash from across the room.

  import { onMount, tick } from 'svelte';
  import { goto } from '$app/navigation';
  import { atHome, withoutMain } from '#lib/home.ts';
  import { afterForgetServer } from '#lib/shell.ts';
  import { api, endpoints, Unauthorized } from '#lib/api/index.ts';
  import { focusable, focusScope } from '#lib/focus/focusable.ts';
  import { focusManager } from '#lib/focus/manager.ts';
  import { focusFirstOf, restoreAgain, restoreGuard, restoreKeyed, takeFocusMemo } from '#lib/focus/memory.ts';
  import QrCode from '#lib/components/QrCode.svelte';
  import TopNav from '#lib/components/TopNav.svelte';
  import { PRIVACY_POLICY_URL } from '#lib/legal.ts';
  import { pushTo } from '#lib/nav.ts';
  import { APP_VERSION } from '#lib/version.ts';
  import { hasExtraScrobblers, scrobbleSummary } from '#lib/scrobbleLink.ts';
  import OptionsDialog from '#lib/components/OptionsDialog.svelte';
  import {
    LANGUAGE_OPTIONS,
    QUALITY_ROWS,
    SUBTITLE_LANGUAGE_OPTIONS,
    langLabel,
    languageSaver,
    nextLangValue,
    qualityLabel,
    qualityOptions,
    qualitySaver,
    qualityValue,
    nextSubtitleMode,
    subtitleModeChange,
    subtitleModeLabel,
    type QualityField,
    type QualityRow,
  } from '#lib/settingsPrefs.ts';
  import { subtitleModeOf, type SubtitleMode } from '#lib/subtitleSelect.ts';
  import type { ScrobbleStatus } from '#lib/api/index.ts';
  import { LOCALES, LOCALE_NAMES, i18n, locale, storedLocale, t, type Locale } from '#lib/i18n/index.svelte.ts';
  import { chooseLocale } from '#lib/i18n/account.ts';
  import type { QualityProfileUpdate, UserPreferences } from '#lib/api/endpoints.ts';

  const username = $derived(api.getUser()?.username ?? '');
  const serverUrl = $derived(api.getOrigin() ?? '');

  // Back from Licence & terms (lib/nav's goBack) puts focus back on its row
  // (lib/focus/memory). Taken before the rows mount, so Sign out can hold
  // its autofocus for it.
  const backMemo = takeFocusMemo();
  // The rows load in above that row after it has the ring (preferences,
  // scrobbling) and push it off the screen: each load brings it back while
  // the user hasn't moved on.
  const guard = backMemo?.focusedId ? restoreGuard() : null;

  type Confirm = 'signOut' | 'forgetServer';
  let confirming = $state<Confirm | null>(null);

  // A confirm closed by Cancel or Back puts focus back on the row that
  // opened it (data-confirm), as the home screen's Change server does. The
  // dialog's buttons go with it, and focus left on nothing spent the next
  // press on the focus manager finding something (the Settings pill, the
  // page scrolled to the top) and made OK only bring the ring up.
  async function closeConfirm() {
    const which = confirming;
    if (!which) return;
    confirming = null;
    await tick();
    focusFirstOf(`.action-row[data-confirm="${which}"]`);
  }

  // Sign out / Forget server confirmed and under way. The revoke can take
  // the request timeout (20 s) on a server that doesn't answer, so the
  // dialog stays up saying "Signing out…" with focus on its button (both
  // disabled), and every key is swallowed until it's done: Back would only
  // close the dialog over a sign-out still running, and a second OK would
  // start a second one.
  let signingOut = $state(false);

  $effect(() => {
    if (!signingOut) return;
    return focusManager.pushKeyHandler(() => true);
  });

  // The app's language (lib/i18n): this TV's choice, else the TV's own
  // language. Picking one switches at once and saves it to the account, so
  // the user's other devices follow (lib/i18n/account); a failed save keeps
  // it on this TV and says so. Re-read whenever the language changes: the
  // account's choice can arrive after the page opened.
  const uiChoice = $derived.by(() => {
    locale();
    return storedLocale();
  });
  const uiLanguageLabel = $derived(
    uiChoice ? LOCALE_NAMES[uiChoice] : $i18n('language.deviceCurrent', { language: LOCALE_NAMES[locale()] }),
  );
  let uiLanguagePicker = $state(false);
  let uiLanguageError = $state('');

  async function closeUiLanguagePicker() {
    uiLanguagePicker = false;
    await tick();
    focusFirstOf('.action-row[data-ui-language]');
  }

  async function pickUiLanguage(next: Locale | null) {
    void closeUiLanguagePicker();
    if (next === uiChoice) return;
    uiLanguageError = '';
    const saved = await chooseLocale(next, (lang) => endpoints.users.setUILanguage(lang));
    if (!saved) uiLanguageError = t('language.saveFailed');
  }

  // Playback preferences — server-side per-user defaults. The language
  // choices (639-2/T codes, as Android writes them) and their matching live
  // in lib/settingsPrefs.
  let audioLang = $state('');
  let subLang = $state('');
  // When the subtitle language comes on by itself (lib/subtitleSelect
  // SubtitleMode). A server older than migration 00066 answers no
  // subtitle_mode and keeps only the forced-only flag: no "foreign" there.
  let subtitleMode = $state<SubtitleMode>('foreign');
  let serverHasModes = $state(true);
  // Admin-set parental ceiling: shown, never edited here (the preferences
  // PUT doesn't take it). null = no limit.
  let maxRating = $state<string | null>(null);
  let prefsLoaded = $state(false);
  let prefsSaving = $state(false);
  // The quality profile's save ("Show subtitles" and the Playback quality
  // rows).
  let qualitySaving = $state(false);
  // One error line per save path. Each stays up until a save on that path
  // succeeds, so a press that starts the next save doesn't wipe the reason
  // the previous one failed.
  let langError = $state('');
  let qualityError = $state('');

  // Playback quality (v2.6): the caps of the user's quality profile, which
  // the server applies on every device. null = no limit / automatic. Each
  // row opens a list of its choices (lib/settingsPrefs QUALITY_ROWS).
  let quality = $state<Record<QualityField, number | string | null>>({
    max_video_height: null,
    max_video_bitrate_kbps: null,
    max_audio_bitrate_kbps: null,
    preferred_video_codec: null,
  });
  let qualityPicker = $state<QualityRow | null>(null);

  // Scrobble link status (ListenBrainz, plus Last.fm + Trakt on v2.5
  // servers) — surfaced as a row that opens the dedicated
  // /settings/scrobble link flow.
  let scrobbleStatus = $state<ScrobbleStatus | null>(null);
  const scrobbleBadge = $derived(scrobbleSummary(scrobbleStatus));
  const scrobbleExtras = $derived(hasExtraScrobblers(scrobbleStatus));

  function applyPrefs(p: UserPreferences) {
    audioLang = p.preferred_audio_lang ?? '';
    subLang = p.preferred_subtitle_lang ?? '';
    subtitleMode = subtitleModeOf(p);
    serverHasModes = typeof p.subtitle_mode === 'string';
    maxRating = p.max_content_rating ?? null;
    for (const row of QUALITY_ROWS) quality[row.field] = qualityValue(p, row.field);
  }

  onMount(() => {
    if (backMemo?.focusedId && !restoreKeyed(backMemo, guard)) focusFirstOf('.action-row', guard);

    (async () => {
      try {
        applyPrefs(await endpoints.users.preferences());
      } catch (e) {
        if (e instanceof Unauthorized) goto('#/login');
        // Otherwise best-effort: the rows show their defaults.
      } finally {
        prefsLoaded = true;
      }
      await tick();
      restoreAgain(backMemo, guard);
    })();

    (async () => {
      try {
        scrobbleStatus = await endpoints.scrobble.status();
      } catch {
        // Best-effort — the row falls back to "Off" if status can't load.
      }
      await tick();
      restoreAgain(backMemo, guard);
    })();

    const offBack = focusManager.pushBack(() => {
      if (confirming) {
        void closeConfirm();
        return true;
      }
      goto('#/hub');
      return true;
    });
    return () => {
      offBack();
      guard?.end();
    };
  });

  // Saves the two languages (the endpoint answers 204 with no body, and
  // writes both, a null clearing one). Presses while a save is in flight
  // fold into one more save of the latest values, so a quick run through
  // the options can't land out of order. A failure re-reads what the server
  // kept, unless another press is already on its way (see languageSaver).
  const persist = languageSaver({
    current: () => ({ audio: audioLang, sub: subLang }),
    put: (langs) =>
      endpoints.users.setPreferences({
        preferred_audio_lang: langs.audio || null,
        preferred_subtitle_lang: langs.sub || null,
      }),
    read: async () => {
      const p = await endpoints.users.preferences();
      return { audio: p.preferred_audio_lang ?? '', sub: p.preferred_subtitle_lang ?? '' };
    },
    show: (langs) => {
      audioLang = langs.audio;
      subLang = langs.sub;
    },
    saving: (on) => (prefsSaving = on),
    error: (text) => (langError = text),
    fatal: (e) => {
      if (!(e instanceof Unauthorized)) return false;
      goto('#/login');
      return true;
    },
  });

  function cycleAudio() {
    audioLang = nextLangValue(LANGUAGE_OPTIONS, audioLang);
    void persist();
  }
  function cycleSub() {
    subLang = nextLangValue(SUBTITLE_LANGUAGE_OPTIONS, subLang);
    void persist();
  }

  // "Show subtitles" and the Playback quality rows live in the quality
  // profile, not the preferences (whose PUT ignores them, which is why the
  // old forced-only toggle used to snap back on reload). That PUT replaces
  // the whole profile, so each save echoes the fields it doesn't change
  // from a read made right before it rather than from when the page opened;
  // a refused or failed save puts the server's values back (see
  // qualitySaver).
  const saveQuality = qualitySaver({
    read: async () => {
      const fresh = await endpoints.users.preferences();
      maxRating = fresh.max_content_rating ?? null;
      return fresh;
    },
    put: (body) => endpoints.users.setQualityProfile(body),
    show: (stored, pending) => {
      if (!pending.has('subtitle_mode') && !pending.has('forced_subtitles_only')) subtitleMode = subtitleModeOf(stored);
      for (const row of QUALITY_ROWS) {
        if (!pending.has(row.field)) quality[row.field] = qualityValue(stored, row.field);
      }
    },
    saving: (on) => (qualitySaving = on),
    error: (text) => (qualityError = text),
    fatal: (e) => {
      if (!(e instanceof Unauthorized)) return false;
      goto('#/login');
      return true;
    },
  });

  function cycleSubtitleMode() {
    subtitleMode = nextSubtitleMode(subtitleMode, serverHasModes);
    void saveQuality(subtitleModeChange(subtitleMode));
  }

  // A quality row's list: picking puts the choice on the row at once and
  // saves it; Cancel / Back leave it. Either way focus returns to the row.
  async function closeQualityPicker() {
    const row = qualityPicker;
    qualityPicker = null;
    await tick();
    if (row) focusFirstOf(`.action-row[data-quality="${row.field}"]`);
  }

  function pickQuality(row: QualityRow, value: number | string | null) {
    void closeQualityPicker();
    if (quality[row.field] === value) return;
    quality[row.field] = value;
    void saveQuality({ [row.field]: value } as Partial<QualityProfileUpdate>);
  }

  const audioLabel = $derived(langLabel(LANGUAGE_OPTIONS, audioLang));
  const subLabel = $derived(langLabel(SUBTITLE_LANGUAGE_OPTIONS, subLang));
  const subtitleModeText = $derived(subtitleModeLabel(subtitleMode));

  // On the box at home, while the main server gives no answer: the way back in
  // may be closed until it does. The dialog says so, and nobody signs out before
  // it had the chance to.
  let offline = $state(false);
  let offlineAsked: Promise<boolean> = Promise.resolve(false);
  function askSignOut() {
    confirming = 'signOut';
    offline = false;
    offlineAsked = withoutMain().then((yes) => (offline = yes));
  }

  async function doSignOut() {
    if (signingOut) return;
    signingOut = true;
    if (!offline && (await offlineAsked)) {
      signingOut = false; // it has only just been said
      return;
    }
    // Best-effort — the network call invalidates the refresh token
    // server-side, but `clearTokens()` runs in `finally` so the local
    // session ends cleanly even if the request fails.
    await api.logout();
    goto('#/login');
  }

  async function doForgetServer() {
    if (signingOut) return;
    signingOut = true;
    // Signs out (tokens cleared) and removes the origin, so the next launch
    // starts at /setup again. Shared with the home screen's Change server.
    await api.forgetServer();
    const next = afterForgetServer();
    if (next) goto(next);
  }
</script>

<div class="page">
  <TopNav />
  <h1>{$i18n('settings.title')}</h1>

  <section>
    <div class="section-title">{$i18n('settings.account')}</div>
    {#if username || serverUrl}
      <div class="identity">
        {#if username}
          <div class="identity-line">
            {#each $i18n.rich('settings.signedInAs', { username }) as seg}
              {#if seg.param}<strong>{seg.text}</strong>{:else}{seg.text}{/if}
            {/each}
          </div>
        {/if}
        {#if serverUrl}
          <div class="identity-server">{serverUrl}</div>
          {#if atHome() !== null}
            <div class="identity-server">{$i18n('settings.atHome', { name: atHome() ?? '' })}</div>
          {:else if serverUrl.toLowerCase().startsWith('http://')}
            <!-- Persistent reminder that this session (password, refresh
                 token) travels in cleartext; fine on a trusted LAN only. -->
            <div class="identity-insecure">{$i18n('settings.insecure')}</div>
          {/if}
        {/if}
      </div>
    {/if}

    <button
      use:focusable={{ autofocus: !backMemo?.focusedId }}
      class="action-row"
      data-confirm="signOut"
      onclick={askSignOut}
    >
      <div class="action-title">{$i18n('settings.signOut')}</div>
      <div class="action-desc">{$i18n('settings.signOutDesc')}</div>
    </button>

    <button
      use:focusable
      class="action-row"
      data-confirm="forgetServer"
      onclick={() => (confirming = 'forgetServer')}
    >
      <div class="action-title">{$i18n('settings.forgetServer')}</div>
      <div class="action-desc">{$i18n('settings.forgetServerDesc')}</div>
    </button>
  </section>

  <section>
    <div class="section-title">{$i18n('language.section')}</div>
    <div class="section-note">{$i18n('language.help')}</div>
    <button
      use:focusable
      class="action-row"
      data-ui-language
      data-focus-key="settings:language"
      data-focus-control
      onclick={() => (uiLanguagePicker = true)}
    >
      <div class="action-title">{$i18n('language.label')}</div>
      <div class="action-desc">{uiLanguageLabel}</div>
    </button>
    {#if uiLanguageError}<div class="prefs-error" role="status">{uiLanguageError}</div>{/if}
  </section>

  <section>
    <div class="section-title">{$i18n('settings.playback')}</div>
    {#if !prefsLoaded}
      <div class="action-desc">{$i18n('settings.loadingPrefs')}</div>
    {:else}
      <button use:focusable class="action-row" onclick={cycleAudio}>
        <div class="action-title">{$i18n('settings.audioLanguage')}</div>
        <div class="action-desc">
          {prefsSaving ? $i18n('common.valueSaving', { value: audioLabel }) : audioLabel}
        </div>
      </button>
      <button use:focusable class="action-row" onclick={cycleSub}>
        <div class="action-title">{$i18n('settings.subtitleLanguage')}</div>
        <div class="action-desc">{subLabel}</div>
      </button>
      <button use:focusable class="action-row" onclick={cycleSubtitleMode}>
        <div class="action-title">{$i18n('settings.subtitleMode')}</div>
        <div class="action-desc">
          {qualitySaving ? $i18n('common.valueSaving', { value: subtitleModeText }) : subtitleModeText}
        </div>
      </button>
      {#if langError}<div class="prefs-error" role="status">{langError}</div>{/if}
      <!-- Read-only: the ceiling is the administrator's parental control
           (Android shows it the same way). -->
      <div class="info-row indented">
        <div class="info-label">{$i18n('settings.maxRating')}</div>
        <div class="info-value">
          {maxRating ?? $i18n('settings.noLimit')}<span class="info-note">{$i18n('settings.managedByAdmin')}</span>
        </div>
      </div>
    {/if}
  </section>

  {#if prefsLoaded}
    <section>
      <div class="section-title">{$i18n('settings.quality')}</div>
      <div class="section-note">{$i18n('settings.qualityNote')}</div>
      {#each QUALITY_ROWS as row (row.field)}
        <button
          use:focusable
          class="action-row"
          data-quality={row.field}
          data-focus-key={`settings:quality:${row.field}`}
          data-focus-control
          onclick={() => (qualityPicker = row)}
        >
          <div class="action-title">{row.title}</div>
          <div class="action-desc">{qualityLabel(row, quality[row.field])}</div>
        </button>
      {/each}
      {#if qualityError}<div class="prefs-error" role="status">{qualityError}</div>{/if}
    </section>
  {/if}

  <section>
    <div class="section-title">{$i18n('settings.scrobbling')}</div>
    <button use:focusable class="action-row" onclick={() => goto('#/settings/scrobble')}>
      <div class="action-title">
        {scrobbleExtras ? $i18n('settings.scrobbleAll') : 'ListenBrainz'}
        <span class="badge {scrobbleBadge.on ? 'on' : 'off'}">{scrobbleBadge.label}</span>
      </div>
      <div class="action-desc">
        {scrobbleExtras ? $i18n('settings.scrobbleAllDesc') : $i18n('settings.scrobbleLbDesc')}
      </div>
    </button>
  </section>

  <!-- The page only scrolls as focus moves: the two rows at the end bring
       About (version, account, server) into view on their way down. -->
  <section>
    <div class="section-title">{$i18n('settings.about')}</div>
    <div class="info-row">
      <div class="info-label">{$i18n('settings.version')}</div>
      <div class="info-value">{APP_VERSION}</div>
    </div>
    {#if username}
      <div class="info-row">
        <div class="info-label">{$i18n('settings.signedInAsLabel')}</div>
        <div class="info-value">{username}</div>
      </div>
    {/if}
    {#if serverUrl}
      <div class="info-row">
        <div class="info-label">{$i18n('settings.server')}</div>
        <div class="info-value mono">{serverUrl}</div>
      </div>
    {/if}

    <!-- LG: "Provide Privacy Policy within your app". The TV has no browser
         to open it in, so the address shows as text and as a QR code for a
         phone. Focusable so the D-pad reaches it (OK does nothing). Both
         rows are keyed for lib/focus/memory: Back from Licence & terms
         lands on the row that opened it. -->
    <div use:focusable class="link-row" data-focus-key="settings:privacy" data-focus-control>
      <div class="link-text">
        <div class="action-title">{$i18n('settings.privacy')}</div>
        <div class="action-desc">{$i18n('settings.privacyDesc')}</div>
        <div class="link-url">{PRIVACY_POLICY_URL}</div>
      </div>
      <div class="link-qr">
        <QrCode text={PRIVACY_POLICY_URL} size={200} label={$i18n('settings.privacyQr')} />
      </div>
    </div>

    <button
      use:focusable
      class="action-row"
      data-focus-key="settings:legal"
      data-focus-control
      onclick={() => pushTo('#/settings/legal')}
    >
      <div class="action-title">{$i18n('settings.legal')}</div>
      <div class="action-desc">{$i18n('settings.legalDesc')}</div>
    </button>

    <button
      use:focusable
      class="action-row"
      data-focus-key="settings:diagnostics"
      data-focus-control
      onclick={() => pushTo('#/settings/diagnostics')}
    >
      <div class="action-title">{$i18n('settings.diagnostics')}</div>
      <div class="action-desc">{$i18n('settings.diagnosticsDesc')}</div>
    </button>
  </section>
</div>

{#if uiLanguagePicker}
  <!-- Starts on the current choice (✓). Each language is named in itself. -->
  {@const choices: (Locale | null)[] = [null, ...LOCALES]}
  <OptionsDialog
    title={$i18n('language.label')}
    options={choices.map((c) => ({
      label: `${c === uiChoice ? '✓ ' : ''}${c ? LOCALE_NAMES[c] : $i18n('language.device')}`,
      onselect: () => void pickUiLanguage(c),
    }))}
    initialIndex={choices.indexOf(uiChoice)}
    oncancel={() => void closeUiLanguagePicker()}
  />
{/if}

{#if qualityPicker}
  {@const row = qualityPicker}
  {@const opts = qualityOptions(row, quality[row.field])}
  <!-- Starts on the current choice (✓), so OK alone keeps it. -->
  <OptionsDialog
    title={row.title}
    options={opts.map((o) => ({
      label: `${o.value === quality[row.field] ? '✓ ' : ''}${o.label}`,
      onselect: () => pickQuality(row, o.value),
    }))}
    initialIndex={opts.findIndex((o) => o.value === quality[row.field])}
    oncancel={() => void closeQualityPicker()}
  />
{/if}

<!-- use:focusScope confines D-pad navigation to the modal — without it
     the focus manager's spatial search still considers the action rows
     behind the scrim, so a stray press could fire a hidden destructive
     control. -->
{#if confirming === 'signOut'}
  <div class="modal-backdrop" role="dialog" aria-modal="true" aria-labelledby="confirm-title" use:focusScope>
    <div class="modal">
      <div class="modal-title" id="confirm-title">{$i18n('settings.signOutTitle')}</div>
      <div class="modal-body">{$i18n(offline ? 'settings.signOutOffline' : 'settings.signOutBody')}</div>
      <div class="modal-actions">
        <button
          use:focusable
          class="btn-confirm"
          disabled={signingOut}
          onclick={doSignOut}
        >
          {signingOut ? $i18n('settings.signingOut') : $i18n('settings.signOut')}
        </button>
        <button
          use:focusable={{ autofocus: true }}
          class="btn-cancel"
          disabled={signingOut}
          onclick={() => void closeConfirm()}
        >
          {$i18n('common.cancel')}
        </button>
      </div>
    </div>
  </div>
{:else if confirming === 'forgetServer'}
  <div class="modal-backdrop" role="dialog" aria-modal="true" aria-labelledby="confirm-title" use:focusScope>
    <div class="modal">
      <div class="modal-title" id="confirm-title">{$i18n('settings.forgetTitle')}</div>
      <div class="modal-body">{$i18n('settings.forgetBody')}</div>
      <div class="modal-actions">
        <button
          use:focusable
          class="btn-confirm"
          disabled={signingOut}
          onclick={doForgetServer}
        >
          {signingOut ? $i18n('settings.signingOut') : $i18n('settings.forget')}
        </button>
        <button
          use:focusable={{ autofocus: true }}
          class="btn-cancel"
          disabled={signingOut}
          onclick={() => void closeConfirm()}
        >
          {$i18n('common.cancel')}
        </button>
      </div>
    </div>
  </div>
{/if}

<style>
  /* Bottom padding: room under About for the scroll box's bottom
     scroll-padding (app.css), which a scroll to the page's end aims for. */
  .page {
    padding: 0 var(--page-pad) var(--page-pad);
  }
  h1 {
    font-size: var(--font-2xl);
    margin: 24px 0 32px;
  }

  section {
    max-width: 1200px;
    margin: 0 0 48px;
  }
  .section-title {
    font-size: var(--font-sm);
    color: var(--accent);
    text-transform: uppercase;
    letter-spacing: 0.15em;
    margin-bottom: 16px;
  }
  /* Lined up with the rows' text (their 20px padding + border). */
  .section-note {
    margin: 0 0 8px;
    padding: 0 22px;
    font-size: var(--font-sm);
    color: var(--text-secondary);
  }

  .identity {
    margin-bottom: 16px;
  }
  .identity-line {
    font-size: var(--font-md);
    color: var(--text-primary);
  }
  .identity-insecure {
    margin-top: 4px;
    font-size: var(--font-sm);
    color: #fcd34d;
  }
  .identity-server {
    margin-top: 4px;
    font-family: monospace;
    font-size: var(--font-sm);
    color: var(--text-secondary);
  }

  .action-row {
    display: block;
    width: 100%;
    text-align: left;
    background: transparent;
    border: 2px solid transparent;
    color: inherit;
    padding: 16px 20px;
    margin-bottom: 8px;
    border-radius: 8px;
    cursor: pointer;
    font-family: inherit;
  }
  .action-row:focus {
    border-color: var(--accent);
    outline: none;
  }
  .action-title {
    font-size: var(--font-md);
    margin-bottom: 4px;
  }
  .action-desc {
    font-size: var(--font-sm);
    color: var(--text-secondary);
  }

  /* Privacy policy: lined up with the action rows, the code on the right
     (a margin, not flexbox `gap`: Chromium 79). */
  .link-row {
    display: flex;
    align-items: center;
    padding: 16px 20px;
    margin: 16px 0 8px;
    border: 2px solid transparent;
    border-radius: 8px;
  }
  .link-text {
    flex: 1 1 auto;
    min-width: 0;
  }
  .link-url {
    margin-top: 8px;
    font-family: monospace;
    font-size: var(--font-md);
  }
  .link-qr {
    margin-left: 32px;
  }

  .badge {
    display: inline-block;
    margin-left: 10px;
    font-size: var(--font-sm);
    font-weight: 700;
    padding: 2px 10px;
    border-radius: 999px;
    text-transform: uppercase;
    letter-spacing: 0.05em;
    vertical-align: middle;
  }
  .badge.on { background: rgba(52, 211, 153, 0.15); color: #34d399; }
  .badge.off { background: var(--bg-elevated, #2a2a32); color: var(--text-secondary); }

  /* Spacing here uses margins and spelled-out offsets, not flexbox `gap`
     (Chrome 84) or `inset` (Chrome 87): webOS 6 runs Chromium 79. */
  .info-row {
    display: flex;
    padding: 8px 0;
    font-size: var(--font-md);
  }
  .info-label {
    color: var(--text-secondary);
    min-width: 200px;
  }
  .info-value {
    margin-left: 32px;
  }
  .info-note {
    margin-left: 16px;
    font-size: var(--font-sm);
    color: var(--text-secondary);
  }
  /* The Playback rows are buttons with 20px of inner padding: line up. */
  .info-row.indented {
    padding: 8px 22px;
  }
  .prefs-error {
    margin: 0 0 8px;
    padding: 0 22px;
    font-size: var(--font-sm);
    color: #fca5a5;
  }
  .info-value.mono {
    font-family: monospace;
  }

  .modal-backdrop {
    position: fixed;
    top: 0;
    right: 0;
    bottom: 0;
    left: 0;
    background: rgba(0, 0, 0, 0.7);
    display: flex;
    align-items: center;
    justify-content: center;
    z-index: 100;
  }
  .modal {
    background: var(--bg-secondary, #1f1f24);
    border-radius: 12px;
    padding: 32px;
    max-width: 600px;
    box-shadow: 0 8px 32px rgba(0, 0, 0, 0.5);
  }
  .modal-title {
    font-size: var(--font-lg);
    margin-bottom: 16px;
  }
  .modal-body {
    font-size: var(--font-md);
    color: var(--text-secondary);
    margin-bottom: 24px;
    line-height: 1.4;
  }
  /* Combinators below put the inner part in :global(): Svelte 5 scopes
     every compound after the first as :where(.svelte-xyz), and :where()
     needs Chrome 88, so on webOS 6 (Chromium 79) the whole rule would be
     dropped. :global() leaves that part unscoped, and the rule stays valid
     (the outer class still keeps it to this component). */
  .modal-actions {
    display: flex;
    justify-content: flex-end;
  }
  .modal-actions > :global(button + button) {
    margin-left: 12px;
  }
  .modal-actions > :global(button) {
    padding: 12px 28px;
    font-size: var(--font-sm);
    border-radius: 6px;
    cursor: pointer;
    background: var(--bg-primary, #0a0a0e);
    border: 2px solid transparent;
    color: var(--text-primary);
    font-family: inherit;
  }
  .modal-actions > :global(button:focus) {
    border-color: var(--accent);
    outline: none;
  }
  /* Signing out: Cancel dims; the focused button keeps its look and says
     what is happening. */
  .modal-actions > :global(button:disabled) {
    cursor: default;
  }
  .modal-actions > :global(button:disabled:not([data-focused='true'])) {
    opacity: 0.5;
  }
  .btn-confirm:focus {
    background: var(--accent);
    color: white;
  }
</style>
