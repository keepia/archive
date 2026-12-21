// A device sign-in's start at /device/authorize (#184, part 3). A native
// app (archivum for Mac) opens the system browser there with its request
// in the query: client, loopback redirect, PKCE challenge, scopes, state
// and the device's name. main.tsx imports this module right after
// oauthCallback.ts, so before the page renders, reads its address or sends
// a request, it takes the request from the address bar and replaces the
// history entry with the confirm view: no later request, log line or
// referrer carries it, Back does not lead to it, and a reload finds
// nothing. The request stays in this module's memory, also through the
// login and the forced screens (the UI does not reload on login), until
// the confirm view sends it on (Confirm or Cancel). A reload loses it: the
// view then says to start again in the app. The server checks every value
// (the preview); this module only carries them. It imports nothing.

/** Where the app opens the browser (deviceAuthorizePath on the server). */
export const authorizePath = "/device/authorize";

/** The view of the confirm page, as the cleaned history entry names it. */
export const deviceView = "device-sign-in";

/** The page the cleaned history entry shows. */
export const signInPage = `/?view=${deviceView}`;

/** The request as the app sent it, by the OAuth parameter names; checked only by the server. */
export interface DeviceRequest {
  client_id: string;
  redirect_uri: string;
  code_challenge: string;
  code_challenge_method: string;
  scope: string;
  state: string;
  device_name: string;
}

const names: readonly (keyof DeviceRequest)[] = ["client_id", "redirect_uri", "code_challenge", "code_challenge_method", "scope", "state", "device_name"];

let request: DeviceRequest | null = null;

/**
 * Takes the request from the address and replaces the history entry with
 * signInPage. Does nothing on any other path. A parameter given twice is
 * sent empty (RFC 6749 §3.1 allows each once), so the server refuses the
 * request; an address without any parameter, typed by hand, is no request.
 */
export function readDeviceRequest(loc: Pick<Location, "pathname" | "search"> = window.location, history: Pick<History, "replaceState"> = window.history): void {
  if (loc.pathname !== authorizePath) return;
  const q = new URLSearchParams(loc.search);
  history.replaceState(null, "", signInPage);
  if (!names.some((n) => q.has(n))) return;
  const r = {} as DeviceRequest;
  for (const n of names) {
    const all = q.getAll(n);
    r[n] = all.length === 1 ? all[0]! : "";
  }
  request = r;
}

/** The request in memory, until endDeviceSignIn; null without one. */
export function pendingDeviceSignIn(): DeviceRequest | null {
  return request;
}

/** Forgets the request: it was confirmed or cancelled. */
export function endDeviceSignIn(): void {
  request = null;
}

readDeviceRequest();
