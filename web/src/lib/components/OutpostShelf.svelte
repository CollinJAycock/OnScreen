<script lang="ts">
  // What an outpost keeps at home, for everybody who lives there. The one who looks after it
  // has the list of what they picked here too, and its settings (docs/outposts.md).
  import { onDestroy, onMount } from 'svelte';
  import { outpostApi, type Shelf, type ShelfDevice, type ShelfPick, type ShelfTitle } from '#lib/api.ts';
  import { formatBytes } from '#lib/downloads.ts';
  import { duration, fromTime, toTime } from '#lib/outpost.ts';
  import { toast } from '#lib/stores/toast.ts';
  import { i18n, t, type MessageKey } from '#lib/i18n/index.svelte.ts';

  const GB = 1024 ** 3;

  let shelf = $state<Shelf | null>(null);
  let failed = $state('');
  let busy = $state(false);
  let opened = $state(''); // the device whose titles are shown
  let naming = $state('');
  let name = $state('');
  let leaving = $state(false);
  let gone = $state(false);

  // The caretaker's settings, as typed. '' is no limit.
  let space = $state('');
  let limitHours = $state(false);
  let from = $state('');
  let until = $state('');
  let speed = $state('');
  let address = $state('');

  let timer: ReturnType<typeof setInterval> | null = null;

  const message = (e: unknown, key: MessageKey) => (e instanceof Error && e.message ? e.message : t(key));
  const size = (n: number) => formatBytes(n) || '0 B';
  const when = (iso: string) => new Date(iso).toLocaleString();
  const unit = (n: number, u: 'day' | 'hour' | 'minute') => t(`outpost.time.${u}`, { n });

  /** "Lost S1 E4: House of the Rising Sun" */
  function fullName(x: Omit<ShelfTitle, 'size' | 'done'>): string {
    if (!x.parent) return x.year ? `${x.title} (${x.year})` : x.title;
    const place = x.type === 'episode' && x.number != null ? ` ${x.season != null ? `S${x.season} ` : ''}E${x.number}` : '';
    return `${x.parent}${place}: ${x.title}`;
  }
  const problems: Record<string, MessageKey> = {
    no_room: 'outpost.problem.noRoom', changed: 'outpost.problem.changed', unreadable: 'outpost.problem.unreadable',
    damaged: 'outpost.problem.damaged', disk: 'outpost.problem.disk', connection: 'outpost.problem.connection',
  };
  const portOf = (address: string) => /:(\d+)$/.exec(address)?.[1] ?? '80';
  const deviceName = (d: ShelfDevice) => d.label || d.name;

  function fill(s: Shelf) {
    space = s.rules.bytes ? String(Math.round(s.rules.bytes / GB)) : '';
    limitHours = s.rules.from !== null;
    from = toTime(s.rules.from) || '01:00';
    until = toTime(s.rules.until) || '07:00';
    speed = s.rules.kbps ? String(s.rules.kbps / 1000) : '';
    address = s.addresses?.[0] ?? '';
  }

  async function refresh() {
    const first = !shelf;
    shelf = await outpostApi.shelf();
    if (first) fill(shelf);
  }

  onMount(async () => {
    try {
      await refresh();
    } catch (e) {
      failed = message(e, 'outpost.loadFailed');
      return;
    }
    timer = setInterval(() => void refresh().catch(() => {}), 5000);
  });
  onDestroy(() => {
    if (timer) clearInterval(timer);
  });

  async function act(run: () => Promise<unknown>, done?: MessageKey) {
    busy = true;
    try {
      await run();
      if (!gone) await refresh();
      if (done) toast.success(t(done));
    } catch (e) {
      toast.error(message(e, 'outpost.saveFailed'));
    } finally {
      busy = false;
    }
  }

  const save = () =>
    act(
      () =>
        outpostApi.setRules({
          bytes: Number(space) > 0 ? Math.round(Number(space) * GB) : null,
          from: limitHours ? fromTime(from) : null,
          until: limitHours ? fromTime(until) : null,
          kbps: Number(speed) > 0 ? Math.round(Number(speed) * 1000) : null,
        }),
      'outpost.saved',
    );

  const takeOff = (p: ShelfPick) => act(() => (p.type === 'playlist' ? outpostApi.unpinPlaylist(p.id) : outpostApi.takeOff(p.id)));

  const pickName = (p: ShelfPick) => (p.type ? fullName(p) : t('outpost.unknownPick'));

  /** How much of a pick is here. A playlist doesn't say. */
  const progress = (p: ShelfPick) =>
    p.type === 'playlist' ? t('outpost.playlist') : !p.total ? '' : p.kept === p.total ? t('outpost.pin.kept') : p.total === 1 ? t('outpost.pin.waiting') : t('outpost.pin.keptSome', { kept: p.kept, total: p.total });

  const disconnect = () =>
    act(async () => {
      await outpostApi.disconnect();
      gone = true;
      if (timer) clearInterval(timer);
    });
</script>

{#snippet titles(list: ShelfTitle[], note: (x: ShelfTitle) => string)}
  <ul class="titles">
    {#each list as x (x.id)}
      <li>
        <a href="/watch/{x.id}">{fullName(x)}</a>
        <span class="hint">{note(x)}</span>
        <span class="size">{size(x.size)}</span>
      </li>
    {/each}
  </ul>
{/snippet}

<div class="page">
  <h1>{$i18n('outpost.title')}</h1>
  {#if failed}
    <p class="err">{failed}</p>
  {:else if gone}
    <p>{$i18n('outpost.gone')}</p>
  {:else if shelf}
    {@const s = shelf}
    <p class="hint">{$i18n('outpost.intro', { main: s.main })}</p>

    {#if s.problem === 'disk_missing' || s.problem === 'disk_other'}
      <div class="notice bad" role="alert">
        <p>{$i18n(s.problem === 'disk_other' ? 'outpost.diskOther' : 'outpost.diskMissing')}</p>
        {#if s.caretaker}<button class="btn" disabled={busy} onclick={() => act(() => outpostApi.newDisk())}>{$i18n('outpost.newDisk')}</button>{/if}
      </div>
    {:else if s.problem}
      <p class="notice bad" role="alert">{$i18n('outpost.diskFailed')}</p>
    {/if}
    {#if s.locked}
      <p class="notice bad" role="alert">{$i18n('outpost.locked', { days: s.lock_days, main: s.main })}</p>
    {:else if s.offline}
      <p class="notice">{$i18n('outpost.offline', { main: s.main, when: s.since ? when(s.since) : '' })}</p>
    {/if}

    <section>
      <h2>{$i18n('outpost.space')}</h2>
      <div class="bar" role="meter" aria-valuemin="0" aria-valuemax={s.room} aria-valuenow={s.bytes} aria-label={$i18n('outpost.space')}>
        <span style:width="{s.room ? Math.min(100, (100 * s.bytes) / s.room) : 0}%"></span>
      </div>
      <p>{$i18n.n('outpost.used', s.titles, { used: size(s.bytes), room: size(s.room) })}</p>
      {#if s.active}
        {@const left = duration(s.waiting_bytes, s.speed, unit)}
        <p class="now">
          {#if s.copying}
            {$i18n('outpost.copying', { title: fullName(s.copying), percent: s.copying.size ? Math.floor((100 * s.copying.done) / s.copying.size) : 0 })}
          {:else}{$i18n('outpost.copyingHidden')}{/if}
          {#if s.speed}<span class="hint">{$i18n('outpost.speedNow', { speed: ((s.speed * 8) / 1e6).toFixed(1) })}</span>{/if}
        </p>
        {#if left}<p class="hint">{$i18n('outpost.allDone', { time: left, size: size(s.waiting_bytes) })}</p>{/if}
      {:else if s.waiting_count}
        <p class="hint">
          {s.offline
            ? $i18n.n('outpost.waitingOffline', s.waiting_count, { size: size(s.waiting_bytes) })
            : s.paused
              ? $i18n.n('outpost.waitingHours', s.waiting_count, { size: size(s.waiting_bytes), from: toTime(s.rules.from) })
              : $i18n.n('outpost.waiting', s.waiting_count, { size: size(s.waiting_bytes) })}
        </p>
      {:else if s.titles}
        <p class="hint">{$i18n('outpost.upToDate')}</p>
      {/if}
      {#if s.left_count}<p class="warn">{$i18n.n('outpost.noRoomFor', s.left_count)}</p>{/if}
    </section>

    {#if s.caretaker}
      <section>
        <h2>{$i18n('outpost.picks')}</h2>
        <p class="hint">{$i18n('outpost.picksHint')}</p>
        {#if !s.picks}
          <p>{$i18n('outpost.picksOffline', { main: s.main })}</p>
        {:else if s.picks.length}
          <ul class="titles">
            {#each s.picks as p (p.id)}
              <li>
                {#if p.type === 'playlist' || !p.type}<span class="name">{pickName(p)}</span>{:else}<a href="/watch/{p.id}">{fullName(p)}</a>{/if}
                <span class="hint">{progress(p)}</span>
                <button class="link" disabled={busy} aria-label={$i18n('outpost.takeOffTitle', { title: pickName(p) })} onclick={() => takeOff(p)}>{$i18n('outpost.takeOff')}</button>
              </li>
            {/each}
          </ul>
        {:else}<p>{$i18n('outpost.picksNone')}</p>{/if}
        {#if s.unpicked}
          <p class="warn">{$i18n.n('outpost.unpickedCount', s.unpicked, { size: size(s.unpicked_bytes) })}</p>
          <button class="btn" disabled={busy || !s.picks} onclick={() => act(() => outpostApi.takeOffRest())}>{$i18n('outpost.unpickedRemove')}</button>
        {/if}
      </section>
    {/if}

    {#if s.devices.length}
      <section>
        <h2>{$i18n('outpost.devices')}</h2>
        <p class="hint">{$i18n('outpost.devicesHint')}</p>
        <ul class="devices">
          {#each s.devices as d (d.id)}
            <li>
              {#if naming === d.id}
                <form onsubmit={(e) => { e.preventDefault(); void act(async () => { await outpostApi.labelDevice(d.id, name); naming = ''; }); }}>
                  <input type="text" maxlength="60" bind:value={name} aria-label={$i18n('outpost.deviceName')} placeholder={d.name} />
                  <button class="btn" disabled={busy}>{$i18n('outpost.save')}</button>
                </form>
              {:else}
                <strong>{deviceName(d)}</strong>
                {#if s.caretaker && d.address}<span class="hint">{d.address}</span>{/if}
                {#if d.fails.length}
                  <button class="link" aria-expanded={opened === d.id} onclick={() => (opened = opened === d.id ? '' : d.id)}>{$i18n.n('outpost.fails', d.fails.length)}</button>
                {:else}<span class="ok">{$i18n('outpost.allPlay')}</span>{/if}
                {#if s.caretaker}
                  <span class="tools">
                    <button class="link" onclick={() => { naming = d.id; name = d.label; }}>{$i18n('outpost.rename')}</button>
                    <button class="link" disabled={busy} onclick={() => act(() => outpostApi.forgetDevice(d.id))}>{$i18n('outpost.forget')}</button>
                  </span>
                {/if}
              {/if}
              {#if opened === d.id}{@render titles(d.fails, () => '')}{/if}
            </li>
          {/each}
        </ul>
      </section>
    {/if}

    {#if s.home}
      {@const at = s.home}
      <section>
        <h2>{$i18n('outpost.reach')}</h2>
        {#if at.addresses.length}<p>{$i18n('outpost.reachAt', { addresses: at.addresses.join(', '), main: s.main })}</p>
        {:else if at.secure}<p>{$i18n('outpost.reachSecure')}</p>
        {:else}<p>{$i18n('outpost.reachUnknown')}</p>{/if}
        {#if at.misses.length}
          <div class="notice" role="alert">
            <p>{$i18n('outpost.misses', { main: s.main })}</p>
            <ul class="misses">
              {#each at.misses as m, i (i)}<li>{$i18n('outpost.missed', { device: m.device, when: when(m.at) })}</li>{/each}
            </ul>
            <p class="hint">{$i18n('outpost.missesWhy', { port: portOf(at.misses[0].address) })}</p>
          </div>
        {:else if at.addresses.length && s.devices.length < 2}
          <p class="warn">{$i18n('outpost.reachNobody', { address: at.addresses[0] })}</p>
        {/if}
      </section>
    {/if}

    <section>
      <h2>{$i18n('outpost.kept')}</h2>
      {#if !s.caretaker}<p class="hint">{$i18n('outpost.keptHint')}</p>{/if}
      {#if s.kept.length}
        {@render titles(s.kept, (x) => (s.caretaker && x.unpicked ? $i18n('outpost.unpicked') : x.watched ? $i18n('outpost.watched') : ''))}
      {:else}<p>{$i18n('outpost.nothing')}</p>{/if}
      {#if s.hidden}<p class="hint">{$i18n.n('outpost.hidden', s.hidden, { size: size(s.hidden_bytes) })}</p>{/if}
    </section>

    {#if s.waiting.length}
      <section>
        <h2>{$i18n('outpost.next')}</h2>
        {@render titles(s.waiting, (x) => (x.problem && problems[x.problem] ? $i18n(problems[x.problem]) : ''))}
      </section>
    {/if}
    {#if s.left.length}
      <section>
        <h2>{$i18n('outpost.left')}</h2>
        {@render titles(s.left, (x) => (x.problem && problems[x.problem] ? $i18n(problems[x.problem]) : ''))}
      </section>
    {/if}

    {#if s.caretaker}
      <section>
        <h2>{$i18n('outpost.settings')}</h2>
        <form onsubmit={(e) => { e.preventDefault(); void save(); }}>
          <label class="field">{$i18n('outpost.limitSpace')}
            <input type="number" min="1" step="1" bind:value={space} placeholder={$i18n('outpost.wholeDisk')} />
          </label>
          <label class="field">{$i18n('outpost.limitSpeed')}
            <input type="number" min="0.1" step="any" bind:value={speed} placeholder={$i18n('outpost.noLimit')} />
          </label>
          <label class="check"><input type="checkbox" bind:checked={limitHours} /><span>{$i18n('outpost.limitHours')}</span></label>
          {#if limitHours}
            <div class="hours">
              <label>{$i18n('outpost.from')} <input type="time" bind:value={from} required /></label>
              <label>{$i18n('outpost.until')} <input type="time" bind:value={until} required /></label>
            </div>
          {/if}
          <button class="btn primary" disabled={busy}>{$i18n('outpost.save')}</button>
        </form>
        {#if s.converts}<p class="hint">{$i18n(s.converts.uhd >= 1.2 ? 'outpost.converts.all' : s.converts.hd >= 1.2 ? 'outpost.converts.hd' : 'outpost.converts.none')}</p>{/if}

        <form class="apart" onsubmit={(e) => { e.preventDefault(); void act(() => outpostApi.setMain(address), 'outpost.saved'); }}>
          <label class="field">{$i18n('outpost.address', { main: s.main })}
            <input type="text" bind:value={address} autocomplete="off" spellcheck="false" placeholder="tv.example.com:7369" />
            <span class="hint">{$i18n('outpost.addressHint')}</span>
          </label>
          <button class="btn" disabled={busy}>{$i18n('outpost.save')}</button>
        </form>

        <div class="apart">
          {#if leaving}
            <div role="alertdialog" aria-label={$i18n('outpost.disconnectQuestion', { main: s.main })}>
              <p class="warn">{$i18n('outpost.disconnectQuestion', { main: s.main })}</p>
              <button class="btn danger" disabled={busy} onclick={disconnect}>{$i18n('outpost.disconnect')}</button>
              <button class="btn" onclick={() => (leaving = false)}>{$i18n('outpost.cancel')}</button>
            </div>
          {:else}<button class="btn danger" onclick={() => (leaving = true)}>{$i18n('outpost.disconnect')}</button>{/if}
        </div>
      </section>
    {/if}
  {/if}
</div>

<style>
  .page { padding: 2rem 2.5rem 5rem; max-width: 60rem; }
  h1 { font-size: 1.4rem; margin: 0 0 0.3rem; }
  h2 { font-size: 0.95rem; margin: 0 0 0.5rem; font-weight: 600; }
  p { margin: 0.35rem 0; font-size: 0.88rem; color: var(--text-secondary); }
  section { background: var(--bg-elevated); border: 1px solid var(--border); border-radius: 10px; padding: 1.1rem 1.25rem; margin-top: 1rem; }
  .hint { color: var(--text-muted); font-size: 0.78rem; line-height: 1.45; }
  .err { color: var(--error); }
  .warn { border-left: 3px solid var(--warning); padding-left: 0.7rem; }
  .notice { border: 1px solid var(--border-strong); border-left: 3px solid var(--warning); border-radius: 7px; padding: 0.6rem 0.9rem; margin-top: 1rem; }
  .notice.bad { border-left-color: var(--error); }
  .bar { height: 8px; border-radius: 999px; background: var(--bg-hover); overflow: hidden; }
  .bar span { display: block; height: 100%; background: var(--accent); }
  .now { color: var(--text-primary); }
  ul { list-style: none; margin: 0.5rem 0 0; padding: 0; }
  .misses { margin: 0.3rem 0 0.5rem; padding-left: 1.1rem; list-style: disc; font-size: 0.86rem; }
  .titles { max-height: 22rem; overflow-y: auto; }
  .titles li { display: flex; gap: 0.8rem; align-items: baseline; padding: 0.35rem 0; border-top: 1px solid var(--border); font-size: 0.85rem; }
  .titles .name { flex: 1; min-width: 0; overflow-wrap: anywhere; }
  .titles a { color: var(--text-primary); text-decoration: none; flex: 1; min-width: 0; overflow-wrap: anywhere; }
  .titles a:hover { color: var(--accent-ink); }
  .size { color: var(--text-muted); font-size: 0.78rem; white-space: nowrap; }
  .devices > li { padding: 0.55rem 0; border-top: 1px solid var(--border); font-size: 0.86rem; }
  .devices .tools { float: right; }
  .ok { color: var(--success); font-size: 0.8rem; }
  .link { background: none; border: 0; padding: 0; margin-left: 0.5rem; color: var(--accent-ink); font-size: 0.8rem; cursor: pointer; text-decoration: underline; }
  .check { display: flex; align-items: center; gap: 0.5rem; margin-top: 0.6rem; font-size: 0.86rem; cursor: pointer; }
  .check input { accent-color: var(--accent); }
  .field { display: flex; flex-direction: column; gap: 0.3rem; margin-top: 0.8rem; max-width: 24rem; font-size: 0.78rem; color: var(--text-secondary); }
  .hours { display: flex; gap: 1rem; margin-top: 0.5rem; font-size: 0.8rem; }
  .apart { border-top: 1px solid var(--border); margin-top: 1.2rem; padding-top: 0.6rem; }
  input[type='text'], input[type='number'], input[type='time'] {
    padding: 0.48rem 0.7rem; border-radius: 7px; border: 1px solid var(--border-strong); background: var(--input-bg);
    color: var(--text-primary); font-family: inherit; font-size: 0.85rem; box-sizing: border-box;
  }
  .btn { margin-top: 0.8rem; padding: 0.42rem 0.85rem; border-radius: 7px; border: 1px solid var(--border-strong); background: transparent; color: var(--text-primary); font-size: 0.8rem; cursor: pointer; }
  .btn:hover:not(:disabled) { background: var(--bg-hover); }
  .btn:disabled { opacity: 0.5; cursor: not-allowed; }
  .btn.primary { background: var(--accent); color: #fff; border-color: transparent; }
  .btn.danger { color: var(--error); border-color: var(--error); }
  @media (max-width: 600px) { .page { padding: 1.2rem 1rem 4rem; } .titles li { flex-wrap: wrap; } }
</style>
