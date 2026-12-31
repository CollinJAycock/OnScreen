import { writable, derived } from 'svelte/store';
import { notificationApi, assetUrl, type Notification } from '#lib/api.ts';
import { beforeRequest } from '#lib/serverProof.ts';
import { PLAYBACK_STOP_EVENT, parsePlaybackStop, type PlaybackStopEvent } from '#lib/playback-stop.ts';

export const notifications = writable<Notification[]>([]);
export const unreadCount = derived(notifications, ($n) => $n.filter((x) => !x.read).length);

/** Cross-device sync: shape of a `progress.updated` SSE event. The
 *  server publishes one of these every time the same user posts new
 *  progress on an item from any device, so other devices can refresh
 *  their resume position without polling. Subscribers filter on
 *  itemId before reacting — most subscribers care about a single
 *  item (e.g. the watch page they're rendering). */
export type ProgressUpdate = {
  itemId: string;
  positionMs: number;
  durationMs: number;
  state: 'playing' | 'paused' | 'stopped';
};

/** Pub-sub for sync events. Components on the watch/play surfaces
 *  subscribe and update their resume position when a matching event
 *  lands. Not a writable<state> because each event is a discrete
 *  update — keeping the most recent value would let stale events
 *  fire on late subscribers. */
export const progressUpdates = writable<ProgressUpdate | null>(null);

/** Cross-device "play on this device" event. The originator posts
 *  to /api/v1/playback/transfer; the broker fans out per-user; each
 *  receiving client filters on `targetClientName === own client name`
 *  and starts playback at `positionMs` on a match. Same discrete-
 *  event shape as progressUpdates so a late subscriber doesn't fire
 *  on a stale transfer. */
export type PlaybackTransfer = {
  itemId: string;
  positionMs: number;
  targetClientName: string;
};
export const playbackTransfers = writable<PlaybackTransfer | null>(null);

/** Admin "stop this stream" (`playback.stop`). Discrete like the stores
 *  above; the watch page decides whether it targets its own player — see
 *  #lib/playback-stop. */
export const playbackStops = writable<PlaybackStopEvent | null>(null);

/** Each persisted notification as it arrives over SSE (not the initial
 *  list load). Discrete like the stores above, so a subscriber reacts to new
 *  arrivals only — e.g. the admin nav badge refreshes on `request_pending`. */
export const liveNotifications = writable<Notification | null>(null);

let eventSource: EventSource | null = null;
let reconnectTimer: ReturnType<typeof setTimeout> | null = null;

// Reconnect backoff: 5 s after the first failure, doubling to a minute while
// the stream keeps failing (server down, a proxy refusing it), back to 5 s
// once a connection opens.
export const SSE_RETRY_MIN_MS = 5_000;
export const SSE_RETRY_MAX_MS = 60_000;
let retryMs = SSE_RETRY_MIN_MS;

export function initNotifications() {
  loadInitial();
  connectSSE();
}

export function stopNotifications() {
  wanted++;
  if (eventSource) {
    eventSource.close();
    eventSource = null;
  }
  if (reconnectTimer) {
    clearTimeout(reconnectTimer);
    reconnectTimer = null;
  }
  retryMs = SSE_RETRY_MIN_MS;
  notifications.set([]);
}

async function loadInitial() {
  try {
    const items = await notificationApi.list(30, 0);
    notifications.set(items);
  } catch {
    /* ignore — user might not be authenticated yet */
  }
}

/** Counts the connections that were wanted: an older one isn't any more. */
let wanted = 0;

function connectSSE() {
  if (eventSource) eventSource.close();
  const mine = ++wanted;
  const proof = beforeRequest();
  if (!proof) return openSSE();
  proof.then(() => { if (mine === wanted) openSSE(); }, () => { if (mine === wanted) retrySSE(); });
}

function retrySSE() {
  reconnectTimer = setTimeout(connectSSE, retryMs);
  retryMs = Math.min(retryMs * 2, SSE_RETRY_MAX_MS);
}

function openSSE() {
  // EventSource can't attach an Authorization header — same problem
  // as <img>/<audio> tags. Route through assetUrl so the bearer
  // lands as `?token=<paseto>` for cross-origin builds; same-origin
  // browser builds get the path back unchanged and rely on the
  // httpOnly cookie like before.
  eventSource = new EventSource(assetUrl('/api/v1/notifications/stream'));

  eventSource.onopen = () => { retryMs = SSE_RETRY_MIN_MS; };

  eventSource.onmessage = (e) => {
    try {
      const ev = JSON.parse(e.data) as Notification & {
        type: string;
        data?: { item_id: string; position_ms: number; duration_ms: number; state: ProgressUpdate['state'] };
      };
      // Sync events (cross-device resume-position broadcast) are
      // routed to a separate store — they aren't user-facing and
      // shouldn't pollute the bell-icon list. Other event types
      // are persisted notifications and land in the list.
      if (ev.type === 'progress.updated' && ev.data) {
        progressUpdates.set({
          itemId: ev.data.item_id,
          positionMs: ev.data.position_ms,
          durationMs: ev.data.duration_ms,
          state: ev.data.state,
        });
        return;
      }
      if (ev.type === 'playback.transfer' && ev.data) {
        // Re-cast `data` because TransferPayload uses a different
        // shape than ProgressUpdateData — both ride this same SSE
        // channel; the type field discriminates.
        const tdata = ev.data as unknown as {
          item_id: string;
          position_ms: number;
          target_client_name: string;
        };
        playbackTransfers.set({
          itemId: tdata.item_id,
          positionMs: tdata.position_ms,
          targetClientName: tdata.target_client_name,
        });
        return;
      }
      if (ev.type === PLAYBACK_STOP_EVENT) {
        // Sync event, never a bell-list notification — even when the
        // payload is unusable.
        const stop = parsePlaybackStop(ev.data);
        if (stop) playbackStops.set(stop);
        return;
      }
      notifications.update((prev) => [ev, ...prev].slice(0, 50));
      liveNotifications.set(ev);
    } catch { /* bad payload */ }
  };

  eventSource.onerror = () => {
    eventSource?.close();
    eventSource = null;
    retrySSE();
  };
}

export async function markRead(id: string) {
  await notificationApi.markRead(id);
  notifications.update((prev) => prev.map((n) => (n.id === id ? { ...n, read: true } : n)));
}

export async function markAllRead() {
  await notificationApi.markAllRead();
  notifications.update((prev) => prev.map((n) => ({ ...n, read: true })));
}
