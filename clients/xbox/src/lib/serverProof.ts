// On the page of the box at home (lib/home): the box proves that it is still
// the one at its address before anything with a token goes there. After a sleep
// or a change of network somebody else's device may have it.
//
// On the main server's page nothing is set here, and nothing waits.

export interface ProofWanted {
  /** By a proof of this moment, and not one of a few seconds ago. */
  fresh?: boolean;
  /** Something is reported, or ended on the server, which mustn't be lost
   *  because a busy box takes long to prove itself: it has as much time for
   *  that as the request would have had. */
  patient?: boolean;
}
type Proof = (wanted: ProofWanted) => Promise<void>;
let proof: Proof | null = null;

/** Rejects when the server isn't the one. */
export function onBeforeRequest(fn: Proof | null): void {
  proof = fn;
}

/** What to wait for before a request; null: nothing. */
export const beforeRequest = (wanted: ProofWanted = {}): Promise<void> | null => proof?.(wanted) ?? null;

/** fetch for a URL of the server that `api` isn't used for (a subtitle). */
export function fetchHere(url: string, init?: RequestInit): Promise<Response> {
  const wait = beforeRequest({ patient: !!init?.method && init.method !== 'GET' });
  return wait ? wait.then(() => fetch(url, init)) : fetch(url, init);
}
