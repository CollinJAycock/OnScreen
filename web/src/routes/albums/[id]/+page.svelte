<script lang="ts">
  import { onMount } from 'svelte';
  import { goto } from '$app/navigation';
  import { page } from '#lib/stores/page.svelte.ts';
  import { itemApi, assetUrl, type ItemDetail, type ItemFile, type ChildItem } from '#lib/api.ts';
  import { audio, currentTrack, type AudioTrack } from '#lib/stores/audio.ts';
  import LongText from '#lib/components/LongText.svelte';
  import MusicMetadataTools from '#lib/components/MusicMetadataTools.svelte';
  import TrackInfo from '#lib/components/TrackInfo.svelte';
  import LinkedFrom from '#lib/components/LinkedFrom.svelte';
  import OutpostPin from '#lib/components/OutpostPin.svelte';
  import { replayGainFromFile } from '#lib/replaygain.ts';
  import { albumTrackOrder, discGroups } from '#lib/albumDiscs.ts';
  import { startInstantMix } from '#lib/instantMix.ts';
  import { toast } from '#lib/stores/toast.ts';
  import { t, i18n, type MessageKey, type Translator } from '#lib/i18n/index.svelte.ts';

  let album: ItemDetail | null = null;
  // Keyed by album so navigating to another album retries its own disc.
  let discFailedFor: string | null = null;
  $: discFailed = !!album && discFailedFor === album.id;
  let tracks: ChildItem[] = [];
  let trackDetails: Map<string, ItemDetail> = new Map(); // trackId -> full detail
  let artist: { id: string; title: string } | null = null;
  let loading = true;
  let error = '';
  let infoTrack: ItemDetail | null = null;
  let isAdmin = false;

  $: id = $page.params.id!;
  $: nowPlayingId = $currentTrack?.id ?? null;
  $: discs = discGroups(tracks);

  onMount(async () => {
    const raw = localStorage.getItem('onscreen_user');
    if (!raw) { goto('/login'); return; }
    try { isAdmin = !!JSON.parse(raw)?.is_admin; } catch { /* keep false */ }
    await load();
  });

  $: if (id && album && id !== album.id) {
    load();
  }

  async function load() {
    loading = true;
    error = '';
    try {
      const detail = await itemApi.get(id);
      if (detail.type !== 'album') {
        if (detail.type === 'artist') {
          goto(`/artists/${detail.id}`, { replace: true });
          return;
        }
        goto(`/libraries/${detail.library_id}`, { replace: true });
        return;
      }
      album = detail;

      // Parent (artist) — best-effort, used for the breadcrumb only.
      artist = null;
      if (detail.parent_id) {
        try {
          const a = await itemApi.get(detail.parent_id);
          artist = { id: a.id, title: a.title };
        } catch {
          // Non-fatal: orphan album just won't show artist breadcrumb.
        }
      }

      const list = await itemApi.children(id);
      // Disc, then track: every disc restarts at track 1.
      tracks = albumTrackOrder(list.items);

      // Resolve full detail for every track in parallel. Tracks need a file to
      // stream; without one the play button is disabled. We keep the full
      // ItemDetail so the info panel can show audiophile/MusicBrainz fields.
      const map = new Map<string, ItemDetail>();
      await Promise.all(tracks.map(async (t) => {
        try {
          const td = await itemApi.get(t.id);
          if (td.files.length > 0) map.set(t.id, td);
        } catch {
          // Track with no file — disabled in the UI.
        }
      }));
      trackDetails = map;
    } catch (e: unknown) {
      error = e instanceof Error ? e.message : t('albums.loadFailed');
    } finally {
      loading = false;
    }
  }

  function buildQueue(startIdx: number): { queue: AudioTrack[]; index: number } {
    const queue: AudioTrack[] = [];
    let index = 0;
    for (let i = 0; i < tracks.length; i++) {
      const t = tracks[i];
      const td = trackDetails.get(t.id);
      const fileId = td?.files[0]?.id;
      if (!fileId) continue;
      if (i === startIdx) index = queue.length;
      queue.push({
        id: t.id,
        fileId,
        title: t.title,
        durationMS: t.duration_ms,
        index: t.index,
        album: album?.title,
        albumId: album?.id,
        artist: artist?.title,
        artistId: artist?.id,
        posterPath: album?.poster_path,
        posterVersion: album?.updated_at,
        // Tags ride along so the browser player knows each track's
        // ReplayGain before it starts (no per-track lookup).
        replayGain: replayGainFromFile(td?.files[0])
      });
    }
    return { queue, index };
  }

  function playTrack(idx: number) {
    const t = tracks[idx];
    if (!trackDetails.has(t.id)) return;
    const { queue, index } = buildQueue(idx);
    audio.play(queue, index);
  }

  function playAlbum() {
    const firstPlayable = tracks.findIndex((t) => trackDetails.has(t.id));
    if (firstPlayable >= 0) playTrack(firstPlayable);
  }

  let mixing = false;
  async function instantMix() {
    if (!album || mixing) return;
    mixing = true;
    try {
      if ((await startInstantMix(album.id)) === 0) toast.info(t('albums.mixNothing'));
    } catch (e) {
      toast.error(e instanceof Error ? e.message : t('albums.mixFailed'));
    } finally {
      mixing = false;
    }
  }

  function qualityBadge(file?: ItemFile): { labelKey: MessageKey; titleKey: MessageKey; cls: string } | null {
    if (!file) return null;
    if (!file.lossless) return null;
    const hiRes = (file.bit_depth ?? 0) > 16 || (file.sample_rate ?? 0) > 48000;
    return hiRes
      ? { labelKey: 'albums.hiRes', titleKey: 'albums.hiResAudio', cls: 'hires' }
      : { labelKey: 'albums.lossless', titleKey: 'albums.losslessAudio', cls: 'lossless' };
  }

  function formatDuration(ms?: number): string {
    if (!ms) return '';
    const s = Math.round(ms / 1000);
    const m = Math.floor(s / 60);
    return `${m}:${String(s % 60).padStart(2, '0')}`;
  }

  function totalDuration(tx: Translator): string {
    const total = tracks.reduce((sum, t) => sum + (t.duration_ms ?? 0), 0);
    if (!total) return '';
    const min = Math.floor(total / 60000);
    if (min < 60) return tx('albums.durMin', { min });
    return tx('albums.durHoursMin', { hours: Math.floor(min / 60), min: min % 60 });
  }
</script>

<svelte:head><title>{album?.title ? $i18n('albums.pageTitle', { title: album.title }) : $i18n('albums.pageTitleDefault')}</title></svelte:head>

<div class="page">
  {#if loading}
    <p class="loading">{$i18n('browse.loading')}</p>
  {:else if error}
    <p class="err">{error}</p>
  {:else if album}
    <nav class="crumb">
      <a href="/">{$i18n('albums.crumbLibraries')}</a>
      <span>/</span>
      <a href="/libraries/{album.library_id}">{$i18n('albums.crumbMusic')}</a>
      {#if artist}
        <span>/</span>
        <a href="/artists/{artist.id}">{artist.title}</a>
      {/if}
      <span>/</span>
      <span>{album.title}</span>
    </nav>

    <header class="hero">
      <div class="hero-art" class:with-disc={!!album.disc_art_path && !discFailed}>
        <!-- Disc art (fanart.tv cdart or the folder's cdart.png) peeks out
             from behind the cover. Full size: a resize re-encodes as JPEG
             and would square off the transparent disc. -->
        {#if album.disc_art_path && !discFailed}
          <img class="hero-disc" aria-hidden="true" alt=""
               src={assetUrl(`/artwork/${encodeURI(album.disc_art_path)}?v=${album.updated_at}`)}
               on:error={() => (discFailedFor = album?.id ?? null)} />
        {/if}
        {#if album.poster_path}
          <img class="hero-poster"
               src={assetUrl(`/artwork/${encodeURI(album.poster_path)}?v=${album.updated_at}&w=400`)}
               alt={album.title} />
        {:else}
          <div class="hero-poster placeholder">♪</div>
        {/if}
      </div>
      <div class="hero-meta">
        <div class="kind">{$i18n('albums.kind')}</div>
        <h1>{album.title}</h1>
        {#if artist}
          {@const ar = artist}
          <div class="byline">{#each $i18n.rich('albums.byArtist', { artist: ar.title }) as seg}{#if seg.param}<a href="/artists/{ar.id}">{seg.text}</a>{:else}{seg.text}{/if}{/each}</div>
        {/if}
        <div class="counts">
          {#if album.year}{album.year} · {/if}
          {$i18n.n('albums.tracks', tracks.length)}
          {#if totalDuration($i18n)} · {totalDuration($i18n)}{/if}
        </div>
        <div class="actions">
          <button class="btn-play" on:click={playAlbum} disabled={trackDetails.size === 0}>
            <span class="ico">▶</span> {$i18n('browse.play')}
          </button>
          <button class="btn-mix" on:click={instantMix} disabled={mixing || trackDetails.size === 0}
                  title={$i18n('albums.mixTitle')}>
            {mixing ? $i18n('albums.mixing') : $i18n('albums.instantMix')}
          </button>
          <OutpostPin kind="item" id={album.id} />
          {#if isAdmin && !album.linked_from}
            <MusicMetadataTools item={album} onchange={(fresh) => (album = fresh)} />
          {/if}
        </div>
        {#if album.linked_from}<div class="from"><LinkedFrom info={album.linked_from} /></div>{/if}
        {#if album.summary}<LongText text={album.summary} />{/if}
      </div>
    </header>

    {#if tracks.length === 0}
      <p class="empty">{$i18n('albums.noTracks')}</p>
    {:else}
      {#each discs as d (d.disc)}
        {#if discs.length > 1}
          <h2 class="disc">{$i18n('albums.disc', { number: String(d.disc) })}</h2>
        {/if}
        <ol class="tracks">
          {#each d.tracks as t, j (t.id)}
            {@const i = d.start + j}
            {@const detail = trackDetails.get(t.id)}
            {@const playable = !!detail}
            {@const playing = nowPlayingId === t.id}
            {@const badge = qualityBadge(detail?.files[0])}
            <li class="row" class:playing class:disabled={!playable}>
              <button class="num" on:click={() => playTrack(i)} disabled={!playable}
                      title={playable ? $i18n('albums.playTitle', { title: t.title }) : $i18n('albums.noFile')}>
                {#if playing}
                  <span class="eq" aria-hidden="true">♫</span>
                {:else}
                  <span class="num-text">{t.index ?? i + 1}</span>
                  <span class="num-play" aria-hidden="true">▶</span>
                {/if}
              </button>
              <div class="title">{t.title}</div>
              {#if badge}
                <span class="badge {badge.cls}" title={$i18n(badge.titleKey)}>{$i18n(badge.labelKey)}</span>
              {:else}
                <span class="badge-spacer"></span>
              {/if}
              <div class="dur">{formatDuration(t.duration_ms)}</div>
              <button class="info" on:click={() => detail && (infoTrack = detail)}
                      disabled={!detail} title={$i18n('albums.fileDetails')} aria-label={$i18n('albums.fileDetails')}>
                ⓘ
              </button>
            </li>
          {/each}
        </ol>
      {/each}
    {/if}
  {/if}
</div>

{#if infoTrack}
  <TrackInfo track={infoTrack} {album} on:close={() => infoTrack = null} />
{/if}

<style>
  .page { padding: 2.5rem 2.5rem 5rem; max-width: 1200px; margin: 0 auto; }

  .crumb {
    display: flex; align-items: center; gap: 0.4rem;
    font-size: 0.75rem; color: var(--text-muted); margin-bottom: 1.5rem;
    flex-wrap: wrap;
  }
  .crumb a { color: var(--text-muted); text-decoration: none; }
  .crumb a:hover { color: var(--text-secondary); }

  .hero { display: flex; gap: 2rem; margin-bottom: 2.5rem; align-items: flex-start; }
  .hero-poster {
    display: block; width: 220px; height: 220px; object-fit: cover; border-radius: 8px;
    background: var(--bg-elevated); box-shadow: 0 8px 24px rgba(0,0,0,0.4);
  }
  .hero-poster.placeholder {
    display: flex; align-items: center; justify-content: center;
    font-size: 5rem; color: var(--text-muted);
  }
  .hero-art { position: relative; flex-shrink: 0; }
  .hero-art.with-disc { padding-right: 70px; }
  .hero-art .hero-poster { position: relative; z-index: 1; }
  .hero-disc {
    position: absolute; top: 10px; left: 80px; z-index: 0;
    width: 200px; height: 200px; object-fit: contain;
  }
  /* At the foot of the cover, or beside it from the top if there is more. */
  .hero-meta {
    flex: 1; min-width: 0; min-height: 220px;
    display: flex; flex-direction: column; justify-content: flex-end;
  }
  .kind { text-transform: uppercase; font-size: 0.7rem; letter-spacing: 0.1em; color: var(--accent-ink); margin-bottom: 0.5rem; }
  .hero-meta h1 { font-size: 2.5rem; margin: 0 0 0.4rem; line-height: 1.1; }
  .byline { color: var(--text-secondary); margin-bottom: 0.4rem; }
  .byline a { color: var(--text-secondary); text-decoration: none; }
  .byline a:hover { color: var(--accent-ink); }
  .counts { color: var(--text-muted); font-size: 0.85rem; margin-bottom: 1rem; }

  .from { margin-bottom: 1rem; }
  .actions { display: flex; flex-wrap: wrap; align-items: center; gap: 0.5rem; margin-bottom: 1rem; }
  .btn-play {
    display: inline-flex; align-items: center; gap: 0.5rem;
    background: var(--accent); color: white; border: 0; padding: 0.6rem 1.4rem;
    border-radius: 999px; font-size: 0.9rem; font-weight: 600; cursor: pointer;
  }
  .btn-play:disabled { opacity: 0.5; cursor: not-allowed; }
  .btn-play:hover:not(:disabled) { filter: brightness(1.1); }
  :global([data-theme="light"]) .btn-play:hover:not(:disabled) { filter: none; background: var(--accent-hover); }
  .btn-play .ico { font-size: 0.7rem; }
  .btn-mix {
    background: transparent; color: var(--text-secondary);
    border: 1px solid var(--border, rgba(255,255,255,0.2)); padding: 0.55rem 1.2rem;
    border-radius: 999px; font-size: 0.9rem; cursor: pointer;
  }
  .btn-mix:hover:not(:disabled) { border-color: var(--accent); color: var(--accent-ink); }
  .btn-mix:disabled { opacity: 0.5; cursor: not-allowed; }

  .tracks { list-style: none; padding: 0; margin: 0;
            border-top: 1px solid var(--border, rgba(255,255,255,0.08)); }
  .disc {
    margin: 2rem 0 0.5rem; font-size: 0.75rem; font-weight: 600;
    text-transform: uppercase; letter-spacing: 0.1em; color: var(--text-muted);
  }
  .disc:first-of-type { margin-top: 0; }
  .row {
    display: grid; grid-template-columns: 3rem 1fr auto auto 2.5rem;
    gap: 0.75rem; align-items: center;
    padding: 0.5rem 0.75rem;
    border-bottom: 1px solid var(--border, rgba(255,255,255,0.06));
    font-size: 0.95rem;
  }
  .badge {
    display: inline-block; padding: 0.1rem 0.45rem; border-radius: 999px;
    font-size: 0.6rem; font-weight: 700; letter-spacing: 0.05em; text-transform: uppercase;
    line-height: 1.4;
  }
  .badge.hires { background: linear-gradient(135deg, #d4af37, #b8941f); color: #1a1a1a; }
  .badge.lossless { background: var(--accent, #4a9eff); color: white; }
  .badge-spacer { width: 0; }
  .info {
    background: transparent; border: 0; color: var(--text-muted);
    cursor: pointer; padding: 0.3rem; font-size: 1rem; line-height: 1;
    border-radius: 4px; opacity: 0;
  }
  .row:hover .info { opacity: 1; }
  .info:hover:not(:disabled) { color: var(--accent-ink); background: var(--bg-hover); }
  .info:disabled { cursor: not-allowed; }
  .row:hover:not(.disabled) { background: var(--bg-hover); }
  .row.playing { color: var(--accent-ink); }
  .row.disabled { opacity: 0.4; }

  .num {
    width: 2.5rem; height: 2.5rem; display: inline-flex; align-items: center; justify-content: center;
    background: transparent; border: 0; color: inherit; cursor: pointer;
    border-radius: 4px;
  }
  .num:disabled { cursor: not-allowed; }
  .num-text { color: var(--text-muted); }
  .num-play { display: none; color: var(--accent-ink); }
  .row:hover .num-text { display: none; }
  .row:hover .num-play { display: inline; }
  .row.disabled:hover .num-text { display: inline; }
  .row.disabled:hover .num-play { display: none; }
  .eq { color: var(--accent-ink); }

  .title { overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
  .dur { color: var(--text-muted); font-variant-numeric: tabular-nums; font-size: 0.85rem; }

  .empty, .loading, .err { color: var(--text-muted); padding: 2rem 0; }
  .err { color: var(--error); }

  @media (max-width: 600px) {
    .page { padding: 1.5rem 1rem 6rem; }
    .hero { flex-direction: column; align-items: flex-start; gap: 1rem; }
    .hero-poster { width: 160px; height: 160px; }
    .hero-art.with-disc { padding-right: 50px; }
    .hero-disc { top: 8px; left: 60px; width: 144px; height: 144px; }
    .hero-meta { min-height: 0; }
    .hero-meta h1 { font-size: 1.6rem; }
  }
</style>
