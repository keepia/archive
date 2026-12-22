// A stand-in for window.visualViewport, shared by the specs that model the
// soft keyboard of a phone (#125, #150). Neither engine here has a soft
// keyboard, so the test sets the visual viewport's top and height and
// dispatches its resize event; the layout, flatpickr and every rect stay real.
// The real keyboard is the device check.
import type { Page } from "@playwright/test";

/** Replaces window.visualViewport before the page's scripts run. */
export async function installStandIn(page: Page) {
  await page.addInitScript(() => {
    class Stand extends EventTarget {
      offsetLeft = 0;
      pageLeft = 0;
      scale = 1;
      /** Listeners added less removed: none may stay behind a closed calendar. */
      listeners = 0;
      addEventListener(...args: Parameters<EventTarget["addEventListener"]>) {
        this.listeners++;
        super.addEventListener(...args);
      }
      removeEventListener(...args: Parameters<EventTarget["removeEventListener"]>) {
        this.listeners--;
        super.removeEventListener(...args);
      }
      get offsetTop() {
        return (window as unknown as { standInTop?: number }).standInTop ?? 0;
      }
      /** The spec's pan: the visual viewport's top in the document (pklnx/archivum#227). */
      get pageTop() {
        return window.scrollY + this.offsetTop;
      }
      get width() {
        return window.innerWidth;
      }
      get height() {
        return (window as unknown as { standInHeight?: number }).standInHeight ?? window.innerHeight;
      }
    }
    Object.defineProperty(window, "visualViewport", { configurable: true, value: new Stand() });
  });
}

/** Sets the stand-in's top (the browser's pan) and height and tells the page. */
export function setView(page: Page, view: { top: number; height: number }) {
  return page.evaluate((v) => {
    const w = window as unknown as { standInTop: number; standInHeight: number };
    w.standInTop = v.top;
    w.standInHeight = v.height;
    window.visualViewport!.dispatchEvent(new Event("resize"));
  }, view);
}

/** The listeners the page has left on the stand-in. */
export function standInListeners(page: Page) {
  return page.evaluate(() => (window.visualViewport as unknown as { listeners: number }).listeners);
}
