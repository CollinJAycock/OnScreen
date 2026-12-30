<script lang="ts">
  import { goto } from '$app/navigation';
  import { notifications, markRead, markAllRead } from '#lib/stores/notifications.ts';
  import type { Notification } from '#lib/api.ts';
  import { createEventDispatcher } from 'svelte';
  import { notificationKind, notificationHref, NOTIFICATION_ICONS } from '#lib/notificationDisplay.ts';
  import { t, i18n } from '#lib/i18n/index.svelte.ts';

  const dispatch = createEventDispatcher();

  function timeAgo(ts: number): string {
    const diff = Date.now() - ts;
    const mins = Math.floor(diff / 60000);
    if (mins < 1) return t('ui.relative.justNow');
    if (mins < 60) return t('ui.relative.mShort', { n: mins });
    const hrs = Math.floor(mins / 60);
    if (hrs < 24) return t('ui.relative.hShort', { n: hrs });
    const days = Math.floor(hrs / 24);
    return t('ui.relative.dShort', { n: days });
  }

  async function handleClick(notif: Notification) {
    if (!notif.read) {
      await markRead(notif.id);
    }
    // Request notices open the Requests page (a fulfilled one opens the
    // title); others open their item, when they have one.
    const href = notificationHref(notif);
    if (href) {
      goto(href);
      dispatch('close');
    }
  }

  async function handleMarkAll() {
    await markAllRead();
  }
</script>

<!-- svelte-ignore a11y-click-events-have-key-events -->
<!-- svelte-ignore a11y-no-static-element-interactions -->
<div class="panel" on:click|stopPropagation>
  <div class="header">
    <span class="title">{$i18n('ui.notifications.title')}</span>
    {#if $notifications.some(n => !n.read)}
      <button class="mark-all" on:click={handleMarkAll}>{$i18n('ui.notifications.markAll')}</button>
    {/if}
  </div>

  <div class="list">
    {#if $notifications.length === 0}
      <div class="empty">{$i18n('ui.notifications.empty')}</div>
    {:else}
      {#each $notifications as notif (notif.id)}
        {@const kind = notificationKind(notif.type)}
        <button
          class="item"
          class:unread={!notif.read}
          on:click={() => handleClick(notif)}
        >
          <div class="icon {kind}" data-kind={kind}>
            <svg viewBox="0 0 20 20" fill="currentColor" width="14" height="14" aria-hidden="true">
              <path fill-rule="evenodd" d={NOTIFICATION_ICONS[kind]} clip-rule="evenodd"/>
            </svg>
          </div>
          <div class="content">
            <span class="item-title">{notif.title}</span>
            {#if notif.body}
              <span class="body">{notif.body}</span>
            {/if}
            <span class="time">{timeAgo(notif.created_at)}</span>
          </div>
          {#if !notif.read}
            <div class="dot"></div>
          {/if}
        </button>
      {/each}
    {/if}
  </div>
</div>

<style>
  .panel {
    position: absolute;
    bottom: calc(100% + 8px);
    left: 0;
    width: 300px;
    max-height: 400px;
    background: var(--bg-elevated);
    border: 1px solid var(--border-strong);
    border-radius: 12px;
    box-shadow: 0 12px 40px var(--shadow);
    overflow: hidden;
    animation: slideUp 0.12s ease-out;
    z-index: 1001;
  }
  @keyframes slideUp {
    from { opacity: 0; transform: translateY(6px); }
    to { opacity: 1; transform: none; }
  }

  .header {
    display: flex;
    align-items: center;
    justify-content: space-between;
    padding: 0.7rem 0.85rem;
    border-bottom: 1px solid var(--border);
  }
  .title {
    font-size: 0.78rem;
    font-weight: 600;
    color: var(--text-primary);
  }
  .mark-all {
    background: none;
    border: none;
    color: var(--accent-ink);
    font-size: 0.68rem;
    font-weight: 500;
    cursor: pointer;
    padding: 0.15rem 0.3rem;
    border-radius: 4px;
    transition: background 0.12s;
  }
  .mark-all:hover {
    background: var(--accent-bg);
  }

  .list {
    overflow-y: auto;
    max-height: 340px;
  }

  .empty {
    padding: 2rem 1rem;
    text-align: center;
    color: var(--text-muted);
    font-size: 0.78rem;
  }

  .item {
    display: flex;
    align-items: flex-start;
    gap: 0.6rem;
    width: 100%;
    padding: 0.65rem 0.85rem;
    background: none;
    border: none;
    border-bottom: 1px solid var(--border);
    color: var(--text-primary);
    text-align: left;
    cursor: pointer;
    transition: background 0.12s;
  }
  .item:last-child { border-bottom: none; }
  .item:hover { background: var(--bg-hover); }
  .item.unread { background: var(--accent-bg); }
  .item.unread:hover { background: rgba(124,106,247,0.16); }

  .icon {
    width: 28px;
    height: 28px;
    border-radius: 50%;
    display: flex;
    align-items: center;
    justify-content: center;
    flex-shrink: 0;
    background: var(--bg-hover);
    color: var(--text-muted);
    margin-top: 1px;
  }
  .icon.new_content { background: var(--accent-bg); color: var(--accent-ink); }
  .icon.scan_complete { background: var(--success-bg); color: var(--success); }
  .icon.request_pending { background: var(--accent-bg); color: var(--accent-ink); }
  .icon.request_waiting { background: var(--bg-hover); color: var(--text-secondary); }
  .icon.request_approved { background: var(--success-bg); color: var(--success); }
  .icon.request_available { background: var(--success-bg); color: var(--success); }
  .icon.request_problem { background: var(--error-bg); color: var(--error); }
  .icon.issue_reported { background: var(--warning-bg); color: var(--warning); }
  .icon.issue_resolved { background: var(--success-bg); color: var(--success); }

  .content {
    flex: 1;
    min-width: 0;
    display: flex;
    flex-direction: column;
    gap: 0.15rem;
  }
  .item-title {
    font-size: 0.76rem;
    font-weight: 500;
    line-height: 1.3;
  }
  .body {
    font-size: 0.7rem;
    color: var(--text-secondary);
    line-height: 1.3;
    display: -webkit-box;
    -webkit-line-clamp: 2;
    -webkit-box-orient: vertical;
    overflow: hidden;
  }
  .time {
    font-size: 0.64rem;
    color: var(--text-muted);
    margin-top: 0.1rem;
  }

  .dot {
    width: 7px;
    height: 7px;
    border-radius: 50%;
    background: var(--accent);
    flex-shrink: 0;
    margin-top: 6px;
  }

  @media (max-width: 768px) {
    .panel {
      position: fixed;
      bottom: 64px;
      left: 0.5rem;
      right: 0.5rem;
      width: auto;
    }
  }
</style>
