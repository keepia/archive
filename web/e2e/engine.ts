// Engine facts that some tests' expectations follow (#398). The suite runs
// in Chromium (Playwright's headless shell) and in Playwright's WebKit: the
// Linux port in CI, the macOS port on a local Mac (#159, helpers below). An
// assertion about the app holds in both; where an expected value is an engine
// fact, a helper here reads that fact from the browser, or names it by engine
// where only provoking it would show it, instead of a skip per browser.
import type { Page } from "@playwright/test";
import { expect, lostCharacter } from "./fixtures";

/**
 * Whether the page's browser has passkeys as the app checks it
 * (web/src/webauthn.ts, passkeysSupported): window.PublicKeyCredential is a
 * function and navigator.credentials exists. Playwright's WebKit stubs
 * PublicKeyCredential as an object in its bootstrap script, so the app
 * offers no passkeys there. In Chromium it must be true, so a check that
 * follows it is never vacuous there.
 */
export async function passkeysSupported(page: Page, browserName: string): Promise<boolean> {
  const supported = await page.evaluate(() => typeof window.PublicKeyCredential === "function" && !!navigator.credentials);
  if (browserName === "chromium") expect(supported, "Chromium has WebAuthn").toBe(true);
  return supported;
}

/**
 * Whether the engine refuses a fetch that a document starts while its main
 * frame has a navigation to a new document in flight (#552). WebKit does:
 * CachedResource::load fails it before any request is sent, and WebKit logs
 * "Fetch API cannot load <url> due to access control checks.", which
 * Playwright reports as a page error. Chromium sends the request. A test
 * that waits for the one or the other times out where this is wrong, so it
 * is never vacuous.
 */
export function refusesFetchDuringNavigation(browserName: string): boolean {
  return browserName === "webkit";
}

/**
 * The first line of the guards' problem for a same-origin fetch that fails
 * an access-control check (route.abort("accessdenied")), as each engine
 * reports it (#552). WebKit: the page error "Fetch API cannot load <url> due
 * to access control checks.", which WebKit logs from the network callback,
 * with no script running, so it has no stack; Playwright dropped the
 * character after the first colon, the one in the URL's "http:", and the
 * guards show lostCharacter for it (fixtures.ts, pageErrorText). Chromium:
 * the console error "Failed to load resource: net::ERR_ACCESS_DENIED" at
 * the URL.
 */
export function accessDeniedFetchProblem(browserName: string, url: string): string {
  if (browserName !== "webkit") return `console error: Failed to load resource: net::ERR_ACCESS_DENIED (${url})`;
  const colon = url.indexOf(":");
  return `page error: Fetch API cannot load ${url.slice(0, colon + 1)}${lostCharacter}${url.slice(colon + 2)} due to access control checks.`;
}

/**
 * Whether the page's browser is WebKit on macOS (Safari's engine on its own
 * platform). The webkit project's Desktop Safari descriptor sets a Macintosh
 * user agent on every platform, so the platform is read from
 * navigator.platform, which the descriptor does not override.
 * Two engine facts follow from it (#159): a click does not focus a button or
 * link (clickModel.ts models it for every engine), and plain Tab does not
 * always reach a control: whether it reaches a button depends on the system's
 * keyboard navigation setting, and whether it reaches a link on the
 * tabs-to-links preference (with keyboard navigation on, plain Tab reaches
 * the header bar's buttons but still not the Profile link). Option+Tab walks
 * every control in both settings. Chromium is never it.
 */
export async function isMacWebKit(page: Page, browserName: string): Promise<boolean> {
  if (browserName !== "webkit") return false;
  return page.evaluate(() => navigator.platform.startsWith("Mac"));
}

/** Whether a mouse click focuses the clicked button (not on macOS WebKit). */
export async function clickFocusesButtons(page: Page, browserName: string): Promise<boolean> {
  return !(await isMacWebKit(page, browserName));
}

/**
 * The key that walks every control forwards or backwards, as a keyboard
 * user of the engine presses it: Tab, but Option+Tab in WebKit on macOS,
 * where whether plain Tab reaches a button depends on the system's keyboard
 * navigation setting, and a link on the tabs-to-links preference, while
 * Option+Tab walks every control in both settings. The test does not assert
 * that plain Tab skips anything.
 */
export async function tabKeys(page: Page, browserName: string): Promise<{ next: string; prev: string }> {
  return (await isMacWebKit(page, browserName)) ? { next: "Alt+Tab", prev: "Alt+Shift+Tab" } : { next: "Tab", prev: "Shift+Tab" };
}

/**
 * Whether Playwright reports the Cookie header the browser sends in a
 * request's headers (request.allHeaders()) (#67). Playwright's WebKit does
 * not: under the suite's interception its requests show no Cookie header
 * even where the browser sends one, so a test reads the session cookie from
 * the browser context there instead. A check that follows it in Chromium
 * expects the header where the cookie is sent, so it is never vacuous there.
 */
export function reportsCookieHeader(browserName: string): boolean {
  return browserName !== "webkit";
}
