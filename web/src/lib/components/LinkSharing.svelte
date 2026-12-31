<script lang="ts">
  // One link's libraries: what this server shares with the other one, and
  // what the other one shares.
  import { onDestroy, onMount } from 'svelte';
  import { linksApi, type LinkOwnLibrary, type LinkSharingView, type LinkTheirLibrary } from '#lib/api.ts';
  import { toast } from '#lib/stores/toast.ts';
  import { i18n, t } from '#lib/i18n/index.svelte.ts';
  import { SHARE_RATINGS, playToSave, sharesToSave, sharingState } from '#lib/linkedServers.ts';

  let { linkId, name }: { linkId: string; name: string } = $props();

  // blocked is what's typed: labels separated by commas.
  type Row = LinkOwnLibrary & { blocked: string };
  let own = $state<Row[]>([]);
  let theirs = $state<LinkTheirLibrary[]>([]);
  let saved = $state('');
  let loaded = $state(false);
  let error = $state('');
  let saving = $state(false);
  let adding = $state('');
  let added = $state(false);

  // What their viewers may play from here. The speed is in Mbit/s, empty for no limit.
  let streams = $state<number | null>(2);
  let mbit = $state<number | null>(null);
  let conversions = $state<number | null>(2);
  const play = $derived(playToSave(streams, mbit, conversions));

  const wanted = $derived(JSON.stringify([sharesToSave(own), play]));
  const message = (e: unknown, key: Parameters<typeof t>[0]) => (e instanceof Error && e.message ? e.message : t(key));

  function applyOwn(s: LinkSharingView) {
    own = s.own.map((l) => ({ ...l, blocked: l.blocked_labels.join(', ') }));
    streams = s.play.max_streams;
    mbit = s.play.max_kbps ? s.play.max_kbps / 1000 : null;
    conversions = s.play.max_conversions;
    saved = JSON.stringify([sharesToSave(own), s.play]);
  }

  async function load(everything: boolean) {
    try {
      const s = await linksApi.sharing(linkId);
      theirs = s.theirs;
      if (everything) applyOwn(s);
      loaded = true;
      error = '';
    } catch (e) {
      if (!loaded) error = message(e, 'settings.links.sharingFailed');
    }
  }

  let timer: ReturnType<typeof setInterval> | null = null;
  onMount(() => {
    void load(true);
    timer = setInterval(() => { if (!saving && !adding) void load(!loaded); }, 5000);
  });
  onDestroy(() => { if (timer) clearInterval(timer); });

  async function save() {
    saving = true;
    try {
      const s = await linksApi.updateShares(linkId, sharesToSave(own), play ?? undefined);
      applyOwn(s);
      theirs = s.theirs;
      toast.success(t('settings.links.saved'));
    } catch (e) {
      toast.error(message(e, 'settings.links.saveFailed'));
    } finally {
      saving = false;
    }
  }

  async function add(l: LinkTheirLibrary) {
    adding = l.id;
    try {
      await linksApi.addLibrary(linkId, l.id);
      added = true;
      await load(false);
    } catch (e) {
      toast.error(message(e, 'settings.links.addFailed'));
    } finally {
      adding = '';
    }
  }
</script>

{#if error}
  <p class="error">{error}</p>
{:else if loaded}
  <div class="sharing">
    <div>
      <h3>{$i18n('settings.links.theyShare', { name })}</h3>
      {#if theirs.length === 0}
        <p class="hint">{$i18n('settings.links.theyShareNothing')}</p>
      {:else}
        <ul>
          {#each theirs as l (l.id)}
            <li>
              <div class="what">
                {#if l.library_id}<a href="/libraries/{l.library_id}">{l.local_name || l.name}</a>{:else}<span>{l.name}</span>{/if}
                <span class="hint">{sharingState(l, $i18n)}</span>
              </div>
              {#if !l.library_id}
                <button class="btn" disabled={!!adding} onclick={() => add(l)}>{$i18n('settings.links.add')}</button>
              {/if}
            </li>
          {/each}
        </ul>
      {/if}
      {#if added}
        <p class="note">
          {#each $i18n.rich('settings.links.added', { users: $i18n('librarySettings.usersLink') }) as seg}{#if seg.param}<a href="/settings/users">{seg.text}</a>{:else}{seg.text}{/if}{/each}
        </p>
      {/if}
    </div>

    <div>
      <h3>{$i18n('settings.links.youShare', { name })}</h3>
      {#if own.length === 0}
        <p class="hint">{$i18n('settings.links.nothingToShare')}</p>
      {:else}
        <p class="hint">{$i18n('settings.links.youShareHint')}</p>
        <ul>
          {#each own as l (l.id)}
            <li class="own">
              <label class="check"><input type="checkbox" bind:checked={l.shared} disabled={saving} />{l.name}</label>
              {#if l.shared}
                <div class="limits">
                  <!-- Music has no age ratings, so a limit would hold all of it back. -->
                  {#if l.type !== 'music' || l.max_rating}<label>
                    {$i18n('settings.links.maxRating')}
                    <select bind:value={l.max_rating} disabled={saving}>
                      <option value="">{$i18n('settings.links.anyRating')}</option>
                      {#each SHARE_RATINGS as r (r)}<option value={r}>{r}</option>{/each}
                      {#if l.max_rating && !SHARE_RATINGS.includes(l.max_rating)}<option value={l.max_rating}>{l.max_rating}</option>{/if}
                    </select>
                  </label>{/if}
                  <label>
                    {$i18n('settings.links.keepBack')}
                    <input type="text" bind:value={l.blocked} disabled={saving} placeholder={$i18n('settings.links.keepBackPlaceholder')} />
                  </label>
                </div>
                {#if l.max_rating}<p class="hint limits-note">{$i18n('settings.links.maxRatingHint')}</p>{/if}
                <div class="limits">
                  {#if l.type !== 'music' || l.direct_only}<label class="check"><input type="checkbox" bind:checked={l.direct_only} disabled={saving} />{$i18n('settings.links.directOnly')}</label>{/if}
                  <label class="check"><input type="checkbox" bind:checked={l.downloads} disabled={saving} />{$i18n('settings.links.downloads')}</label>
                </div>
                {#if l.direct_only}<p class="hint limits-note">{$i18n('settings.links.directOnlyHint')}</p>{/if}
              {/if}
            </li>
          {/each}
        </ul>
        <div class="limits play">
          <label>
            {$i18n('settings.links.maxStreams')}
            <input type="number" min="0" max="100" step="1" bind:value={streams} disabled={saving} />
          </label>
          <label>
            {$i18n('settings.links.maxConversions')}
            <input type="number" min="0" max="100" step="1" bind:value={conversions} disabled={saving} />
          </label>
          <label>
            {$i18n('settings.links.maxSpeed')}
            <input type="number" min="0.5" step="any" bind:value={mbit} disabled={saving} placeholder={$i18n('settings.links.noSpeedLimit')} />
          </label>
        </div>
        <p class="hint">{$i18n('settings.links.playHint')}</p>
        <button class="btn btn-primary" disabled={saving || !play || wanted === saved} onclick={save}>
          {saving ? $i18n('settings.links.saving') : $i18n('settings.links.save')}
        </button>
      {/if}
    </div>
  </div>
{/if}

<style>
  .sharing { display: grid; grid-template-columns: 1fr 1fr; gap: 1.5rem; margin-top: 0.9rem; }
  h3 { font-size: 0.8rem; font-weight: 600; margin: 0 0 0.35rem; color: var(--text-primary); }
  p { margin: 0.3rem 0; }
  .hint { color: var(--text-muted); font-size: 0.78rem; line-height: 1.45; }
  .error { color: var(--error, #f87171); font-size: 0.8rem; }
  .note { font-size: 0.8rem; color: var(--text-secondary); border-left: 3px solid var(--accent); padding: 0.3rem 0 0.3rem 0.7rem; }
  ul { list-style: none; margin: 0.4rem 0 0.7rem; padding: 0; }
  li { display: flex; align-items: center; justify-content: space-between; gap: 0.75rem; padding: 0.45rem 0; font-size: 0.85rem; color: var(--text-primary); }
  li.own { display: block; }
  .what { display: flex; flex-direction: column; min-width: 0; overflow-wrap: anywhere; }
  a { color: var(--accent-ink); }
  .check { display: flex; align-items: center; gap: 0.5rem; cursor: pointer; overflow-wrap: anywhere; }
  .check input { width: auto; flex: none; accent-color: var(--accent); }
  .limits { display: grid; gap: 0.6rem; margin: 0.4rem 0 0 1.5rem; }
  .limits label { display: flex; flex-direction: column; gap: 0.25rem; font-size: 0.75rem; color: var(--text-secondary); min-width: 0; }
  .limits label.check { flex-direction: row; gap: 0.5rem; }
  .limits-note { margin-left: 1.5rem; }
  .limits.play { margin: 0.6rem 0 0; grid-template-columns: repeat(auto-fit, minmax(9rem, 1fr)); align-items: end; }
  select, input[type="text"], input[type="number"] {
    padding: 0.4rem 0.55rem; border-radius: 7px; border: 1px solid var(--border-strong);
    background: var(--input-bg); color: var(--text-primary); font: inherit; font-size: 0.82rem; width: 100%; box-sizing: border-box;
  }
  select:focus, input[type="text"]:focus, input[type="number"]:focus { outline: none; border-color: var(--accent); box-shadow: 0 0 0 3px var(--accent-bg); }
  .btn {
    padding: 0.4rem 0.8rem; border-radius: 7px; font-size: 0.8rem; font-weight: 500; flex: none;
    border: 1px solid var(--border-strong); background: transparent; color: var(--text-primary); cursor: pointer;
  }
  .btn:disabled { opacity: 0.55; cursor: not-allowed; }
  .btn-primary { background: var(--accent); color: #fff; border-color: transparent; }
  .btn-primary:hover:not(:disabled) { background: var(--accent-hover); }
  @media (max-width: 860px) { .sharing { grid-template-columns: 1fr; } }
</style>
