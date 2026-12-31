<script lang="ts">
  import { onMount, onDestroy, tick } from 'svelte';
  import { goto } from '$app/navigation';
  import { page } from '#lib/stores/page.svelte.ts';
  import Hls from 'hls.js';
  import { hlsWorkerUrl } from '#lib/hlsWorker.ts';
  import { liveTvApi, type LiveTVChannel, type LiveTVNowNext } from '#lib/api.ts';
  import { hlsProof } from '#lib/serverProof.ts';
  import { t, i18n } from '#lib/i18n/index.svelte.ts';

  $: id = $page.params.id!;

  let channels: LiveTVChannel[] = [];
  let channel: LiveTVChannel | null = null;
  let nowNext: LiveTVNowNext[] = [];
  let videoEl: HTMLVideoElement;
  let hls: Hls | null = null;
  let error = '';
  let loading = true;
  let ready = false;

  onMount(async () => {
    if (!localStorage.getItem('onscreen_user')) { goto('/login'); return; }
    ready = true;
    await load();
  });

  onDestroy(() => {
    if (hls) { hls.destroy(); hls = null; }
  });

  // The channel whose stream is up (or being attached). load() sets it with
  // `channels`, so the first load attaches once, not here a second time.
  let shownId = '';

  $: if (id && ready && channels.length > 0 && id !== shownId) {
    // Re-attach when navigating between channels (e.g. P key).
    shownId = id;
    void switchChannel(id);
  }

  // Fatal errors hls.js may recover from (startLoad / recoverMediaError) in a
  // row, per stream. A buffered fragment refills the budget, so a transient
  // segment 404 or decoder hiccup is still ridden out; a channel that never
  // plays (tuner busy, a dead source, a 403) ends at an error instead of
  // looping behind a black player.
  const MAX_FATAL_RECOVERIES = 5;

  async function load() {
    loading = true; error = '';
    try {
      const [chRes, nnRes] = await Promise.all([
        liveTvApi.channels(),
        liveTvApi.nowNext(),
      ]);
      channels = chRes.items;
      const found = channels.find(c => c.id === id);
      if (!found) { error = t('tvChannel.notFound'); return; }
      channel = found;
      shownId = id;
      nowNext = nnRes.items.filter(e => e.channel_id === id);
    } catch (e: unknown) {
      error = e instanceof Error ? e.message : t('tvChannel.loadFailed');
    } finally {
      loading = false;
    }
    // Wait for the {#if !loading} block to render so videoEl is bound,
    // THEN attach the stream. Without the tick, attachStream runs while
    // <video> is still off-DOM and silently bails.
    await tick();
    if (channel) await attachStream(id);
  }

  async function switchChannel(channelId: string) {
    const found = channels.find(c => c.id === channelId);
    if (!found) return;
    channel = found;
    nowNext = nowNext.filter(e => e.channel_id === channelId); // best-effort; reload below refreshes
    await tick();
    await attachStream(channelId);
    try {
      const nnRes = await liveTvApi.nowNext();
      nowNext = nnRes.items.filter(e => e.channel_id === channelId);
    } catch {}
  }

  async function attachStream(channelId: string) {
    if (!videoEl) {
      // Defensive: should never happen now that callers tick() first.
      console.warn('attachStream: videoEl not bound yet');
      return;
    }
    if (hls) { hls.destroy(); hls = null; }
    error = '';

    const url = liveTvApi.streamUrl(channelId);
    // RTMP "go live" broadcasts are a clean encoder feed (OBS/ffmpeg), so we
    // sit close to the live edge for low latency. OTA/IPTV tuner channels keep
    // a larger buffer to ride out signal/decoder bursts that would otherwise
    // underrun a tight buffer. With 2s segments: broadcast ≈ 4s behind edge,
    // tuner ≈ 8s.
    const isBroadcast = channel?.tuner_type === 'rtmp';
    if (Hls.isSupported()) {
      hls = new Hls({
        // Transmux in a Web Worker, off the UI thread (#lib/hlsWorker).
        workerPath: hlsWorkerUrl,
        ...hlsProof(),
        liveDurationInfinity: true,
        lowLatencyMode: false,
        liveSyncDurationCount: isBroadcast ? 2 : 4,
        liveMaxLatencyDurationCount: isBroadcast ? 5 : 10,
        // When latency drifts past the sync target, catch up by playing
        // slightly faster instead of a visible seek/skip.
        maxLiveSyncPlaybackRate: 1.5,
        // Aggressively recover from transient errors instead of giving up
        // on the first stall — broadcast TV via TS+ffmpeg has occasional
        // bursts the decoder hates, and there's no point bailing on the
        // session for one bad segment.
        nudgeOffset: 0.2,
        nudgeMaxRetry: 10,
        manifestLoadingMaxRetry: 4,
        levelLoadingMaxRetry: 4,
        fragLoadingMaxRetry: 4,
      });
      const instance = hls;
      let recoveries = 0;
      instance.loadSource(url);
      instance.attachMedia(videoEl);
      instance.on(Hls.Events.FRAG_BUFFERED, () => { recoveries = 0; });
      instance.on(Hls.Events.ERROR, (_event, data) => {
        // Auto-recover from media errors (decoder confusion) and network
        // errors (transient segment 404s while ffmpeg rotates files) —
        // bounded (MAX_FATAL_RECOVERIES).
        if (!data.fatal) return;
        const recoverable = data.type === Hls.ErrorTypes.NETWORK_ERROR || data.type === Hls.ErrorTypes.MEDIA_ERROR;
        if (recoverable && recoveries < MAX_FATAL_RECOVERIES) {
          recoveries++;
          if (data.type === Hls.ErrorTypes.NETWORK_ERROR) instance.startLoad();
          else instance.recoverMediaError();
          return;
        }
        error = data.details || t('tvChannel.streamError');
        instance.destroy();
        if (hls === instance) hls = null;
      });
    } else if (videoEl.canPlayType('application/vnd.apple.mpegurl')) {
      // Safari: native HLS.
      videoEl.src = url;
    } else {
      error = t('tvChannel.noHls');
    }
  }

  function prevChannel() {
    if (!channel) return;
    const i = channels.findIndex(c => c.id === channel!.id);
    if (i > 0) goto(`/tv/${channels[i - 1].id}`);
  }
  function nextChannel() {
    if (!channel) return;
    const i = channels.findIndex(c => c.id === channel!.id);
    if (i >= 0 && i < channels.length - 1) goto(`/tv/${channels[i + 1].id}`);
  }

  function fmtTime(iso?: string): string {
    if (!iso) return '';
    return new Date(iso).toLocaleTimeString([], { hour: 'numeric', minute: '2-digit' });
  }
  function progressPct(start?: string, end?: string): number {
    if (!start || !end) return 0;
    const s = new Date(start).getTime(), e = new Date(end).getTime(), now = Date.now();
    if (now <= s || e <= s) return 0;
    if (now >= e) return 100;
    return Math.round(((now - s) / (e - s)) * 100);
  }

  function onKey(e: KeyboardEvent) {
    if (e.target instanceof HTMLInputElement) return;
    if (e.key === 'p' || e.key === 'P') { prevChannel(); }
    if (e.key === 'n' || e.key === 'N') { nextChannel(); }
  }
</script>

<svelte:head><title>{channel ? $i18n('tvChannel.pageTitle', { name: channel.name }) : $i18n('liveTv.pageTitle')}</title></svelte:head>
<svelte:window on:keydown={onKey} />

{#if ready}
<div class="page">
  {#if error}
    <div class="banner-error">{error}</div>
  {/if}

  {#if loading}
    <div class="loading">{$i18n('tvChannel.loading')}</div>
  {:else if channel}
    <div class="player-wrap">
      <video bind:this={videoEl} controls autoplay muted playsinline></video>
    </div>

    <div class="info-bar">
      <div class="ident">
        {#if channel.logo_url}<img referrerpolicy="no-referrer" class="logo" src={channel.logo_url} alt="" />{/if}
        <div class="ident-text">
          <div class="number">{channel.number}</div>
          <div class="name">{channel.name}</div>
        </div>
      </div>
      <div class="program-block">
        {#if nowNext[0]}
          <div class="program-title">{nowNext[0].title ?? $i18n('liveTv.nowPlaying')}</div>
          <div class="program-meta">{fmtTime(nowNext[0].starts_at)} – {fmtTime(nowNext[0].ends_at)}</div>
          <div class="progress"><div class="bar" style:width="{progressPct(nowNext[0].starts_at, nowNext[0].ends_at)}%"></div></div>
          {#if nowNext[1]}
            <div class="next">{#each $i18n.rich('tvChannel.nextAt', { title: nowNext[1].title ?? '', time: fmtTime(nowNext[1].starts_at) }) as seg}{#if seg.param === 'title'}<strong>{seg.text}</strong>{:else}{seg.text}{/if}{/each}</div>
          {/if}
        {:else}
          <div class="program-meta">{$i18n('tvChannel.noGuideData')}</div>
        {/if}
      </div>
      <div class="controls">
        <button class="btn" on:click={prevChannel}>{$i18n('tvChannel.prev')}</button>
        <button class="btn" on:click={nextChannel}>{$i18n('tvChannel.next')}</button>
        <a class="btn" href="/tv">{$i18n('tvChannel.allChannels')}</a>
      </div>
    </div>

    <p class="hint">{#each $i18n.rich('tvChannel.keyHint', { prevKey: 'P', nextKey: 'N' }) as seg}{#if seg.param}<kbd>{seg.text}</kbd>{:else}{seg.text}{/if}{/each}</p>
  {/if}
</div>
{/if}

<style>
  .page { padding: 1.5rem; max-width: 1400px; margin: 0 auto; }
  .banner-error { background: var(--error-bg); border: 1px solid var(--error); color: var(--error); padding: 0.65rem 1rem; border-radius: 8px; margin-bottom: 1rem; }
  .loading { padding: 4rem; text-align: center; color: var(--text-muted); }

  .player-wrap { background: #000; border-radius: 10px; overflow: hidden; aspect-ratio: 16 / 9; }
  .player-wrap video { width: 100%; height: 100%; display: block; }

  .info-bar {
    display: grid;
    grid-template-columns: auto 1fr auto;
    gap: 1.5rem;
    align-items: center;
    background: var(--bg-elevated);
    border: 1px solid var(--border);
    border-radius: 10px;
    padding: 1rem 1.25rem;
    margin-top: 1rem;
  }
  .ident { display: flex; align-items: center; gap: 0.75rem; }
  .logo { width: 64px; height: 40px; object-fit: contain; background: #000; border-radius: 4px; }
  .ident-text { display: flex; flex-direction: column; }
  .number { color: var(--text-muted); font-size: 0.8rem; }
  .name { color: var(--text-primary); font-weight: 600; }

  .program-block { display: flex; flex-direction: column; gap: 0.3rem; }
  .program-title { font-size: 1rem; color: var(--text-primary); }
  .program-meta { font-size: 0.78rem; color: var(--text-muted); }
  .progress { background: var(--bg-primary); height: 4px; border-radius: 2px; overflow: hidden; }
  .bar { background: var(--accent); height: 100%; transition: width 0.5s; }
  .next { font-size: 0.78rem; color: var(--text-muted); }

  .controls { display: flex; gap: 0.5rem; }
  .btn {
    padding: 0.5rem 0.85rem; background: transparent;
    color: var(--text-primary); border: 1px solid var(--border);
    border-radius: 6px; font-size: 0.85rem; cursor: pointer; text-decoration: none;
  }
  .btn:hover { background: var(--bg-hover); }

  .hint { color: var(--text-muted); font-size: 0.78rem; margin-top: 0.75rem; text-align: center; }
  kbd { background: var(--bg-elevated); border: 1px solid var(--border); padding: 0.05rem 0.35rem; border-radius: 3px; font-family: monospace; font-size: 0.78rem; }

  @media (max-width: 800px) {
    .info-bar { grid-template-columns: 1fr; gap: 1rem; }
    .controls { justify-content: stretch; }
    .btn { flex: 1; text-align: center; }
  }
</style>
