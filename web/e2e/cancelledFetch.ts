// A request the browser cancels, not the page (pklnx/archivum#220): an
// Escape that settles a typed date starts a list request inside its keydown,
// and the browser may cancel it; fetch then rejects with a TypeError. No
// engine here cancels it on its own, so a stand-in for fetch rejects the next
// request to a path once, as the browser would, before anything is sent: no
// request, no console error, the same in every engine. The retry is a real
// request.
import type { Page } from "@playwright/test";

/**
 * Installs the stand-in before the page's scripts run. With `first` the
 * first fetch of that path after each load fails; otherwise nothing fails
 * until cancelNext.
 */
export async function installCancelledFetch(page: Page, first?: string) {
  await page.addInitScript((first) => {
    const w = window as unknown as { cancelNext?: string; cancelled?: string[] };
    w.cancelled = [];
    w.cancelNext = first;
    const real = window.fetch.bind(window);
    window.fetch = (input: RequestInfo | URL, init?: RequestInit) => {
      const url = typeof input === "string" ? input : input instanceof URL ? input.href : input.url;
      const path = new URL(url, location.href).pathname;
      if (w.cancelNext && path === w.cancelNext) {
        w.cancelNext = undefined;
        w.cancelled!.push(url);
        return Promise.reject(new TypeError("Failed to fetch"));
      }
      return real(input, init);
    };
  }, first);
}

/** The next fetch of this path (e.g. "/api/audit") fails as a request the browser cancelled. */
export async function cancelNext(page: Page, path: string) {
  await page.evaluate((p) => ((window as unknown as { cancelNext?: string }).cancelNext = p), path);
}

/** The URLs the stand-in failed so far. */
export async function cancelledURLs(page: Page): Promise<string[]> {
  return page.evaluate(() => (window as unknown as { cancelled: string[] }).cancelled);
}
