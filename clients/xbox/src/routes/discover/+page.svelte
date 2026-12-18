<script lang="ts">
  // TMDB-discover search + in-app request submit. Same shape as the
  // Android TV DiscoverFragment: type-aware results from the server's
  // /discover/search endpoint (which proxies TMDB and annotates each
  // row with library + active-request state), with a Request button
  // on rows the user doesn't already have. Submitting a request
  // routes through /api/v1/requests; the admin then wires it to the
  // configured Sonarr / Radarr.
  //
  // Locally, the "Already in library" rows route through the normal
  // /item/[id] detail flow, since the user has them already.

  import { onMount, tick } from 'svelte';
  import { goto } from '$app/navigation';
  import { endpoints, type DiscoverItem, Unauthorized } from '#lib/api/index.ts';
  import OnScreenKeyboard from '#lib/components/OnScreenKeyboard.svelte';
  import { focusable } from '#lib/focus/focusable.ts';
  import { focusManager } from '#lib/focus/manager.ts';
  import { focusFirstOf, restoreGuard } from '#lib/focus/memory.ts';
  import Spinner from '#lib/components/Spinner.svelte';
  import TopNav from '#lib/components/TopNav.svelte';
  import { i18n, t, type MessageKey } from '#lib/i18n/index.svelte.ts';
  import { formatDecimal } from '#lib/i18n/format.ts';
  import { resultTypeLabel } from '#lib/librarySearch.ts';
  import { pushTo } from '#lib/nav.ts';

  let query = $state('');
  let results = $state<DiscoverItem[]>([]);
  let loading = $state(false);
  let error = $state('');
  // Local cache of (tmdb_id → "pending" | "approved" | etc.) so a
  // just-submitted request flips its row chip without a re-search.
  // Keyed on tmdb_id because the same TMDB title can come back from
  // a re-search with a different active_request_id.
  let requested = $state<Record<number, string>>({});
  let submitting = $state<number | null>(null);

  let searchTimer: ReturnType<typeof setTimeout> | null = null;
  // Bumped per search: only the newest answer lands. A slow 'The' coming
  // back after 'The M' overwrote its results, and its finally cleared
  // loading while 'The M' was still out.
  let searchSeq = 0;

  onMount(() => {
    // Open on the keyboard, as Search does. With nothing focused the first
    // press went to the top nav (Down landed on it, OK left the page).
    const guard = restoreGuard();
    void tick().then(() => focusFirstOf('.osk [data-focusable]', guard));
    const pop = focusManager.pushBack(() => {
      goto('#/hub');
      return true;
    });
    return () => {
      pop();
      if (searchTimer) clearTimeout(searchTimer);
      searchSeq++;
    };
  });

  function onQueryChange(v: string) {
    query = v;
    error = '';
    if (searchTimer) clearTimeout(searchTimer);
    if (v.trim().length < 2) {
      searchSeq++; // an answer still out for a longer query is stale
      results = [];
      loading = false;
      return;
    }
    // Debounce — the on-screen keyboard fires onchange per character;
    // a 250 ms gate keeps the discover endpoint from getting hit
    // every keystroke.
    searchTimer = setTimeout(() => void runSearch(), 250);
  }

  async function runSearch() {
    const seq = ++searchSeq;
    loading = true;
    try {
      const fresh = await endpoints.discover.search(query.trim(), 18);
      if (seq !== searchSeq) return;
      results = fresh;
    } catch (e) {
      if (seq !== searchSeq) return;
      if (e instanceof Unauthorized) goto('#/login');
      else error = (e as Error).message ?? t('discover.searchFailed');
      results = [];
    } finally {
      if (seq === searchSeq) loading = false;
    }
  }

  async function submitRequest(item: DiscoverItem) {
    if (item.type !== 'movie' && item.type !== 'show') return;
    submitting = item.tmdb_id;
    try {
      const created = await endpoints.discover.createRequest(item.type, item.tmdb_id);
      requested = { ...requested, [item.tmdb_id]: created.status };
    } catch (e) {
      error = (e as Error).message ?? t('discover.requestFailed');
    } finally {
      submitting = null;
    }
  }

  function rowStatus(item: DiscoverItem): string | null {
    if (item.in_library) return 'in library';
    const local = requested[item.tmdb_id];
    if (local) return local;
    if (item.has_active_request) return item.active_request_status ?? 'requested';
    return null;
  }

  // A row's status (rowStatus: the server's request status, or the two
  // above) in the app's language. Its CSS class keeps the status itself. A
  // status this build doesn't know shows as the server sends it.
  const STATUS_LABELS: Readonly<Record<string, MessageKey>> = {
    'in library': 'discover.statusInLibrary',
    requested: 'discover.statusRequested',
    pending: 'discover.statusPending',
    approved: 'discover.statusApproved',
    declined: 'discover.statusDeclined',
    downloading: 'discover.statusDownloading',
    available: 'discover.statusAvailable',
    failed: 'discover.statusFailed',
  };
  function statusLabel(status: string): string {
    const key = Object.prototype.hasOwnProperty.call(STATUS_LABELS, status) ? STATUS_LABELS[status] : undefined;
    return key ? t(key) : status;
  }
</script>

<div class="page">
  <TopNav />
  <h1>{$i18n('nav.discover')}</h1>

  <div class="search-row">
    <OnScreenKeyboard value={query} onchange={onQueryChange} />
  </div>

  {#if error}
    <p class="error">{error}</p>
  {/if}

  {#if loading}
    <Spinner />
  {:else if results.length === 0 && query.trim().length >= 2}
    <p class="empty">{$i18n('discover.noResults')}</p>
  {:else if results.length === 0}
    <p class="empty">{$i18n('discover.hint')}</p>
  {:else}
    <div class="grid">
      {#each results as r, i (`${r.type}-${r.tmdb_id}`)}
        {@const status = rowStatus(r)}
        <div class="card">
          {#if r.poster_url}
            <img src={r.poster_url} alt="" class="poster" />
          {:else}
            <div class="poster placeholder"></div>
          {/if}
          <div class="card-body">
            <div class="card-title">
              {r.title}{#if r.year}{' · '}{r.year}{/if}
            </div>
            <div class="card-meta">
              <span class="type-tag">{resultTypeLabel(r.type)}</span>
              {#if r.rating}<span>★ {formatDecimal(r.rating, 1)}</span>{/if}
              {#if status}<span class="status status-{status}">{statusLabel(status)}</span>{/if}
            </div>
            {#if r.overview}
              <p class="overview">{r.overview}</p>
            {/if}
            <div class="card-actions">
              {#if r.in_library && r.library_item_id}
                <button
                  use:focusable={{ autofocus: i === 0 }}
                  class="btn-primary"
                  onclick={() => pushTo(`#/item/${r.library_item_id}`)}
                >
                  {$i18n('browse.open')}
                </button>
              {:else if status}
                <button
                  use:focusable={{ autofocus: i === 0 }}
                  class="btn-secondary"
                  disabled
                >
                  {status === 'pending' ? $i18n('discover.requested') : statusLabel(status)}
                </button>
              {:else}
                <button
                  use:focusable={{ autofocus: i === 0 }}
                  class="btn-primary"
                  disabled={submitting === r.tmdb_id}
                  onclick={() => submitRequest(r)}
                >
                  {submitting === r.tmdb_id ? $i18n('discover.requesting') : $i18n('discover.request')}
                </button>
              {/if}
            </div>
          </div>
        </div>
      {/each}
    </div>
  {/if}
</div>

<style>
  .page {
    padding: 0 var(--page-pad);
  }
  h1 {
    font-size: var(--font-2xl);
    margin: 24px 0 32px;
  }

  .search-row { margin-bottom: 24px; }
  .error { color: #fca5a5; }
  .empty { color: var(--text-secondary); }

  .grid {
    display: grid;
    grid-template-columns: repeat(2, 1fr);
    gap: 24px;
  }
  .card {
    display: flex;
    background: rgba(255, 255, 255, 0.03);
    border-radius: 8px;
    padding: 20px;
  }
  .poster {
    width: 160px;
    height: 240px;
    object-fit: cover;
    border-radius: 6px;
    background: rgba(255, 255, 255, 0.05);
  }
  .poster.placeholder { display: block; }
  /* Spacing by margins, not flexbox gap (Chrome 84): webOS 6 runs
     Chromium 79. */
  .poster { margin-right: 20px; flex: 0 0 auto; }
  .card-body > * + * { margin-top: 8px; }
  .card-meta > * + * { margin-left: 16px; }
  .card-body {
    flex: 1;
    display: flex;
    flex-direction: column;
    min-width: 0;
  }
  .card-title {
    font-size: var(--font-md);
    font-weight: 600;
  }
  .card-meta {
    display: flex;
    font-size: var(--font-sm);
    color: var(--text-secondary);
  }
  .type-tag {
    text-transform: uppercase;
    letter-spacing: 0.1em;
    color: var(--accent);
  }
  .status {
    text-transform: uppercase;
    letter-spacing: 0.05em;
    font-size: var(--font-xs, 14px);
  }
  .status-pending { color: #fbbf24; }
  .status-approved, .status-downloading { color: #60a5fa; }
  .status-available { color: #34d399; }
  .status-declined, .status-failed { color: #f87171; }
  .overview {
    margin: 0;
    font-size: var(--font-sm);
    color: var(--text-secondary);
    display: -webkit-box;
    -webkit-line-clamp: 3;
    line-clamp: 3;
    -webkit-box-orient: vertical;
    overflow: hidden;
  }
  .card-actions { margin-top: auto; }
  .card-actions button {
    padding: 10px 24px;
    font-size: var(--font-sm);
    border-radius: 6px;
    cursor: pointer;
    background: var(--bg-secondary, #1f1f24);
    border: 2px solid transparent;
    color: var(--text-primary);
    font-family: inherit;
  }
  .card-actions button:focus {
    border-color: var(--accent);
    outline: none;
  }
  .card-actions .btn-primary:focus {
    background: var(--accent);
    color: white;
  }
  .card-actions button[disabled] {
    opacity: 0.6;
    cursor: not-allowed;
  }
</style>
