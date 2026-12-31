<script lang="ts">
  import { onMount, onDestroy, tick } from 'svelte';
  import { goto, replaceState } from '$app/navigation';
  import { page } from '#lib/stores/page.svelte.ts';
  import type { Snapshot } from './$types';
  import { libraryApi, mediaApi, itemApi, outpostApi, searchApi, artworkUrl, assetUrl, type Library, type MediaItem, type SortField, type ListItemsParams, type GenreCount, type EventCollection, type WatchFilter, type SearchResult, type ItemLetter } from '#lib/api.ts';
  import { itemHref as resolveItemHref } from '#lib/itemHref.ts';
  import { photoViewerHref } from '#lib/photoViewerContext.ts';
  import { libraryStudioKind } from '#lib/studios.ts';
  import PlaylistPicker from '#lib/components/PlaylistPicker.svelte';
  import MetadataEditor from '#lib/components/MetadataEditor.svelte';
  import WatchBadge from '#lib/components/WatchBadge.svelte';
  import CardMenu from '#lib/components/CardMenu.svelte';
  import CollectionsTab from '#lib/components/CollectionsTab.svelte';
  import PodcastSubscriptions from '#lib/components/PodcastSubscriptions.svelte';
  import AlbumPicker from '#lib/components/AlbumPicker.svelte';
  import CollectionPicker from '#lib/components/CollectionPicker.svelte';
  import LinkedFrom from '#lib/components/LinkedFrom.svelte';
  import { linkedFromText } from '#lib/linkedServers.ts';
  import LabelPicker from '#lib/components/LabelPicker.svelte';
  import BulkMetadataEditor from '#lib/components/BulkMetadataEditor.svelte';
  import { selectRange, toggleAll, allSelected, runLimited } from '#lib/gridSelection.ts';
  import OptimizeDialog from '#lib/components/OptimizeDialog.svelte';
  import { OPTIMIZABLE_LIBRARY_TYPES } from '#lib/optimize.ts';
  import { toast } from '#lib/stores/toast.ts';
  import { formatBytes } from '#lib/downloads.ts';
  import { pickable, picksHere } from '#lib/outpost.ts';
  import { t, tn, i18n, type MessageKey, type Translator } from '#lib/i18n/index.svelte.ts';
  import { toggleSelected } from '#lib/photoAlbums.ts';
  import { isBrowserImage, photoImageUrl } from '#lib/photos.ts';
  import {
    WATCH_FILTER_OPTIONS,
    parseWatchFilter,
    urlWithWatchFilter,
    supportsWatchState,
    canMarkWatched,
    watchMenuActions,
    applyWatchedMark,
    isNotFound,
  } from '#lib/watchState.ts';
  import {
    MUSIC_SORTS,
    defaultSortAsc,
    sortOffered,
    musicViewFromURL,
    musicBrowseURL,
    type MusicView,
  } from '#lib/musicBrowse.ts';

  let playlistPickerItemId = '';
  let showPlaylistPicker = false;

  // Select mode, where a tile click toggles it in or out of the selection
  // instead of opening it. Photo libraries send the selection to an album
  // (AlbumPicker); for admins, movie and show libraries send it to a shared
  // collection (CollectionPicker). Enter it with the Select button, a tile's
  // hover checkbox, or a long press on touch; shift-click selects a range.
  let selecting = false;
  let selectedIds = new Set<string>();
  // The last tile clicked in Select mode: the start of a shift-click range.
  let selectAnchor: string | null = null;
  let albumPickerOpen = false;
  let collectionPickerOpen = false;
  // Admins can also label the selection (LabelPicker) — labels drive
  // per-user label restrictions — and edit its metadata in one go
  // (BulkMetadataEditor).
  let labelPickerOpen = false;
  let bulkEditOpen = false;
  let bulkMarking = false;

  function toggleSelecting() {
    selecting = !selecting;
    selectedIds = new Set();
    selectAnchor = null;
  }

  function endSelecting() {
    selecting = false;
    selectedIds = new Set();
    selectAnchor = null;
  }

  // Enter Select mode with this tile selected (hover checkbox, long press).
  function startSelecting(item: MediaItem) {
    selecting = true;
    selectedIds = new Set([item.id]);
    selectAnchor = item.id;
  }

  function onGridItemClick(e: MouseEvent, item: MediaItem) {
    if (suppressNextClick) {
      // The click that ends a long press: it already selected the tile.
      suppressNextClick = false;
      e.preventDefault();
      return;
    }
    if (!selecting || !canSelect || !selectable(item)) return;
    e.preventDefault();
    selectedIds = e.shiftKey
      ? selectRange(selectedIds, selectableIds, selectAnchor, item.id)
      : toggleSelected(selectedIds, item.id);
    selectAnchor = item.id;
  }

  // Long press (touch) starts Select mode on the pressed tile. Movement or
  // an early release cancels it, so scrolling and taps behave as before.
  const LONG_PRESS_MS = 500;
  let pressTimer: ReturnType<typeof setTimeout> | null = null;
  let pressStart = { x: 0, y: 0 };
  let suppressNextClick = false;

  function cancelPress() {
    if (pressTimer) clearTimeout(pressTimer);
    pressTimer = null;
  }
  function onTilePointerDown(e: PointerEvent, item: MediaItem) {
    if (e.pointerType !== 'touch' || selecting || !canSelect || !selectable(item)) return;
    cancelPress();
    pressStart = { x: e.clientX, y: e.clientY };
    pressTimer = setTimeout(() => {
      pressTimer = null;
      suppressNextClick = true;
      startSelecting(item);
    }, LONG_PRESS_MS);
  }
  function onTilePointerMove(e: PointerEvent) {
    if (pressTimer && Math.hypot(e.clientX - pressStart.x, e.clientY - pressStart.y) > 10) cancelPress();
  }
  function onTileContextMenu(e: Event) {
    // A long press opens the browser's link menu on some phones; not when
    // it just started Select mode.
    if (suppressNextClick) e.preventDefault();
  }

  function onSelectCheckClick(e: MouseEvent, item: MediaItem) {
    e.preventDefault();
    e.stopPropagation();
    startSelecting(item);
  }

  function selectAllOnPage() {
    selectedIds = toggleAll(selectedIds, selectableIds);
  }

  // Mark watched / unwatched for the whole selection (per user, like the
  // card menu). Optimistic, four requests at a time; failures roll back.
  async function bulkMark(watched: boolean) {
    const targets = selectedItems.filter((i) => canMarkWatched(i.type));
    if (bulkMarking || targets.length === 0) return;
    bulkMarking = true;
    const before = new Map(targets.map((i) => [i.id, i]));
    allItems = allItems.map((x) => (before.has(x.id) ? applyWatchedMark(x, watched) : x));
    const failed = await runLimited(targets, 4, (it) =>
      watched ? itemApi.markWatched(it.id) : itemApi.markUnwatched(it.id));
    if (failed.length) {
      const back = new Map(failed.map((i) => [i.id, before.get(i.id)!]));
      allItems = allItems.map((x) => back.get(x.id) ?? x);
      toast.error(t(watched ? 'library.bulkMarkWatchedFailed' : 'library.bulkMarkUnwatchedFailed', { failed: failed.length, count: targets.length }));
    } else {
      toast.success(tn(watched ? 'library.bulkMarkedWatched' : 'library.bulkMarkedUnwatched', targets.length));
    }
    bulkMarking = false;
  }

  // Per-tile metadata editor — admin-only, triggered by the ✎ overlay
  // button on home_video tiles (no external metadata source so the
  // user owns title/summary/taken_at). Bound to a single shared modal
  // instance so we don't spawn one per tile.
  let isAdmin = false;
  let editingItem: MediaItem | null = null;
  let editMetadataOpen = false;

  function openMetadataEditor(e: MouseEvent, item: MediaItem) {
    e.preventDefault();
    e.stopPropagation();
    editingItem = item;
    editMetadataOpen = true;
  }

  function openPlaylistPicker(e: MouseEvent, itemId: string) {
    e.preventDefault();
    e.stopPropagation();
    playlistPickerItemId = itemId;
    showPlaylistPicker = true;
  }

  let alive = true;
  let enrichingIds = new Set<string>();

  async function enrichItem(e: MouseEvent, itemId: string) {
    e.preventDefault();
    e.stopPropagation();
    const capturedId = id;
    enrichingIds = new Set(enrichingIds).add(itemId);
    try {
      await mediaApi.enrichItem(itemId);
      for (let i = 0; i < 10; i++) {
        if (!alive || id !== capturedId) break;
        await new Promise(r => setTimeout(r, 2000));
        if (!alive || id !== capturedId) break;
        const r = await mediaApi.listItems(capturedId, PAGE, 0, filterParams());
        const updated = r.items.find(x => x.id === itemId);
        if (updated?.poster_path) {
          allItems = allItems.map(x => x.id === itemId ? updated : x);
          break;
        }
      }
    } finally {
      enrichingIds = new Set([...enrichingIds].filter(x => x !== itemId));
    }
  }

  let library: Library | null = null;
  let allItems: MediaItem[] = [];
  // musicVideos sits alongside the artist grid on a music library
  // page — videos hang off artists in the schema (no album), so the
  // library landing page renders them as a separate shelf above the
  // artists. Empty for any non-music library.
  let musicVideos: MediaItem[] = [];
  // eventCollections renders an "Events" shelf on home_video libraries:
  // one tile per non-root subfolder under the library root, auto-
  // created by the scanner. Empty for any other library type.
  let eventCollections: EventCollection[] = [];
  let loadingLib = true;
  let loadingItems = false;
  let scanning = false;
  let error = '';
  let enrichTimeout = '';

  const PAGE = 48;
  const BATCH = 24;
  // allItems is the window [startOffset, offset) of the listing. It starts
  // at 0 and grows downwards with infinite scroll; a jump from the A-Z rail
  // starts it at that letter instead, and "Load earlier" grows it upwards.
  let startOffset = 0;
  let offset = 0;
  let total = 0;
  let hasMore = false;
  $: hasEarlier = startOffset > 0;

  let query = '';
  let sortField: SortField = 'title';
  let sortAsc = true;
  let sortDefaulted = false;

  // Filters
  let genres: GenreCount[] = [];
  let selectedGenre = '';
  let yearMin = '';
  let yearMax = '';
  let ratingMin = '';
  // Caller's watch state (?watch=unwatched|in_progress|watched); '' = all.
  let watchFilter: WatchFilter | '' = '';

  // Music libraries browse either their artists (the top-level rows) or
  // every album in the library (?view=albums). See #lib/musicBrowse.
  let musicView: MusicView = 'artists';

  // Hydrate filters from URL on first load (?genre=Drama, ?year_min=, ?year_max=)
  // so deep-links from the genre/year browse pages preselect the correct filter.
  // Also reads ?sort= and ?sort_dir= so the home page's "Recently Added"
  // shelf can land here on /libraries/{id}?sort=created_at&sort_dir=desc and
  // have the right pill pre-selected — no extra click to flip the sort.
  // Also re-run when the URL changes under a mounted page (another library,
  // or Back/Forward between two music views), so it resets what the URL
  // leaves out.
  function readFiltersFromURL() {
    const sp = $page.url.searchParams;
    selectedGenre = sp.get('genre') ?? '';
    yearMin = sp.get('year_min') ?? '';
    yearMax = sp.get('year_max') ?? '';
    watchFilter = parseWatchFilter(sp.get('watch'));
    libTab = tabFromURL($page.url);
    musicView = musicViewFromURL($page.url);

    const s = sp.get('sort');
    if (s === 'title' || s === 'year' || s === 'rating' || s === 'created_at' || s === 'taken_at' || s === 'artist') {
      sortField = s;
      // Preserve sort_dir from the URL when present; otherwise pick a
      // sensible default per field (newest-first for time-based sorts,
      // ascending for names).
      const dir = sp.get('sort_dir');
      if (dir === 'asc') sortAsc = true;
      else if (dir === 'desc') sortAsc = false;
      else sortAsc = defaultSortAsc(s);
      // Mark as user-driven so loadLibrary's photo/home-video default
      // doesn't stomp on the URL-supplied sort.
      sortDefaulted = true;
    } else {
      sortField = 'title';
      sortAsc = true;
      sortDefaulted = false;
    }
  }

  // The query string the grid currently reflects. A navigation that changes
  // $page.url without remounting the page (Back/Forward between two music
  // views, or a link to this same library) must be followed; our own
  // writeMusicURL navigations are recorded here first so they aren't.
  let appliedSearch = '';

  // id and prevId are passed so this runs after `id` is derived and after
  // the id block below: a different library is that block's job.
  $: if (mounted) followURL($page.url, id, prevId);

  function followURL(url: URL, currentId: string, loadedId: string) {
    if (currentId !== loadedId || url.search === appliedSearch) return;
    appliedSearch = url.search;
    const viewBefore = musicView;
    readFiltersFromURL();
    applyLibraryDefaultSort();
    if (musicView !== viewBefore) {
      genres = [];
      loadGenres();
    }
    applyFilters();
  }

  // Music libraries keep their browse state (view, sort, genre, years) in
  // the URL through a real navigation rather than a shallow replaceState:
  // SvelteKit hands a shallow entry its original $page.url back on Back,
  // which would lose the view on the way back from an album. Switching
  // views adds a history entry; sort and filter changes replace the
  // current one.
  function writeMusicURL(push = false) {
    if (library?.type !== 'music') return;
    const url = musicBrowseURL($page.url, {
      view: musicView,
      sort: sortField,
      sortAsc,
      genre: selectedGenre,
      yearMin,
      yearMax,
    });
    appliedSearch = url.search;
    goto(url, { replace: !push, reset: false });
  }

  $: albumsView = isMusicLibrary && musicView === 'albums';

  // Artists ↔ Albums. Genres and years exist only on albums, so the facets
  // are reloaded and the genre / year filters cleared; the sort is kept when
  // the other view offers it.
  function setMusicView(next: MusicView) {
    if (next === musicView) return;
    musicView = next;
    selectedGenre = '';
    yearMin = '';
    yearMax = '';
    if (!sortOffered(next, sortField)) {
      sortField = 'title';
      sortAsc = true;
    }
    writeMusicURL(true);
    genres = [];
    loadGenres();
    applyFilters();
  }

  function clearYears() {
    yearMin = '';
    yearMax = '';
    writeMusicURL();
    applyFilters();
  }

  function clearFilters() {
    selectedGenre = '';
    clearYears();
  }

  let mounted = false;
  let prevId = '';

  $: id = $page.params.id!;

  $: isPhotoLibrary = library?.type === 'photo';
  $: isMusicLibrary = library?.type === 'music';
  // Audiobook libraries surface authors at the top level (the typed
  // shelf — same shape as music's artist row). Round-poster + label-
  // overlay-suppressed treatment matches the artist cards visually.
  $: isAudiobookLibrary = library?.type === 'audiobook';
  $: isHomeVideoLibrary = library?.type === 'home_video';

  // Movie and show libraries get a "Collections" tab: TMDB film series and
  // admin-made collections with titles in this library (CollectionsTab).
  // ?tab=collections keeps the choice across a reload and Back from a
  // collection page. Podcast libraries get a "Subscriptions" tab instead,
  // for admins: the RSS feeds that download into the library.
  let libTab: 'items' | 'collections' | 'subscriptions' = 'items';
  $: hasCollectionsTab = collectionLibrary;
  $: hasSubscriptionsTab = isAdmin && library?.type === 'podcast';
  // "Optimize…" (admin, video libraries): the whole library, or the
  // selected titles.
  $: canOptimize = isAdmin && !library?.linked && OPTIMIZABLE_LIBRARY_TYPES.includes(library?.type ?? '');
  let optimizeOpen = false;
  let optimizeSelectionOnly = false;
  // Libraries whose movies and shows can go into a manual collection.
  $: collectionLibrary = ['movie', 'show', 'anime', 'cartoons'].includes(library?.type ?? '');
  // Admins can select in any library browsed as the main grid (bulk
  // metadata edit, labels); the month-bucketed home-video grid and the
  // albums index have no Select mode.
  $: canSelect = isPhotoLibrary || (isAdmin && !isHomeVideoLibrary && !albumsView);
  /** Whether Select mode can pick this tile. Admins can pick anything (the
   *  bulk editor skips what doesn't apply); "Add to collection" takes only
   *  the movies and shows of the selection. */
  function selectable(item: MediaItem): boolean {
    return isPhotoLibrary || isAdmin || item.type === 'movie' || item.type === 'show';
  }
  $: selectableIds = canSelect ? allItems.filter(selectable).map((i) => i.id) : [];
  $: selectedItems = allItems.filter((i) => selectedIds.has(i.id));
  $: collectionIds = selectedItems.filter((i) => i.type === 'movie' || i.type === 'show').map((i) => i.id);
  $: markableCount = watchable ? selectedItems.filter((i) => canMarkWatched(i.type)).length : 0;
  $: pageAllSelected = allSelected(selectedIds, selectableIds);
  function tabFromURL(u: URL): 'items' | 'collections' | 'subscriptions' {
    const tab = u.searchParams.get('tab');
    return tab === 'collections' || tab === 'subscriptions' ? tab : 'items';
  }
  function setLibTab(next: 'items' | 'collections' | 'subscriptions') {
    libTab = next;
    try {
      const u = new URL($page.url);
      if (next !== 'items') u.searchParams.set('tab', next);
      else u.searchParams.delete('tab');
      replaceState(u, $page.state);
    } catch { /* router not ready (tests / early mount) — the tab still switches */ }
  }

  // Date-grouped buckets for home-video libraries: [{ key, label, items }].
  // Group key is "YYYY-MM" so chronological sort just works on the key;
  // label is the human-friendly "April 2024" form for the section header.
  // Items missing taken_at land in an "Undated" bucket so they're still
  // visible (no silent dropping).
  $: dateBuckets = (() => {
    if (!isHomeVideoLibrary) return [] as Array<{ key: string; label: string; items: MediaItem[] }>;
    const map = new Map<string, MediaItem[]>();
    for (const it of allItems) {
      let key = '0000-00';
      if (it.taken_at) {
        const d = new Date(it.taken_at);
        if (!isNaN(d.getTime())) {
          key = `${d.getUTCFullYear()}-${String(d.getUTCMonth() + 1).padStart(2, '0')}`;
        }
      }
      const arr = map.get(key) ?? [];
      arr.push(it);
      map.set(key, arr);
    }
    const fmt = new Intl.DateTimeFormat(undefined, { month: 'long', year: 'numeric', timeZone: 'UTC' });
    return [...map.entries()]
      .sort((a, b) => b[0].localeCompare(a[0])) // newest first
      .map(([key, items]) => {
        let label = $i18n('library.undated');
        if (key !== '0000-00') {
          const [y, m] = key.split('-').map(Number);
          label = fmt.format(new Date(Date.UTC(y, m - 1, 1)));
        }
        return { key, label, items };
      });
  })();

  // Top-level items in a music library are artists; in show libraries, shows;
  // in photo libraries, photos; in podcast libraries, the podcast show. Each
  // routes to a different detail view; everything else falls back to the
  // watch page (which itself bounces movie/episode-shaped types).
  // A photo opened from the grid also carries where it sits in this listing
  // (index i of allItems is at startOffset + i) and the listing's sort and
  // filters, so the viewer fetches its neighbours around it instead of
  // from the top.
  function itemHref(item: MediaItem, i?: number): string {
    if (item.type === 'photo' && i !== undefined) {
      return photoViewerHref(item.id, { kind: 'library', pos: startOffset + i, params: filterParams() });
    }
    return resolveItemHref(item.type, item.id);
  }

  // ── Search this library ─────────────────────────────────────────────────
  // The box searches the whole library on the server (GET /search with
  // library_id), not just the tiles infinite scroll has loaded so far.
  // While it has text, its results stand in for the grid; the listing
  // underneath (items, paging, scroll position) is kept for when it's
  // cleared. Responses to an older query are dropped.
  const SEARCH_LIMIT = 100;
  const SEARCH_DEBOUNCE_MS = 275;
  let searchInput: HTMLInputElement | null = null;
  let searchResults: SearchResult[] = [];
  let searching = false;
  let searchError = '';
  // The query searchResults answer ('' before the first one lands).
  let searchedQuery = '';
  let searchSeq = 0;
  let searchTimer: ReturnType<typeof setTimeout> | null = null;
  let scrollBeforeSearch = 0;

  $: searchActive = query.trim() !== '';
  // Mixed results (a show and its episodes, an artist and their tracks)
  // say what each one is.
  $: mixedResultTypes = new Set(searchResults.map((r) => r.type)).size > 1;

  // Read from the input event rather than a bind:value, like the selects.
  function setQuery(next: string) {
    const before = query.trim();
    query = next;
    const q = next.trim();
    if (searchTimer) clearTimeout(searchTimer);
    searchTimer = null;
    if (!q) {
      if (before) endSearch(true);
      return;
    }
    if (!before) scrollBeforeSearch = scrollRoot()?.scrollTop ?? 0;
    // Only whitespace changed: the results on screen still answer it.
    if (q === searchedQuery && !searching) return;
    const seq = ++searchSeq;
    searching = true;
    searchTimer = setTimeout(() => runSearch(q, seq), SEARCH_DEBOUNCE_MS);
  }

  async function runSearch(q: string, seq: number) {
    searchTimer = null;
    const libId = id;
    let results: SearchResult[] = [];
    let failure = '';
    try {
      results = (await searchApi.search(q, libId, SEARCH_LIMIT)) ?? [];
    } catch (e: unknown) {
      failure = e instanceof Error ? e.message : t('library.searchFailed');
    }
    if (seq !== searchSeq || libId !== id) return;
    searchResults = results;
    searchError = failure;
    searchedQuery = q;
    searching = false;
  }

  // Drop the search state (and anything in flight) without touching the
  // listing.
  function resetSearch() {
    if (searchTimer) clearTimeout(searchTimer);
    searchTimer = null;
    searchSeq++;
    query = '';
    searching = false;
    searchResults = [];
    searchError = '';
    searchedQuery = '';
  }

  // Back to the listing, scrolled where it was when the search started.
  async function endSearch(restoreScroll: boolean) {
    resetSearch();
    if (!restoreScroll) return;
    await tick();
    const root = scrollRoot();
    if (root) root.scrollTop = scrollBeforeSearch;
  }

  function clearSearch() {
    endSearch(true);
    searchInput?.focus();
  }

  // The search survives Back from a result (a snapshot rides the history
  // entry); the listing itself reloads as before.
  export const snapshot: Snapshot<string> = {
    capture: () => query,
    restore: (q) => { if (q) setQuery(q); },
  };

  const RESULT_TYPE_LABEL: Record<string, MessageKey> = {
    movie: 'library.resultMovie', show: 'library.resultShow', season: 'library.resultSeason', episode: 'library.resultEpisode',
    artist: 'library.resultArtist', album: 'library.resultAlbum', track: 'library.resultTrack', music_video: 'library.resultMusicVideo',
    audiobook: 'library.resultAudiobook', book: 'library.resultBook', book_author: 'library.resultAuthor', book_series: 'library.resultSeries',
    podcast: 'library.resultPodcast', podcast_episode: 'library.resultEpisode', photo: 'library.resultPhoto', home_video: 'library.resultVideo',
  };

  // A result's tile shape: round for people, square for covers, landscape
  // for photos and episode stills, the poster otherwise.
  function resultShape(r: SearchResult): 'circle' | 'square' | 'photo' | 'wide' | 'poster' {
    switch (r.type) {
      case 'artist': case 'book_author': return 'circle';
      case 'album': case 'track': case 'podcast': case 'audiobook': case 'music_video': return 'square';
      case 'photo': return 'photo';
      case 'episode': case 'podcast_episode': return r.poster_path ? 'poster' : 'wide';
      default: return 'poster';
    }
  }

  // "Episode · 2004" when the results mix types, else just the year.
  function resultSubtitle(r: SearchResult, mixed: boolean, tx: Translator): string {
    const typeKey = RESULT_TYPE_LABEL[r.type];
    return [mixed ? (typeKey ? tx(typeKey) : r.type) : '', r.year ? String(r.year) : '']
      .filter(Boolean).join(' · ');
  }

  function resultArt(r: SearchResult): string {
    if (r.type === 'photo' && r.poster_path) return photoImageUrl({ id: r.id, poster_path: r.poster_path, updated_at: r.updated_at }, { w: 300 });
    const art = r.poster_path ?? r.thumb_path;
    return art ? artworkUrl(art, r.updated_at, 300) : '';
  }

  // The page's scroll container: the shell's <main> (it has overflow:
  // hidden itself), else the document.
  let pageEl: HTMLElement | null = null;
  function scrollRoot(): HTMLElement | null {
    return (pageEl?.closest('main') as HTMLElement | null)
      ?? (typeof document !== 'undefined' ? (document.scrollingElement as HTMLElement | null) : null);
  }

  // ── A-Z rail ────────────────────────────────────────────────────────────
  // Beside a title-sorted listing, a letter jumps straight to the page of
  // the listing that letter starts on (GET /items/letters gives its
  // offset), rather than loading every item before it. Re-fetched with
  // every fresh listing (filters, sort, view); a server without the
  // endpoint (404) or any other sort has no index, and no rail.
  let letters: ItemLetter[] = [];
  let lettersSeq = 0;
  let loadingEarlier = false;
  // Each fresh listing or jump is a new window; a "Load earlier" answer
  // for an older one is dropped.
  let windowGen = 0;

  async function loadLetters() {
    const seq = ++lettersSeq;
    // Read the library type directly: the reactive flags may lag a just
    // loaded library.
    if (sortField !== 'title' || library?.type === 'home_video') {
      letters = [];
      return;
    }
    try {
      const r = await mediaApi.itemLetters(id, filterParams());
      if (seq === lettersSeq) letters = r ?? [];
    } catch {
      // 404 from an older server, or a failure: no rail, nothing else lost.
      if (seq === lettersSeq) letters = [];
    }
  }

  const ALPHABET = ['A','B','C','D','E','F','G','H','I','J','K','L','M','N','O','P','Q','R','S','T','U','V','W','X','Y','Z'];

  // The whole #, A-Z in listing order, letters with no items disabled.
  // "#" goes where the server puts it (before A on an ascending listing
  // when digits lead, after Z when it is mostly other scripts).
  $: railLetters = (() => {
    const byLetter = new Map(letters.map((l) => [l.letter, l]));
    const alpha = sortAsc ? ALPHABET : [...ALPHABET].reverse();
    const hashAt = letters.findIndex((l) => l.letter === '#');
    const firstAlpha = letters.findIndex((l) => l.letter !== '#');
    const hashFirst = hashAt >= 0 ? (firstAlpha < 0 || hashAt < firstAlpha) : sortAsc;
    const order = hashFirst ? ['#', ...alpha] : [...alpha, '#'];
    return order.map((letter) => ({ letter, entry: byLetter.get(letter) }));
  })();

  $: showRail = !searchActive && sortField === 'title' && letters.length > 0
    && !isHomeVideoLibrary && allItems.length > 0;

  function letterLabel(l: string, tx: Translator, count?: number): string {
    if (l === '#') return count ? tx('library.jumpToSymbol', { count }) : tx('library.noTitlesSymbol');
    return count ? tx('library.jumpToLetter', { letter: l, count }) : tx('library.noTitlesLetter', { letter: l });
  }

  async function jumpToLetter(entry: ItemLetter) {
    // Already loaded: just scroll there.
    if (entry.offset >= startOffset && entry.offset < offset) {
      await tick();
      revealItem(allItems[entry.offset - startOffset]?.id);
      return;
    }
    const seq = ++listSeq;
    const gen = ++windowGen;
    loadingItems = true;
    try {
      const r = await mediaApi.listItems(id, PAGE, entry.offset, filterParams());
      if (seq !== listSeq || gen !== windowGen) return;
      if (r.items.length === 0) {
        // The index is stale (items went since): start over from the top.
        loadingItems = false;
        await applyFilters();
        return;
      }
      allItems = r.items;
      total = r.total;
      startOffset = entry.offset;
      offset = entry.offset + r.items.length;
      hasMore = offset < total;
      error = '';
    } catch (e: unknown) {
      if (seq === listSeq) error = e instanceof Error ? e.message : t('browse.loadFailed');
      return;
    } finally {
      if (seq === listSeq) loadingItems = false;
    }
    await tick();
    revealItem(allItems[0]?.id);
  }

  // Scroll a tile to the top and put focus on it, so the keyboard carries
  // on from the letter rather than from the rail.
  function revealItem(itemId: string | undefined) {
    if (!itemId || !pageEl) return;
    const cell = pageEl.querySelector<HTMLElement>(`[data-item-id="${itemId}"]`);
    if (!cell) return;
    cell.scrollIntoView?.({ block: 'start' });
    cell.querySelector<HTMLElement>('a.item')?.focus({ preventScroll: true });
  }

  // Grow the window upwards after a jump, keeping what's on screen where
  // it is (the scroll position moves by the height the new rows add).
  async function loadEarlier() {
    if (loadingEarlier || startOffset <= 0) return;
    const gen = windowGen;
    const from = Math.max(0, startOffset - PAGE);
    const want = startOffset - from;
    loadingEarlier = true;
    try {
      const r = await mediaApi.listItems(id, want, from, filterParams());
      if (gen !== windowGen) return;
      const have = new Set(allItems.map((i) => i.id));
      const root = scrollRoot();
      const heightBefore = root?.scrollHeight ?? 0;
      allItems = [...r.items.filter((i) => !have.has(i.id)), ...allItems];
      startOffset = from;
      total = r.total;
      await tick();
      if (root) root.scrollTop += root.scrollHeight - heightBefore;
    } catch (e: unknown) {
      if (gen === windowGen) toast.error(e instanceof Error ? e.message : t('library.loadEarlierFailed'));
    } finally {
      loadingEarlier = false;
    }
  }

  // Scrolling up to the top of the window loads the rows before it. Root
  // margin 0: right after a jump the row sits just above the screen, and
  // only scrolling up reaches it.
  function earlierSentinel(node: HTMLElement) {
    const obs = new IntersectionObserver((entries) => {
      if (entries[0]?.isIntersecting) loadEarlier();
    }, { root: node.closest('main') });
    obs.observe(node);
    return { destroy() { obs.disconnect(); } };
  }

  // Touch: slide a finger along the rail to pick a letter (shown in a
  // bubble), lift to jump. Mouse and keyboard use the buttons' click.
  let scrubbing = false;
  let scrubLetter: ItemLetter | null = null;
  let suppressRailClick = false;

  function scrubAt(e: PointerEvent) {
    const el = document.elementFromPoint(e.clientX, e.clientY)?.closest<HTMLElement>('[data-letter]');
    const entry = el ? letters.find((l) => l.letter === el.dataset.letter) : undefined;
    if (entry) scrubLetter = entry;
  }
  function onRailPointerDown(e: PointerEvent) {
    if (e.pointerType !== 'touch') return;
    scrubbing = true;
    scrubLetter = null;
    try { (e.currentTarget as HTMLElement).setPointerCapture(e.pointerId); } catch { /* not capturable */ }
    scrubAt(e);
  }
  function onRailPointerMove(e: PointerEvent) {
    if (scrubbing) scrubAt(e);
  }
  function onRailPointerUp() {
    if (!scrubbing) return;
    scrubbing = false;
    const entry = scrubLetter;
    scrubLetter = null;
    if (!entry) return;
    // The click that follows the lift would jump a second time.
    suppressRailClick = true;
    setTimeout(() => { suppressRailClick = false; }, 400);
    jumpToLetter(entry);
  }
  function onRailPointerCancel() {
    scrubbing = false;
    scrubLetter = null;
  }
  // One tab stop for the rail (roving tabindex): the letter last focused,
  // else the first with titles. Up / Down / Home / End move along it.
  let railFocus = '';
  $: railTabStop = railLetters.some((r) => r.entry && r.letter === railFocus)
    ? railFocus
    : (railLetters.find((r) => r.entry)?.letter ?? '');

  function onRailKeydown(e: KeyboardEvent, from: string) {
    const enabled = railLetters.filter((r) => r.entry).map((r) => r.letter);
    const i = enabled.indexOf(from);
    let next: number;
    switch (e.key) {
      case 'ArrowDown': next = Math.min(enabled.length - 1, i + 1); break;
      case 'ArrowUp': next = Math.max(0, i - 1); break;
      case 'Home': next = 0; break;
      case 'End': next = enabled.length - 1; break;
      default: return;
    }
    e.preventDefault();
    railFocus = enabled[next];
    (e.currentTarget as HTMLElement).parentElement
      ?.querySelector<HTMLElement>(`[data-letter="${railFocus}"]`)?.focus();
  }

  function onLetterClick(entry: ItemLetter) {
    if (suppressRailClick) {
      suppressRailClick = false;
      return;
    }
    jumpToLetter(entry);
  }

  // Sort pills: [field, catalog key of its label], like MUSIC_SORTS.
  const PHOTO_SORTS: ReadonlyArray<readonly [SortField, MessageKey]> =
    [['taken_at', 'library.sortTaken'], ['created_at', 'library.sortAdded'], ['title', 'library.sortTitle']];
  $: sortOptions = isPhotoLibrary ? PHOTO_SORTS : MUSIC_SORTS[albumsView ? 'albums' : 'artists'];
  const WATCH_FILTER_EMPTY: Record<string, MessageKey> = {
    unwatched: 'library.emptyUnwatched', in_progress: 'library.emptyInProgress', watched: 'library.emptyWatched',
  };

  function filterParams(): ListItemsParams {
    const p: ListItemsParams = { sort: sortField, sort_dir: sortAsc ? 'asc' : 'desc' };
    if (library?.type === 'music' && musicView === 'albums') p.type = 'album';
    if (selectedGenre) p.genre = selectedGenre;
    if (yearMin) p.year_min = parseInt(yearMin);
    if (yearMax) p.year_max = parseInt(yearMax);
    if (ratingMin) p.rating_min = parseFloat(ratingMin);
    if (watchFilter && supportsWatchState(library?.type)) p.watch = watchFilter;
    return p;
  }

  // ── Watch state: filter, Surprise me, mark watched ──────────────────────
  $: watchable = supportsWatchState(library?.type);

  // The filter lives in ?watch= (same as genre/year deep-links), so a
  // reload or Back from an item keeps it.
  function setWatchFilter(next: WatchFilter | '') {
    watchFilter = next;
    try {
      replaceState(urlWithWatchFilter($page.url, next), $page.state);
    } catch { /* router not ready (tests / early mount) — the filter still applies */ }
    surpriseMsg = '';
    applyFilters();
  }

  let surprising = false;
  let surpriseMsg = '';

  async function surpriseMe() {
    if (surprising) return;
    surprising = true;
    surpriseMsg = '';
    try {
      // Same filters as the grid; randomItem ignores the sort fields.
      const pick = await mediaApi.randomItem(id, filterParams());
      goto(resolveItemHref(pick.type, pick.id));
    } catch (e: unknown) {
      surpriseMsg = isNotFound(e)
        ? t('library.surpriseNoMatch')
        : (e instanceof Error ? e.message : t('library.surpriseFailed'));
    } finally {
      surprising = false;
    }
  }

  let markingIds = new Set<string>();

  // Optimistic: flip the badge now, roll back if the server says no.
  async function markItem(item: MediaItem, watched: boolean) {
    if (markingIds.has(item.id)) return;
    markingIds = new Set(markingIds).add(item.id);
    const before = item;
    const replace = (next: MediaItem) => {
      allItems = allItems.map((x) => (x.id === before.id ? next : x));
    };
    replace(applyWatchedMark(before, watched));
    try {
      if (watched) await itemApi.markWatched(before.id);
      else await itemApi.markUnwatched(before.id);
    } catch (e: unknown) {
      replace(before);
      toast.error(e instanceof Error ? e.message : t(watched ? 'library.markWatchedFailed' : 'library.markUnwatchedFailed', { title: before.title }));
    } finally {
      const next = new Set(markingIds);
      next.delete(before.id);
      markingIds = next;
    }
  }

  function cardActions(item: MediaItem, tx: Translator, picks: Set<string> | null) {
    const actions = (watchable && canMarkWatched(item.type) ? watchMenuActions(item) : []).map((a) => ({
      label: a === 'watched' ? tx('library.markWatched') : tx('library.markUnwatched'),
      onSelect: () => markItem(item, a === 'watched'),
    }));
    if (picks && pickable(item.type)) {
      const on = !picks.has(item.id);
      actions.push({ label: on ? tx('outpost.pin.off') : tx('outpost.takeOff'), onSelect: () => pickItem(item, on) });
    }
    return actions;
  }

  // On an outpost, for the one who looks after it: what they picked.
  let homePicks: Set<string> | null = null;
  async function pickItem(item: MediaItem, on: boolean) {
    try {
      const s = await outpostApi.pin(item.id, on);
      const next = new Set(homePicks);
      if (on) next.add(item.id);
      else next.delete(item.id);
      homePicks = next;
      toast.success(on ? t('outpost.picked', { title: item.title, size: formatBytes(s.size ?? 0) || '0 B' }) : t('outpost.takenOff', { title: item.title }));
    } catch (e) {
      toast.error(e instanceof Error && e.message ? e.message : t('outpost.pin.failed'));
    }
  }

  // Set while the sentinel is mounted: makes its observer report again.
  let recheckSentinel: (() => void) | null = null;

  function infiniteScroll(node: HTMLElement) {
    // Use the actual scroll container (.main) as root so rootMargin works correctly.
    // With root: null the viewport is used, but .main is the real scroll ancestor
    // (the shell has overflow: hidden), so the 600px margin never fires early.
    const scrollRoot = node.closest('main') as HTMLElement | null;
    const obs = new IntersectionObserver((entries) => {
      // A load already running re-checks when it ends (loadItems below), so
      // a sentinel seen while busy isn't lost.
      if (entries[0]?.isIntersecting && hasMore && !loadingItems) loadItems(true);
    }, { root: scrollRoot, rootMargin: '600px' });
    obs.observe(node);
    // An IntersectionObserver reports changes only. A sentinel still in view
    // when a load ends (a screen taller than what's loaded, or a listing that
    // replaced another mid-load and swallowed the report) would otherwise wait
    // for a scroll that can't happen: the grid stopped at its first 48 items,
    // which on a 4K window looked like a library filtered to "A".
    // Re-observing makes the observer report the current state again; tick()
    // first so the new rows are laid out and the sentinel has moved.
    const recheck = async () => {
      await tick();
      if (!hasMore) return;
      obs.unobserve(node);
      obs.observe(node);
    };
    recheckSentinel = recheck;
    return {
      destroy() {
        obs.disconnect();
        if (recheckSentinel === recheck) recheckSentinel = null;
      }
    };
  }

  onMount(async () => {
    const raw = localStorage.getItem('onscreen_user');
    if (!raw) { goto('/login'); return; }
    try { isAdmin = !!JSON.parse(raw)?.is_admin; } catch { /* keep false */ }
    void picksHere().then((p) => (homePicks = p));
    prevId = id;
    appliedSearch = $page.url.search;
    readFiltersFromURL();
    // Await library first so we can pick the right default sort before listing.
    await loadLibrary();
    await Promise.all([loadItems(), loadGenres(), loadMusicVideos(), loadEventCollections()]);
    mounted = true;
  });

  onDestroy(() => { alive = false; });

  $: if (mounted && id && id !== prevId) {
    prevId = id;
    appliedSearch = $page.url.search;
    allItems = [];
    musicVideos = [];
    eventCollections = [];
    letters = [];
    startOffset = 0;
    offset = 0;
    total = 0;
    hasMore = true;
    resetSearch();
    loadingLib = true;
    loadingItems = true;
    error = '';
    library = null;
    genres = [];
    // Filters, sort, watch filter, tab and music view all come from the
    // new library's URL — nothing carries over from the previous one.
    readFiltersFromURL();
    surpriseMsg = '';
    endSelecting();
    loadLibrary().then(() => {
      loadItems();
      loadGenres();
      loadMusicVideos();
      loadEventCollections();
    });
  }

  async function loadLibrary() {
    try {
      library = await libraryApi.get(id);
      applyLibraryDefaultSort();
    }
    catch (e: unknown) { error = e instanceof Error ? e.message : t('browse.loadFailed'); }
    finally { loadingLib = false; }
  }

  // Photo + home-video libraries sort by date taken by default —
  // alphabetic title is hostile when items are date-stamped events
  // ("2024-04-15 - Hike" wouldn't sort by recency without this).
  // User can still override via the sort menu.
  function applyLibraryDefaultSort() {
    if ((library?.type === 'photo' || library?.type === 'home_video') && !sortDefaulted) {
      sortField = 'taken_at';
      sortAsc = false;
      sortDefaulted = true;
    }
  }

  // A music library's albums view filters by the albums' own genres; the
  // artists it lists otherwise carry none.
  async function loadGenres() {
    const capturedId = id;
    const capturedView = musicView;
    const type = library?.type === 'music' && musicView === 'albums' ? 'album' : undefined;
    try {
      const g = await mediaApi.genres(capturedId, type);
      if (id === capturedId && musicView === capturedView) genres = g;
    }
    catch { /* non-critical */ }
  }

  // Home-video libraries get a separate "Events" shelf above the
  // date-bucketed grid. Skipped on every other library type. The
  // /event-collections endpoint returns [] for any non-home-video
  // library, but skipping the call avoids a useless round-trip.
  async function loadEventCollections() {
    if (library?.type !== 'home_video') {
      eventCollections = [];
      return;
    }
    try {
      eventCollections = await mediaApi.eventCollections(id);
    } catch { /* non-critical — shelf just won't render */ }
  }

  // Music libraries get a separate Music Videos shelf above the artist
  // grid. Skipped on every other library type — the type-override is
  // server-validated, so a podcast library would 400 on this call.
  // Capped at a small batch — if the user has more than 24 music videos
  // we surface a "View all" affordance and keep the shelf compact.
  async function loadMusicVideos() {
    if (library?.type !== 'music') {
      musicVideos = [];
      return;
    }
    try {
      const r = await mediaApi.listItems(id, 24, 0, { type: 'music_video', sort: 'title', sort_dir: 'asc' });
      musicVideos = r.items;
    } catch { /* non-critical — shelf just won't render */ }
  }

  // Each listing request is numbered; a response that a newer request
  // superseded (a view, sort or filter change mid-flight) is dropped, so
  // artists never land in the albums grid or vice versa.
  let listSeq = 0;

  async function loadItems(append = false) {
    const seq = ++listSeq;
    loadingItems = true;
    // A fresh listing starts a new window at the top, with its own A-Z
    // index.
    if (!append) {
      windowGen++;
      loadLetters();
    }
    try {
      const limit = append ? BATCH : PAGE;
      const r = await mediaApi.listItems(id, limit, append ? offset : 0, filterParams());
      if (seq !== listSeq) return;
      allItems = append ? [...allItems, ...r.items] : r.items;
      total = r.total;
      if (!append) startOffset = 0;
      offset = append ? offset + r.items.length : r.items.length;
      hasMore = offset < total;
    } catch (e: unknown) { if (seq === listSeq) error = e instanceof Error ? e.message : t('browse.loadFailed'); }
    finally {
      if (seq === listSeq) {
        loadingItems = false;
        recheckSentinel?.();
      }
    }
  }

  async function scan() {
    scanning = true;
    enrichTimeout = '';
    const capturedId = id;
    try {
      await libraryApi.scan(capturedId);
      const prevTotal = total;
      let sawChange = false;
      let enrichDeadline = 0;
      let enrichTimedOut = false;
      for (let i = 0; i < 40; i++) {
        if (!alive || id !== capturedId) break;
        await new Promise(r => setTimeout(r, 3000));
        if (!alive || id !== capturedId) break;
        const r = await mediaApi.listItems(capturedId, PAGE, 0, filterParams());
        windowGen++;
        allItems = r.items;
        total = r.total;
        startOffset = 0;
        offset = r.items.length;
        hasMore = offset < total;
        const countChanged = r.total !== prevTotal || (r.total > 0 && allItems.length === 0);
        if (countChanged && !sawChange) {
          sawChange = true;
          enrichDeadline = Date.now() + 20_000;
        }
        if (sawChange && Date.now() >= enrichDeadline) {
          const missingArt = r.items.some(item => !item.poster_path);
          if (missingArt) enrichTimedOut = true;
          break;
        }
        if (!sawChange && i >= 29) break;
      }
      if (enrichTimedOut) {
        enrichTimeout = t('library.enrichTimeout');
      }
      // New items, new letters.
      if (alive && id === capturedId) loadLetters();
    } catch (e: unknown) {
      error = e instanceof Error ? e.message : t('library.scanFailed');
    } finally {
      scanning = false;
    }
  }

  async function refresh() { await loadItems(); }

  async function applyFilters() {
    allItems = [];
    startOffset = 0;
    offset = 0;
    total = 0;
    hasMore = false;
    await loadItems();
  }

  function toggleSort(f: SortField) {
    if (sortField === f) sortAsc = !sortAsc;
    else { sortField = f; sortAsc = defaultSortAsc(f); }
    writeMusicURL();
    applyFilters();
  }

  // Read from the event rather than a bind:value, so the listing never
  // races the binding for which one sees the change first.
  function setGenre(next: string) {
    selectedGenre = next;
    writeMusicURL();
    applyFilters();
  }

  function dur(ms?: number) {
    if (!ms) return '';
    const m = Math.round(ms / 60000);
    return m < 60 ? `${m}m` : `${Math.floor(m / 60)}h ${m % 60}m`;
  }

  const typeColor: Record<string, string> = {
    movie: '#60a5fa', show: '#a78bfa', music: '#34d399', photo: '#fb923c',
    audiobook: '#f59e0b', podcast: '#ec4899',
    home_video: '#10b981', book: '#8b5cf6', dvr: '#94a3b8',
  };
  const typeLabel: Record<string, MessageKey> = {
    movie: 'library.typeMovie', show: 'library.typeShow', music: 'library.typeMusic', photo: 'library.typePhoto',
    audiobook: 'library.typeAudiobook', podcast: 'library.typePodcast',
    home_video: 'library.typeHomeVideo', book: 'library.typeBook', dvr: 'library.typeDvr',
  };
</script>

<svelte:head><title>{$i18n('library.pageTitle', { name: library?.name ?? $i18n('library.fallbackName') })}</title></svelte:head>

<div class="page" bind:this={pageEl}>
  <nav class="crumb">
    <a href="/">{$i18n('library.crumbLibraries')}</a>
    <span>/</span>
    <span>{library?.name ?? '…'}</span>
  </nav>

  <!-- Library header -->
  {#if !loadingLib && library}
    {@const color = typeColor[library.type] ?? '#aaa'}
    <div class="lib-head">
      <div>
        <div class="lib-type" style="--type:{color}">{typeLabel[library.type] ? $i18n(typeLabel[library.type]) : library.type}</div>
        <h1>{library.name}</h1>
        {#if library.linked}<LinkedFrom info={library.linked} />{:else}<div class="lib-paths">{(library.scan_paths ?? []).join('  ·  ')}</div>{/if}
      </div>
      <div class="head-actions">
        <button class="btn-refresh" title={$i18n('library.reloadItems')} disabled={loadingItems} on:click={refresh}>
          <svg viewBox="0 0 16 16" fill="currentColor" width="13" height="13">
            <path d="M1.705 8.005a.75.75 0 0 1 .834.656 5.5 5.5 0 0 0 9.592 2.97l-1.204-1.204a.25.25 0 0 1 .177-.427h3.646a.25.25 0 0 1 .25.25v3.646a.25.25 0 0 1-.427.177l-1.38-1.38A7.002 7.002 0 0 1 1.05 8.84a.75.75 0 0 1 .656-.834ZM8 2.5a5.487 5.487 0 0 0-4.131 1.869l1.204 1.204A.25.25 0 0 1 4.896 6H1.25A.25.25 0 0 1 1 5.75V2.104a.25.25 0 0 1 .427-.177l1.38 1.38A7.002 7.002 0 0 1 14.95 7.16a.75.75 0 0 1-1.49.178A5.5 5.5 0 0 0 8 2.5Z"/>
          </svg>
        </button>
        {#if !library.linked}
        <button class="btn-scan" class:running={scanning} disabled={scanning} on:click={scan}>
          {#if scanning}
            <span class="spin">⟳</span> {$i18n('library.scanning')}
          {:else}
            <svg viewBox="0 0 16 16" fill="currentColor" width="13" height="13">
              <path fill-rule="evenodd" d="M8 2.5A5.5 5.5 0 1013.5 8a.75.75 0 011.5 0 7 7 0 11-3.5-6.062V.75a.75.75 0 011.5 0v3a.75.75 0 01-.75.75h-3a.75.75 0 010-1.5h1.335A5.472 5.472 0 008 2.5z" clip-rule="evenodd"/>
            </svg>
            {$i18n('library.scan')}
          {/if}
        </button>
        {/if}
        {#if canOptimize}
          <button class="btn-settings" title={$i18n('library.optimizeHint')}
                  on:click={() => { optimizeSelectionOnly = false; optimizeOpen = true; }}>{$i18n('library.optimize')}</button>
        {/if}
        <a href="/libraries/{id}/settings" class="btn-settings">{$i18n('library.settings')}</a>
      </div>
    </div>
  {/if}

  {#if error}
    <div class="error-bar">{error}</div>
  {/if}
  {#if enrichTimeout}
    <div class="error-bar">{enrichTimeout}</div>
  {/if}

  {#if hasCollectionsTab}
    <div class="lib-tabs" role="tablist" aria-label={$i18n('library.viewTabs')}>
      <button type="button" role="tab" aria-selected={libTab === 'items'} class:on={libTab === 'items'}
              on:click={() => setLibTab('items')}>{$i18n('library.tabLibrary')}</button>
      <button type="button" role="tab" aria-selected={libTab === 'collections'} class:on={libTab === 'collections'}
              on:click={() => setLibTab('collections')}>{$i18n('nav.collections')}</button>
    </div>
  {:else if hasSubscriptionsTab}
    <div class="lib-tabs" role="tablist" aria-label={$i18n('library.viewTabs')}>
      <button type="button" role="tab" aria-selected={libTab === 'items'} class:on={libTab === 'items'}
              on:click={() => setLibTab('items')}>{$i18n('library.tabLibrary')}</button>
      <button type="button" role="tab" aria-selected={libTab === 'subscriptions'} class:on={libTab === 'subscriptions'}
              on:click={() => setLibTab('subscriptions')}>{$i18n('library.tabSubscriptions')}</button>
    </div>
  {/if}

  {#if isMusicLibrary}
    <div class="lib-tabs" role="tablist" aria-label={$i18n('library.musicTabs')}>
      <button type="button" role="tab" aria-selected={musicView === 'artists'} class:on={musicView === 'artists'}
              on:click={() => setMusicView('artists')}>{$i18n('library.tabArtists')}</button>
      <button type="button" role="tab" aria-selected={musicView === 'albums'} class:on={musicView === 'albums'}
              on:click={() => setMusicView('albums')}>{$i18n('library.tabAlbums')}</button>
    </div>
  {/if}

  {#if hasCollectionsTab && libTab === 'collections'}
    <CollectionsTab libraryId={id} libraryType={library?.type ?? ''} />
  {:else if hasSubscriptionsTab && libTab === 'subscriptions'}
    <PodcastSubscriptions libraryId={id} onchange={() => loadLibrary()} />
  {:else}
  <!-- Controls -->
  <div class="controls">
    <div class="search-box">
      <svg viewBox="0 0 16 16" fill="currentColor" width="13" height="13" class="search-ico">
        <path d="M6.02 2a4.02 4.02 0 100 8.04A4.02 4.02 0 006.02 2zm-5.52 4.02a5.52 5.52 0 119.842 3.461l3.11 3.11a.75.75 0 11-1.061 1.06l-3.11-3.11A5.52 5.52 0 01.5 6.02z"/>
      </svg>
      <input
        type="search"
        bind:this={searchInput}
        value={query}
        placeholder={$i18n('library.searchPlaceholder')}
        aria-label={$i18n('library.searchLabel')}
        on:input={(e) => setQuery(e.currentTarget.value)}
        on:keydown={(e) => { if (e.key === 'Escape' && query) { e.preventDefault(); clearSearch(); } }}
      />
      {#if query}<button type="button" class="clear-btn" aria-label={$i18n('library.clearSearch')} on:click={clearSearch}>×</button>{/if}
    </div>

    <div class="sort-row">
      {#each sortOptions as [f, l]}
        <button class="sort-pill" class:on={sortField === f} on:click={() => toggleSort(f)}>
          {$i18n(l)}{sortField === f ? (sortAsc ? ' ↑' : ' ↓') : ''}
        </button>
      {/each}
    </div>

    {#if genres.length > 0}
      <select class="filter-select" aria-label={$i18n('library.filterGenre')} value={selectedGenre}
              on:change={(e) => setGenre(e.currentTarget.value)}>
        <option value="">{$i18n('library.allGenres')}</option>
        {#each genres as g}
          <option value={g.name}>{g.name} ({g.count})</option>
        {/each}
      </select>
    {/if}

    {#if yearMin || yearMax}
      <!-- A year filter arrives from Browse years; show it so it can be cleared. -->
      <span class="filter-chip">
        {yearMin === yearMax ? yearMin : `${yearMin || '…'}–${yearMax || '…'}`}
        <button type="button" aria-label={$i18n('library.clearYearFilter')} on:click={clearYears}>×</button>
      </span>
    {/if}

    {#if watchable}
      <select
        class="filter-select"
        aria-label={$i18n('library.filterWatch')}
        value={watchFilter}
        on:change={(e) => setWatchFilter(parseWatchFilter(e.currentTarget.value))}
      >
        {#each WATCH_FILTER_OPTIONS as opt (opt.value)}
          <option value={opt.value}>{$i18n(opt.label)}</option>
        {/each}
      </select>
      <button
        type="button"
        class="surprise-btn"
        disabled={surprising}
        on:click={surpriseMe}
        title={$i18n('library.surpriseHint')}
      >
        <svg viewBox="0 0 16 16" fill="currentColor" width="13" height="13" aria-hidden="true">
          <path d="M2.5 1A1.5 1.5 0 001 2.5v11A1.5 1.5 0 002.5 15h11a1.5 1.5 0 001.5-1.5v-11A1.5 1.5 0 0013.5 1h-11zM5 4a1 1 0 110 2 1 1 0 010-2zm6 6a1 1 0 110 2 1 1 0 010-2zm-3-3a1 1 0 110 2 1 1 0 010-2zm3-3a1 1 0 110 2 1 1 0 010-2zM5 10a1 1 0 110 2 1 1 0 010-2z"/>
        </svg>
        {surprising ? $i18n('library.picking') : $i18n('library.surprise')}
      </button>
    {/if}

    {#if canSelect}
      <button
        type="button"
        class="surprise-btn"
        class:on={selecting}
        aria-pressed={selecting}
        on:click={toggleSelecting}
        title={isPhotoLibrary ? $i18n('library.selectPhotosHint') : $i18n('library.selectTitlesHint')}
      >{selecting ? $i18n('browse.done') : $i18n('browse.select')}</button>
    {/if}

    <div class="browse-links">
      {#if isPhotoLibrary}
        <a href="/photos/map?library={id}">{$i18n('library.linkMap')}</a>
        <a href="/photos/albums">{$i18n('library.linkAlbums')}</a>
        <a href="/photos/people?library={id}">{$i18n('library.linkPeople')}</a>
        <a href="/photos/memories">{$i18n('library.linkMemories')}</a>
      {/if}
      <a href="/libraries/{id}/genres">{$i18n('library.browseGenres')}</a>
      <a href="/libraries/{id}/years">{$i18n('library.browseYears')}</a>
      {#if libraryStudioKind(library?.type)}
        <a href="/libraries/{id}/studios">{libraryStudioKind(library?.type) === 'network' ? $i18n('library.browseNetworks') : $i18n('library.browseStudios')}</a>
      {/if}
    </div>

    <div class="count">
      {#if searchActive}{searching && !searchedQuery ? $i18n('library.searching') : searchResults.length >= SEARCH_LIMIT ? $i18n.n('library.matchesMore', searchResults.length) : $i18n.n('library.matches', searchResults.length)}{:else if albumsView}{$i18n.n('library.albums', total)}{:else}{$i18n.n('browse.items', total)}{/if}
    </div>
  </div>
  <p class="surprise-msg" role="status" aria-live="polite">{surpriseMsg}</p>

  <!-- Grid -->
  {#if searchActive}
    <!-- Search results for the whole library, in the server's order (exact
         title, starts with, contains, then the closest matches). -->
    {#if searchError && searchResults.length === 0}
      <div class="empty">
        <p class="empty-t">{$i18n('library.searchFailed')}</p>
        <p class="empty-s">{searchError}</p>
      </div>
    {:else if searchResults.length === 0 && searching}
      <div class="grid" aria-busy="true">
        {#each {length: 8} as _}
          <div class="item skeleton-item">
            <div class="poster skeleton-poster"></div>
          </div>
        {/each}
      </div>
    {:else if searchResults.length === 0}
      <div class="empty">
        <p class="empty-t">{$i18n('library.noResults', { query: searchedQuery, library: library?.name ?? $i18n('library.thisLibrary') })}</p>
        <button class="clear-link" on:click={clearSearch}>{$i18n('library.clearSearch')}</button>
      </div>
    {:else}
      <div class="grid search-grid" class:stale={searching} aria-label={$i18n('library.searchResults')} role="list">
        {#each searchResults as r (r.id)}
          {@const shape = resultShape(r)}
          {@const art = resultArt(r)}
          <div class="item-cell" role="listitem">
            <a class="item result-{shape}" href={resolveItemHref(r.type, r.id)}>
              <div class="poster">
                {#if art}
                  <img src={art} alt={r.title} loading="lazy" />
                {:else}
                  <div class="poster-blank"><span>{r.title[0]?.toUpperCase() ?? '?'}</span></div>
                {/if}
              </div>
              <div class="item-foot">
                <div class="item-title">{r.title}</div>
                {#if resultSubtitle(r, mixedResultTypes, $i18n)}
                  <div class="item-year">{resultSubtitle(r, mixedResultTypes, $i18n)}</div>
                {/if}
              </div>
            </a>
          </div>
        {/each}
      </div>
      {#if searchResults.length >= SEARCH_LIMIT}
        <p class="search-more">{$i18n('library.searchMore', { count: SEARCH_LIMIT })}</p>
      {/if}
    {/if}
  {:else if allItems.length === 0 && !loadingItems && watchable && watchFilter}
    <div class="empty">
      <p class="empty-t">{WATCH_FILTER_EMPTY[watchFilter] ? $i18n(WATCH_FILTER_EMPTY[watchFilter]) : $i18n('library.emptyFiltered')}</p>
      <button class="clear-link" on:click={() => setWatchFilter('')}>{$i18n('library.showAllItems')}</button>
    </div>
  {:else if allItems.length === 0 && !loadingItems && albumsView && (selectedGenre || yearMin || yearMax)}
    <div class="empty">
      <p class="empty-t">{$i18n('library.noAlbumsMatch')}</p>
      <button class="clear-link" on:click={clearFilters}>{$i18n('library.showAllAlbums')}</button>
    </div>
  {:else if allItems.length === 0 && !loadingItems}
    <div class="empty">
      <div class="empty-icon">⬡</div>
      <p class="empty-t">{$i18n('library.emptyTitle')}</p>
      {#if library?.linked}
        <p class="empty-s">{linkedFromText(library.linked, $i18n)}</p>
      {:else}
        <p class="empty-s">{$i18n('library.emptyHint')}</p>
        <button class="btn-scan" on:click={scan}>{$i18n('library.scanNow')}</button>
      {/if}
    </div>
  {:else}
    {#if isMusicLibrary && !albumsView && musicVideos.length > 0}
      <section class="mv-shelf">
        <h2 class="mv-shelf-title">{$i18n('library.musicVideos')}</h2>
        <div class="mv-row">
          {#each musicVideos as v (v.id)}
            <a class="mv-card" href="/watch/{v.id}" title={v.title}>
              <div class="mv-thumb">
                {#if v.poster_path}
                  <img src={assetUrl(`/artwork/${encodeURI(v.poster_path)}?v=${v.updated_at}&w=320`)}
                       alt={v.title} loading="lazy" />
                {:else}
                  <div class="mv-thumb-blank">{v.title[0]?.toUpperCase()}</div>
                {/if}
                <div class="mv-play">▶</div>
              </div>
              <div class="mv-meta">
                <div class="mv-title">{v.title}</div>
                {#if v.duration_ms}<div class="mv-dur">{dur(v.duration_ms)}</div>{/if}
              </div>
            </a>
          {/each}
        </div>
      </section>
    {/if}
    {#if isHomeVideoLibrary && eventCollections.length > 0}
      <!-- Events shelf: one tile per non-root subfolder under the
           library root (e.g. "Yellowstone 2024"). Auto-created by
           the scanner; clicking lands on the collection detail page
           which renders the bundled clips. Skipped when the library
           is fully flat (every file at root). -->
      <section class="events-shelf">
        <h2 class="events-title">{$i18n('library.events')}</h2>
        <div class="events-row">
          {#each eventCollections as ev (ev.id)}
            <a class="event-card" href="/collections/{ev.id}" title={ev.name}>
              <div class="event-thumb">
                {#if ev.poster_path}
                  <img src={assetUrl(`/artwork/${encodeURI(ev.poster_path)}?w=320`)}
                       alt={ev.name} loading="lazy" />
                {:else}
                  <div class="event-thumb-blank">{ev.name[0]?.toUpperCase() ?? '◇'}</div>
                {/if}
              </div>
              <div class="event-name">{ev.name}</div>
            </a>
          {/each}
        </div>
      </section>
    {/if}
    {#if isHomeVideoLibrary}
      <!-- Home-video libraries render as a chronologically-bucketed
           grid (one section per month) instead of one big alphabetic
           grid. Items within a bucket keep the user-selected sort. -->
      {#each dateBuckets as bucket (bucket.key)}
        <h2 class="bucket-title">{bucket.label}</h2>
        <div class="grid bucket-grid">
          {#each bucket.items as item (item.id)}
            <a class="item" href={itemHref(item)} tabindex="0">
              <div class="poster">
                {#if item.poster_path}
                  <img src={assetUrl(`/artwork/${encodeURI(item.poster_path)}?v=${item.updated_at}&w=300`)}
                       srcset="{assetUrl(`/artwork/${encodeURI(item.poster_path)}?v=${item.updated_at}&w=150`)} 150w, {assetUrl(`/artwork/${encodeURI(item.poster_path)}?v=${item.updated_at}&w=300`)} 300w"
                       sizes="(max-width: 768px) 100px, 180px"
                       alt={item.title} loading="lazy" />
                {:else}
                  <div class="poster-blank"><span>▶</span></div>
                {/if}
                <div class="poster-overlay">
                  <div class="play-icon">▶</div>
                  <div class="overlay-title">{item.title}</div>
                  <div class="overlay-meta">
                    {#if item.taken_at}{new Date(item.taken_at).toLocaleDateString()}{/if}
                    {#if item.duration_ms} · {dur(item.duration_ms)}{/if}
                  </div>
                </div>
                {#if isAdmin}
                  <button class="edit-meta-btn" title={$i18n('library.editMetaHint')}
                          aria-label={$i18n('library.editMeta')}
                          on:click={(e) => openMetadataEditor(e, item)}>✎</button>
                {/if}
                <WatchBadge {item} />
              </div>
            </a>
          {/each}
        </div>
      {/each}
    {:else}
    <!-- The grid, with the A-Z rail beside it on a title sort. -->
    <div class="grid-row">
    {#if showRail}
      <!-- Every letter, in listing order; one with no titles is disabled.
           Before the grid in the tab order (drawn to its right) with one
           tab stop: the arrow keys move along it. On touch, sliding along
           the rail picks a letter (shown in a bubble) and lifting jumps
           to it. -->
      <nav
        class="az-rail"
        aria-label={$i18n('library.jumpRail')}
        on:pointerdown={onRailPointerDown}
        on:pointermove={onRailPointerMove}
        on:pointerup={onRailPointerUp}
        on:pointercancel={onRailPointerCancel}
      >
        {#each railLetters as { letter, entry } (letter)}
          <button
            type="button"
            data-letter={letter}
            disabled={!entry}
            class:scrub={scrubLetter?.letter === letter}
            tabindex={letter === railTabStop ? 0 : -1}
            aria-label={letterLabel(letter, $i18n, entry?.count)}
            title={entry ? `${letter} · ${entry.count}` : undefined}
            on:click={() => { if (entry) onLetterClick(entry); }}
            on:keydown={(e) => onRailKeydown(e, letter)}
            on:focus={() => railFocus = letter}
          >{letter}</button>
        {/each}
      </nav>
      {#if scrubLetter}<div class="az-bubble" aria-hidden="true">{scrubLetter.letter}</div>{/if}
    {/if}
    <div class="grid-col">
    {#if hasEarlier}
      <!-- After a jump: the rows before the window. Scrolling up to here
           loads them too. -->
      <div class="load-earlier" use:earlierSentinel>
        <button type="button" class="surprise-btn" disabled={loadingEarlier} on:click={loadEarlier}>
          {loadingEarlier ? $i18n('browse.loading') : $i18n('library.loadEarlier')}
        </button>
      </div>
    {/if}
    {#if albumsView}
      <!-- Albums index: every album in the library as a square cover with
           its title, then its artist and year. The artist is a link of its
           own, beside the card link rather than nested in it. -->
      <div class="grid album-grid">
        {#each allItems as item (item.id)}
          <div class="item-cell" data-item-id={item.id}>
            <a class="item" href={itemHref(item)}>
              <div class="poster">
                {#if item.poster_path}
                  <img src={assetUrl(`/artwork/${encodeURI(item.poster_path)}?v=${item.updated_at}&w=300`)}
                       srcset="{assetUrl(`/artwork/${encodeURI(item.poster_path)}?v=${item.updated_at}&w=150`)} 150w, {assetUrl(`/artwork/${encodeURI(item.poster_path)}?v=${item.updated_at}&w=300`)} 300w, {assetUrl(`/artwork/${encodeURI(item.poster_path)}?v=${item.updated_at}&w=450`)} 450w"
                       sizes="(max-width: 768px) 100px, 180px"
                       alt={item.title} loading="lazy" />
                {:else}
                  <div class="poster-blank"><span>♪</span></div>
                  {#if !library?.linked}<button
                    class="refresh-art"
                    class:spinning={enrichingIds.has(item.id)}
                    title={$i18n('library.refreshArt')}
                    on:click={(e) => enrichItem(e, item.id)}
                  >⟳</button>{/if}
                {/if}
              </div>
              <div class="item-foot">
                <div class="item-title">{item.title}</div>
              </div>
            </a>
            <div class="album-meta">
              {#if item.parent_title && item.parent_id}
                <a class="album-artist" href="/artists/{item.parent_id}">{item.parent_title}</a>
              {:else if item.parent_title}
                <span class="album-artist">{item.parent_title}</span>
              {/if}
              {#if item.parent_title && item.year}<span aria-hidden="true">·</span>{/if}
              {#if item.year}<span class="album-year">{item.year}</span>{/if}
            </div>
          </div>
        {/each}

        {#if loadingItems}
          {#each {length: 8} as _}
            <div class="item skeleton-item">
              <div class="poster skeleton-poster"></div>
            </div>
          {/each}
        {/if}
      </div>
    {:else}
    <div class="grid" class:photo-grid={isPhotoLibrary} class:music-grid={isMusicLibrary || isAudiobookLibrary}>
      {#each allItems as item, i (item.id)}
        {@const withMenu = (watchable && canMarkWatched(item.type)) || (homePicks !== null && pickable(item.type))}
        <!-- The cell holds the card link plus the ⋯ menu as a sibling (not
             nested in the link), so the menu is its own tab stop. -->
        {@const tileSelected = selecting && selectedIds.has(item.id)}
        <div class="item-cell" class:has-menu={withMenu} data-item-id={item.id}>
        <a
          class="item"
          class:circle-poster={isMusicLibrary || (isAudiobookLibrary && item.type === 'book_author')}
          class:photo-selected={tileSelected}
          href={itemHref(item, i)}
          tabindex="0"
          aria-label={selecting && canSelect && selectable(item) ? (tileSelected ? $i18n('library.deselectTitle', { title: item.title }) : $i18n('library.selectTitle', { title: item.title })) : undefined}
          on:click={(e) => onGridItemClick(e, item)}
          on:pointerdown={(e) => onTilePointerDown(e, item)}
          on:pointermove={onTilePointerMove}
          on:pointerup={cancelPress}
          on:pointercancel={cancelPress}
          on:pointerleave={cancelPress}
          on:contextmenu={onTileContextMenu}
        >
          <div class="poster">
            {#if item.poster_path && isPhotoLibrary && !isBrowserImage(item.poster_path)}
              <!-- Camera RAW / HEIC / TIFF: the server renders it. -->
              <img src={photoImageUrl(item, { w: 300 })} alt={item.title} loading="lazy" />
            {:else if item.poster_path}
              <img src={assetUrl(`/artwork/${encodeURI(item.poster_path)}?v=${item.updated_at}&w=300`)}
                   srcset="{assetUrl(`/artwork/${encodeURI(item.poster_path)}?v=${item.updated_at}&w=150`)} 150w, {assetUrl(`/artwork/${encodeURI(item.poster_path)}?v=${item.updated_at}&w=300`)} 300w, {assetUrl(`/artwork/${encodeURI(item.poster_path)}?v=${item.updated_at}&w=450`)} 450w"
                   sizes="(max-width: 768px) 100px, 180px"
                   alt={item.title} loading="lazy" />
            {:else}
              <div class="poster-blank">
                <span>{item.title[0]?.toUpperCase()}</span>
              </div>
            {/if}
            <!-- The title is under the card already, so the hover layer holds
                 only the play mark (centred) and the details line; the
                 buttons sit bottom-right, clear of that line. -->
            <div class="poster-overlay">
              {#if !isPhotoLibrary && !isMusicLibrary && !isAudiobookLibrary}<div class="play-icon center">▶</div>{/if}
              {#if item.type === 'audiobook' && item.original_title}
                <div class="overlay-meta">{$i18n('library.byAuthor', { author: item.original_title })}{#if item.duration_ms} · {dur(item.duration_ms)}{/if}</div>
              {:else if item.type === 'book_author' || item.type === 'book_series'}
                <!-- Author + series cards lean on the title alone; child
                     count would need a separate /children fetch and
                     isn't worth the request count on a grid render. -->
              {:else if !isPhotoLibrary && !isMusicLibrary}
                <div class="overlay-meta">
                  {#if item.year}{item.year}{/if}
                  {#if item.duration_ms} · {dur(item.duration_ms)}{/if}
                </div>
              {/if}
            </div>
            {#if item.rating}
              <div class="rating">{item.rating.toFixed(1)}</div>
            {/if}
            <div class="poster-actions">
              {#if !item.poster_path && !library?.linked}
                <button
                  class="refresh-art"
                  class:spinning={enrichingIds.has(item.id)}
                  title={$i18n('library.refreshArt')}
                  on:click={(e) => enrichItem(e, item.id)}
                >⟳</button>
              {/if}
              {#if !isMusicLibrary && !isPhotoLibrary && !isAudiobookLibrary}
                <button
                  class="add-playlist-btn"
                  title={$i18n('library.addToPlaylist')}
                  aria-label={$i18n('library.addTitleToPlaylist', { title: item.title })}
                  on:click={(e) => openPlaylistPicker(e, item.id)}
                >+</button>
              {/if}
            </div>
            {#if selecting && canSelect && selectable(item)}
              <span class="select-check" aria-hidden="true">{tileSelected ? '✓' : ''}</span>
            {/if}
            {#if isAdmin && isPhotoLibrary && !selecting}
              <button
                class="edit-meta-btn"
                title={$i18n('library.editMetaHint')}
                aria-label={$i18n('library.editMeta')}
                on:click={(e) => openMetadataEditor(e, item)}
              >✎</button>
            {/if}
            <WatchBadge {item} />
          </div>
          <div class="item-foot">
            <div class="item-title">{item.title}</div>
            {#if item.year}<div class="item-year">{item.year}</div>{/if}
          </div>
        </a>
        {#if withMenu}
          <div class="item-menu">
            <CardMenu label={$i18n('library.moreActions', { title: item.title })} actions={cardActions(item, $i18n, homePicks)} />
          </div>
        {/if}
        {#if canSelect && !selecting && selectable(item)}
          <!-- Hover checkbox: starts Select mode with this tile. A sibling of
               the card link (not inside it) so the link's name stays the
               title; out of the tab order — keyboard users have Select. -->
          <button
            type="button"
            class="hover-check"
            tabindex="-1"
            aria-label={$i18n('library.selectTitle', { title: item.title })}
            title={$i18n('browse.select')}
            on:click={(e) => onSelectCheckClick(e, item)}
          ></button>
        {/if}
        </div>
      {/each}

      {#if loadingItems}
        {#each {length: 8} as _}
          <div class="item skeleton-item">
            <div class="poster skeleton-poster"></div>
          </div>
        {/each}
      {/if}
    </div>
    {/if}
    </div>
    </div>
    {/if}

    {#if hasMore}
      <div class="scroll-sentinel" use:infiniteScroll></div>
      {#if loadingItems}
        <div class="loading-more">
          <span class="spin">&#8635;</span> {$i18n('browse.loading')}
        </div>
      {/if}
    {/if}
  {/if}
  {/if}
</div>

<PlaylistPicker
  mediaItemId={playlistPickerItemId}
  open={showPlaylistPicker}
  on:close={() => showPlaylistPicker = false}
/>

{#if selecting && canSelect}
  <div class="select-bar" role="toolbar" aria-label={isPhotoLibrary ? $i18n('library.selectedPhotos') : $i18n('library.selectedTitles')}>
    <span class="sel-count" role="status">{$i18n.n('library.selectedCount', selectedIds.size)}</span>
    <button
      type="button"
      class="btn-refresh sel-all"
      disabled={selectableIds.length === 0}
      title={$i18n('library.shiftClickHint')}
      on:click={selectAllOnPage}
    >{pageAllSelected ? $i18n('library.clearPage') : $i18n('library.selectAllOnPage')}</button>
    {#if isPhotoLibrary}
      <button
        type="button"
        class="btn-scan"
        disabled={selectedIds.size === 0}
        on:click={() => albumPickerOpen = true}
      >{$i18n('library.addToAlbum')}</button>
    {:else if isAdmin && collectionLibrary}
      <button
        type="button"
        class="btn-scan"
        disabled={collectionIds.length === 0}
        on:click={() => collectionPickerOpen = true}
      >{$i18n('library.addToCollection')}</button>
    {/if}
    {#if isAdmin}
      <button
        type="button"
        class="btn-scan"
        disabled={selectedIds.size === 0}
        on:click={() => labelPickerOpen = true}
      >{$i18n('library.addLabel')}</button>
      {#if !isPhotoLibrary && !library?.linked}
        <button
          type="button"
          class="btn-scan"
          disabled={selectedIds.size === 0}
          on:click={() => bulkEditOpen = true}
        >{$i18n('library.editMetadataBulk')}</button>
      {/if}
    {/if}
    {#if markableCount > 0}
      <button type="button" class="btn-refresh sel-mark" disabled={bulkMarking} on:click={() => bulkMark(true)}>{$i18n('library.markWatched')}</button>
      <button type="button" class="btn-refresh sel-mark" disabled={bulkMarking} on:click={() => bulkMark(false)}>{$i18n('library.markUnwatched')}</button>
    {/if}
    {#if canOptimize}
      <button
        type="button"
        class="btn-scan"
        disabled={selectedIds.size === 0 || selectedIds.size > 500}
        title={selectedIds.size > 500 ? $i18n('library.optimizeTooMany', { count: 500 }) : undefined}
        on:click={() => { optimizeSelectionOnly = true; optimizeOpen = true; }}
      >{$i18n('library.optimize')}</button>
    {/if}
    <button type="button" class="btn-refresh sel-done" on:click={toggleSelecting}>{$i18n('browse.done')}</button>
  </div>
{/if}

{#if canOptimize}
  <OptimizeDialog
    open={optimizeOpen}
    selection={optimizeSelectionOnly ? { item_ids: [...selectedIds] } : { library_id: id }}
    what={optimizeSelectionOnly ? $i18n.n('library.titles', selectedIds.size) : (library?.name ?? $i18n('library.thisLibrary'))}
    onclose={() => optimizeOpen = false}
    ondone={() => { if (optimizeSelectionOnly) { selecting = false; selectedIds = new Set(); } }}
  />
{/if}

{#if isAdmin && canSelect}
  <LabelPicker
    open={labelPickerOpen}
    mediaItemIds={[...selectedIds]}
    on:close={() => labelPickerOpen = false}
    on:applied={endSelecting}
  />
  {#if !isPhotoLibrary}
    <BulkMetadataEditor
      bind:open={bulkEditOpen}
      items={selectedItems.map((i) => ({ id: i.id, type: i.type, title: i.title }))}
      onapplied={() => { loadGenres(); }}
    />
  {/if}
{/if}

{#if isAdmin && collectionLibrary}
  <CollectionPicker
    open={collectionPickerOpen}
    mediaItemIds={collectionIds}
    on:close={() => collectionPickerOpen = false}
    on:added={endSelecting}
  />
{/if}

{#if isPhotoLibrary}
  <AlbumPicker
    open={albumPickerOpen}
    mediaItemIds={[...selectedIds]}
    onclose={() => albumPickerOpen = false}
    ondone={endSelecting}
  />
{/if}

{#if editingItem}
  <MetadataEditor
    itemId={editingItem.id}
    initialTitle={editingItem.title}
    initialSummary={editingItem.summary}
    initialTakenAt={editingItem.taken_at}
    open={editMetadataOpen}
    on:close={() => { editMetadataOpen = false; editingItem = null; }}
    on:saved={(e) => {
      // Reflect the edit in the local grid without re-fetching the
      // whole list. Date changes can re-bucket the item; the
      // dateBuckets reactive picks that up automatically when
      // allItems changes.
      if (editingItem) {
        const id = editingItem.id;
        allItems = allItems.map(x => x.id === id
          ? { ...x, title: e.detail.title, summary: e.detail.summary ?? undefined, taken_at: e.detail.taken_at ?? undefined }
          : x);
      }
    }}
  />
{/if}

<style>
  .page { padding: 2.5rem 2.5rem 5rem; }

  .lib-tabs { display: flex; gap: 0.35rem; margin: 0 0 1.25rem; border-bottom: 1px solid var(--border); }
  .lib-tabs button {
    background: none; border: none; border-bottom: 2px solid transparent; margin-bottom: -1px;
    padding: 0.45rem 0.8rem; font-size: 0.82rem; font-weight: 600; color: var(--text-muted); cursor: pointer;
  }
  .lib-tabs button:hover { color: var(--text-secondary); }
  .lib-tabs button.on { color: var(--text-primary); border-bottom-color: var(--accent); }

  .crumb {
    display: flex; align-items: center; gap: 0.4rem;
    font-size: 0.75rem; color: var(--text-muted); margin-bottom: 1.5rem;
  }
  .crumb a { color: var(--text-muted); text-decoration: none; }
  .crumb a:hover { color: var(--text-secondary); }

  .lib-head {
    display: flex;
    align-items: flex-start;
    justify-content: space-between;
    gap: 2rem;
    margin-bottom: 2rem;
    padding-bottom: 2rem;
    border-bottom: 1px solid var(--border);
  }
  .lib-type {
    font-size: 0.68rem;
    font-weight: 700;
    text-transform: uppercase;
    letter-spacing: 0.08em;
    color: color-mix(in srgb, var(--type) var(--dark-share), var(--text-primary));
    opacity: 0.8;
    margin-bottom: 0.3rem;
  }
  h1 { font-size: 1.4rem; font-weight: 800; color: var(--text-primary); letter-spacing: -0.025em; margin-bottom: 0.3rem; }
  .lib-paths { font-size: 0.75rem; color: var(--text-muted); font-family: monospace; }

  .head-actions { display: flex; gap: 0.5rem; align-items: center; flex-shrink: 0; }

  .btn-scan {
    display: inline-flex; align-items: center; gap: 0.4rem;
    padding: 0.42rem 0.85rem;
    background: var(--accent-bg);
    border: 1px solid rgba(124,106,247,0.25);
    border-radius: 7px;
    color: var(--accent-text);
    font-size: 0.78rem;
    font-weight: 600;
    cursor: pointer;
    transition: background 0.12s;
  }
  .btn-scan:hover { background: rgba(124,106,247,0.2); }
  .btn-scan.running { opacity: 0.6; cursor: not-allowed; }
  .btn-scan:disabled { cursor: not-allowed; }
  .spin { display: inline-block; animation: spin 0.8s linear infinite; }
  @keyframes spin { to { transform: rotate(360deg); } }

  .btn-settings {
    padding: 0.42rem 0.85rem;
    background: var(--bg-hover);
    border: 1px solid var(--border-strong);
    border-radius: 7px;
    color: var(--text-muted);
    font-size: 0.78rem;
    text-decoration: none;
    transition: border-color 0.12s, color 0.12s;
  }
  .btn-settings:hover { border-color: var(--accent-bg); color: var(--text-secondary); }

  .btn-refresh {
    display: inline-flex; align-items: center; justify-content: center;
    width: 30px; height: 30px;
    background: var(--bg-hover);
    border: 1px solid var(--border-strong);
    border-radius: 7px;
    color: var(--text-muted);
    cursor: pointer;
    transition: border-color 0.12s, color 0.12s;
  }
  .btn-refresh:hover { border-color: var(--accent-bg); color: var(--text-secondary); }
  .btn-refresh:disabled { opacity: 0.4; cursor: not-allowed; }


  .error-bar {
    background: var(--error-bg);
    border: 1px solid var(--error-bg);
    color: var(--error);
    padding: 0.6rem 0.9rem;
    border-radius: 8px;
    font-size: 0.8rem;
    margin-bottom: 1.5rem;
  }

  .controls {
    display: flex;
    align-items: center;
    gap: 1rem;
    margin-bottom: 1.75rem;
    flex-wrap: wrap;
  }

  .search-box {
    position: relative;
    flex: 0 0 220px;
    display: flex;
    align-items: center;
  }
  .search-ico {
    position: absolute;
    left: 0.65rem;
    color: var(--text-muted);
    pointer-events: none;
  }
  .search-box input {
    width: 100%;
    background: var(--bg-hover);
    border: 1px solid var(--border-strong);
    border-radius: 7px;
    padding: 0.42rem 1.75rem 0.42rem 2rem;
    font-size: 0.8rem;
    color: var(--text-primary);
    transition: border-color 0.15s;
  }
  .search-box input:focus { outline: none; border-color: var(--accent); }
  /* The × button clears it; not a second, native one. */
  .search-box input::-webkit-search-cancel-button { -webkit-appearance: none; appearance: none; }
  ::placeholder { color: var(--text-muted); }
  .clear-btn {
    position: absolute; right: 0.5rem;
    background: none; border: none; color: var(--text-muted);
    font-size: 1rem; cursor: pointer; padding: 0 0.2rem; line-height: 1;
  }
  .clear-btn:hover { color: var(--text-secondary); }

  .sort-row { display: flex; gap: 4px; }
  .sort-pill {
    padding: 0.35rem 0.65rem;
    background: var(--input-bg);
    border: 1px solid var(--border);
    border-radius: 20px;
    font-size: 0.72rem;
    color: var(--text-muted);
    cursor: pointer;
    transition: all 0.12s;
    white-space: nowrap;
  }
  .sort-pill:hover { background: var(--border); color: var(--text-secondary); }
  .sort-pill.on { background: rgba(124,106,247,0.1); border-color: rgba(124,106,247,0.3); color: var(--accent-text); }

  .filter-select {
    background: var(--bg-hover);
    border: 1px solid var(--border-strong);
    border-radius: 7px;
    padding: 0.35rem 0.6rem;
    font-size: 0.75rem;
    color: var(--text-secondary);
    cursor: pointer;
  }
  .filter-select:focus { outline: none; border-color: var(--accent); }
  .filter-select option { background: var(--bg-elevated); color: var(--text-primary); }

  .surprise-btn {
    display: inline-flex; align-items: center; gap: 0.35rem;
    padding: 0.35rem 0.7rem;
    background: var(--bg-hover);
    border: 1px solid var(--border-strong);
    border-radius: 7px;
    font-size: 0.75rem;
    color: var(--text-secondary);
    cursor: pointer;
    white-space: nowrap;
    transition: border-color 0.12s, color 0.12s;
  }
  .surprise-btn:hover:not(:disabled) { border-color: var(--accent); color: var(--text-primary); }
  .surprise-btn:focus-visible { outline: 2px solid var(--accent); outline-offset: 1px; }
  .surprise-btn:disabled { opacity: 0.6; cursor: progress; }
  .surprise-msg { margin: -1rem 0 1.25rem; font-size: 0.78rem; color: var(--text-muted); }
  .surprise-msg:empty { margin: 0; }
  /* Photo Select toggle, when on. */
  .surprise-btn.on { background: var(--accent-bg); border-color: rgba(124,106,247,0.3); color: var(--accent-text); }

  /* Photo Select mode: a check on each tile and a floating action bar. */
  .item.photo-selected .poster { box-shadow: 0 0 0 3px var(--accent); }
  .item.photo-selected .poster img { opacity: 0.8; }
  .select-check {
    position: absolute; top: 0.4rem; left: 0.4rem; z-index: 2;
    width: 22px; height: 22px; border-radius: 50%;
    display: flex; align-items: center; justify-content: center;
    border: 2px solid #fff; background: rgba(0,0,0,0.35);
    color: #fff; font-size: 0.75rem; font-weight: 800;
  }
  .item.photo-selected .select-check { background: var(--accent); border-color: var(--accent); }
  /* Hover checkbox: an empty circle over the poster's top-left corner that
     starts Select mode. Shown on hover (and always on touch-less focus of
     the tile); long press does the same on touch screens. */
  .hover-check {
    position: absolute; top: 0.4rem; left: 0.4rem; z-index: 3;
    width: 22px; height: 22px; border-radius: 50%; padding: 0;
    border: 2px solid #fff; background: rgba(0,0,0,0.35);
    cursor: pointer; opacity: 0; transition: opacity 0.12s;
  }
  .item-cell:hover .hover-check, .item-cell:focus-within .hover-check { opacity: 1; }
  .hover-check:hover { border-color: var(--accent); }
  @media (hover: none) { .hover-check { display: none; } }
  .select-bar {
    position: fixed; left: 50%; bottom: 1.25rem; transform: translateX(-50%);
    z-index: 950;
    display: flex; align-items: center; gap: 0.6rem;
    padding: 0.55rem 0.7rem 0.55rem 1rem;
    background: var(--bg-elevated); border: 1px solid var(--border-strong);
    border-radius: 12px; box-shadow: 0 12px 32px var(--shadow);
  }
  .sel-count { font-size: 0.8rem; color: var(--text-secondary); margin-right: 0.4rem; white-space: nowrap; }
  .select-bar { flex-wrap: wrap; justify-content: center; max-width: calc(100vw - 2rem); }
  .select-bar .sel-done, .select-bar .sel-all, .select-bar .sel-mark { width: auto; padding: 0 0.8rem; font-size: 0.78rem; }

  /* Card + its ⋯ menu. The menu sits in the footer's right edge, outside
     the link, so the title gets room reserved for it. */
  .item-cell { position: relative; min-width: 0; display: flex; flex-direction: column; }
  .item-cell.has-menu .item-foot { padding-right: 1.7rem; }
  .item-menu { position: absolute; right: 0; bottom: 0; }

  .browse-links { display: flex; gap: 0.75rem; align-items: center; }
  .browse-links a {
    font-size: 0.78rem; color: var(--text-secondary); text-decoration: none;
    padding: 0.3rem 0.55rem; border-radius: 6px; border: 1px solid var(--border);
    transition: background 0.15s, color 0.15s, border-color 0.15s;
  }
  .browse-links a:hover { background: var(--bg-hover); color: var(--text-primary); border-color: var(--border-strong); }

  .count { margin-left: auto; font-size: 0.75rem; color: var(--text-muted); white-space: nowrap; }

  /* Poster grid */
  .grid {
    display: grid;
    grid-template-columns: repeat(auto-fill, minmax(130px, 1fr));
    gap: 1rem;
  }
  .photo-grid {
    grid-template-columns: repeat(auto-fill, minmax(180px, 1fr));
    gap: 0.5rem;
  }
  .music-grid {
    grid-template-columns: repeat(auto-fill, minmax(160px, 1fr));
    gap: 1.25rem;
  }

  .item { display: flex; flex-direction: column; text-decoration: none; color: inherit; }

  .photo-grid .poster {
    aspect-ratio: 4/3;
  }
  .photo-grid .poster img {
    object-fit: cover;
  }

  .music-grid .poster,
  .item.circle-poster .poster {
    aspect-ratio: 1 / 1;
    border-radius: 50%;
  }
  .music-grid .item-foot {
    text-align: center;
  }

  /* Albums index: square covers, artist · year under the title. */
  .album-grid {
    grid-template-columns: repeat(auto-fill, minmax(160px, 1fr));
    gap: 1.25rem 1rem;
  }
  .album-grid .poster,
  .album-grid .skeleton-poster {
    aspect-ratio: 1 / 1;
    border-radius: 6px;
  }
  .album-meta {
    display: flex; align-items: baseline; gap: 0.3rem; min-width: 0;
    padding: 0.1rem 0.1rem 0;
    font-size: 0.68rem; color: var(--text-muted);
  }
  .album-artist {
    min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap;
    color: var(--text-muted); text-decoration: none;
  }
  a.album-artist:hover { color: var(--text-secondary); text-decoration: underline; }
  .album-year { flex-shrink: 0; }

  .filter-chip {
    display: inline-flex; align-items: center; gap: 0.3rem;
    padding: 0.25rem 0.35rem 0.25rem 0.6rem;
    background: rgba(124,106,247,0.1);
    border: 1px solid rgba(124,106,247,0.3);
    border-radius: 20px;
    font-size: 0.72rem; color: var(--accent-text);
    white-space: nowrap;
  }
  .filter-chip button {
    background: none; border: none; padding: 0 0.2rem; line-height: 1;
    font-size: 0.9rem; color: inherit; cursor: pointer;
  }
  .filter-chip button:hover { color: var(--text-primary); }

  .poster {
    aspect-ratio: 2/3;
    border-radius: 8px;
    overflow: hidden;
    position: relative;
    background: var(--bg-elevated);
    cursor: pointer;
  }
  .poster img { width: 100%; height: 100%; object-fit: cover; display: block; transition: transform 0.3s; }
  .item:hover .poster img { transform: scale(1.04); }

  .poster-blank {
    width: 100%;
    height: 100%;
    display: flex;
    align-items: center;
    justify-content: center;
    background: var(--poster-blank);
  }
  .poster-blank span {
    font-size: 2.5rem;
    font-weight: 800;
    color: var(--text-muted);
    line-height: 1;
  }

  .poster-overlay {
    position: absolute;
    inset: 0;
    background: linear-gradient(to top, rgba(0,0,0,0.85) 0%, transparent 50%);
    display: flex;
    flex-direction: column;
    justify-content: flex-end;
    padding: 0.6rem;
    opacity: 0;
    transition: opacity 0.2s;
  }
  .item:hover .poster-overlay { opacity: 1; }
  .play-icon {
    font-size: 1.5rem;
    color: rgba(255,255,255,0.9);
    margin-bottom: 0.3rem;
    text-shadow: 0 2px 8px rgba(0,0,0,0.6);
  }
  /* White on a light tile, where the poster is missing. */
  :global([data-theme="light"]) .play-icon { text-shadow: 0 0 2px rgba(0,0,0,0.7), 0 2px 8px rgba(0,0,0,0.6); }
  .play-icon.center {
    position: absolute;
    top: 50%;
    left: 50%;
    transform: translate(-50%, -50%);
    margin: 0;
    font-size: 1.8rem;
  }
  .overlay-title { font-size: 0.72rem; font-weight: 700; color: #fff; line-height: 1.3; }
  .overlay-meta { font-size: 0.65rem; color: rgba(255,255,255,0.55); margin-top: 0.15rem; padding-right: 1.7rem; }

  .rating {
    position: absolute;
    top: 0.4rem;
    right: 0.4rem;
    background: rgba(0,0,0,0.7);
    color: #fbbf24;
    font-size: 0.62rem;
    font-weight: 700;
    padding: 0.15rem 0.3rem;
    border-radius: 4px;
    backdrop-filter: blur(4px);
  }

  /* Card buttons, bottom-right: refresh artwork (only without a poster)
     then add to playlist. */
  .poster-actions {
    position: absolute;
    bottom: 0.35rem;
    right: 0.35rem;
    display: flex;
    gap: 0.3rem;
  }
  .refresh-art {
    background: rgba(0,0,0,0.65);
    border: none;
    border-radius: 50%;
    color: rgba(255,255,255,0.6);
    font-size: 0.85rem;
    width: 24px;
    height: 24px;
    display: flex;
    align-items: center;
    justify-content: center;
    cursor: pointer;
    opacity: 0;
    transition: opacity 0.15s, color 0.15s;
    line-height: 1;
    padding: 0;
  }
  .item:hover .refresh-art { opacity: 1; }
  .refresh-art:hover { color: #fff; }
  .refresh-art.spinning { animation: spin 0.8s linear infinite; opacity: 1; }
  @keyframes spin { to { transform: rotate(360deg); } }

  .edit-meta-btn {
    position: absolute;
    top: 0.35rem;
    right: 0.35rem;
    background: rgba(0,0,0,0.65);
    border: none;
    border-radius: 50%;
    color: rgba(255,255,255,0.75);
    font-size: 0.85rem;
    width: 26px;
    height: 26px;
    display: flex;
    align-items: center;
    justify-content: center;
    cursor: pointer;
    opacity: 0;
    transition: opacity 0.15s, color 0.15s;
    line-height: 1;
    padding: 0;
    z-index: 2;
  }
  .item:hover .edit-meta-btn { opacity: 1; }
  .edit-meta-btn:hover { color: var(--accent); }

  .add-playlist-btn {
    background: rgba(0,0,0,0.65);
    border: none;
    border-radius: 50%;
    color: rgba(255,255,255,0.6);
    font-size: 1rem;
    width: 24px;
    height: 24px;
    display: flex;
    align-items: center;
    justify-content: center;
    cursor: pointer;
    opacity: 0;
    transition: opacity 0.15s, color 0.15s;
    line-height: 1;
  }
  .item:hover .add-playlist-btn { opacity: 1; }
  .add-playlist-btn:hover { color: var(--accent); }
  /* The circle is see-through: only grey on a light tile. */
  :global([data-theme="light"]) :is(.edit-meta-btn, .add-playlist-btn):hover { background: rgba(0,0,0,0.85); }

  .item-foot { padding: 0.4rem 0.1rem 0; }
  .item-title {
    font-size: 0.75rem;
    font-weight: 500;
    color: var(--text-secondary);
    line-height: 1.3;
    display: -webkit-box;
    -webkit-line-clamp: 1;
    -webkit-box-orient: vertical;
    overflow: hidden;
  }
  .item-year { font-size: 0.68rem; color: var(--text-muted); }

  /* Skeleton */
  .skeleton-item { pointer-events: none; }
  .skeleton-poster {
    aspect-ratio: 2/3;
    border-radius: 8px;
    background: linear-gradient(90deg, var(--bg-elevated) 25%, var(--bg-hover) 50%, var(--bg-elevated) 75%);
    background-size: 200% 100%;
    animation: shimmer 1.4s infinite;
  }
  @keyframes shimmer { 0% { background-position: 200% 0; } 100% { background-position: -200% 0; } }

  .bucket-title {
    font-size: 0.95rem; font-weight: 600; color: var(--text-secondary);
    margin: 1.5rem 0 0.6rem; text-transform: uppercase; letter-spacing: 0.05em;
  }
  .bucket-title:first-child { margin-top: 0; }
  .bucket-grid { margin-bottom: 0.5rem; }

  .events-shelf { margin: 0 0 2rem; }
  .events-title {
    font-size: 0.95rem; font-weight: 600; color: var(--text-secondary);
    margin: 0 0 0.75rem; text-transform: uppercase; letter-spacing: 0.05em;
  }
  .events-row {
    display: grid;
    grid-template-columns: repeat(auto-fill, minmax(160px, 1fr));
    gap: 1rem;
  }
  .event-card { color: inherit; text-decoration: none; min-width: 0; }
  .event-thumb {
    aspect-ratio: 16 / 9; border-radius: 8px; overflow: hidden;
    background: var(--bg-elevated);
  }
  .event-thumb img { width: 100%; height: 100%; object-fit: cover; display: block; }
  .event-thumb-blank {
    width: 100%; height: 100%; display: flex; align-items: center;
    justify-content: center; color: var(--text-muted); font-size: 1.8rem; font-weight: 700;
    background: var(--poster-blank);
  }
  .event-name {
    padding: 0.45rem 0.1rem 0; font-size: 0.82rem; color: var(--text-primary);
    overflow: hidden; text-overflow: ellipsis; white-space: nowrap;
  }

  .mv-shelf { margin: 0 0 2rem; }
  .mv-shelf-title {
    font-size: 0.95rem; font-weight: 600; color: var(--text-secondary);
    margin: 0 0 0.75rem; text-transform: uppercase; letter-spacing: 0.05em;
  }
  .mv-row {
    display: grid;
    grid-template-columns: repeat(auto-fill, minmax(200px, 1fr));
    gap: 0.9rem;
  }
  .mv-card { color: inherit; text-decoration: none; min-width: 0; }
  .mv-thumb {
    position: relative; aspect-ratio: 16 / 9; border-radius: 6px;
    overflow: hidden; background: var(--bg-elevated);
  }
  .mv-thumb img { width: 100%; height: 100%; object-fit: cover; display: block; }
  .mv-thumb-blank {
    width: 100%; height: 100%; display: flex; align-items: center;
    justify-content: center; color: var(--text-muted); font-size: 1.5rem;
  }
  .mv-play {
    position: absolute; inset: 0; display: flex; align-items: center;
    justify-content: center; font-size: 2rem; color: white;
    background: rgba(0,0,0,0.4); opacity: 0; transition: opacity 0.15s;
  }
  .mv-card:hover .mv-play { opacity: 1; }
  .mv-meta { padding: 0.4rem 0.1rem 0; }
  .mv-title {
    font-size: 0.82rem; color: var(--text-primary);
    overflow: hidden; text-overflow: ellipsis; white-space: nowrap;
  }
  .mv-dur { font-size: 0.7rem; color: var(--text-muted); }

  .empty {
    display: flex; flex-direction: column; align-items: center;
    padding: 6rem 2rem; text-align: center; gap: 0.4rem;
  }
  .empty-icon { font-size: 2rem; color: var(--text-muted); margin-bottom: 0.75rem; }
  .empty-t { font-size: 0.9rem; font-weight: 600; color: var(--text-muted); }
  .empty-s { font-size: 0.78rem; color: var(--text-muted); margin-bottom: 1rem; }
  .clear-link {
    background: none; border: none; color: var(--accent-ink); font-size: 0.8rem; cursor: pointer;
    text-decoration: underline;
  }

  .scroll-sentinel { height: 1px; }

  /* Search results: the grid's tiles, shaped by what each result is. */
  .search-grid { transition: opacity 0.15s; }
  .search-grid.stale { opacity: 0.6; }
  .item.result-circle .poster { aspect-ratio: 1 / 1; border-radius: 50%; }
  .item.result-circle .item-foot { text-align: center; }
  .item.result-square .poster { aspect-ratio: 1 / 1; border-radius: 6px; }
  .item.result-photo .poster { aspect-ratio: 4 / 3; }
  .item.result-wide .poster { aspect-ratio: 16 / 9; }
  .search-more { margin: 1.25rem 0 0; text-align: center; font-size: 0.78rem; color: var(--text-muted); }

  /* Grid + A-Z rail. The rail sticks to the top of the scroll container
     while the grid scrolls past it, and shrinks its letters to fit a short
     window. */
  .grid-row { display: flex; align-items: flex-start; gap: 0.75rem; }
  .grid-col { flex: 1 1 auto; min-width: 0; }
  .load-earlier { display: flex; justify-content: center; margin: 0 0 1rem; }
  .az-rail {
    position: sticky; top: 1rem;
    order: 2;
    flex: 0 0 auto;
    display: flex; flex-direction: column;
    padding: 0.2rem 0;
    touch-action: none;
    user-select: none; -webkit-user-select: none;
  }
  .az-rail button {
    width: 1.6rem;
    height: clamp(0.8rem, calc((100vh - 10rem) / 27), 1.3rem);
    padding: 0;
    border: none; border-radius: 4px; background: none;
    font-size: 0.66rem; font-weight: 700; line-height: 1;
    color: var(--text-secondary);
    cursor: pointer;
    transition: background 0.1s, color 0.1s;
  }
  .az-rail button:hover:not(:disabled),
  .az-rail button.scrub { background: var(--accent-bg); color: var(--accent-text); }
  .az-rail button:focus-visible { outline: 2px solid var(--accent); outline-offset: -2px; }
  .az-rail button:disabled { color: var(--text-muted); opacity: 0.35; cursor: default; }
  .az-bubble {
    position: fixed; top: 50%; left: 50%; transform: translate(-50%, -50%);
    z-index: 960; pointer-events: none;
    width: 4.5rem; height: 4.5rem;
    display: flex; align-items: center; justify-content: center;
    background: var(--bg-elevated); border: 1px solid var(--border-strong);
    border-radius: 16px; box-shadow: 0 12px 32px var(--shadow);
    font-size: 2rem; font-weight: 800; color: var(--text-primary);
  }
  .loading-more {
    text-align: center;
    padding: 1.5rem 0;
    font-size: 0.8rem;
    color: var(--text-muted);
  }

  /* ── Mobile ────────────────────────────────────────────────────────────── */
  @media (max-width: 768px) {
    .page { padding: 1.25rem 1rem 5rem; }

    .lib-head {
      flex-direction: column;
      gap: 1rem;
    }
    .head-actions { flex-wrap: wrap; }

    .controls { gap: 0.65rem; }
    .search-box { flex: 1 1 100%; }
    .sort-row { flex-wrap: wrap; gap: 4px; }
    /* Above the bottom tab bar. */
    .select-bar { bottom: 72px; max-width: calc(100% - 1.5rem); }

    .grid {
      grid-template-columns: repeat(auto-fill, minmax(100px, 1fr));
      gap: 0.65rem;
    }
    /* A narrow rail tight against the edge; above the bottom tab bar. */
    .grid-row { gap: 0.3rem; }
    .az-rail { top: 0.5rem; margin-right: -0.6rem; }
    .az-rail button {
      width: 1.35rem;
      height: clamp(0.75rem, calc((100vh - 12rem) / 27), 1.2rem);
      font-size: 0.6rem;
    }

    .poster-blank span { font-size: 1.8rem; }
    .item-title { font-size: 0.68rem; }
    .item-year { font-size: 0.6rem; }
  }
</style>
