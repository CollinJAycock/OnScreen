// The desktop app, while it plays from the box at home (lib/home.ts): the box
// proves that it is still the one at its address before anything with a token
// goes there. A laptop wakes up in another network, and there the address is
// somebody else's.
//
// Everywhere else nothing is set here, and nothing waits.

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

/** fetch for a URL of the server that `api` isn't used for (a file, a subtitle). */
export function fetchHere(url: string, init?: RequestInit): Promise<Response> {
  const wait = beforeRequest({ patient: !!init?.method && init.method !== 'GET' });
  if (wait) return wait.then(() => fetch(url, init));
  return init ? fetch(url, init) : fetch(url);
}
