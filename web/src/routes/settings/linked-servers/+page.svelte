<script lang="ts">
  // Settings ▸ Linked servers: link this server with another home's OnScreen
  // server. One of the two needs an open port; whoever can reach the other
  // connects. Linking takes an invite code from one side and an approval by
  // the admin who sent it.
  import { onDestroy, onMount } from 'svelte';
  import { linksApi, type LinkedServer, type LinkInvite, type LinkProblem, type LinksView } from '#lib/api.ts';
  import { toast } from '#lib/stores/toast.ts';
  import { t, i18n } from '#lib/i18n/index.svelte.ts';
  import { externalPortError } from '#lib/remoteAccess.ts';
  import LinkSharing from '#lib/components/LinkSharing.svelte';
  import Outposts from '#lib/components/Outposts.svelte';
  import { linkProblem, linkProblemReason, linkStateLabel, linkTone, portState, webAddress, withWebAddress } from '#lib/linkedServers.ts';

  let loading = $state(true);
  let error = $state('');
  let view = $state<LinksView | null>(null);

  // The settings form.
  let enabled = $state(false);
  let name = $state('');
  let accept = $state(false);
  let addresses = $state('');
  let mapPort = $state(false);
  let externalPort = $state<number | null>(null);
  let saving = $state(false);

  // Linking.
  let invite = $state<(LinkInvite & { code: string }) | null>(null);
  let inviting = $state(false);
  let code = $state('');
  let theirAddress = $state('');
  let accepting = $state(false);
  let reply = $state<{ code: string; name: string; problem?: LinkProblem } | null>(null);

  // One link at a time can be edited or asked about.
  let busy = $state('');
  let editing = $state('');
  let editLabel = $state('');
  let editAddresses = $state('');
  let removing = $state('');

  let timer: ReturnType<typeof setInterval> | null = null;

  const lines = (s: string) => s.split(/[\n,]/).map((a) => a.trim()).filter(Boolean);
  // Where the page is open is this server's web address, unless that is inside the home.
  let web = $state('');
  const throughWeb = $derived(lines(addresses).some((a) => /^https:\/\//i.test(a)));
  function chooseWeb(on: boolean) {
    addresses = withWebAddress(lines(addresses), web, on).join('\n');
  }
  const portErr = $derived(externalPortError(externalPort ?? 0, $i18n));
  const dirty = $derived.by(() => {
    if (!view) return false;
    const s = view.settings;
    return (
      enabled !== s.enabled || name !== s.name || accept !== s.accept || mapPort !== s.map_port ||
      (externalPort ?? 0) !== s.external_port || lines(addresses).join('\n') !== s.addresses.join('\n')
    );
  });
  const port = $derived(view ? portState(view) : 'off');
  const requests = $derived(view?.links.filter((l) => l.status === 'awaiting_approval') ?? []);
  const links = $derived(view?.links.filter((l) => l.status !== 'awaiting_approval') ?? []);

  function apply(v: LinksView) {
    view = v;
    enabled = v.settings.enabled;
    name = v.settings.name || v.suggested_name || '';
    accept = v.settings.accept;
    addresses = v.settings.addresses.join('\n');
    web = webAddress(v.settings.addresses, location.origin);
    mapPort = v.settings.map_port;
    externalPort = v.settings.external_port || null;
  }

  const message = (e: unknown, key: Parameters<typeof t>[0]) => (e instanceof Error && e.message ? e.message : t(key));

  async function load() {
    try {
      apply(await linksApi.get());
      error = '';
    } catch (e) {
      error = message(e, 'settings.links.loadFailed');
    } finally {
      loading = false;
    }
  }

  // Everything but the form, so unsaved edits stay.
  async function refresh() {
    if (saving || !view) return;
    try {
      view = await linksApi.get();
      if (invite && !view.invites.some((i) => i.id === invite?.id)) invite = null;
    } catch {
      // Transient: the next tick retries.
    }
  }

  onMount(() => {
    void load();
    timer = setInterval(refresh, 5000);
  });
  onDestroy(() => {
    if (timer) clearInterval(timer);
  });

  async function save() {
    if (portErr) return;
    saving = true;
    try {
      apply(
        await linksApi.updateSettings({
          enabled, name: name.trim(), accept, addresses: lines(addresses), map_port: mapPort, external_port: externalPort ?? 0,
        }),
      );
      toast.success(t('settings.links.saved'));
    } catch (e) {
      toast.error(message(e, 'settings.links.saveFailed'));
    } finally {
      saving = false;
    }
  }

  async function createInvite() {
    inviting = true;
    try {
      invite = await linksApi.invite();
      await refresh();
    } catch (e) {
      toast.error(message(e, 'settings.links.inviteFailed'));
    } finally {
      inviting = false;
    }
  }

  async function withdraw(id: string) {
    busy = id;
    try {
      await linksApi.withdrawInvite(id);
      if (invite?.id === id) invite = null;
      await refresh();
    } catch (e) {
      toast.error(message(e, 'settings.links.withdrawFailed'));
    } finally {
      busy = '';
    }
  }

  async function useCode() {
    accepting = true;
    reply = null;
    try {
      const r = await linksApi.accept({ code, address: theirAddress.trim() || undefined });
      if (r.reply_code) reply = { code: r.reply_code, name: r.link.name, problem: r.problem };
      else toast.success(r.link.status === 'active' ? t('settings.links.linkedNow', { name: r.link.name }) : t('settings.links.nowApprove', { name: r.link.name }));
      code = '';
      theirAddress = '';
      await refresh();
    } catch (e) {
      toast.error(message(e, 'settings.links.codeFailed'));
    } finally {
      accepting = false;
    }
  }

  async function act(id: string, run: () => Promise<unknown>, failed: Parameters<typeof t>[0]) {
    busy = id;
    try {
      await run();
      editing = '';
      removing = '';
      await refresh();
    } catch (e) {
      toast.error(message(e, failed));
    } finally {
      busy = '';
    }
  }

  function edit(l: LinkedServer) {
    removing = '';
    editing = l.id;
    editLabel = l.label;
    editAddresses = l.addresses.join('\n');
  }

  async function copy(text: string) {
    try {
      await navigator.clipboard.writeText(text);
      toast.success(t('settings.main.copied'));
    } catch {
      toast.error(t('settings.links.copyFailed'));
    }
  }

  const when = (iso?: string) => (iso ? new Date(iso).toLocaleString() : '');
</script>

<svelte:head><title>{$i18n('settings.links.pageTitle')}</title></svelte:head>

{#snippet codeBox(text: string, label: string)}
  <div class="code">
    <textarea readonly rows="4" aria-label={label} value={text} onfocus={(e) => e.currentTarget.select()}></textarea>
    <button class="btn" onclick={() => copy(text)}>{$i18n('settings.main.copy')}</button>
  </div>
{/snippet}

{#snippet remove(l: LinkedServer, ask: string, question: string, yes: string)}
  {#if removing === l.id}
    <div class="confirm" role="alertdialog" aria-label={question}>
      <span>{question}</span>
      <button class="btn btn-danger" disabled={busy === l.id} onclick={() => act(l.id, () => linksApi.remove(l.id), 'settings.links.removeFailed')}>{yes}</button>
      <button class="btn" onclick={() => (removing = '')}>{$i18n('settings.links.cancel')}</button>
    </div>
  {:else}
    <button class="btn" disabled={busy === l.id} onclick={() => { editing = ''; removing = l.id; }}>{ask}</button>
  {/if}
{/snippet}

{#if loading}
  <div class="skeleton-block"></div>
{:else if error || !view}
  <p class="error">{error || $i18n('settings.links.loadFailed')}</p>
{:else}
  <div class="wrap">
    {#each requests as l (l.id)}
      <section class="request">
        <h2>{$i18n('settings.links.requestTitle', { name: l.name || $i18n('settings.links.unnamed') })}</h2>
        <p class="hint">{$i18n('settings.links.requestHint')}</p>
        <p class="mono finger">{l.fingerprint}</p>
        <div class="actions">
          <button class="btn btn-primary" disabled={busy === l.id} onclick={() => act(l.id, () => linksApi.approve(l.id), 'settings.links.approveFailed')}>
            {$i18n('settings.links.approve')}
          </button>
          {@render remove(l, $i18n('settings.links.turnDown'), $i18n('settings.links.turnDownQuestion'), $i18n('settings.links.turnDown'))}
        </div>
      </section>
    {/each}

    <section>
      <header>
        <h2>{$i18n('settings.links.title')}</h2>
        <p class="hint">{$i18n('settings.links.intro')}</p>
      </header>

      <label class="check">
        <input type="checkbox" bind:checked={enabled} disabled={saving} />
        <span>{$i18n('settings.links.enable')}</span>
      </label>

      {#if enabled}
        <label class="field">
          {$i18n('settings.links.name')}
          <input type="text" maxlength="64" bind:value={name} disabled={saving} placeholder={$i18n('settings.links.namePlaceholder')} />
          <span class="hint">{$i18n('settings.links.nameHint')}</span>
        </label>

        <label class="check">
          <input type="checkbox" bind:checked={accept} disabled={saving} />
          <span>{$i18n('settings.links.accept')}<span class="hint block">{$i18n('settings.links.acceptHint')}</span></span>
        </label>

        {#if accept}
          <div class="sub">
            {#if web || throughWeb}
              <label class="check">
                <input type="checkbox" checked={throughWeb} onchange={(e) => chooseWeb(e.currentTarget.checked)} disabled={saving} />
                <span>{$i18n('settings.links.web', { address: webAddress(lines(addresses), '') || web })}<span class="hint block">{$i18n('settings.links.webHint')}</span></span>
              </label>
            {:else}
              <p class="hint">{$i18n('settings.links.webElsewhere')}</p>
            {/if}
            <label class="field">
              {$i18n('settings.links.addresses')}
              <textarea rows="2" bind:value={addresses} disabled={saving} placeholder="home.example.net"></textarea>
              <span class="hint">{$i18n('settings.links.addressesHint')}</span>
            </label>
            <label class="check">
              <input type="checkbox" bind:checked={mapPort} disabled={saving} />
              <span>{$i18n('settings.links.mapPort')}<span class="hint block">{$i18n('settings.links.portHint', { port: String(view.listen_port) })}</span></span>
            </label>
            <label class="field narrow">
              {$i18n('settings.links.externalPort')}
              <input type="number" min="1" max="65535" placeholder={String(view.listen_port)} bind:value={externalPort} disabled={saving} />
              {#if portErr}<span class="field-error">{portErr}</span>{:else}<span class="hint">{$i18n('settings.links.externalPortHint', { port: String(view.listen_port) })}</span>{/if}
            </label>
          </div>
        {/if}
      {/if}

      <div class="actions">
        <button class="btn btn-primary" disabled={saving || !dirty || !!portErr || (enabled && !name.trim())} onclick={save}>
          {saving ? $i18n('settings.links.saving') : $i18n('settings.links.save')}
        </button>
      </div>

      {#if view.settings.enabled}
        <dl class="facts">
          <dt>{$i18n('settings.links.thisServer')}</dt>
          <dd class="mono finger">{view.fingerprint}</dd>
          {#if view.settings.accept}
            <dt>{$i18n('settings.links.port')}</dt>
            <dd class={{ ok: port === 'open', err: port === 'failed' || port === 'closed' || port === 'web_closed' || port === 'shared' }}>
              {#if port === 'failed'}{$i18n('settings.links.portFailed', { port: String(view.listen_port), error: view.listen_error ?? '' })}
              {:else if port === 'open'}{$i18n('settings.links.portOpen', { address: view.port.address ?? '', name: view.port.by ?? '' })}
              {:else if port === 'closed'}{$i18n('settings.links.portClosed', { name: view.port.by ?? '' })}
              {:else if port === 'web_closed'}{$i18n('settings.links.webClosed', { name: view.port.by ?? '' })}
              {:else if port === 'shared'}{$i18n('settings.links.portShared')}
              {:else if port === 'nowhere'}{$i18n('settings.links.portNowhere')}
              {:else}{$i18n('settings.links.portUnknown')}{/if}
            </dd>
            {#if view.reachable.length}
              <dt>{$i18n('settings.links.reachable')}</dt>
              <dd class="mono">{view.reachable.join(', ')}</dd>
            {/if}
            {#if view.router?.last_error}
              <dt>{$i18n('settings.links.router')}</dt>
              <dd class="err">{view.router.last_error}</dd>
            {/if}
          {/if}
        </dl>
      {/if}
    </section>

    {#if view.settings.enabled}
      {#if links.length}
        <section>
          <header><h2>{$i18n('settings.links.listTitle')}</h2></header>
          <ul class="links">
            {#each links as l (l.id)}
              <li>
                <div class="row">
                  <strong>{l.name || $i18n('settings.links.unnamed')}</strong>
                  {#if l.label && l.peer_name && l.label !== l.peer_name}<span class="hint">{l.peer_name}</span>{/if}
                  <span class="chip {linkTone(l)}">{linkStateLabel(l, $i18n)}</span>
                </div>
                {#if linkProblem(l, $i18n)}<p class="warn">{linkProblem(l, $i18n)}</p>{/if}
                <p class="hint">
                  {#if l.connected}
                    {l.outbound ? $i18n('settings.links.weConnected', { address: l.address ?? '' }) : $i18n('settings.links.theyConnected', { address: l.address ?? '' })}
                    {#if l.rtt_ms}· {$i18n('settings.links.rtt', { ms: l.rtt_ms })}{/if}
                  {:else if l.status === 'awaiting_peer'}{$i18n('settings.links.awaitingHint')}
                  {:else if l.last_seen_at}{$i18n('settings.links.lastSeen', { when: when(l.last_seen_at) })}{/if}
                  {#if l.version}· OnScreen {l.version}{/if}
                </p>
                {#if editing === l.id}
                  <div class="sub">
                    <label class="field">
                      {$i18n('settings.links.label')}
                      <input type="text" maxlength="64" bind:value={editLabel} placeholder={l.peer_name} />
                    </label>
                    <label class="field">
                      {$i18n('settings.links.theirAddresses')}
                      <textarea rows="2" bind:value={editAddresses} placeholder={l.learned_addresses[0] ?? ''}></textarea>
                      <span class="hint">{$i18n('settings.links.theirAddressesHint')}</span>
                    </label>
                    <p class="mono finger hint">{l.fingerprint}</p>
                    <div class="actions">
                      <button class="btn btn-primary" disabled={busy === l.id}
                              onclick={() => act(l.id, () => linksApi.update(l.id, { label: editLabel, addresses: lines(editAddresses) }), 'settings.links.saveFailed')}>
                        {$i18n('settings.links.save')}
                      </button>
                      <button class="btn" onclick={() => (editing = '')}>{$i18n('settings.links.cancel')}</button>
                    </div>
                  </div>
                {:else}
                  <div class="actions">
                    {#if l.status !== 'ended'}<button class="btn" onclick={() => edit(l)}>{$i18n('settings.links.edit')}</button>{/if}
                    {@render remove(l,
                      l.status === 'ended' ? $i18n('settings.links.removeEnded') : $i18n('settings.links.unlink'),
                      l.status === 'ended' ? $i18n('settings.links.removeEndedQuestion') : $i18n('settings.links.unlinkQuestion', { name: l.name }),
                      l.status === 'ended' ? $i18n('settings.links.removeEnded') : $i18n('settings.links.unlink'))}
                  </div>
                {/if}
                {#if l.status === 'active'}<LinkSharing linkId={l.id} name={l.name || $i18n('settings.links.unnamed')} />{/if}
              </li>
            {/each}
          </ul>
        </section>
      {/if}

      <section>
        <header>
          <h2>{$i18n('settings.links.inviteTitle')}</h2>
          <p class="hint">{$i18n('settings.links.inviteHint')}</p>
        </header>
        {#if invite}
          {@render codeBox(invite.code, $i18n('settings.links.inviteCode'))}
          <p class="hint">{$i18n('settings.links.inviteOnce', { when: when(invite.expires_at) })}</p>
          {#if !view.reachable.length}<p class="warn">{$i18n('settings.links.inviteClosed')}</p>{/if}
        {/if}
        <div class="actions">
          <button class={['btn', !invite && 'btn-primary']} disabled={inviting} onclick={createInvite}>
            {invite ? $i18n('settings.links.inviteAnother') : $i18n('settings.links.invite')}
          </button>
        </div>
        {#if view.invites.length}
          <ul class="invites">
            {#each view.invites as i (i.id)}
              <li>
                <span class="hint">{$i18n('settings.links.openInvite', { created: when(i.created_at), when: when(i.expires_at) })}</span>
                <button class="btn" disabled={busy === i.id} onclick={() => withdraw(i.id)}>{$i18n('settings.links.withdraw')}</button>
              </li>
            {/each}
          </ul>
        {/if}
      </section>

      <section>
        <header>
          <h2>{$i18n('settings.links.useTitle')}</h2>
          <p class="hint">{$i18n('settings.links.useHint')}</p>
        </header>
        <label class="field">
          {$i18n('settings.links.code')}
          <textarea rows="4" bind:value={code} disabled={accepting} spellcheck="false" autocomplete="off" placeholder="osl1-…"></textarea>
        </label>
        <details>
          <summary>{$i18n('settings.links.otherAddress')}</summary>
          <label class="field">
            <input type="text" bind:value={theirAddress} disabled={accepting} aria-label={$i18n('settings.links.otherAddress')} placeholder="192.168.1.20" />
            <span class="hint">{$i18n('settings.links.otherAddressHint')}</span>
          </label>
        </details>
        <div class="actions">
          <button class="btn btn-primary" disabled={accepting || !code.trim()} onclick={useCode}>
            {accepting ? $i18n('settings.links.connecting') : $i18n('settings.links.use')}
          </button>
        </div>
        {#if reply}
          <div class="reply">
            <strong>{$i18n('settings.links.replyTitle', { name: reply.name })}</strong>
            <p class="hint">{linkProblemReason(reply.problem, $i18n)} {$i18n('settings.links.replyHint')}</p>
            {@render codeBox(reply.code, $i18n('settings.links.replyCode'))}
          </div>
        {/if}
      </section>

      <Outposts />
    {/if}
  </div>
{/if}

<style>
  .wrap { display: flex; flex-direction: column; gap: 1.5rem; }
  section {
    background: var(--bg-elevated);
    border: 1px solid var(--border);
    border-radius: 10px;
    padding: 1.1rem 1.25rem;
  }
  .request { border-color: var(--accent); }
  h2 { font-size: 0.95rem; margin: 0 0 0.5rem; font-weight: 600; color: var(--text-primary); }
  p { margin: 0.3rem 0; }
  .hint { color: var(--text-muted); font-weight: 400; font-size: 0.78rem; line-height: 1.45; }
  .hint.block { display: block; }
  header .hint { margin: 0 0 0.6rem; }
  .warn {
    font-size: 0.8rem; color: var(--text-secondary);
    border-left: 3px solid var(--warning); padding: 0.3rem 0 0.3rem 0.7rem; margin: 0.4rem 0;
  }
  .error, .err { color: var(--error, #f87171); }
  .field {
    display: flex; flex-direction: column; gap: 0.3rem; margin-top: 0.9rem;
    font-size: 0.78rem; color: var(--text-secondary);
  }
  .narrow { max-width: 14rem; }
  input[type="text"], input[type="number"], textarea {
    padding: 0.48rem 0.7rem;
    border-radius: 7px;
    border: 1px solid var(--border-strong);
    background: var(--input-bg);
    color: var(--text-primary);
    font-family: inherit;
    font-size: 0.85rem;
    width: 100%;
    box-sizing: border-box;
    resize: vertical;
  }
  input:focus, textarea:focus {
    outline: none;
    border-color: var(--accent);
    box-shadow: 0 0 0 3px var(--accent-bg);
  }
  .field-error { color: var(--error, #f87171); font-size: 0.72rem; }
  .check {
    display: flex; align-items: flex-start; gap: 0.5rem; margin-top: 0.9rem;
    font-size: 0.85rem; color: var(--text-primary); cursor: pointer;
  }
  /* A checkbox keeps its own size whatever form-wide input rules say. */
  .check input { width: auto; margin-top: 0.2rem; accent-color: var(--accent); }
  .sub { border-left: 2px solid var(--border); margin: 0.6rem 0 0 0.45rem; padding-left: 1rem; }
  .actions { display: flex; flex-wrap: wrap; align-items: center; gap: 0.5rem; margin-top: 0.9rem; }
  .btn {
    padding: 0.45rem 0.9rem;
    border-radius: 7px;
    font-size: 0.82rem;
    font-weight: 500;
    border: 1px solid var(--border-strong);
    background: transparent;
    color: var(--text-primary);
    cursor: pointer;
  }
  .btn:disabled { opacity: 0.55; cursor: not-allowed; }
  .btn-primary { background: var(--accent); color: #fff; border-color: transparent; }
  .btn-primary:hover:not(:disabled) { background: var(--accent-hover); }
  .btn-danger { color: var(--error, #f87171); border-color: var(--error, #f87171); }
  .confirm { display: flex; flex-wrap: wrap; align-items: center; gap: 0.5rem; font-size: 0.8rem; color: var(--text-secondary); }
  .code { display: flex; gap: 0.5rem; align-items: flex-start; }
  .code textarea, .field textarea[spellcheck="false"], .mono { font-family: ui-monospace, SFMono-Regular, Menlo, monospace; font-size: 0.78rem; }
  .code textarea { word-break: break-all; }
  .finger { overflow-wrap: anywhere; }
  .facts {
    display: grid; grid-template-columns: max-content 1fr; gap: 0.4rem 1rem;
    margin: 1rem 0 0; padding-top: 0.9rem; border-top: 1px solid var(--border); font-size: 0.8rem;
  }
  dt { color: var(--text-muted); }
  dd { margin: 0; color: var(--text-primary); min-width: 0; overflow-wrap: anywhere; line-height: 1.45; }
  dd.ok { color: var(--success); }
  dd.err { color: var(--error, #f87171); }
  ul { list-style: none; margin: 0; padding: 0; }
  .links li { padding: 0.9rem 0; border-top: 1px solid var(--border); }
  .links li:first-child { border-top: 0; padding-top: 0; }
  .links li:last-child { padding-bottom: 0; }
  .row { display: flex; flex-wrap: wrap; align-items: center; gap: 0.5rem; font-size: 0.88rem; color: var(--text-primary); }
  .invites li { display: flex; align-items: center; justify-content: space-between; gap: 0.75rem; padding-top: 0.6rem; }
  .chip {
    display: inline-block; padding: 2px 8px; border-radius: 999px;
    font-size: 0.72rem; font-weight: 600; border: 1px solid currentColor;
  }
  .chip.ok { color: var(--success); }
  .chip.warn { color: var(--warning); border-left-width: 1px; margin: 0; }
  .chip.off { color: var(--text-muted); }
  details { margin-top: 0.7rem; font-size: 0.78rem; color: var(--text-secondary); }
  summary { cursor: pointer; }
  .reply { margin-top: 1rem; padding-top: 0.9rem; border-top: 1px solid var(--border); font-size: 0.85rem; color: var(--text-primary); }
  .skeleton-block {
    height: 120px;
    border-radius: 10px;
    background: linear-gradient(90deg, var(--bg-elevated) 25%, var(--bg-hover) 50%, var(--bg-elevated) 75%);
    background-size: 200% 100%;
    animation: shimmer 1.4s infinite;
  }
  @keyframes shimmer {
    0% { background-position: 200% 0; }
    100% { background-position: -200% 0; }
  }
  @media (max-width: 720px) {
    .facts { grid-template-columns: 1fr; gap: 0.15rem; }
    .facts dd { margin-bottom: 0.5rem; }
    .code { flex-direction: column; }
  }
</style>
