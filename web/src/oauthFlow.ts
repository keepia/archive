import { useSyncExternalStore } from "react";
import { ApiError, oauthApi, type OAuthFinish, type OAuthProvider, type OAuthProviderId } from "./api";
import { t } from "./i18n";
import { errorMessage } from "./imapText";
import { takeReturned } from "./oauthCallback";

// Signing in with Microsoft or Google (keepia/archive#3, part 5): the start
// in the Accounts pages, and the finish after the provider sent the browser
// back. oauthCallback.ts has already taken the code and the state from the
// address; the Accounts page hands them to startReturn, which sends the
// finish request once per page load: React's StrictMode runs effects twice,
// and a page that is left and opened again mounts anew, but both find the
// return already started here. A reload or Back finds the address cleaned
// and nothing in memory, so nothing is sent again; the server uses a flow
// once in any case.

/**
 * What a sign-in was started for, kept in the tab's sessionStorage while
 * the browser is at the provider: the provider and, for a reconnect or a
 * switch, the account. Not secret; the state and the code never go there.
 */
export interface SignInContext {
  provider: OAuthProviderId;
  account?: string;
}

const contextKey = "keepia-archive.oauth-sign-in";

/**
 * The provider id as a literal of this file, for storing: what goes into
 * storage is built from constants and the account's name only, never from
 * the server's provider list (code scanning took that list for a secret).
 */
function storedProvider(id: OAuthProviderId): OAuthProviderId {
  switch (id) {
    case "microsoft":
      return "microsoft";
    case "google":
      return "google";
  }
}

function saveContext(c: SignInContext) {
  const stored: SignInContext = { provider: storedProvider(c.provider) };
  if (c.account !== undefined) stored.account = c.account;
  try {
    sessionStorage.setItem(contextKey, JSON.stringify(stored));
  } catch {
    // No storage (a private window, say): the return still works, it only names no account.
  }
}

function takeContext(): SignInContext | null {
  try {
    const raw = sessionStorage.getItem(contextKey);
    sessionStorage.removeItem(contextKey);
    if (!raw) return null;
    const c = JSON.parse(raw) as Partial<SignInContext>;
    if (c.provider !== "microsoft" && c.provider !== "google") return null;
    return typeof c.account === "string" ? { provider: c.provider, account: c.account } : { provider: c.provider };
  } catch {
    return null;
  }
}

/**
 * What a started sign-in resolves to: the page is on its way to the
 * provider. The Accounts page reloads nothing then; a request started now
 * would only be cancelled by the navigation.
 */
export const leftForProvider = Symbol("leftForProvider");

/** Leaves the page for the provider; tests replace it. */
export const browser = {
  open: (url: string) => window.location.assign(url),
};

/**
 * Starts a sign-in with provider, for a new account or for account
 * (reconnect, switch), and opens the provider in this tab: the page's
 * Cross-Origin-Opener-Policy rules out a popup. Only an http(s) URL is
 * opened. A refusal throws with a text for the page; a start resolves to
 * leftForProvider.
 */
export async function beginSignIn(provider: OAuthProviderId, account?: string): Promise<typeof leftForProvider> {
  let url: string;
  try {
    url = await oauthApi.begin(provider, account);
  } catch (err) {
    throw new Error(signInError(err));
  }
  const u = new URL(url, window.location.href);
  if (u.protocol !== "https:" && u.protocol !== "http:") throw new Error(t.oauthRefused);
  saveContext(account === undefined ? { provider } : { provider, account });
  browser.open(u.href);
  return leftForProvider;
}

/** The text of a failed start, finish or save of a sign-in; username names the mailbox of a reconnect. */
export function signInError(err: unknown, username?: string): string {
  if (err instanceof ApiError) {
    switch (err.body.code) {
      case "oauth_origin":
        return t.oauthOrigin;
      case "oauth_scope":
        return t.oauthScope;
      case "oauth_other_mailbox":
        return username ? t.oauthOtherMailbox(username) : err.message;
      case "oauth_refused":
        return t.oauthRefused;
      case "oauth_flow":
        return t.oauthFlowGone;
      case "oauth_flows":
        return t.oauthTooMany;
    }
  }
  return errorMessage(err);
}

/**
 * The return from the provider: finishing (the request is on its way),
 * done with the server's answer and the flow (the state, which saves a new
 * account), adding (the Add account page shows the sign-in's form), or
 * failed with the error. context is what the sign-in was started for, if
 * this tab knows it.
 */
export type SignInReturn =
  | { phase: "finishing"; context: SignInContext | null }
  | { phase: "done"; finish: OAuthFinish; flow: string; context: SignInContext | null }
  | { phase: "adding"; finish: OAuthFinish; flow: string; context: SignInContext | null }
  | { phase: "failed"; error: unknown; context: SignInContext | null };

let current: SignInReturn | null = null;
const listeners = new Set<() => void>();

function set(next: SignInReturn | null) {
  current = next;
  listeners.forEach((fn) => fn());
}

/**
 * Starts finishing the provider's return, if there is one: the finish
 * request goes out once per page load, however often this is called.
 */
export function startReturn(): void {
  if (current) return;
  const r = takeReturned();
  if (!r) return;
  const context = takeContext();
  if (r.kind === "error") {
    set({ phase: "failed", error: null, context });
    return;
  }
  set({ phase: "finishing", context });
  oauthApi.finish(r.state, r.code).then(
    (finish) => set({ phase: "done", finish, flow: r.state, context }),
    (error: unknown) => set({ phase: "failed", error, context }),
  );
}

/** The Add account page shows the new account's form: the return is in use. */
export function addingReturn(): void {
  if (current?.phase === "done") set({ ...current, phase: "adding" });
}

/** The return is dealt with: saved, cancelled, or the page moved on. */
export function endReturn(): void {
  if (current) set(null);
}

function subscribe(fn: () => void) {
  listeners.add(fn);
  return () => {
    listeners.delete(fn);
  };
}

/** The current return from the provider, null without one. */
export function useSignInReturn(): SignInReturn | null {
  return useSyncExternalStore(subscribe, () => current);
}

/** Forgets every return: for tests. */
export function resetReturn(): void {
  current = null;
}

/** The name of provider id for the texts: the server's, else the brand. */
export function providerName(id: OAuthProviderId | null | undefined, providers: OAuthProvider[] = []): string {
  return providers.find((p) => p.id === id)?.name ?? (id === "google" ? "Google" : "Microsoft");
}
