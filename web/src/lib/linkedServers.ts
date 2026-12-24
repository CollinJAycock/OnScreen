// Settings ▸ Linked servers: what a link's state is called and what to say
// about a problem. The page passes $i18n as tx so the text follows the
// language (it defaults to the current one).
import { get } from 'svelte/store';
import type { LinkedServer, LinksView } from '#lib/api.ts';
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
    default:
      return '';
  }
}

/** Whether 100.64.0.0/10, a private range or loopback: not reachable from outside. */
export function isInsideAddress(ip: string | undefined): boolean {
  const m = /^(\d+)\.(\d+)\.\d+\.\d+$/.exec(ip ?? '');
  if (!m) return false;
  const a = Number(m[1]);
  const b = Number(m[2]);
  return a === 10 || a === 127 || (a === 172 && b >= 16 && b < 32) || (a === 192 && b === 168) || (a === 100 && b >= 64 && b < 128);
}

export type PortState = 'off' | 'failed' | 'shared' | 'open' | 'closed' | 'unknown' | 'nowhere';

/** What is known about whether other servers can connect here. */
export function portState(v: LinksView): PortState {
  if (!v.settings.enabled || !v.settings.accept) return 'off';
  if (v.listen_error) return 'failed';
  if (v.port.checked) return v.port.open ? 'open' : 'closed';
  // The router's own "public" address is private: the provider puts many
  // homes behind one address, and no port opened here can be reached.
  if (isInsideAddress(v.router?.external_ip)) return 'shared';
  return v.reachable.length ? 'unknown' : 'nowhere';
}
