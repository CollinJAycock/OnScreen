// Settings ▸ Linked servers: what a link's state is called and what to say
// about a problem. The page passes $i18n as tx so the text follows the
// language (it defaults to the current one).
import { get } from 'svelte/store';
import type { LinkedInfo, LinkedServer, LinkOwnLibrary, LinkPlayLimits, LinkShareSetting, LinksView, LinkTheirLibrary } from '#lib/api.ts';
import { normalizeLabel } from '#lib/api.ts';
import { i18n, type Translator } from '#lib/i18n/index.svelte.ts';

type State = Pick<LinkedServer, 'status' | 'connected' | 'problem'>;

export function linkStateLabel(l: State, tx: Translator = get(i18n)): string {
  switch (l.status) {
    case 'awaiting_approval':
      return tx('lib.links.wantsToLink');
    case 'awaiting_peer':
      return tx('lib.links.awaitingPeer');
    case 'ended':
      return tx('lib.links.ended');
    default:
      return l.connected ? tx('lib.links.connected') : tx('lib.links.notConnected');
  }
}

export function linkTone(l: State): 'ok' | 'warn' | 'off' {
  if (l.status === 'awaiting_approval') return 'warn';
  if (l.status !== 'active') return 'off';
  return l.connected && !l.problem ? 'ok' : 'warn';
}

/** What is wrong, in words; '' when nothing is. */
export function linkProblem(l: State, tx: Translator = get(i18n)): string {
  if (l.status === 'awaiting_approval' || l.status === 'ended') return '';
  if (l.problem === 'duplicate') return tx('lib.links.duplicate');
  if (l.connected) return '';
  // Until they approve, their server refuses this one: that is expected.
  if (l.status === 'awaiting_peer') return l.problem === 'refused' ? '' : linkProblemReason(l.problem, tx);
  return linkProblemReason(l.problem, tx);
}

export function linkProblemReason(p: LinkedServer['problem'], tx: Translator = get(i18n)): string {
  switch (p) {
    case 'no_address':
      return tx('lib.links.noAddress');
    case 'unreachable':
      return tx('lib.links.unreachable');
    case 'refused':
      return tx('lib.links.refused');
    case 'wrong_server':
      return tx('lib.links.wrongServer');
    case 'not_onscreen':
      return tx('lib.links.notOnScreen');
    case 'no_websocket':
      return tx('lib.links.noWebSocket');
    case 'certificate':
      return tx('lib.links.certificate');
    default:
      return '';
  }
}

/** "From Kim's server", and what's wrong with it. */
export function linkedFromText(l: LinkedInfo, tx: Translator = get(i18n)): string {
  const server = l.server || tx('settings.links.unnamed');
  if (l.state === 'withdrawn') return tx('lib.links.fromWithdrawn', { server });
  return l.online ? tx('lib.links.from', { server }) : tx('lib.links.fromOffline', { server });
}

/** The ratings a share can stop at (the ones a profile can). */
export const SHARE_RATINGS: readonly string[] = ['G', 'PG', 'PG-13', 'R', 'NC-17'];

/** What to save: the ticked libraries, with the labels as typed. */
export function sharesToSave(own: readonly (LinkOwnLibrary & { blocked: string })[]): LinkShareSetting[] {
  return own
    .filter((l) => l.shared)
    .map((l) => ({
      library_id: l.id,
      max_rating: l.max_rating,
      blocked_labels: [...new Set(l.blocked.split(',').map(normalizeLabel).filter(Boolean))],
      direct_only: l.direct_only,
      downloads: l.downloads,
    }));
}

/** The limits as typed: '' for no speed limit, which is in Mbit/s. null: not a limit. */
export function playToSave(streams: number | null | undefined, mbit: number | null | undefined, conversions: number | null | undefined): LinkPlayLimits | null {
  const kbps = Math.round((mbit ?? 0) * 1000);
  const count = (n: number | null | undefined): n is number => n != null && Number.isInteger(n) && n >= 0 && n <= 100;
  if (!count(streams) || !count(conversions)) return null;
  if (kbps !== 0 && (kbps < 500 || kbps > 10_000_000)) return null;
  return { max_streams: streams, max_kbps: kbps, max_conversions: conversions };
}

/** How a library of the other server is doing here. */
export function sharingState(l: LinkTheirLibrary, tx: Translator = get(i18n)): string {
  if (l.state === 'withdrawn') return tx('lib.links.stateWithdrawn');
  const titles = tx.n('library.titles', l.items);
  if (!l.library_id) return titles;
  if (l.state === 'failed') return tx('lib.links.stateFailed');
  return l.synced_at ? titles : tx('lib.links.stateCopying');
}

const isWebAddress = (a: string) => /^https:\/\//i.test(a.trim());

/** The web address that others may connect through: the one entered, or else where this page is open, if that can be reached from outside. */
export function webAddress(addresses: readonly string[], origin: string): string {
  const entered = addresses.find(isWebAddress);
  if (entered) return entered.trim();
  if (!isWebAddress(origin)) return '';
  const host = new URL(origin).hostname;
  const name = host.includes('.') && !/\.(local|lan|home|internal)$/.test(host) && !/^[\d.]+$/.test(host);
  return name ? origin : '';
}

/** The addresses with the web address among them, or without any. */
export function withWebAddress(addresses: readonly string[], web: string, on: boolean): string[] {
  const others = addresses.filter((a) => !isWebAddress(a));
  return on && web ? [web, ...others] : others;
}

/** Whether 100.64.0.0/10, a private range or loopback: not reachable from outside. */
export function isInsideAddress(ip: string | undefined): boolean {
  const m = /^(\d+)\.(\d+)\.\d+\.\d+$/.exec(ip ?? '');
  if (!m) return false;
  const a = Number(m[1]);
  const b = Number(m[2]);
  return a === 10 || a === 127 || (a === 172 && b >= 16 && b < 32) || (a === 192 && b === 168) || (a === 100 && b >= 64 && b < 128);
}

export type PortState = 'off' | 'failed' | 'shared' | 'open' | 'closed' | 'web_closed' | 'unknown' | 'nowhere';

/** What is known about whether other servers can connect here. */
export function portState(v: LinksView): PortState {
  if (!v.settings.enabled || !v.settings.accept) return 'off';
  if (v.port.checked && v.port.open) return 'open';
  // With a web address alone, whatever the port and the router do doesn't matter.
  const web = v.reachable.length > 0 && v.reachable.every(isWebAddress);
  if (web) return v.port.checked ? 'web_closed' : 'unknown';
  if (v.listen_error) return 'failed';
  if (v.port.checked) return 'closed';
  if (v.reachable.some(isWebAddress)) return 'unknown';
  // The router's own "public" address is private: the provider puts many
  // homes behind one address, and no port opened here can be reached.
  if (isInsideAddress(v.router?.external_ip)) return 'shared';
  return v.reachable.length ? 'unknown' : 'nowhere';
}
