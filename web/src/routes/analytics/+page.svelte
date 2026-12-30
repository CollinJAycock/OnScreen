<script lang="ts">
  import { onMount } from 'svelte';
  import { goto } from '$app/navigation';
  import { api, analyticsApi, sessionsApi, assetUrl, type AnalyticsData, type DayCount, type DayBytes, type DayStreamTypes, type ActiveSession } from '#lib/api.ts';
  import {
    STREAM_SEGMENTS, REPORTED_SEGMENTS, NOT_REPORTED_NOTE, emptyCounts, normalizeStreamDay, countTotal,
    resolveTotals, reportedShares, fmtShare, segmentWidth, streamBreakdown, type StreamDay
  } from './stream-types';
  import { locale, t, i18n, type Translator } from '#lib/i18n/index.svelte.ts';
  import NowPlayingCard from './NowPlayingCard.svelte';
  import StopStreamDialog from './StopStreamDialog.svelte';

  let data: AnalyticsData | null = null;
  let loading = true;
  let error = '';        // shown full-screen only while no data has ever loaded
  let staleError = false; // a refresh failed but earlier data is still on screen
  let refreshing = false; // manual refresh in flight
  let rangeDays = 30;     // 7 | 30 | 90 — drives every windowed panel
  let sessions: ActiveSession[] = [];
  let alive = true;
  let ready = false;

  async function refresh(force = false) {
    if (!alive || (document.hidden && !force)) return;
    try {
      data = await analyticsApi.get({ days: rangeDays, ...(force ? { refresh: true } : {}) });
      error = '';
      staleError = false;
    } catch (e: unknown) {
      if (!alive) return;
      console.warn('analytics refresh failed', e);
      // Keep showing the last good data; only blank the page when there has
      // never been a successful load.
      if (data) staleError = true;
      else error = t('analytics.loadFailed');
    } finally {
      loading = false;
    }
  }

  async function manualRefresh() {
    refreshing = true;
    try { await refresh(true); } finally { refreshing = false; }
  }

  function setRange(days: number) {
    if (days === rangeDays) return;
    rangeDays = days;
    refresh(true); // force: the user explicitly asked for a different view
  }

  async function refreshSessions() {
    if (!alive || document.hidden) return;
    try {
      sessions = await sessionsApi.list() ?? [];
    } catch (e) { if (alive) console.warn(e); }
  }

  // Admin "stop this stream" — every playback mode, direct play included
  // (POST /sessions/{id}/stop; audited server-side). Stop opens a confirm
  // with an optional message for the viewer; on success the card is dropped
  // (the next poll is the source of truth). 404 = the stream already ended.
  let stoppingId: string | null = null;
  let stopTarget: ActiveSession | null = null;
  let stopError = '';

  function askStop(s: ActiveSession) {
    stopTarget = s;
    stopError = '';
  }

  function cancelStop() {
    if (stoppingId) return;
    stopTarget = null;
    stopError = '';
  }

  async function confirmStop(message: string) {
    if (!stopTarget) return;
    const id = stopTarget.id;
    stoppingId = id;
    stopError = '';
    try {
      await sessionsApi.adminStop(id, message || undefined);
      sessions = sessions.filter((s) => s.id !== id);
      stopTarget = null;
    } catch (e) {
      if ((e as { status?: number } | null)?.status === 404) {
        // Ended between the poll and the click — nothing left to stop.
        sessions = sessions.filter((s) => s.id !== id);
        stopTarget = null;
      } else {
        console.warn('stop session failed', e);
        stopError = e instanceof Error && e.message ? e.message : t('analytics.stopFailed');
      }
    } finally {
      stoppingId = null;
    }
  }

  function onVisibility() {
    // Catch up immediately when the tab returns to the foreground; the
    // interval ticks themselves no-op while hidden.
    if (!document.hidden) { refresh(); refreshSessions(); }
  }

  onMount(() => {
    const user = api.getUser();
    if (!user) { goto('/login'); return; }
    if (!user.is_admin) { goto('/'); return; }
    ready = true;
    refresh();
    refreshSessions();
    const slowInterval = setInterval(refresh, 30000);
    const fastInterval = setInterval(refreshSessions, 5000);
    document.addEventListener('visibilitychange', onVisibility);
    return () => {
      alive = false;
      clearInterval(slowInterval);
      clearInterval(fastInterval);
      document.removeEventListener('visibilitychange', onVisibility);
    };
  });

  // ── Formatting helpers ──────────────────────────────────────────────────────

  function fmtBytes(bytes: number): string {
    if (bytes === 0) return '0 B';
    const units = ['B', 'KB', 'MB', 'GB', 'TB'];
    const i = Math.floor(Math.log(bytes) / Math.log(1024));
    return (bytes / Math.pow(1024, i)).toFixed(i >= 3 ? 2 : 0) + ' ' + units[i];
  }

  // The text-producing helpers are built from the translator: this is a
  // legacy component, so a template call only re-runs when one of its
  // inputs changes. `$: fmtX = make($i18n)` makes the language one of them.
  function durationFormatter(tx: Translator) {
    return (ms: number): string => {
      if (!ms) return tx('analytics.duration.zero');
      const d = Math.floor(ms / 86400000);
      const h = Math.floor((ms % 86400000) / 3600000);
      const m = Math.floor((ms % 3600000) / 60000);
      if (d > 0) return h > 0 ? tx('analytics.duration.daysHours', { d, h }) : tx('analytics.duration.days', { d });
      if (h === 0) return tx('analytics.duration.minutes', { m });
      if (m === 0) return tx('analytics.duration.hours', { h });
      return tx('analytics.duration.hoursMinutes', { h, m });
    };
  }

  // d is a date-only "YYYY-MM-DD" key in the viewer's timezone. Parse the
  // parts locally — new Date("2026-06-10") would read as UTC midnight and
  // render as the previous day for anyone west of Greenwich.
  function dateFormatter(_tx: Translator) {
    const loc = locale();
    return (day: string): string => {
      const [y, m, d] = day.split('-').map(Number);
      return new Date(y, m - 1, d).toLocaleDateString(loc, { month: 'short', day: 'numeric' });
    };
  }

  function timeFormatter(_tx: Translator) {
    const loc = locale();
    return (iso: string): string => new Date(iso).toLocaleString(loc, {
      month: 'short', day: 'numeric',
      hour: 'numeric', minute: '2-digit'
    });
  }

  $: fmtDuration = durationFormatter($i18n);
  $: fmtDate = dateFormatter($i18n);
  $: fmtTime = timeFormatter($i18n);

  // Local-timezone "YYYY-MM-DD" — must match the server's tz-bucketed keys
  // (toISOString would build UTC keys and misalign evening plays).
  function localDayKey(d: Date): string {
    return `${d.getFullYear()}-${String(d.getMonth() + 1).padStart(2, '0')}-${String(d.getDate()).padStart(2, '0')}`;
  }

  // Artwork paths are filesystem-derived: encode each segment (handles # ? in
  // filenames) while keeping the / separators.
  function artworkSrc(path: string, w: number): string {
    const encoded = path.split('/').map(encodeURIComponent).join('/');
    return assetUrl(`/artwork/${encoded}?w=${w}`);
  }

  // The local-day keys for the selected window, oldest first. Use the
  // server-confirmed range (data.range_days) so the fill width can't drift
  // from what the response actually covers mid-range-switch.
  function windowKeys(n: number): string[] {
    const keys: string[] = [];
    for (let i = n - 1; i >= 0; i--) {
      const d = new Date();
      d.setDate(d.getDate() - i);
      keys.push(localDayKey(d));
    }
    return keys;
  }

  // Build a full window-sized array, filling missing dates with 0.
  function fillDays(raw: DayCount[], n: number): DayCount[] {
    const map = new Map(raw.map(d => [d.date, d.count]));
    return windowKeys(n).map(key => ({ date: key, count: map.get(key) ?? 0 }));
  }

  $: chartDays = data?.range_days ?? rangeDays;
  $: days = data ? fillDays(data.plays_by_day, chartDays) : [];
  $: maxDay = days.reduce((m, d) => Math.max(m, d.count), 0) || 1;

  function fillDayBytes(raw: DayBytes[], n: number): DayBytes[] {
    const map = new Map(raw.map(d => [d.date, d.bytes]));
    return windowKeys(n).map(key => ({ date: key, bytes: map.get(key) ?? 0 }));
  }

  $: bwDays = data ? fillDayBytes(data.bandwidth_by_day ?? [], chartDays) : [];
  $: maxBw  = bwDays.reduce((m, d) => Math.max(m, d.bytes), 0) || 1;

  // Stream-type stacked series (direct play / direct stream / transcode /
  // not reported per local day).
  function fillStreamDays(raw: DayStreamTypes[], n: number): StreamDay[] {
    const map = new Map(raw.map(d => [d.date, normalizeStreamDay(d)]));
    return windowKeys(n).map(key => map.get(key) ?? { date: key, ...emptyCounts() });
  }

  // Day segments top-down in the DOM (the column is bottom-anchored), so the
  // visual stack reads bottom-up in STREAM_SEGMENTS order.
  const streamSegmentsTopDown = [...STREAM_SEGMENTS].reverse();

  $: streamDays = data ? fillStreamDays(data.stream_types_by_day ?? [], chartDays) : [];
  $: maxStream = streamDays.reduce((m, d) => Math.max(m, countTotal(d)), 0) || 1;
  // stream_totals / stream_types_by_client are absent on servers older than
  // the direct-play / direct-stream split: totals fall back to the day rows,
  // and the per-client panel is hidden rather than shown as empty.
  $: streamTotals = data ? resolveTotals(data.stream_totals, streamDays) : emptyCounts();
  $: streamPlays = countTotal(streamTotals);
  $: shares = reportedShares(streamTotals);
  $: clientStreams = data?.stream_types_by_client;

  // Hour-of-day chart: fill 0..23.
  $: hours = (() => {
    const map = new Map((data?.plays_by_hour ?? []).map(h => [h.hour, h.count]));
    return Array.from({ length: 24 }, (_, h) => ({ hour: h, count: map.get(h) ?? 0 }));
  })();
  $: maxHour = hours.reduce((m, h) => Math.max(m, h.count), 0) || 1;

  $: maxUserWatch = (data?.top_users ?? []).reduce((m, u) => Math.max(m, u.watch_time_ms), 0) || 1;
  $: maxClient = (data?.clients ?? []).reduce((m, c) => Math.max(m, c.count), 0) || 1;

  $: completionPct = data && data.completion.plays > 0
    ? Math.round((data.completion.completed / data.completion.plays) * 100)
    : null;

  function hourFormatter(tx: Translator) {
    return (h: number): string => {
      if (h === 0) return tx('analytics.hourAm', { h: 12 });
      if (h === 12) return tx('analytics.hourPm', { h: 12 });
      return h < 12 ? tx('analytics.hourAm', { h }) : tx('analytics.hourPm', { h: h - 12 });
    };
  }
  $: fmtHour = hourFormatter($i18n);

  function pct(val: number, total: number): number {
    return total === 0 ? 0 : Math.round((val / total) * 100);
  }

  $: totalRes = (data?.libraries ?? []).reduce((s, l) =>
    s + l.res_4k + l.res_1080p + l.res_720p + l.res_sd, 0) || 1;
  $: res4k    = (data?.libraries ?? []).reduce((s, l) => s + l.res_4k, 0);
  $: res1080  = (data?.libraries ?? []).reduce((s, l) => s + l.res_1080p, 0);
  $: res720   = (data?.libraries ?? []).reduce((s, l) => s + l.res_720p, 0);
  $: resSd    = (data?.libraries ?? []).reduce((s, l) => s + l.res_sd, 0);

  $: maxCodec = (data?.video_codecs ?? []).reduce((m, c) => Math.max(m, c.count), 0) || 1;
  $: maxCont  = (data?.containers  ?? []).reduce((m, c) => Math.max(m, c.count), 0) || 1;
  $: maxPlayed = (data?.top_played ?? []).reduce((m, t) => Math.max(m, t.play_count), 0) || 1;
</script>

{#if ready}
<div class="page">
  <header class="page-header">
    <h1>{$i18n('analytics.title')}</h1>
    {#if data}
      <div class="header-controls">
        <div class="range-picker" role="group" aria-label={$i18n('analytics.dateRange')}>
          {#each [7, 30, 90] as d}
            <button class="range-btn" class:active={rangeDays === d} on:click={() => setRange(d)}>
              {$i18n('analytics.rangeDays', { days: d })}
            </button>
          {/each}
        </div>
        <button class="refresh-btn" on:click={manualRefresh} disabled={refreshing}>
          {refreshing ? $i18n('analytics.refreshing') : $i18n('analytics.refresh')}
        </button>
      </div>
    {/if}
  </header>

  {#if loading}
    <div class="empty">{$i18n('analytics.loading')}</div>
  {:else if error && !data}
    <div class="empty error">
      <p>{error}</p>
      <button class="refresh-btn" on:click={() => { loading = true; refresh(true); }}>{$i18n('common.tryAgain')}</button>
    </div>
  {:else if data}

    {#if staleError}
      <div class="stale-banner" role="status">{$i18n('analytics.stale')}</div>
    {/if}

    <!-- ── Overview stat cards ───────────────────────────────────────────── -->
    <section class="cards">
      <div class="card">
        <div class="card-value">{data.overview.total_items.toLocaleString()}</div>
        <div class="card-label">{$i18n('analytics.items')}</div>
      </div>
      <div class="card">
        <div class="card-value">{fmtBytes(data.overview.total_size_bytes)}</div>
        <div class="card-label">{$i18n('analytics.storage')}</div>
      </div>
      <div class="card">
        <div class="card-value">{data.overview.total_plays.toLocaleString()}</div>
        <div class="card-label">{$i18n('analytics.playsLabel')}</div>
      </div>
      <div class="card">
        <div class="card-value">{fmtDuration(data.overview.total_watch_time_ms)}</div>
        <div class="card-label">{$i18n('analytics.watchTime')}</div>
      </div>
      <div class="card">
        <div class="card-value">{data.overview.total_files.toLocaleString()}</div>
        <div class="card-label">{$i18n('analytics.files')}</div>
      </div>
      <div class="card" title={$i18n.n('analytics.completionTitle', chartDays)}>
        <div class="card-value">{completionPct === null ? '—' : completionPct + '%'}</div>
        <div class="card-label">{$i18n('analytics.completion')}</div>
      </div>
    </section>

    <!-- ── Now Playing ────────────────────────────────────────────────────── -->
    {#if sessions.length > 0}
      <section class="now-playing">
        <h2>{$i18n('analytics.nowPlaying')} <span class="live-dot"></span></h2>
        <div class="stream-list">
          {#each sessions as s}
            <!-- Who / where / how + why; Stop asks first (optional message
                 to the viewer) and works for direct play too. -->
            <NowPlayingCard session={s} stopping={stoppingId === s.id} onstop={askStop} />
          {/each}
        </div>
      </section>
    {/if}
    {#if stopTarget}
      <StopStreamDialog session={stopTarget} busy={stoppingId !== null} error={stopError}
                        onconfirm={confirmStop} oncancel={cancelStop} />
    {/if}

    <div class="grid">

      <!-- ── Play activity ─────────────────────────────────────────────── -->
      <section class="panel wide">
        <h2>{$i18n('analytics.playActivity')} <span class="muted">{$i18n.n('analytics.lastDays', chartDays)}</span></h2>
        <div class="bar-chart" role="img"
             aria-label={$i18n('analytics.playActivityAria', { days: chartDays, peak: maxDay })}>
          {#each days as d}
            <div class="bar-col" title={$i18n('analytics.dayValue', { date: fmtDate(d.date), value: $i18n.n('analytics.plays', d.count) })}>
              <div class="bar-fill" style="height:{(d.count / maxDay) * 100}%"></div>
              {#if d.count > 0}
                <div class="bar-tip">{d.count}</div>
              {/if}
            </div>
          {/each}
        </div>
        <div class="bar-x-labels" style="grid-template-columns:repeat({days.length}, 1fr)">
          {#each days as d, i}
            {#if i === 0 || i === Math.floor((days.length - 1) / 2) || i === days.length - 1}
              <span style="grid-column:{i + 1}">{fmtDate(d.date)}</span>
            {/if}
          {/each}
        </div>
      </section>

      <!-- ── Bandwidth ─────────────────────────────────────────────────── -->
      <section class="panel wide">
        <h2>{$i18n('analytics.bandwidth')} <span class="muted">{$i18n.n('analytics.bandwidthSub', chartDays)}</span></h2>
        <div class="bar-chart" role="img"
             aria-label={$i18n('analytics.bandwidthAria', { days: chartDays, peak: fmtBytes(maxBw) })}>
          {#each bwDays as d}
            <div class="bar-col" title={$i18n('analytics.dayValue', { date: fmtDate(d.date), value: fmtBytes(d.bytes) })}>
              <div class="bar-fill bw" style="height:{(d.bytes / maxBw) * 100}%"></div>
              {#if d.bytes > 0}
                <div class="bar-tip">{fmtBytes(d.bytes)}</div>
              {/if}
            </div>
          {/each}
        </div>
        <div class="bar-x-labels" style="grid-template-columns:repeat({bwDays.length}, 1fr)">
          {#each bwDays as d, i}
            {#if i === 0 || i === Math.floor((bwDays.length - 1) / 2) || i === bwDays.length - 1}
              <span style="grid-column:{i + 1}">{fmtDate(d.date)}</span>
            {/if}
          {/each}
        </div>
      </section>

      <!-- ── Stream types (direct play / direct stream / transcode) ────── -->
      <section class="panel wide">
        <h2 class="has-legend">
          {$i18n('analytics.streamTypes')} <span class="muted">{$i18n.n('analytics.lastDays', chartDays)}</span>
          <span class="legend">
            {#each STREAM_SEGMENTS as seg}
              <span class="legend-item" title={$i18n(seg.hint)}><span class="legend-dot {seg.cls}"></span>{$i18n(seg.legend)}</span>
            {/each}
          </span>
        </h2>

        <!-- Shares are of REPORTED plays: not-reported plays say nothing
             about delivery, so they're counted separately, not diluted in. -->
        <div class="stream-summary" role="group"
             aria-label={$i18n.n('analytics.stream.summaryAria', chartDays)}>
          {#each REPORTED_SEGMENTS as seg}
            <div class="stream-stat"
                 title={shares
                   ? $i18n('analytics.stream.shareTitle', { label: $i18n(seg.label), count: streamTotals[seg.key], reported: shares.reported })
                   : $i18n('analytics.stream.shareNone', { label: $i18n(seg.label) })}>
              <span class="legend-dot {seg.cls}"></span>
              <span class="stream-stat-value">{fmtShare(shares?.[seg.key], streamTotals[seg.key])}</span>
              <span class="stream-stat-label">{$i18n(seg.label)}</span>
            </div>
          {/each}
          <div class="stream-stat not-reported" title={$i18n(NOT_REPORTED_NOTE)}>
            <span class="legend-dot unknown"></span>
            <span>{$i18n.n('analytics.stream.countNotReported', streamTotals.unknown)}</span>
          </div>
        </div>

        {#if streamPlays === 0}
          <p class="muted small">{$i18n('analytics.noPlaysInRange')}</p>
        {/if}
        <div class="bar-chart" role="img"
             aria-label={$i18n.n('analytics.stream.daysAria', chartDays)}>
          {#each streamDays as d}
            {@const total = countTotal(d)}
            <div class="bar-col stacked" title={$i18n('analytics.dayValue', { date: fmtDate(d.date), value: streamBreakdown(d, $i18n) })}>
              {#each streamSegmentsTopDown as seg}
                {#if d[seg.key] > 0}<div class="bar-seg {seg.cls}" style="height:{(d[seg.key] / maxStream) * 100}%"></div>{/if}
              {/each}
              {#if total === 0}<div class="bar-fill" style="height:0"></div>{/if}
              {#if total > 0}
                <div class="bar-tip">{total}</div>
              {/if}
            </div>
          {/each}
        </div>
        <div class="bar-x-labels" style="grid-template-columns:repeat({streamDays.length}, 1fr)">
          {#each streamDays as d, i}
            {#if i === 0 || i === Math.floor((streamDays.length - 1) / 2) || i === streamDays.length - 1}
              <span style="grid-column:{i + 1}">{fmtDate(d.date)}</span>
            {/if}
          {/each}
        </div>
        {#if streamTotals.unknown > 0}
          <p class="footnote"><span class="legend-dot unknown"></span>{$i18n(NOT_REPORTED_NOTE)}</p>
        {/if}
      </section>

      <!-- ── Stream types by client ─────────────────────────────────────── -->
      <!-- Hidden (not "empty") against a server that predates the field. -->
      {#if clientStreams}
        <section class="panel wide">
          <h2 class="has-legend">
            {$i18n('analytics.streamByClient')} <span class="muted">{$i18n.n('analytics.streamByClientSub', chartDays)}</span>
            <span class="legend">
              {#each STREAM_SEGMENTS as seg}
                <span class="legend-item" title={$i18n(seg.hint)}><span class="legend-dot {seg.cls}"></span>{$i18n(seg.legend)}</span>
              {/each}
            </span>
          </h2>
          {#if clientStreams.length === 0}
            <p class="muted small">{$i18n('analytics.noPlays')}</p>
          {:else}
            <!-- Two ranked columns (1–4 | 5–8) on desktop; one on mobile. -->
            <div class="hbars client-streams"
                 style="grid-template-rows:repeat({Math.ceil(clientStreams.length / 2)}, auto)">
              {#each clientStreams as c}
                {@const sum = countTotal(c)}
                <div class="hbar-row">
                  <span class="hbar-label user" title={c.client}>{c.client}</span>
                  <div class="hbar-track stacked" role="img"
                       aria-label="{c.client}: {streamBreakdown(c, $i18n)}"
                       title="{c.client}: {streamBreakdown(c, $i18n)}">
                    {#each STREAM_SEGMENTS as seg}
                      {#if c[seg.key] > 0}
                        <div class="hbar-seg {seg.cls}" style="width:{segmentWidth(c[seg.key], sum)}%"
                             title="{c.client}: {$i18n.n(seg.count, c[seg.key])} ({fmtShare(Math.round(segmentWidth(c[seg.key], sum)), c[seg.key])})"></div>
                      {/if}
                    {/each}
                  </div>
                  <span class="hbar-count total" title={$i18n.n('analytics.plays', c.total)}>{c.total.toLocaleString()}</span>
                </div>
              {/each}
            </div>
          {/if}
        </section>
      {/if}

      <!-- ── Top users ─────────────────────────────────────────────────── -->
      <section class="panel">
        <h2>{$i18n('analytics.topUsers')} <span class="muted">{$i18n.n('analytics.lastDays', chartDays)}</span></h2>
        {#if data.top_users.length === 0}
          <p class="muted small">{$i18n('analytics.noPlays')}</p>
        {:else}
          <div class="hbars">
            {#each data.top_users as u}
              <div class="hbar-row">
                <span class="hbar-label user" title={u.username}>{u.username}</span>
                <div class="hbar-track">
                  <div class="hbar-fill" style="width:{pct(u.watch_time_ms, maxUserWatch)}%; background:var(--chart-violet)"></div>
                </div>
                <span class="hbar-count wide" title={$i18n.n('analytics.plays', u.play_count)}>{fmtDuration(u.watch_time_ms)}</span>
              </div>
            {/each}
          </div>
        {/if}
      </section>

      <!-- ── Clients ───────────────────────────────────────────────────── -->
      <section class="panel">
        <h2>{$i18n('analytics.clients')} <span class="muted">{$i18n.n('analytics.lastDays', chartDays)}</span></h2>
        {#if data.clients.length === 0}
          <p class="muted small">{$i18n('analytics.noPlays')}</p>
        {:else}
          <div class="hbars">
            {#each data.clients as c}
              <div class="hbar-row">
                <span class="hbar-label user" title={c.client}>{c.client}</span>
                <div class="hbar-track">
                  <div class="hbar-fill" style="width:{pct(c.count, maxClient)}%; background:var(--chart-sky)"></div>
                </div>
                <span class="hbar-count">{c.count}</span>
              </div>
            {/each}
          </div>
        {/if}
      </section>

      <!-- ── Plays by hour ─────────────────────────────────────────────── -->
      <section class="panel wide">
        <h2>{$i18n('analytics.byHour')} <span class="muted">{$i18n.n('analytics.lastDays', chartDays)}</span></h2>
        <div class="bar-chart" role="img"
             aria-label={$i18n.n('analytics.byHourAria', chartDays)}>
          {#each hours as h}
            <div class="bar-col" title={$i18n('analytics.dayValue', { date: fmtHour(h.hour), value: $i18n.n('analytics.plays', h.count) })}>
              <div class="bar-fill" style="height:{(h.count / maxHour) * 100}%"></div>
              {#if h.count > 0}
                <div class="bar-tip">{h.count}</div>
              {/if}
            </div>
          {/each}
        </div>
        <div class="bar-x-labels" style="grid-template-columns:repeat(24, 1fr)">
          {#each [0, 6, 12, 18, 23] as h}
            <span style="grid-column:{h + 1}">{fmtHour(h)}</span>
          {/each}
        </div>
      </section>

      <!-- ── Resolution breakdown ──────────────────────────────────────── -->
      <section class="panel">
        <h2>{$i18n('analytics.resolution')}</h2>
        <div class="hbars">
          {#each [['4K', res4k, 'var(--chart-violet)'], ['1080p', res1080, 'var(--chart-blue)'], ['720p', res720, 'var(--chart-sky)'], ['SD', resSd, 'var(--chart-green)']] as [label, val, color]}
            <div class="hbar-row">
              <span class="hbar-label">{label}</span>
              <div class="hbar-track">
                <div class="hbar-fill" style="width:{pct(Number(val), totalRes)}%; background:{color}"></div>
              </div>
              <span class="hbar-count">{val}</span>
            </div>
          {/each}
        </div>
      </section>

      <!-- ── Video codecs ──────────────────────────────────────────────── -->
      <section class="panel">
        <h2>{$i18n('analytics.videoCodec')}</h2>
        {#if data.video_codecs.length === 0}
          <p class="muted small">{$i18n('analytics.noData')}</p>
        {:else}
          <div class="hbars">
            {#each data.video_codecs as c}
              <div class="hbar-row">
                <span class="hbar-label">{c.codec}</span>
                <div class="hbar-track">
                  <div class="hbar-fill" style="width:{pct(c.count, maxCodec)}%; background:var(--chart-violet)"></div>
                </div>
                <span class="hbar-count">{c.count}</span>
              </div>
            {/each}
          </div>
        {/if}
      </section>

      <!-- ── Containers ────────────────────────────────────────────────── -->
      <section class="panel">
        <h2>{$i18n('analytics.container')}</h2>
        {#if data.containers.length === 0}
          <p class="muted small">{$i18n('analytics.noData')}</p>
        {:else}
          <div class="hbars">
            {#each data.containers as c}
              <div class="hbar-row">
                <span class="hbar-label">{c.container}</span>
                <div class="hbar-track">
                  <div class="hbar-fill" style="width:{pct(c.count, maxCont)}%; background:var(--chart-blue)"></div>
                </div>
                <span class="hbar-count">{c.count}</span>
              </div>
            {/each}
          </div>
        {/if}
      </section>

      <!-- ── Libraries ────────────────────────────────────────────────── -->
      {#if data.libraries.length > 0}
        <section class="panel">
          <h2>{$i18n('analytics.libraries')}</h2>
          <div class="lib-list">
            {#each data.libraries as lib}
              <div class="lib-row">
                <div class="lib-name">{lib.name}</div>
                <div class="lib-meta">
                  <span>{$i18n.n('analytics.libItems', lib.item_count)}</span>
                  <span>{fmtBytes(lib.total_size_bytes)}</span>
                </div>
              </div>
            {/each}
          </div>
        </section>
      {/if}

      <!-- ── Most played ────────────────────────────────────────────────── -->
      <section class="panel">
        <h2>{$i18n('analytics.mostPlayed')} <span class="muted">{$i18n.n('analytics.lastDays', chartDays)}</span></h2>
        {#if data.top_played.length === 0}
          <p class="muted small">{$i18n('analytics.noPlays')}</p>
        {:else}
          <div class="top-list">
            {#each data.top_played as item, i}
              <div class="top-row">
                <span class="top-rank">{i + 1}</span>
                {#if item.poster_path}
                  <img class="top-thumb" src={artworkSrc(item.poster_path, 150)}
                       srcset="{artworkSrc(item.poster_path, 75)} 75w, {artworkSrc(item.poster_path, 150)} 150w, {artworkSrc(item.poster_path, 300)} 300w"
                       sizes="48px"
                       alt={item.title} loading="lazy" />
                {:else}
                  <div class="top-thumb placeholder"></div>
                {/if}
                <div class="top-info">
                  <div class="top-title" title="{item.parent_title ? item.parent_title + ' — ' : ''}{item.title}">{item.title}</div>
                  {#if item.parent_title}
                    <div class="top-year">{item.parent_title}</div>
                  {:else if item.year}
                    <div class="top-year">{item.year}</div>
                  {/if}
                </div>
                <div class="top-bar-wrap">
                  <div class="top-bar" style="width:{pct(item.play_count, maxPlayed)}%"></div>
                </div>
                <span class="top-count">{item.play_count}</span>
              </div>
            {/each}
          </div>
        {/if}
      </section>

      <!-- ── Recent plays ────────────────────────────────────────────────── -->
      <section class="panel wide">
        <h2>{$i18n('analytics.recentPlays')}</h2>
        {#if data.recent_plays.length === 0}
          <p class="muted small">{$i18n('analytics.noPlays')}</p>
        {:else}
          <table class="recent-table">
            <thead>
              <tr>
                <th>{$i18n('analytics.col.title')}</th>
                <th>{$i18n('analytics.col.type')}</th>
                <th>{$i18n('analytics.col.user')}</th>
                <th>{$i18n('analytics.col.client')}</th>
                <th>{$i18n('analytics.col.duration')}</th>
                <th>{$i18n('analytics.col.played')}</th>
              </tr>
            </thead>
            <tbody>
              {#each data.recent_plays as p}
                <tr>
                  <td class="col-title">
                    {#if p.parent_title}<span class="muted">{p.parent_title} · </span>{/if}{p.title}{#if p.year} <span class="muted">({p.year})</span>{/if}
                  </td>
                  <td><span class="badge">{p.type}</span></td>
                  <td class="muted">{p.user_name ?? '—'}</td>
                  <td class="muted">{p.client_name ?? '—'}</td>
                  <td class="muted">{p.duration_ms ? fmtDuration(p.duration_ms) : '—'}</td>
                  <td class="muted">{fmtTime(p.occurred_at)}</td>
                </tr>
              {/each}
            </tbody>
          </table>
        {/if}
      </section>

    </div>
  {/if}
</div>
{/if}

<style>
  .page { padding: 2rem 2.5rem; max-width: 1400px; }

  .page-header { margin-bottom: 1.8rem; display: flex; align-items: center; justify-content: space-between; }
  h1 { font-size: 1.35rem; font-weight: 700; letter-spacing: -0.02em; }

  .header-controls { display: flex; align-items: center; gap: 0.7rem; }

  .range-picker {
    display: flex; border: 1px solid var(--border); border-radius: 6px; overflow: hidden;
  }
  .range-btn {
    font-size: 0.75rem; padding: 0.4rem 0.7rem; border: none; cursor: pointer;
    background: var(--bg-secondary); color: var(--text-muted);
  }
  .range-btn + .range-btn { border-left: 1px solid var(--border); }
  .range-btn:hover { color: var(--text-primary); }
  .range-btn.active { background: var(--accent-bg); color: var(--accent-text); }

  .refresh-btn {
    font-size: 0.78rem; padding: 0.4rem 0.9rem; border-radius: 6px;
    background: var(--bg-secondary); border: 1px solid var(--border);
    color: var(--text-secondary); cursor: pointer;
  }
  .refresh-btn:hover:not(:disabled) { border-color: var(--accent); color: var(--text-primary); }
  .refresh-btn:disabled { opacity: 0.6; cursor: default; }

  .stale-banner {
    margin-bottom: 1.2rem; padding: 0.55rem 0.9rem; border-radius: 8px;
    font-size: 0.8rem; color: var(--warning);
    background: var(--warning-bg); border: 1px solid rgba(247, 196, 106, 0.25);
  }
  h2 { font-size: 0.78rem; font-weight: 600; color: var(--text-muted); text-transform: uppercase;
       letter-spacing: 0.07em; margin-bottom: 1rem; }

  .empty { color: var(--text-muted); padding: 4rem; text-align: center; }
  .error { color: var(--error); }
  .muted { color: var(--text-muted); }
  .small { font-size: 0.82rem; }

  /* ── Stat cards ──────────────────────────────────────────────────────── */
  .cards {
    display: grid;
    grid-template-columns: repeat(6, 1fr);
    gap: 1rem;
    margin-bottom: 1.8rem;
  }
  .card {
    background: var(--bg-secondary);
    border: 1px solid var(--border);
    border-radius: 10px;
    padding: 1.1rem 1.2rem;
  }
  .card-value { font-size: 1.5rem; font-weight: 700; letter-spacing: -0.03em; }
  .card-label { font-size: 0.75rem; color: var(--text-muted); margin-top: 0.2rem; text-transform: uppercase; letter-spacing: 0.06em; }

  /* ── Grid layout ─────────────────────────────────────────────────────── */
  .grid {
    display: grid;
    grid-template-columns: repeat(2, 1fr);
    gap: 1.2rem;
  }

  .panel {
    background: var(--bg-secondary);
    border: 1px solid var(--border);
    border-radius: 10px;
    padding: 1.2rem 1.4rem;
  }
  .panel.wide { grid-column: 1 / -1; }

  /* ── Activity bar chart ──────────────────────────────────────────────── */
  .bar-chart {
    display: flex;
    align-items: flex-end;
    gap: 3px;
    height: 80px;
    margin-bottom: 0.3rem;
  }
  .bar-col {
    flex: 1;
    display: flex;
    flex-direction: column;
    align-items: center;
    justify-content: flex-end;
    height: 100%;
    position: relative;
    cursor: default;
  }
  .bar-col:hover .bar-fill { background: var(--accent-text); }
  .bar-col:hover .bar-fill.bw { background: var(--chart-sky); }
  .bar-fill.bw { background: var(--chart-blue); }
  .bar-col:hover .bar-tip { opacity: 1; }
  .bar-fill {
    width: 100%;
    min-height: 2px;
    background: var(--accent);
    border-radius: 2px 2px 0 0;
    transition: background 0.1s;
  }
  .bar-tip {
    position: absolute;
    top: -22px;
    font-size: 0.65rem;
    color: var(--text-primary);
    background: var(--bg-secondary);
    border-radius: 3px;
    padding: 1px 4px;
    white-space: nowrap;
    opacity: 0;
    pointer-events: none;
    transition: opacity 0.1s;
  }
  .bar-x-labels {
    display: grid;
    grid-template-columns: repeat(30, 1fr); /* overridden inline per chart width */
    font-size: 0.65rem;
    color: var(--text-muted);
  }
  .bar-x-labels span { grid-row: 1; white-space: nowrap; }

  /* ── Stream types ────────────────────────────────────────────────────── */
  /* Series colours: blue direct play, violet direct stream (remux), orange
     transcode, recessive grey for not reported. */
  .page {
    --st-direct-play: var(--chart-sky);
    --st-direct-stream: var(--chart-violet);
    --st-transcode: var(--chart-orange);
    --st-unknown: var(--border-strong);
  }
  /* The light theme's blue is dark enough for text. The bars need a lighter
     one: with red-green color blindness it looks like the violet beside it. */
  :global([data-theme="light"]) .page { --st-direct-play: #0284c7; }

  /* Stacked day segments, bottom-up: direct play, direct stream, transcode,
     not reported. A 1px surface gap keeps adjacent segments distinct. */
  .bar-col.stacked { gap: 1px; }
  .bar-seg { width: 100%; }
  .bar-seg:first-child { border-radius: 2px 2px 0 0; }

  .bar-seg.direct-play,   .hbar-seg.direct-play,   .legend-dot.direct-play   { background: var(--st-direct-play); }
  .bar-seg.direct-stream, .hbar-seg.direct-stream, .legend-dot.direct-stream { background: var(--st-direct-stream); }
  .bar-seg.transcode,     .hbar-seg.transcode,     .legend-dot.transcode     { background: var(--st-transcode); }
  .bar-seg.unknown,       .hbar-seg.unknown,       .legend-dot.unknown       { background: var(--st-unknown); }

  /* flow-root contains the floated legend when it wraps under a long title. */
  h2.has-legend { display: flow-root; }
  .legend { float: right; display: inline-flex; flex-wrap: wrap; gap: 0.8rem; text-transform: none; letter-spacing: 0; }
  .legend-item { display: inline-flex; align-items: center; gap: 0.3rem; font-size: 0.7rem; color: var(--text-muted); cursor: default; }
  .legend-dot { width: 8px; height: 8px; border-radius: 2px; display: inline-block; flex-shrink: 0; }

  .stream-summary {
    display: flex; flex-wrap: wrap; align-items: center;
    gap: 0.5rem 1.6rem; margin-bottom: 1.1rem;
  }
  .stream-stat { display: inline-flex; align-items: center; gap: 0.4rem; cursor: default; }
  .stream-stat-value {
    font-size: 1.15rem; font-weight: 700; letter-spacing: -0.02em;
    color: var(--text-primary); font-variant-numeric: tabular-nums;
  }
  .stream-stat-label { font-size: 0.75rem; color: var(--text-secondary); }
  .stream-stat.not-reported { font-size: 0.75rem; color: var(--text-muted); }

  .footnote {
    display: flex; align-items: flex-start; gap: 0.4rem;
    margin-top: 0.7rem; font-size: 0.72rem; line-height: 1.4; color: var(--text-muted);
  }
  .footnote .legend-dot { margin-top: 0.3em; }

  /* Per-client 100% stacked bars; the track is transparent so the 1px gaps
     show the panel surface. */
  .hbar-track.stacked { display: flex; gap: 1px; background: transparent; }
  .hbar-seg { height: 100%; min-width: 2px; transition: width 0.3s ease; }
  .hbar-count.total { width: 48px; }
  .hbars.client-streams {
    display: grid; grid-auto-flow: column;
    grid-template-columns: repeat(2, minmax(0, 1fr));
    column-gap: 2.2rem; row-gap: 0.55rem;
  }

  /* ── Horizontal bar rows ─────────────────────────────────────────────── */
  .hbars { display: flex; flex-direction: column; gap: 0.55rem; }
  .hbar-row { display: flex; align-items: center; gap: 0.6rem; }
  .hbar-label { width: 52px; font-size: 0.78rem; color: var(--text-secondary); flex-shrink: 0; }
  .hbar-label.user {
    width: 110px; white-space: nowrap; overflow: hidden; text-overflow: ellipsis;
  }
  .hbar-track { flex: 1; height: 8px; background: var(--border); border-radius: 4px; overflow: hidden; }
  .hbar-fill  { height: 100%; border-radius: 4px; transition: width 0.3s ease; }
  .hbar-count { width: 32px; text-align: right; font-size: 0.75rem; color: var(--text-muted); flex-shrink: 0; }
  .hbar-count.wide { width: 64px; }

  /* ── Libraries ───────────────────────────────────────────────────────── */
  .lib-list { display: flex; flex-direction: column; gap: 0.5rem; }
  .lib-row  { display: flex; justify-content: space-between; align-items: center; }
  .lib-name { font-size: 0.85rem; }
  .lib-meta { display: flex; gap: 1rem; font-size: 0.75rem; color: var(--text-muted); }

  /* ── Most played ─────────────────────────────────────────────────────── */
  .top-list { display: flex; flex-direction: column; gap: 0.55rem; }
  .top-row  { display: flex; align-items: center; gap: 0.65rem; }
  .top-rank { width: 16px; font-size: 0.72rem; color: var(--text-muted); text-align: right; flex-shrink: 0; }
  .top-thumb {
    width: 28px; height: 42px; border-radius: 3px; object-fit: cover; flex-shrink: 0;
  }
  .top-thumb.placeholder {
    background: var(--border); border-radius: 3px;
  }
  .top-info { width: 130px; flex-shrink: 0; }
  .top-title { font-size: 0.82rem; white-space: nowrap; overflow: hidden; text-overflow: ellipsis; }
  .top-year  { font-size: 0.72rem; color: var(--text-muted); }
  .top-bar-wrap { flex: 1; height: 6px; background: var(--border); border-radius: 3px; overflow: hidden; }
  .top-bar  { height: 100%; background: var(--accent); border-radius: 3px; }
  .top-count { width: 28px; text-align: right; font-size: 0.75rem; color: var(--text-muted); flex-shrink: 0; }

  /* ── Recent plays table ──────────────────────────────────────────────── */
  .recent-table { width: 100%; border-collapse: collapse; font-size: 0.82rem; }
  .recent-table th {
    text-align: left; font-size: 0.7rem; font-weight: 600; color: var(--text-muted);
    text-transform: uppercase; letter-spacing: 0.06em;
    padding: 0 0.75rem 0.6rem;
    border-bottom: 1px solid var(--border);
  }
  .recent-table td { padding: 0.5rem 0.75rem; border-bottom: 1px solid var(--bg-hover); }
  .recent-table tr:last-child td { border-bottom: none; }
  .col-title { color: var(--text-primary); }
  .badge {
    font-size: 0.68rem; padding: 2px 6px; border-radius: 4px;
    background: var(--accent-bg); color: var(--accent-text);
    text-transform: capitalize;
  }

  /* ── Now Playing ─────────────────────────────────────────────────────────── */
  .now-playing {
    margin: 0 0 1.5rem;
    padding: 1rem 1.25rem;
    background: rgba(124,106,247,0.07);
    border: 1px solid var(--accent-bg);
    border-radius: 10px;
  }
  .now-playing h2 {
    font-size: 0.78rem; font-weight: 600; color: var(--accent-text);
    text-transform: uppercase; letter-spacing: 0.06em;
    margin-bottom: 0.9rem;
    display: flex; align-items: center; gap: 0.5rem;
  }
  .live-dot {
    display: inline-block; width: 7px; height: 7px;
    border-radius: 50%; background: var(--chart-green);
    animation: pulse 1.4s ease-in-out infinite;
  }
  @media (prefers-reduced-motion: reduce) {
    .live-dot { animation: none; }
  }
  .stream-list { display: flex; flex-direction: column; gap: 0.9rem; }
  /* Card styles live in NowPlayingCard.svelte. */

  /* ── Mobile ────────────────────────────────────────────────────────────── */
  @media (max-width: 768px) {
    .page { padding: 1.25rem 1rem 5rem; }

    .cards {
      grid-template-columns: repeat(2, 1fr);
    }
    .card { padding: 0.85rem 0.9rem; }
    .card-value { font-size: 1.2rem; }

    .grid {
      grid-template-columns: 1fr;
    }
    .panel.wide { grid-column: 1; }
    .panel { padding: 1rem; }

    .bar-chart { gap: 2px; height: 60px; }
    .bar-tip { font-size: 0.55rem; }

    .legend { float: none; display: flex; gap: 0.35rem 0.8rem; margin-top: 0.5rem; }
    .stream-summary { gap: 0.5rem 1.1rem; }
    .stream-stat-value { font-size: 1rem; }
    .hbars.client-streams { grid-auto-flow: row; grid-template-columns: minmax(0, 1fr); }
    .client-streams .hbar-label.user { width: 90px; }

    .top-info { width: 90px; }

    .recent-table { display: block; overflow-x: auto; white-space: nowrap; }
  }
</style>
