<script lang="ts">
  import { onMount } from 'svelte';
  import { goto } from '$app/navigation';
  import { page } from '#lib/stores/page.svelte.ts';
  import { api } from '#lib/api.ts';
  import { i18n, type MessageKey } from '#lib/i18n/index.svelte.ts';

  let ready = false;

  onMount(() => {
    const user = api.getUser();
    if (!user) { goto('/login'); return; }
    if (!user.is_admin) { goto('/'); return; }
    ready = true;
  });

  $: path = $page.url.pathname;

  // Two-level nav. Top-level groups collapse the previous 15-tab list
  // into 7 buckets; selecting a group with multiple children renders a
  // second-level sub-nav that links to the existing per-screen routes
  // (no route changes — bookmarks still work).
  type SubTab = { href: string; label: MessageKey };
  type Group = {
    label: MessageKey;
    href: string; // landing href when the group is clicked
    matches: string[]; // any URL prefix that activates this group
    children: SubTab[]; // empty if the group is a single page
  };

  const groups: Group[] = [
    {
      label: 'settings.nav.general',
      href: '/settings',
      matches: ['/settings', '/settings/security', '/settings/remote-access', '/settings/linked-servers', '/settings/system', '/settings/nodes'],
      children: [
        { href: '/settings', label: 'settings.nav.general' },
        { href: '/settings/security', label: 'settings.nav.security' },
        { href: '/settings/remote-access', label: 'settings.nav.remoteAccess' },
        { href: '/settings/linked-servers', label: 'settings.nav.linkedServers' },
        { href: '/settings/system', label: 'settings.nav.system' },
        { href: '/settings/nodes', label: 'settings.nav.nodes' },
      ],
    },
    {
      label: 'settings.nav.library',
      href: '/settings/unmatched',
      matches: ['/settings/unmatched', '/settings/missing-art', '/settings/library-health', '/settings/optimized', '/settings/tasks', '/settings/maintenance'],
      children: [
        { href: '/settings/unmatched', label: 'settings.nav.fixMatch' },
        { href: '/settings/missing-art', label: 'settings.nav.setPoster' },
        { href: '/settings/library-health', label: 'settings.nav.libraryHealth' },
        { href: '/settings/optimized', label: 'settings.nav.optimized' },
        { href: '/settings/tasks', label: 'settings.nav.tasks' },
        { href: '/settings/maintenance', label: 'settings.nav.maintenance' },
      ],
    },
    {
      label: 'settings.nav.transcode',
      href: '/settings/transcode',
      matches: ['/settings/transcode'],
      children: [],
    },
    {
      label: 'settings.nav.users',
      href: '/settings/users',
      matches: ['/settings/users', '/settings/sso', '/settings/email'],
      children: [
        { href: '/settings/users', label: 'settings.nav.users' },
        { href: '/settings/sso', label: 'settings.nav.sso' },
        { href: '/settings/email', label: 'settings.nav.email' },
      ],
    },
    {
      label: 'settings.nav.integrations',
      href: '/settings/webhooks',
      matches: ['/settings/webhooks', '/settings/notifications', '/settings/arr-services', '/settings/plugins', '/settings/storage', '/settings/import'],
      children: [
        { href: '/settings/webhooks', label: 'settings.nav.webhooks' },
        { href: '/settings/notifications', label: 'settings.nav.notifications' },
        { href: '/settings/arr-services', label: 'settings.nav.arrServices' },
        { href: '/settings/plugins', label: 'settings.nav.plugins' },
        { href: '/settings/storage', label: 'settings.nav.storage' },
        { href: '/settings/import', label: 'settings.nav.import' },
      ],
    },
    {
      label: 'settings.nav.liveTv',
      href: '/settings/tv',
      matches: ['/settings/tv'],
      children: [],
    },
    {
      label: 'settings.nav.observability',
      href: '/settings/observability',
      matches: ['/settings/observability', '/settings/audit', '/settings/backup'],
      children: [
        { href: '/settings/observability', label: 'settings.nav.dashboards' },
        { href: '/settings/audit', label: 'settings.nav.auditLog' },
        { href: '/settings/backup', label: 'settings.nav.backup' },
      ],
    },
  ];

  // The General group's pages all live directly under /settings (the
  // General page itself + Security), but every OTHER settings route also
  // starts with /settings — so plain prefix matching would make General
  // match everything. Enumerate its exact pages instead.
  function groupActive(g: Group, current: string): boolean {
    if (g.label === 'settings.nav.general') return current === '/settings' || current === '/settings/security' || current === '/settings/remote-access' || current === '/settings/linked-servers' || current === '/settings/system' || current === '/settings/nodes';
    return g.matches.some((m) => current === m || current.startsWith(m + '/'));
  }

  $: activeGroup = groups.find((g) => groupActive(g, path));
  $: subTabs = activeGroup?.children ?? [];
</script>

{#if ready}
  <div class="settings-shell">
    <div class="settings-header">
      <h1>{$i18n('settings.nav.title')}</h1>
      <nav class="tab-bar" role="tablist">
        {#each groups as g}
          <a
            href={g.href}
            class="tab"
            class:active={groupActive(g, path)}
            role="tab"
            aria-selected={groupActive(g, path)}
          >
            {$i18n(g.label)}
          </a>
        {/each}
      </nav>
      {#if subTabs.length > 0}
        <nav class="sub-tab-bar" role="tablist" aria-label={activeGroup ? $i18n('settings.nav.sections', { group: $i18n(activeGroup.label) }) : undefined}>
          {#each subTabs as st}
            <a
              href={st.href}
              class="sub-tab"
              class:active={path === st.href}
              role="tab"
              aria-selected={path === st.href}
            >
              {$i18n(st.label)}
            </a>
          {/each}
        </nav>
      {/if}
    </div>
    <slot />
  </div>
{/if}

<style>
  .settings-shell {
    max-width: 720px;
    padding: 2rem 2.5rem;
  }

  .settings-header {
    margin-bottom: 1.75rem;
  }

  h1 {
    font-size: 1.25rem;
    font-weight: 700;
    color: var(--text-primary);
    letter-spacing: -0.02em;
    margin-bottom: 1rem;
  }

  .tab-bar {
    display: flex;
    gap: 0;
    border-bottom: 1px solid rgba(255,255,255,0.07);
  }

  .tab {
    padding: 0.5rem 1rem;
    font-size: 0.78rem;
    font-weight: 500;
    color: var(--text-muted);
    text-decoration: none;
    border-bottom: 2px solid transparent;
    transition: color 0.12s, border-color 0.12s;
    white-space: nowrap;
  }
  .tab:hover {
    color: var(--text-secondary);
  }
  .tab.active {
    color: var(--accent-text);
    border-bottom-color: var(--accent);
  }

  /* Sub-nav rendered when the active top-level group has children.
     Lighter styling than the top tabs so the hierarchy reads at a
     glance — top tabs are the route, sub-tabs are the section. */
  .sub-tab-bar {
    display: flex;
    gap: 0.4rem;
    margin-top: 0.85rem;
    flex-wrap: wrap;
  }
  .sub-tab {
    padding: 0.3rem 0.7rem;
    font-size: 0.72rem;
    font-weight: 500;
    color: var(--text-muted);
    text-decoration: none;
    background: rgba(255,255,255,0.03);
    border: 1px solid rgba(255,255,255,0.06);
    border-radius: 999px;
    transition: color 0.12s, background 0.12s, border-color 0.12s;
  }
  .sub-tab:hover {
    color: var(--text-secondary);
    background: rgba(255,255,255,0.06);
  }
  .sub-tab.active {
    color: var(--accent-text);
    background: rgba(124,106,247,0.18);
    border-color: rgba(124,106,247,0.4);
  }

  @media (max-width: 768px) {
    .settings-shell {
      padding: 1.25rem 1rem 5rem;
      max-width: 100%;
    }

    .tab-bar, .sub-tab-bar {
      overflow-x: auto;
      -webkit-overflow-scrolling: touch;
    }

    .tab {
      padding: 0.5rem 0.75rem;
      font-size: 0.72rem;
    }
  }
</style>
