<script lang="ts">
  import { onMount, onDestroy } from 'svelte';
  import LinkedFrom from '#lib/components/LinkedFrom.svelte';
  import { goto } from '$app/navigation';
  import { libraryApi, hubApi, userApi, itemApi, assetUrl, waitForAuthBootstrap, type Library, type HubItem, type HubData, type HubLibraryRow, type HubRowPref, type HubCollectionRow } from '#lib/api.ts';
  import { itemHref } from '#lib/itemHref.ts';
  import { toast } from '#lib/stores/toast.ts';
  import { nextUpSubtitle, removeById, restoreAt } from '#lib/watchState.ts';
  import { libraryGridHref } from '#lib/musicBrowse.ts';
  import { memoriesApi, type MemoryGroup } from '#lib/api.ts';
  import { isBrowserImage, localISODate, photoImageUrl } from '#lib/photos.ts';
  import { t, i18n, type MessageKey } from '#lib/i18n/index.svelte.ts';

  // Memories ("3 years ago today") — only fetched when the user can open a
  // photo library, and only shown when there's something to show.
  let memoryGroups: MemoryGroup[] = [];
  let memoriesDate = '';

  async function loadMemories(libs: Library[]) {
    if (!libs.some((l) => l.type === 'photo')) { memoryGroups = []; return; }
    memoriesDate = localISODate();
    try {
      memoryGroups = (await memoriesApi.get(memoriesDate))?.groups ?? [];
    } catch {
      memoryGroups = []; // older server, or none to show
    }
  }

  let libraries: Library[] = [];
  let isAdmin = false; // only admins can add a library
  let continueTV: HubItem[] = [];
  let continueMovies: HubItem[] = [];
  let continueOther: HubItem[] = [];
  let recentlyAddedByLibrary: HubLibraryRow[] = [];
  let trending: HubItem[] = [];
  // Next unwatched episode per show in flight; the user's Plan to Watch list.
  let nextUp: HubItem[] = [];
  let planToWatch: HubItem[] = [];
  // Collections an admin put on the home screen.
  let collectionRows: HubCollectionRow[] = [];
  let loading = true;
  let error = '';
  let confirmDelete: Library | null = null;
  let deleting = false;
  let pollTimer: ReturnType<typeof setInterval>;

  // ── Per-user hub layout (row order + visibility) ─────────────────────────
  // Saved server-side so it follows the user across devices. Rows absent
  // from the saved layout render enabled after the configured ones, so new
  // libraries appear without re-saving.
  let hubLayout: HubRowPref[] = [];
  let editMode = false;
  let editEntries: { key: string; title: string; enabled: boolean; empty: boolean }[] = [];
  let savingLayout = false;

  type HubSection = {
    key: string;
    title: string;
    items: HubItem[];
    // 'continue' rows show the progress bar; 'library' rows link their
    // header and may render square; 'plain' is trending; 'libraries' is
    // the library-tile grid (default last, pinnable anywhere); 'next_up'
    // tiles are episodes labelled show title + "S2 · E5 — Title".
    kind: 'continue' | 'plain' | 'library' | 'libraries' | 'next_up' | 'collection' | 'memories';
    libraryId?: string;
    collectionId?: string;
    libraryType?: string;
    librarySquare?: boolean;
  };

  // Canonical section list in default order, derived from hub data.
  $: availableSections = [
    { key: 'continue_tv',     title: $i18n('home.continueTv'), items: continueTV,     kind: 'continue' },
    { key: 'next_up',         title: $i18n('home.nextUp'), items: nextUp,         kind: 'next_up' },
    { key: 'continue_movies', title: $i18n('home.continueMovies'), items: continueMovies, kind: 'continue' },
    { key: 'continue_other',  title: $i18n('home.continueWatching'), items: continueOther,  kind: 'continue' },
    // Memories render from memoryGroups, not HubItems (see the renderer).
    { key: 'memories',        title: $i18n('home.memories'), items: [],             kind: 'memories' },
    { key: 'plan_to_watch',   title: $i18n('home.planToWatch'), items: planToWatch,    kind: 'plain' },
    ...collectionRows.map((row): HubSection => ({
      key: `collection:${row.collection_id}`,
      title: row.name,
      items: row.items,
      kind: 'collection',
      collectionId: row.collection_id,
    })),
    { key: 'trending',        title: $i18n('home.trending'), items: trending,       kind: 'plain' },
    ...recentlyAddedByLibrary.map((row): HubSection => ({
      key: `library:${row.library_id}`,
      title: $i18n('home.recentlyAddedTo', { library: row.library_name }),
      items: row.items,
      kind: 'library',
      libraryId: row.library_id,
      libraryType: row.library_type,
      librarySquare: isSquareLibrary(row.library_type),
    })),
    // The library-tile grid participates in ordering too, so it can be
    // pinned to the top. Its items live in `libraries`, not HubItems —
    // the renderer special-cases it and it never counts as "empty".
    { key: 'libraries', title: $i18n('home.libraries'), items: [], kind: 'libraries' },
  ] as HubSection[];

  // Saved order first (unknown keys skipped — e.g. a deleted library),
  // then anything not in the saved layout in default order.
  $: orderedSections = (() => {
    const byKey = new Map(availableSections.map((s) => [s.key, s]));
    const used = new Set<string>();
    const out: { section: HubSection; enabled: boolean }[] = [];
    for (const pref of hubLayout) {
      const s = byKey.get(pref.key);
      if (!s) continue;
      used.add(pref.key);
      out.push({ section: s, enabled: pref.enabled });
    }
    for (const s of availableSections) {
      if (!used.has(s.key)) out.push({ section: s, enabled: true });
    }
    return out;
  })();

  function openEdit() {
    editEntries = orderedSections.map((e) => ({
      key: e.section.key,
      title: e.section.title,
      enabled: e.enabled,
      empty: e.section.kind === 'memories'
        ? memoryGroups.length === 0
        : e.section.kind !== 'libraries' && e.section.items.length === 0,
    }));
    editMode = true;
  }

  function moveEntry(i: number, delta: number) {
    moveEntryTo(i, i + delta);
  }

  function moveEntryTo(from: number, to: number) {
    if (from === to || to < 0 || to >= editEntries.length) return;
    const next = [...editEntries];
    const [moved] = next.splice(from, 1);
    next.splice(to, 0, moved);
    editEntries = next;
  }

  // Drag to reorder (mouse). The ↑ / ↓ buttons stay for the keyboard and
  // touch screens, where HTML drag and drop doesn't fire.
  let dragFrom: number | null = null;
  let dragOver: number | null = null;

  function onRowDragStart(e: DragEvent, i: number) {
    dragFrom = i;
    if (e.dataTransfer) {
      e.dataTransfer.effectAllowed = 'move';
      // Firefox starts a drag only when some data is set.
      e.dataTransfer.setData('text/plain', editEntries[i].key);
    }
  }

  function onRowDragOver(e: DragEvent, i: number) {
    if (dragFrom === null) return;
    e.preventDefault();
    if (e.dataTransfer) e.dataTransfer.dropEffect = 'move';
    dragOver = i;
  }

  function onRowDrop(e: DragEvent, i: number) {
    e.preventDefault();
    if (dragFrom !== null) moveEntryTo(dragFrom, i);
    dragFrom = dragOver = null;
  }

  function onRowDragEnd() {
    dragFrom = dragOver = null;
  }

  async function saveLayout() {
    savingLayout = true;
    const rows = editEntries.map((e) => ({ key: e.key, enabled: e.enabled }));
    try {
      await userApi.setHubLayout(rows);
      hubLayout = rows;
      editMode = false;
    } catch (e: unknown) {
      toast.error(e instanceof Error ? e.message : t('home.saveLayoutFailed'));
    } finally { savingLayout = false; }
  }

  async function resetLayout() {
    savingLayout = true;
    try {
      await userApi.setHubLayout([]);
      hubLayout = [];
      editMode = false;
    } catch (e: unknown) {
      toast.error(e instanceof Error ? e.message : t('home.resetLayoutFailed'));
    } finally { savingLayout = false; }
  }

  onMount(async () => {
    // SSO/SAML/OIDC callback redirects land here with a marker query
    // param. The layout's onMount races this gate to bootstrap the
    // user from /api/v1/auth/refresh — wait for that refresh to settle
    // (it can queue behind another tab's for a while) so we don't
    // bounce a freshly signed-in user back to /login. Other pages don't
    // need this because every SSO callback redirects to / (this file).
    if (!localStorage.getItem('onscreen_user')) {
      const hasAuthMarker = /(google|oidc|saml)_auth=1/.test(window.location.search);
      if (hasAuthMarker) {
        await waitForAuthBootstrap(() => !!localStorage.getItem('onscreen_user'));
      }
      if (!localStorage.getItem('onscreen_user')) { goto('/login'); return; }
    }
    try { isAdmin = !!JSON.parse(localStorage.getItem('onscreen_user') ?? '')?.is_admin; } catch { /* keep false */ }
    // Honor a stashed post-login redirect. Set by /login when the
    // user arrives via ?next= and clicks an SSO button (the IdP
    // round-trip discards URL state, so /login persists the target
    // here for the / route to pick up). Same-origin guard mirrors
    // the /login validation — never bounce off-site.
    try {
      const stash = sessionStorage.getItem('onscreen_post_login_redirect');
      if (stash && stash.startsWith('/') && !stash.startsWith('//')) {
        sessionStorage.removeItem('onscreen_post_login_redirect');
        goto(stash);
        return;
      }
    } catch { /* sessionStorage disabled / private mode — ignore */ }
    await load();
    // Left before the hub answered: an interval made now would outlive the
    // page and poll /hub for the rest of the tab's life.
    if (destroyed) return;
    pollTimer = setInterval(refreshHub, 30_000);
  });

  let destroyed = false;
  onDestroy(() => {
    destroyed = true;
    if (pollTimer) clearInterval(pollTimer);
  });

  // Older server builds only return `continue_watching` (the
  // combined feed); newer ones return the pre-split arrays. Fall
  // back to a client-side type filter so the UI keeps working
  // either way until every operator has restarted.
  function unpackContinue(hub: HubData) {
    if (hub.continue_watching_tv || hub.continue_watching_movies || hub.continue_watching_other) {
      continueTV = hub.continue_watching_tv ?? [];
      continueMovies = hub.continue_watching_movies ?? [];
      continueOther = hub.continue_watching_other ?? [];
      return;
    }
    const all = hub.continue_watching ?? [];
    continueTV = all.filter(i => i.type === 'episode');
    continueMovies = all.filter(i => i.type === 'movie');
    continueOther = all.filter(i => i.type !== 'episode' && i.type !== 'movie');
  }

  async function refreshHub() {
    // Nobody is looking at a hidden tab; the next visible tick catches up.
    if (document.visibilityState === 'hidden') return;
    try {
      const hub = await hubApi.get();
      unpackContinue(hub);
      recentlyAddedByLibrary = hub.recently_added_by_library ?? [];
      trending = hub.trending ?? [];
      unpackWatchRows(hub);
    } catch { /* silently skip — next poll will retry */ }
  }

  // Both rows are absent on servers that predate them — render as empty
  // (and so hidden) rather than failing.
  function unpackWatchRows(hub: HubData) {
    nextUp = hub.next_up ?? [];
    planToWatch = hub.plan_to_watch ?? [];
    collectionRows = hub.collection_rows ?? [];
  }

  // ── Continue Watching: remove a tile ─────────────────────────────────────
  // Optimistic: the tile disappears at once; if the server call fails it
  // goes back where it was (unless a poll already brought it back).
  let dismissing = new Set<string>();

  async function dismissContinue(item: HubItem) {
    if (dismissing.has(item.id)) return;
    dismissing = new Set(dismissing).add(item.id);
    const tv = removeById(continueTV, item.id);
    const movies = removeById(continueMovies, item.id);
    const other = removeById(continueOther, item.id);
    continueTV = tv.list;
    continueMovies = movies.list;
    continueOther = other.list;
    try {
      await itemApi.dismissContinueWatching(item.id);
    } catch (e: unknown) {
      if (tv.item) continueTV = restoreAt(continueTV, tv.item, tv.index);
      if (movies.item) continueMovies = restoreAt(continueMovies, movies.item, movies.index);
      if (other.item) continueOther = restoreAt(continueOther, other.item, other.index);
      toast.error(e instanceof Error ? e.message : t('home.removeContinueFailed'));
    } finally {
      const next = new Set(dismissing);
      next.delete(item.id);
      dismissing = next;
    }
  }

  async function load() {
    loading = true; error = '';
    try {
      // Preferences are best-effort: a failure just renders the default
      // layout rather than blocking the hub.
      const [libs, hub, prefs] = await Promise.all([
        libraryApi.list(),
        hubApi.get(),
        userApi.getPreferences().catch(() => null),
      ]);
      libraries = libs;
      void loadMemories(libs);
      unpackContinue(hub);
      recentlyAddedByLibrary = hub.recently_added_by_library ?? [];
      trending = hub.trending ?? [];
      unpackWatchRows(hub);
      hubLayout = prefs?.hub_layout ?? [];
    }
    catch (e: unknown) { error = e instanceof Error ? e.message : t('home.loadFailed'); }
    finally { loading = false; }
  }

  async function scan(id: string, e: MouseEvent) {
    e.stopPropagation();
    try {
      await libraryApi.scan(id);
      toast.success(t('home.scanStarted'));
    } catch (e: unknown) {
      toast.error(e instanceof Error ? e.message : t('home.scanFailed'));
    }
  }

  async function doDelete() {
    if (!confirmDelete) return;
    deleting = true;
    try {
      const name = confirmDelete.name;
      await libraryApi.del(confirmDelete.id);
      libraries = libraries.filter(l => l.id !== confirmDelete!.id);
      confirmDelete = null;
      toast.success(t('home.libraryDeleted', { name }));
    } catch (e: unknown) {
      toast.error(e instanceof Error ? e.message : t('home.deleteFailed'));
    } finally { deleting = false; }
  }

  function progressPct(item: HubItem): number {
    if (!item.view_offset_ms || !item.duration_ms || item.duration_ms === 0) return 0;
    return Math.min(100, (item.view_offset_ms / item.duration_ms) * 100);
  }

  // Hub items mix media types; route to the page that knows how to render each.
  function hubHref(item: HubItem): string {
    return itemHref(item.type, item.id);
  }

  // Albums, photos, and audiobook-tree containers look right as
  // squares; movies/shows keep the 2:3 poster.
  function isSquare(item: HubItem): boolean {
    return item.type === 'album'
      || item.type === 'photo'
      || item.type === 'artist'
      || item.type === 'book_author';
  }


  // Whole per-library rows render as squares when the library's item
  // type is square-friendly. Skips the per-item check inside the #each,
  // which would otherwise produce a mix of shapes if a library ever
  // returns cross-typed items (shouldn't, but guards against it).
  function isSquareLibrary(type: string): boolean {
    return type === 'music' || type === 'photo';
  }

  // Per-library-type presentation. `icon` + `label` drive the tile header;
  // `colors` is the accent hue, used both for the type label and the tile's
  // subtle background tint (see .lib-tile). The tint layers over the THEMED
  // surface (var(--bg-elevated)), so tiles read correctly in both light and
  // dark — they used to be hardcoded dark gradients that became dark-on-dark
  // mush in light mode.
  // Every type renders its emoji glyph. `image` stays supported for future
  // ORIGINAL artwork only — the bundled character headshots (Goku, Superman)
  // were removed at the v2.4.0 cut: copyrighted art must not ship in release
  // artifacts or store builds.
  // labelKey, not a label: this table is built once, and the label must
  // follow the interface language.
  const types: Record<string, { labelKey: MessageKey; icon: string; image?: string }> = {
    movie:      { labelKey: 'home.typeMovies',     icon: '🎬' },
    show:       { labelKey: 'home.typeShows',      icon: '📺' },
    music:      { labelKey: 'home.typeMusic',      icon: '🎵' },
    photo:      { labelKey: 'home.typePhotos',     icon: '🖼️' },
    anime:      { labelKey: 'home.typeAnime',      icon: '🌸' },
    cartoons:   { labelKey: 'home.typeCartoons',   icon: '🦸' },
    audiobook:  { labelKey: 'home.typeAudiobooks', icon: '🎧' },
    podcast:    { labelKey: 'home.typePodcasts',   icon: '🎙️' },
    book:       { labelKey: 'home.typeBooks',      icon: '📚' },
    home_video: { labelKey: 'home.typeHomeVideos', icon: '📹' },
    dvr:        { labelKey: 'home.typeDvr',        icon: '📡' },
  };
  const colors: Record<string, string> = {
    movie: '#60a5fa', show: '#a78bfa', music: '#34d399', photo: '#fb923c',
    anime: '#f472b6', cartoons: '#2563eb', audiobook: '#fbbf24', podcast: '#f87171',
    book: '#818cf8', home_video: '#2dd4bf', dvr: '#fb7185',
  };
</script>

<svelte:head><title>OnScreen</title></svelte:head>

<div class="page">
  {#if error}
    <div class="banner-error">{error}</div>
  {/if}

  {#if loading}
    <div class="hub-row">
      <h2 class="hub-title">{$i18n('home.continueWatching')}</h2>
      <div class="hub-scroll">
        {#each [1,2,3,4] as _}
          <div class="hub-card skeleton"></div>
        {/each}
      </div>
    </div>
  {:else}
    <div class="hub-controls">
      <button class="customize-btn" on:click={openEdit} title={$i18n('home.customizeHint')}>
        <svg viewBox="0 0 24 24" width="14" height="14" fill="currentColor" aria-hidden="true">
          <path d="M3 7h12v2H3V7zm0 4h18v2H3v-2zm0 4h9v2H3v-2zM19 4l-2 2 2 2 2-2-2-2z"/>
        </svg>
        {$i18n('home.customizeRows')}
      </button>
    </div>

    {#if editMode}
      <div class="edit-panel">
        <h2 class="edit-title">{$i18n('home.hubRows')}</h2>
        <p class="edit-hint">{$i18n('home.hubRowsHint')}</p>
        <ul class="edit-list">
          {#each editEntries as entry, i (entry.key)}
            <li
              class="edit-row"
              class:disabled={!entry.enabled}
              class:dragging={dragFrom === i}
              class:drop-before={dragOver === i && dragFrom !== null && dragFrom > i}
              class:drop-after={dragOver === i && dragFrom !== null && dragFrom < i}
              draggable="true"
              on:dragstart={(e) => onRowDragStart(e, i)}
              on:dragover={(e) => onRowDragOver(e, i)}
              on:drop={(e) => onRowDrop(e, i)}
              on:dragend={onRowDragEnd}
            >
              <span class="edit-grip" aria-hidden="true">⠿</span>
              <div class="edit-move">
                <button class="edit-btn" disabled={i === 0} on:click={() => moveEntry(i, -1)} aria-label={$i18n('home.moveUp', { row: entry.title })}>↑</button>
                <button class="edit-btn" disabled={i === editEntries.length - 1} on:click={() => moveEntry(i, 1)} aria-label={$i18n('home.moveDown', { row: entry.title })}>↓</button>
              </div>
              <span class="edit-name">
                {entry.title}
                {#if entry.empty}<span class="edit-empty">{$i18n('home.emptyNow')}</span>{/if}
              </span>
              <label class="edit-toggle">
                <input type="checkbox" bind:checked={entry.enabled} />
                {$i18n('home.showRow')}
              </label>
            </li>
          {/each}
        </ul>
        <div class="edit-actions">
          <button class="edit-save" on:click={saveLayout} disabled={savingLayout}>
            {savingLayout ? $i18n('browse.saving') : $i18n('browse.save')}
          </button>
          <button class="edit-cancel" on:click={() => (editMode = false)} disabled={savingLayout}>{$i18n('browse.cancel')}</button>
          <button class="edit-reset" on:click={resetLayout} disabled={savingLayout}>{$i18n('home.resetDefault')}</button>
        </div>
      </div>
    {/if}

    <!-- Hub rows in the user's configured order. Disabled rows and
         empty rows are suppressed (empty so a user with only movies in
         flight doesn't see a bare TV row). -->
    {#each orderedSections as entry (entry.section.key)}
      {@const section = entry.section}
      {#if entry.enabled && section.kind === 'libraries'}
        <section class="hub-section">
          <div class="topbar">
            <h1>{$i18n('home.libraries')}</h1>
            {#if isAdmin}
            <a href="/libraries/new" class="btn-new">
              <svg viewBox="0 0 16 16" fill="currentColor" width="13" height="13">
                <path d="M8.75 3.75a.75.75 0 00-1.5 0v3.5h-3.5a.75.75 0 000 1.5h3.5v3.5a.75.75 0 001.5 0v-3.5h3.5a.75.75 0 000-1.5h-3.5v-3.5z"/>
              </svg>
              {$i18n('home.newLibrary')}
            </a>
            {/if}
          </div>
          {#if libraries.length === 0}
            <div class="empty">
              <div class="empty-glyph">⬡</div>
              <p class="empty-title">{$i18n('home.noLibraries')}</p>
              {#if isAdmin}
                <p class="empty-sub">{$i18n('home.noLibrariesHint')}</p>
                <a href="/libraries/new" class="btn-new">{$i18n('home.newLibrary')}</a>
              {/if}
            </div>
          {:else}
            <div class="grid">
              {#each libraries as lib (lib.id)}
                {@const ty = types[lib.type] ?? { labelKey: undefined, icon: '📁', image: undefined }}
                {@const typeLabel = ty.labelKey ? $i18n(ty.labelKey) : lib.type}
                {@const color = colors[lib.type] ?? '#aaa'}
                <div
                  class="lib-tile"
                  role="button"
                  tabindex="0"
                  style="--tile-accent:{color}"
                  on:click={() => goto(`/libraries/${lib.id}`)}
                  on:keydown={e => (e.key === 'Enter' || e.key === ' ') && (e.preventDefault(), goto(`/libraries/${lib.id}`))}
                >
                  <div class="tile-top">
                    {#if ty.image}
                      <img class="tile-icon-img" src={ty.image} alt={typeLabel} />
                    {:else}
                      <span class="tile-icon">{ty.icon}</span>
                    {/if}
                    <div class="tile-actions">
                      {#if !lib.linked}
                      <button class="tile-btn" title={$i18n('home.scan')} on:click={e => scan(lib.id, e)}>
                        <svg viewBox="0 0 16 16" fill="currentColor" width="13" height="13">
                          <path fill-rule="evenodd" d="M12.416 3.376a.75.75 0 01.208 1.04l-5 7.5a.75.75 0 01-1.154.114l-3-3a.75.75 0 011.06-1.06l2.353 2.353 4.493-6.74a.75.75 0 011.04-.207z" clip-rule="evenodd"/>
                        </svg>
                      </button>
                      {/if}
                      <button class="tile-btn" title={$i18n('nav.settings')} on:click={e => { e.stopPropagation(); goto(`/libraries/${lib.id}/settings`); }}>
                        <svg viewBox="0 0 16 16" fill="currentColor" width="13" height="13">
                          <path d="M8 9.5a1.5 1.5 0 100-3 1.5 1.5 0 000 3z"/>
                          <path fill-rule="evenodd" d="M8 0a.75.75 0 01.716.527l.502 1.607a5.987 5.987 0 011.29.745l1.648-.567a.75.75 0 01.879.344l1 1.732a.75.75 0 01-.14 1.022l-1.345 1.053a6.02 6.02 0 010 1.476l1.345 1.053a.75.75 0 01.14 1.022l-1 1.732a.75.75 0 01-.879.344l-1.648-.567a5.99 5.99 0 01-1.29.745l-.502 1.607a.75.75 0 01-1.432 0l-.502-1.607a5.989 5.989 0 01-1.29-.745l-1.648.567a.75.75 0 01-.879-.344l-1-1.732a.75.75 0 01.14-1.022l1.345-1.053a6.026 6.026 0 010-1.476L.75 7.511a.75.75 0 01-.14-1.022l1-1.732a.75.75 0 01.879-.344l1.648.567a5.989 5.989 0 011.29-.745L5.928.527A.75.75 0 018 0zm0 5.5a2.5 2.5 0 100 5 2.5 2.5 0 000-5z" clip-rule="evenodd"/>
                        </svg>
                      </button>
                      <button class="tile-btn tile-btn-danger" title={$i18n('browse.delete')} on:click={e => { e.stopPropagation(); confirmDelete = lib; }}>
                        <svg viewBox="0 0 16 16" fill="currentColor" width="13" height="13">
                          <path d="M11 1.75V3h2.25a.75.75 0 010 1.5H2.75a.75.75 0 010-1.5H5V1.75C5 .784 5.784 0 6.75 0h2.5C10.216 0 11 .784 11 1.75zM4.496 6.675l.66 6.6a.25.25 0 00.249.225h5.19a.25.25 0 00.249-.225l.66-6.6a.75.75 0 011.492.149l-.66 6.6A1.748 1.748 0 0110.595 15h-5.19a1.75 1.75 0 01-1.741-1.575l-.66-6.6a.75.75 0 111.492-.15z"/>
                        </svg>
                      </button>
                    </div>
                  </div>

                  <div class="tile-body">
                    <div class="tile-type">{typeLabel}</div>
                    <div class="tile-name">{lib.name}</div>
                    {#if lib.linked}
                      <LinkedFrom info={lib.linked} />
                    {:else if (lib.scan_paths ?? []).length > 0}
                      <div class="tile-path">{lib.scan_paths[0]}{lib.scan_paths.length > 1 ? ` +${lib.scan_paths.length - 1}` : ''}</div>
                    {/if}
                  </div>
                </div>
              {/each}
            </div>
          {/if}
        </section>
      {:else if entry.enabled && section.kind === 'memories'}
        {#if memoryGroups.length > 0}
          <section class="hub-section">
            <h2 class="hub-title">
              <a class="hub-title-link" href="/photos/memories?date={memoriesDate}">{$i18n('home.memories')}</a>
            </h2>
            <div class="hub-scroll">
              {#each memoryGroups as g, i (`${g.kind}-${g.year}`)}
                <div class="hub-card-wrap">
                  <a class="hub-card square" href="/photos/memories?date={memoriesDate}#m{i}">
                    <img src={photoImageUrl(g.cover, { w: 300 })} alt={g.title} loading="lazy" />
                    <div class="hub-label">{g.title}</div>
                    <div class="hub-sublabel">{$i18n.n('home.photoCount', g.total)}</div>
                  </a>
                </div>
              {/each}
            </div>
          </section>
        {/if}
      {:else if entry.enabled && section.items.length > 0}
        <section class="hub-section">
          {#if section.kind === 'library'}
            <h2 class="hub-title">
              <!-- A music library's Recently Added row is albums: open its albums view. -->
              <a class="hub-title-link" href={libraryGridHref(section.libraryId ?? '', section.libraryType, { sort: 'created_at', sort_dir: 'desc' })}>
                {section.title}
              </a>
            </h2>
          {:else if section.kind === 'collection'}
            <h2 class="hub-title">
              <a class="hub-title-link" href="/collections/{section.collectionId}">{section.title}</a>
            </h2>
          {:else}
            <h2 class="hub-title">{section.title}</h2>
          {/if}
          <div class="hub-scroll">
            {#each section.items as item (item.id)}
              {@const art = section.kind === 'library' ? item.poster_path : (item.poster_path ?? item.thumb_path)}
              {@const square = section.kind === 'library' ? section.librarySquare : (section.kind === 'continue' && isSquare(item))}
              <div class="hub-card-wrap">
              <a class="hub-card" class:square href={hubHref(item)}>
                {#if art && item.type === 'photo' && !isBrowserImage(art)}
                  <!-- Camera RAW / HEIC / TIFF: the server renders it. -->
                  <img src={photoImageUrl({ id: item.id, poster_path: art, updated_at: item.updated_at }, { w: 300 })} alt={item.title} loading="lazy" />
                {:else if art}
                  <img src={assetUrl(`/artwork/${encodeURI(art)}?v=${item.updated_at}&w=300`)}
                       srcset="{assetUrl(`/artwork/${encodeURI(art)}?v=${item.updated_at}&w=150`)} 150w, {assetUrl(`/artwork/${encodeURI(art)}?v=${item.updated_at}&w=300`)} 300w, {assetUrl(`/artwork/${encodeURI(art)}?v=${item.updated_at}&w=450`)} 450w"
                       sizes="(max-width: 768px) 130px, 220px"
                       alt={item.title} loading="lazy" />
                {:else}
                  <div class="hub-poster-blank" class:square>
                    <span>{item.title[0]?.toUpperCase()}</span>
                  </div>
                {/if}
                {#if section.kind === 'continue'}
                  <div class="hub-progress">
                    <div class="hub-progress-bar" style="width:{progressPct(item)}%"></div>
                  </div>
                {/if}
                {#if section.kind === 'library' && item.show_title}
                  <div class="hub-label">{item.show_title}</div>
                  <div class="hub-sublabel">{item.title}</div>
                {:else if section.kind === 'next_up'}
                  <div class="hub-label">{item.show_title ?? item.title}</div>
                  <div class="hub-sublabel">{nextUpSubtitle(item)}</div>
                {:else}
                  <div class="hub-label">{item.title}</div>
                  {#if item.year}<div class="hub-year">{item.year}</div>{/if}
                {/if}
              </a>
              {#if section.kind === 'continue'}
                <!-- Sibling of the card link (not nested) so it's its own
                     tab stop; hover-revealed on desktop, always shown on
                     touch and on keyboard focus. -->
                <button
                  type="button"
                  class="hub-card-remove"
                  title={$i18n('home.removeContinue')}
                  aria-label={$i18n('home.removeContinueItem', { title: item.show_title ?? item.title })}
                  disabled={dismissing.has(item.id)}
                  on:click={() => dismissContinue(item)}
                >
                  <svg viewBox="0 0 16 16" fill="currentColor" width="12" height="12" aria-hidden="true">
                    <path d="M3.72 3.72a.75.75 0 011.06 0L8 6.94l3.22-3.22a.75.75 0 111.06 1.06L9.06 8l3.22 3.22a.75.75 0 11-1.06 1.06L8 9.06l-3.22 3.22a.75.75 0 01-1.06-1.06L6.94 8 3.72 4.78a.75.75 0 010-1.06z"/>
                  </svg>
                </button>
              {/if}
              </div>
            {/each}
          </div>
        </section>
      {/if}
    {/each}
  {/if}

</div>

{#if confirmDelete}
  <!-- Backdrop click dismisses; the inner dialog stops propagation
       so clicks on the dialog body don't dismiss. The svelte-ignore
       comment skips the keyboard-handler warning because the dialog
       has its own focusable buttons (Cancel/Delete) and Escape is
       handled by the modal's natural focus trap — there's nothing
       useful for a keyboard handler on the wrapper. -->
  <!-- svelte-ignore a11y_click_events_have_key_events a11y_no_static_element_interactions -->
  <div class="overlay" role="presentation" on:click={() => confirmDelete = null}>
    <!-- svelte-ignore a11y_click_events_have_key_events -->
    <div class="dialog" role="dialog" aria-modal="true" tabindex="-1" on:click|stopPropagation>
      <p class="dialog-title">{$i18n('home.deleteTitle', { name: confirmDelete.name })}</p>
      <p class="dialog-body">{$i18n('home.deleteBody')}</p>
      <div class="dialog-actions">
        <button class="dbtn-cancel" on:click={() => confirmDelete = null}>{$i18n('browse.cancel')}</button>
        <button class="dbtn-confirm" disabled={deleting} on:click={doDelete}>
          {deleting ? $i18n('browse.deleting') : $i18n('browse.delete')}
        </button>
      </div>
    </div>
  </div>
{/if}

<style>
  .page { padding: 2.5rem 2.5rem 4rem; }

  .banner-error {
    background: var(--error-bg);
    border: 1px solid var(--error);
    color: var(--error);
    padding: 0.65rem 1rem;
    border-radius: 8px;
    font-size: 0.8rem;
    margin-bottom: 1.5rem;
  }

  /* ── Hub rows ─────────────────────────────────────────────────────────────── */
  .hub-section { margin-bottom: 2.5rem; }

  /* ── Hub customization ─────────────────────────────────────────────── */
  .hub-controls { display: flex; justify-content: flex-end; margin-bottom: 0.5rem; }
  .customize-btn {
    display: inline-flex; align-items: center; gap: 0.4rem;
    font-size: 0.75rem; padding: 0.35rem 0.7rem; border-radius: 6px;
    background: transparent; border: 1px solid var(--border);
    color: var(--text-muted); cursor: pointer;
  }
  .customize-btn:hover { color: var(--text-primary); border-color: var(--border-strong); }

  .edit-panel {
    background: var(--bg-elevated, var(--bg-secondary));
    border: 1px solid var(--border);
    border-radius: 10px;
    padding: 1rem 1.25rem;
    margin-bottom: 1.5rem;
  }
  .edit-title { font-size: 0.95rem; font-weight: 600; margin: 0 0 0.25rem; }
  .edit-hint { font-size: 0.78rem; color: var(--text-muted); margin: 0 0 0.8rem; }
  .edit-list { list-style: none; margin: 0; padding: 0; display: flex; flex-direction: column; gap: 0.35rem; }
  .edit-row {
    display: flex; align-items: center; gap: 0.75rem;
    padding: 0.4rem 0.6rem; border: 1px solid var(--border); border-radius: 7px;
  }
  .edit-row[draggable="true"] { cursor: grab; }
  .edit-row.dragging { opacity: 0.45; }
  .edit-row.drop-before { box-shadow: 0 -2px 0 var(--accent); }
  .edit-row.drop-after { box-shadow: 0 2px 0 var(--accent); }
  .edit-grip { color: var(--text-muted); font-size: 0.9rem; line-height: 1; user-select: none; }
  .edit-row.disabled .edit-name { color: var(--text-muted); text-decoration: line-through; }
  .edit-move { display: flex; gap: 0.25rem; }
  .edit-btn {
    width: 1.7rem; height: 1.7rem; border-radius: 5px;
    background: var(--bg-secondary); border: 1px solid var(--border);
    color: var(--text-secondary); cursor: pointer; line-height: 1;
  }
  .edit-btn:disabled { opacity: 0.35; cursor: default; }
  .edit-btn:hover:not(:disabled) { border-color: var(--accent); color: var(--text-primary); }
  .edit-name { flex: 1; font-size: 0.85rem; }
  .edit-empty { color: var(--text-muted); font-size: 0.72rem; margin-left: 0.4rem; }
  .edit-toggle { display: inline-flex; align-items: center; gap: 0.35rem; font-size: 0.78rem; color: var(--text-secondary); cursor: pointer; }
  .edit-actions { display: flex; gap: 0.6rem; margin-top: 0.9rem; }
  .edit-save {
    padding: 0.4rem 1rem; border-radius: 6px; border: none;
    background: var(--accent); color: #fff; font-size: 0.8rem; font-weight: 600; cursor: pointer;
  }
  .edit-cancel, .edit-reset {
    padding: 0.4rem 0.8rem; border-radius: 6px;
    background: transparent; border: 1px solid var(--border);
    color: var(--text-secondary); font-size: 0.8rem; cursor: pointer;
  }
  .edit-reset { margin-left: auto; }
  .edit-save:disabled, .edit-cancel:disabled, .edit-reset:disabled { opacity: 0.6; cursor: default; }
  .hub-title {
    font-size: 1.1rem;
    font-weight: 700;
    color: var(--text-primary);
    letter-spacing: -0.02em;
    margin-bottom: 0.85rem;
  }
  .hub-title-link {
    color: inherit;
    text-decoration: none;
  }
  .hub-title-link:hover {
    color: var(--accent-ink);
  }
  .hub-scroll {
    display: flex;
    gap: 0.75rem;
    overflow-x: auto;
    padding-bottom: 0.5rem;
    scrollbar-width: thin;
    scrollbar-color: var(--border-strong) transparent;
  }
  .hub-scroll::-webkit-scrollbar { height: 4px; }
  .hub-scroll::-webkit-scrollbar-thumb { background: var(--border-strong); border-radius: 2px; }

  .hub-card {
    --card-w: clamp(120px, 10vw, 220px);
    flex: 0 0 var(--card-w);
    text-decoration: none;
    color: inherit;
    transition: transform 0.15s, box-shadow 0.15s;
    border-radius: 8px;
    overflow: hidden;
    background: var(--bg-elevated);
  }
  .hub-card:hover { transform: translateY(-3px); box-shadow: 0 8px 24px var(--shadow); }
  /* Positioning box for a card plus its sibling controls (the Continue
     Watching remove button). Takes over the card's flex slot. */
  .hub-card-wrap {
    --card-w: clamp(120px, 10vw, 220px);
    flex: 0 0 var(--card-w);
    /* A flex item's minimum width defaults to its content's min-content
       width unless it clips overflow — and a nowrap title's min-content is
       the whole line. Without these the wrapper grew to fit long titles
       ("From Overshadowed to Overpowered: …") instead of ellipsizing, so
       tiles came out wider than their posters. */
    min-width: 0;
    width: var(--card-w);
    position: relative;
  }
  .hub-card-wrap > .hub-card { display: block; width: 100%; }
  .hub-card-remove {
    position: absolute;
    top: 0.35rem;
    right: 0.35rem;
    z-index: 2;
    display: flex;
    align-items: center;
    justify-content: center;
    width: 26px;
    height: 26px;
    padding: 0;
    border: none;
    border-radius: 50%;
    background: rgba(0, 0, 0, 0.7);
    color: rgba(255, 255, 255, 0.85);
    cursor: pointer;
    opacity: 0;
    transition: opacity 0.15s, transform 0.15s, background 0.12s;
  }
  .hub-card-wrap:hover .hub-card-remove { opacity: 1; transform: translateY(-3px); }
  .hub-card-remove:focus-visible { opacity: 1; outline: 2px solid var(--accent); outline-offset: 1px; }
  .hub-card-remove:hover { background: rgba(0, 0, 0, 0.9); color: #fff; }
  .hub-card-remove:disabled { cursor: progress; }
  @media (hover: none) {
    .hub-card-remove { opacity: 1; }
  }
  .hub-card img {
    width: var(--card-w);
    height: calc(var(--card-w) * 1.5);
    object-fit: cover;
    display: block;
  }
  .hub-card.square img,
  .hub-card.square .hub-poster-blank,
  .hub-poster-blank.square {
    height: var(--card-w);
  }
  .hub-poster-blank {
    width: var(--card-w);
    height: calc(var(--card-w) * 1.5);
    display: flex;
    align-items: center;
    justify-content: center;
    background: var(--poster-blank);
    font-size: 2rem;
    font-weight: 700;
    color: color-mix(in srgb, var(--border-strong) var(--dark-share), var(--text-muted));
  }
  .hub-progress {
    height: 3px;
    background: var(--border-strong);
  }
  .hub-progress-bar {
    height: 100%;
    background: var(--accent);
    border-radius: 0 1.5px 1.5px 0;
  }
  .hub-label {
    padding: 0.4rem 0.5rem 0.15rem;
    font-size: 0.72rem;
    font-weight: 600;
    color: var(--text-primary);
    white-space: nowrap;
    overflow: hidden;
    text-overflow: ellipsis;
  }
  .hub-year {
    padding: 0 0.5rem 0.4rem;
    font-size: 0.65rem;
    color: var(--text-muted);
  }
  /* Episode title under the show name on recently-added TV tiles. */
  .hub-sublabel {
    padding: 0 0.5rem 0.4rem;
    font-size: 0.65rem;
    color: var(--text-muted);
    white-space: nowrap;
    overflow: hidden;
    text-overflow: ellipsis;
  }

  .hub-card.skeleton {
    width: var(--card-w);
    height: calc(var(--card-w) * 1.5 + 40px);
    background: linear-gradient(90deg, var(--bg-elevated) 25%, var(--bg-hover) 50%, var(--bg-elevated) 75%);
    background-size: 200% 100%;
    animation: shimmer 1.4s infinite;
  }

  /* ── Library grid ─────────────────────────────────────────────────────────── */
  .topbar {
    display: flex;
    align-items: center;
    justify-content: space-between;
    margin-bottom: 1.25rem;
  }
  h1 { font-size: 1.1rem; font-weight: 700; color: var(--text-primary); letter-spacing: -0.02em; }

  .btn-new {
    display: inline-flex;
    align-items: center;
    gap: 0.35rem;
    background: var(--accent);
    color: #fff;
    border: none;
    padding: 0.45rem 0.9rem;
    border-radius: 7px;
    font-size: 0.8rem;
    font-weight: 600;
    text-decoration: none;
    cursor: pointer;
    transition: background 0.15s;
    letter-spacing: 0.01em;
  }
  .btn-new:hover { background: var(--accent-hover); }

  .grid {
    display: grid;
    grid-template-columns: repeat(auto-fill, minmax(260px, 1fr));
    gap: 1px;
    background: var(--border);
    border: 1px solid var(--border);
    border-radius: 12px;
    overflow: hidden;
  }

  .lib-tile {
    --tile-accent: #8888aa;
    padding: 1.4rem 1.5rem 1.3rem;
    cursor: pointer;
    transition: box-shadow 0.15s;
    min-height: 140px;
    display: flex;
    flex-direction: column;
    justify-content: space-between;
    /* Accent-tinted corner fading into the themed surface. Base is
       var(--bg-elevated) (not a fixed dark), so the tile follows the theme
       and the var(--text-primary) name/labels keep their contrast. */
    background:
      linear-gradient(135deg, color-mix(in srgb, var(--tile-accent) 20%, transparent), transparent 58%),
      var(--bg-elevated);
  }
  .lib-tile:hover {
    box-shadow: inset 0 0 0 2px color-mix(in srgb, var(--tile-accent) 55%, transparent);
  }

  .tile-top {
    display: flex;
    align-items: flex-start;
    justify-content: space-between;
    margin-bottom: 1.25rem;
  }
  .tile-icon { font-size: 1.4rem; line-height: 1; }
  .tile-icon-img {
    width: 2rem;
    height: 2rem;
    border-radius: 50%;
    object-fit: cover;
    display: block;
    box-shadow: 0 0 0 1.5px var(--tile-accent, #f472b6);
  }
  .tile-actions {
    display: flex;
    gap: 2px;
    opacity: 0;
    transition: opacity 0.15s;
  }
  .lib-tile:hover .tile-actions { opacity: 1; }

  .tile-btn {
    display: flex;
    align-items: center;
    justify-content: center;
    width: 26px;
    height: 26px;
    border: none;
    border-radius: 5px;
    background: var(--bg-hover);
    color: var(--text-secondary);
    cursor: pointer;
    transition: background 0.12s, color 0.12s;
  }
  .tile-btn:hover { background: var(--border-strong); color: var(--text-primary); }
  .tile-btn-danger:hover { background: var(--error-bg); color: var(--error); }

  .tile-type {
    font-size: 0.68rem;
    font-weight: 700;
    text-transform: uppercase;
    letter-spacing: 0.08em;
    margin-bottom: 0.3rem;
    /* Accent hue nudged toward the theme's text color so bright accents
       (amber, teal, green) stay legible on the near-white light-mode tile
       (--dark-share) while staying vivid on dark. */
    color: color-mix(in srgb, color-mix(in srgb, var(--tile-accent) 78%, var(--text-primary)) var(--dark-share), var(--text-primary));
  }
  .tile-name {
    font-size: 1rem;
    font-weight: 700;
    color: var(--text-primary);
    letter-spacing: -0.01em;
    margin-bottom: 0.3rem;
    line-height: 1.3;
  }
  .tile-path {
    font-size: 0.72rem;
    color: var(--text-muted);
    font-family: 'SF Mono', 'Consolas', monospace;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }

  .skeleton {
    background: linear-gradient(90deg, var(--bg-elevated) 25%, var(--bg-hover) 50%, var(--bg-elevated) 75%);
    background-size: 200% 100%;
    animation: shimmer 1.4s infinite;
    min-height: 140px;
  }
  @keyframes shimmer { 0% { background-position: 200% 0; } 100% { background-position: -200% 0; } }

  .empty {
    display: flex;
    flex-direction: column;
    align-items: center;
    text-align: center;
    padding: 6rem 2rem;
    gap: 0.5rem;
  }
  .empty-glyph { font-size: 2rem; color: var(--text-muted); margin-bottom: 0.75rem; }
  .empty-title { font-size: 1rem; font-weight: 600; color: var(--text-muted); }
  .empty-sub { font-size: 0.82rem; color: var(--text-muted); margin-bottom: 1.25rem; }

  /* Dialog */
  .overlay {
    position: fixed; inset: 0;
    background: rgba(0,0,0,0.7);
    backdrop-filter: blur(4px);
    display: flex; align-items: center; justify-content: center;
    z-index: 100; padding: 1rem;
  }
  .dialog {
    background: var(--bg-elevated);
    border: 1px solid var(--border-strong);
    border-radius: 12px;
    padding: 1.5rem;
    max-width: 380px;
    width: 100%;
    box-shadow: 0 24px 48px var(--shadow);
  }
  .dialog-title { font-size: 0.9rem; font-weight: 700; color: var(--text-primary); margin-bottom: 0.5rem; }
  .dialog-body { font-size: 0.8rem; color: var(--text-muted); line-height: 1.5; margin-bottom: 1.25rem; }
  .dialog-actions { display: flex; gap: 0.5rem; justify-content: flex-end; }
  .dbtn-cancel {
    padding: 0.45rem 0.9rem;
    background: var(--bg-hover);
    border: 1px solid var(--border-strong);
    border-radius: 7px;
    color: var(--text-secondary);
    font-size: 0.8rem;
    cursor: pointer;
    transition: background 0.12s;
  }
  .dbtn-cancel:hover { background: var(--border-strong); }
  .dbtn-confirm {
    padding: 0.45rem 0.9rem;
    background: rgba(248,113,113,0.15);
    border: 1px solid rgba(248,113,113,0.3);
    border-radius: 7px;
    color: var(--error);
    font-size: 0.8rem;
    font-weight: 600;
    cursor: pointer;
    transition: background 0.12s;
  }
  .dbtn-confirm:hover { background: rgba(248,113,113,0.25); }
  .dbtn-confirm:disabled { opacity: 0.5; cursor: not-allowed; }

  /* ── Mobile ────────────────────────────────────────────────────────────── */
  @media (max-width: 768px) {
    .page { padding: 1.25rem 1rem 5rem; }
    .hub-card, .hub-card-wrap { --card-w: clamp(90px, 26vw, 130px); }

    .grid { grid-template-columns: 1fr; }
    .lib-tile { min-height: 120px; padding: 1rem 1.1rem; }
    .tile-actions { opacity: 1; }
  }
</style>
