// The provider's return to /oauth/callback (keepia/archive#3, part 5). The
// provider sends the browser back with the code and the state in the
// query. main.tsx imports this module first, so before the page renders,
// reads its address or sends a request, it takes them from the address bar
// and replaces the history entry with the Accounts page: no later request,
// log line or referrer carries them, Back does not lead to them, and a
// reload finds nothing to send again. (In the built page the chunks the
// entry imports are evaluated before it, but they only define code. The
// page's Referrer-Policy is no-referrer in any case.) The values stay in
// this module's memory until the Accounts page takes them (oauthFlow.ts),
// which sends the finish request once. This module imports nothing.

/** Where the provider sends the browser back (oauth.CallbackPath). */
export const callbackPath = "/oauth/callback";

/** The page the cleaned history entry shows. */
export const returnPage = "/?view=accounts";

/**
 * What the provider sent back: a code and the state, or an error (the
 * user declined, say). An address without either, typed by hand, is
 * nothing.
 */
export type Returned = { kind: "code"; state: string; code: string } | { kind: "error"; error: string };

let returned: Returned | null = null;

/**
 * Takes the provider's answer from the address and replaces the history
 * entry with returnPage. Does nothing on any other path.
 */
export function readCallback(loc: Pick<Location, "pathname" | "search"> = window.location, history: Pick<History, "replaceState"> = window.history): void {
  if (loc.pathname !== callbackPath) return;
  const q = new URLSearchParams(loc.search);
  history.replaceState(null, "", returnPage);
  const state = q.get("state") ?? "";
  const code = q.get("code") ?? "";
  const error = q.get("error") ?? "";
  if (error) returned = { kind: "error", error };
  else if (state && code) returned = { kind: "code", state, code };
}

/** Hands over what the provider sent back, once: later calls get null. */
export function takeReturned(): Returned | null {
  const r = returned;
  returned = null;
  return r;
}

readCallback();
