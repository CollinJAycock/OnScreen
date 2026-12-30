<script lang="ts">
  // What was stored under another SECRET_KEY looks empty in Settings. This note
  // says that it is there, names it and leads to where it is entered. Saving a
  // page doesn't touch it: only another value, or "Remove them" here, does. The
  // server may well have its old key back, and what is named was then entered in
  // between; so the note doesn't say which of the keys is the old one.
  import { settingsApi } from '#lib/api.ts';
  import { confirmAction } from '#lib/native.ts';
  import { toast } from '#lib/stores/toast.ts';
  import { t, i18n } from '#lib/i18n/index.svelte.ts';

  let { names = $bindable() }: { names: string[] } = $props();
  let busy = $state(false);

  const GUIDE = 'https://github.com/CollinJAycock/OnScreen/blob/main/docs/key-rotation.md#if-the-key-was-changed-without-rotate-key';
  const PLACES: Record<string, [label: string, href: string]> = $derived({
    tmdb_api_key: ['TMDB', '/settings'],
    tvdb_api_key: ['TheTVDB', '/settings'],
    omdb_api_key: ['OMDb', '/settings'],
    fanarttv_api_key: ['fanart.tv', '/settings'],
    arr_api_key: [$i18n('settings.main.arrNotifications'), '/settings'],
    opensubtitles: ['OpenSubtitles', '/settings'],
    lastfm: ['Last.fm', '/settings'],
    trakt: ['Trakt', '/settings'],
    oidc: ['OpenID Connect', '/settings/sso'],
    ldap: ['LDAP', '/settings/sso'],
    saml: ['SAML', '/settings/sso'],
    smtp: ['SMTP', '/settings/email'],
    storage: [$i18n('settings.storage.title'), '/settings/storage'],
    tls: [$i18n('settings.security.tlsTitle'), '/settings/security'],
  });
  const places = $derived(names.map((name) => PLACES[name] ?? [name, '/settings']));

  async function remove() {
    if (!(await confirmAction(t('settings.unreadable.confirm', { names: places.map(([label]) => label).join(', ') })))) return;
    busy = true;
    try {
      await settingsApi.update({ forget_unreadable: names });
      toast.success(t('settings.unreadable.removed'));
      names = [];
    } catch (e) {
      toast.error(e instanceof Error ? e.message : t('settings.main.saveFailed'));
    } finally {
      busy = false;
    }
  }
</script>

{#if names.length > 0}
  <div class="note">
    <p>
      {#each $i18n.rich('settings.unreadable.text', { names: '…', link: $i18n('settings.unreadable.link') }) as seg}{#if seg.param === 'names'}{#each places as [label, href], i}{i > 0 ? ', ' : ''}{#if href === location.pathname}<strong>{label}</strong>{:else}<a {href}>{label}</a>{/if}{/each}{:else if seg.param}<a href={GUIDE} target="_blank" rel="noopener">{seg.text}</a>{:else}{seg.text}{/if}{/each}
    </p>
    <button type="button" onclick={remove} disabled={busy}>{$i18n('settings.unreadable.remove')}</button>
  </div>
{/if}

<style>
  .note {
    padding: 0.6rem 0.8rem; margin-bottom: 1rem;
    background: rgba(251, 191, 36, 0.12); border: 1px solid rgba(251, 191, 36, 0.35); border-radius: 7px;
    color: var(--text-primary); font-size: 0.8rem; line-height: 1.5;
  }
  p { margin: 0 0 0.6rem; }
  a { color: var(--accent-text); }
  button {
    padding: 0.35rem 0.75rem; border: 1px solid var(--border-strong); border-radius: 7px;
    background: transparent; color: var(--text-secondary); font: inherit; font-weight: 500; cursor: pointer;
  }
  button:hover { background: var(--bg-hover); }
  button:disabled { opacity: 0.5; cursor: not-allowed; }
</style>
