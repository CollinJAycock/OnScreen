<script lang="ts">
  // Settings ▸ Linked servers ▸ Outposts: small servers of this one in the homes of
  // people with accounts here. An admin picks the household and makes a setup code.
  import { onDestroy, onMount } from 'svelte';
  import { outpostsApi, type LinkInvite, type Outpost, type OutpostAccount, type OutpostsView } from '#lib/api.ts';
  import { toast } from '#lib/stores/toast.ts';
  import { i18n, t } from '#lib/i18n/index.svelte.ts';
  import { linkProblem, linkStateLabel, linkTone } from '#lib/linkedServers.ts';

  let view = $state<OutpostsView | null>(null);
  const people = $derived(view?.people ?? []);
  let failed = $state('');

  // The household being picked: for a new code, or for the outpost `editing`.
  let chosen = $state<string[]>([]);
  let caretaker = $state('');
  let editing = $state('');
  let label = $state('');
  let removing = $state('');
  let busy = $state(false);
  let code = $state<(LinkInvite & { code: string }) | null>(null);

  let timer: ReturnType<typeof setInterval> | null = null;

  const message = (e: unknown, key: Parameters<typeof t>[0]) => (e instanceof Error && e.message ? e.message : t(key));
  const names = (a: OutpostAccount[]) => a.map((x) => x.username).join(', ');
  const when = (iso: string) => new Date(iso).toLocaleString();

  async function refresh() {
    view = await outpostsApi.get();
    if (code && !view.codes.some((c) => c.id === code?.id)) code = null; // used, or withdrawn
  }

  onMount(async () => {
    try {
      await refresh();
    } catch (e) {
      failed = message(e, 'settings.outposts.loadFailed');
      return;
    }
    timer = setInterval(() => void refresh().catch(() => {}), 5000);
  });
  onDestroy(() => {
    if (timer) clearInterval(timer);
  });

  async function act(run: () => Promise<unknown>, problem: Parameters<typeof t>[0]) {
    busy = true;
    try {
      await run();
      await refresh();
    } catch (e) {
      toast.error(message(e, problem));
    } finally {
      busy = false;
    }
  }

  function pick(accounts: OutpostAccount[] = []) {
    chosen = accounts.map((a) => a.id);
    caretaker = accounts.find((a) => a.caretaker)?.id ?? '';
  }

  function edit(o: Outpost) {
    code = null;
    removing = '';
    editing = o.id;
    label = o.label;
    pick(o.accounts);
  }

  function stop() {
    editing = '';
    pick();
  }

  // Whoever is taken off can't look after the box any more.
  const household = () => ({ accounts: chosen, caretaker: chosen.includes(caretaker) ? caretaker : null });

  const create = () =>
    act(async () => {
      code = await outpostsApi.createCode(household());
      pick();
    }, 'settings.outposts.createFailed');

  const save = (id: string) =>
    act(async () => {
      await outpostsApi.update(id, { label, ...household() });
      stop();
    }, 'settings.outposts.saveFailed');

  async function copy(text: string) {
    try {
      await navigator.clipboard.writeText(text);
      toast.success(t('settings.main.copied'));
    } catch {
      toast.error(t('settings.links.copyFailed'));
    }
  }
</script>

{#snippet picker()}
  <fieldset>
    <legend>{$i18n('settings.outposts.who')}</legend>
    <p class="hint">{$i18n('settings.outposts.whoHint')}</p>
    {#each people as p (p.id)}
      <label class="check"><input type="checkbox" value={p.id} bind:group={chosen} disabled={busy} /><span>{p.username}</span></label>
    {/each}
    {#if people.some((p) => p.admin && chosen.includes(p.id))}
      <p class="hint warn">{$i18n('settings.outposts.adminHint', { people: names(people.filter((p) => p.admin && chosen.includes(p.id))) })}</p>
    {/if}
  </fieldset>
  {#if chosen.length}
    <label class="field">
      {$i18n('settings.outposts.caretaker')}
      <select value={caretaker} onchange={(e) => (caretaker = e.currentTarget.value)} disabled={busy}>
        <option value="">{$i18n('settings.outposts.nobody')}</option>
        {#each people.filter((p) => chosen.includes(p.id)) as p (p.id)}<option value={p.id}>{p.username}</option>{/each}
      </select>
      <span class="hint">{$i18n('settings.outposts.caretakerHint')}</span>
    </label>
  {/if}
{/snippet}

<section>
  <header>
    <h2>{$i18n('settings.outposts.title')}</h2>
    <p class="hint">{$i18n('settings.outposts.intro')}</p>
  </header>
  {#if failed}
    <p class="err">{failed}</p>
  {:else if view}
    {#if view.outposts.length}
      <ul>
        {#each view.outposts as o (o.id)}
          {@const name = o.name || $i18n('settings.links.unnamed')}
          <li>
            <div class="row"><strong>{name}</strong><span class="chip {linkTone(o)}">{linkStateLabel(o, $i18n)}</span></div>
            {#if linkProblem(o, $i18n)}<p class="hint">{linkProblem(o, $i18n)}</p>{/if}
            <p class="hint">
              {$i18n('settings.outposts.for', { people: names(o.accounts) })}
              {#each o.accounts.filter((a) => a.caretaker) as a (a.id)}· {$i18n('settings.outposts.caretakerIs', { name: a.username })}{/each}
              {#if !o.connected && o.last_seen_at}· {$i18n('settings.links.lastSeen', { when: when(o.last_seen_at) })}{/if}
              {#if o.version}· OnScreen {o.version}{/if}
            </p>
            {#if editing === o.id}
              <label class="field">{$i18n('settings.outposts.name')}<input type="text" maxlength="64" bind:value={label} placeholder={o.peer_name} disabled={busy} /></label>
              {@render picker()}
              <div class="actions">
                <button class="btn btn-primary" disabled={busy || !chosen.length} onclick={() => save(o.id)}>{$i18n('settings.outposts.save')}</button>
                <button class="btn" onclick={stop}>{$i18n('settings.outposts.cancel')}</button>
              </div>
            {:else if removing === o.id}
              <div class="actions" role="alertdialog" aria-label={$i18n('settings.outposts.removeQuestion', { name })}>
                <span class="hint">{$i18n('settings.outposts.removeQuestion', { name })}</span>
                <button class="btn btn-danger" disabled={busy} onclick={() => act(() => outpostsApi.remove(o.id), 'settings.outposts.removeFailed')}>{$i18n('settings.outposts.remove')}</button>
                <button class="btn" onclick={() => (removing = '')}>{$i18n('settings.outposts.cancel')}</button>
              </div>
            {:else}
              <div class="actions">
                {#if o.status === 'active'}<button class="btn" disabled={busy} onclick={() => edit(o)}>{$i18n('settings.outposts.edit')}</button>{/if}
                <button class="btn" disabled={busy} onclick={() => { stop(); removing = o.id; }}>{$i18n('settings.outposts.remove')}</button>
              </div>
            {/if}
          </li>
        {/each}
      </ul>
    {/if}

    {#if !view.ready}
      <p class="warn">{$i18n('settings.outposts.notReady')}</p>
    {:else if !editing}
      {#if code}
        <div class="code">
          <textarea readonly rows="4" aria-label={$i18n('settings.outposts.code')} value={code.code} onfocus={(e) => e.currentTarget.select()}></textarea>
          <button class="btn" onclick={() => copy(code?.code ?? '')}>{$i18n('settings.main.copy')}</button>
        </div>
        <p class="hint">{$i18n('settings.outposts.codeOnce', { when: when(code.expires_at) })}</p>
      {/if}
      {@render picker()}
      <div class="actions">
        <button class="btn btn-primary" disabled={busy || !chosen.length} onclick={create}>{busy ? $i18n('settings.outposts.creating') : $i18n('settings.outposts.create')}</button>
      </div>
    {/if}
    {#each view.codes as c (c.id)}
      <div class="open">
        <span class="hint">{$i18n('settings.outposts.openCode', { people: names(c.accounts), when: when(c.expires_at) })}</span>
        <button class="btn" disabled={busy} onclick={() => act(() => outpostsApi.withdrawCode(c.id), 'settings.outposts.withdrawFailed')}>{$i18n('settings.outposts.withdraw')}</button>
      </div>
    {/each}
  {/if}
</section>

<style>
  section { background: var(--bg-elevated); border: 1px solid var(--border); border-radius: 10px; padding: 1.1rem 1.25rem; }
  h2 { font-size: 0.95rem; margin: 0 0 0.5rem; font-weight: 600; color: var(--text-primary); }
  p { margin: 0.3rem 0; }
  .hint { color: var(--text-muted); font-size: 0.78rem; line-height: 1.45; }
  .err { color: var(--error); font-size: 0.85rem; }
  .warn { font-size: 0.8rem; color: var(--text-secondary); border-left: 3px solid var(--warning); padding: 0.3rem 0 0.3rem 0.7rem; margin: 0.6rem 0; }
  ul { list-style: none; margin: 0 0 1rem; padding: 0; }
  li { padding: 0.8rem 0; border-top: 1px solid var(--border); }
  .row, .actions, .open { display: flex; flex-wrap: wrap; align-items: center; gap: 0.5rem; }
  .row { font-size: 0.88rem; color: var(--text-primary); }
  .actions { margin-top: 0.7rem; }
  .open { margin-top: 0.6rem; justify-content: space-between; }
  .chip { font-size: 0.72rem; padding: 0.1rem 0.5rem; border: 1px solid var(--border); border-radius: 999px; }
  .chip.ok { color: var(--success); }
  .chip.warn { color: var(--warning); margin: 0; }
  .chip.off { color: var(--text-muted); }
  fieldset { border: 0; margin: 0.9rem 0 0; padding: 0; }
  legend, .field { font-size: 0.78rem; color: var(--text-secondary); padding: 0; }
  .field { display: flex; flex-direction: column; gap: 0.3rem; margin-top: 0.9rem; max-width: 24rem; }
  .check { display: flex; align-items: center; gap: 0.5rem; margin-top: 0.4rem; font-size: 0.85rem; color: var(--text-primary); cursor: pointer; }
  .check input { accent-color: var(--accent); }
  input[type='text'], select, textarea {
    padding: 0.48rem 0.7rem; border-radius: 7px; border: 1px solid var(--border-strong); background: var(--input-bg);
    color: var(--text-primary); font-family: inherit; font-size: 0.85rem; width: 100%; box-sizing: border-box;
  }
  .code { display: flex; gap: 0.5rem; align-items: flex-start; margin-top: 0.6rem; }
  .code textarea { font-family: monospace; font-size: 0.75rem; }
  .btn { padding: 0.42rem 0.85rem; border-radius: 7px; border: 1px solid var(--border-strong); background: transparent; color: var(--text-primary); font-size: 0.8rem; cursor: pointer; }
  .btn:hover:not(:disabled) { background: var(--bg-hover); }
  .btn:disabled { opacity: 0.5; cursor: not-allowed; }
  .btn-primary { background: var(--accent); color: #fff; border-color: transparent; }
  .btn-primary:hover:not(:disabled) { background: var(--accent-hover); }
  .btn-danger { color: var(--error); border-color: var(--error); }
</style>
