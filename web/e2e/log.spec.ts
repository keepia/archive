// The Log page's From/To in a real browser (#377): the search filters'
// Carbon date range, not the browser's date input. Aktion and Wer take
// several values, kept in the address (#376). The calendar is
// flatpickr's, appended to the body, so it neither widens nor scrolls the
// page or its scroll container (.accounts-page). The fixture's guards fail
// a test on any console error or CSP violation, which covers flatpickr's
// positioning under style-src 'self'.
import { devices, type Locator, type Page } from "@playwright/test";
import { expect, test } from "./fixtures";
import { sideScroll, sideScrolls } from "./layout";
import { installStandIn } from "./visualViewport";
import { caretToEnd } from "./engine";
import { cancelledURLs, installCancelledFetch } from "./cancelledFetch";

/** Today in the page's time zone, as YYYY-MM-DD. */
const today = (page: Page) =>
  page.evaluate(() => {
    const d = new Date();
    return `${d.getFullYear()}-${String(d.getMonth() + 1).padStart(2, "0")}-${String(d.getDate()).padStart(2, "0")}`;
  });

/** The Log's default since: the local day 30 days back, as LogPage's defaultFilter has it. */
const defaultSince = (page: Page) =>
  page.evaluate(() => {
    const d = new Date();
    d.setDate(d.getDate() - 30);
    return `${d.getFullYear()}-${String(d.getMonth() + 1).padStart(2, "0")}-${String(d.getDate()).padStart(2, "0")}`;
  });

/**
 * The instant the request carries for a local day (#402): the start of the
 * day as since (startOf), the start of the next day as until (endOf).
 * Computed before a request promise is set up, so auditRequest stays
 * synchronous.
 */
const localMidnight = (page: Page, day: string, after: number) =>
  page.evaluate(
    ([day, after]) => {
      const [y, m, d] = day.split("-").map(Number);
      return new Date(y!, m! - 1, d! + after).toISOString();
    },
    [day, after] as const,
  );
const startOf = (page: Page, day: string) => localMidnight(page, day, 0);
const endOf = (page: Page, day: string) => localMidnight(page, day, 1);

/**
 * Fixes the page's clock at 00:01 of today's local day (capped at the real
 * now), before the page loads: the hour after local midnight in which a
 * plain since=today was read as a UTC day after the server's default until
 * and answered 400 (#402). Timers keep running.
 */
async function justAfterMidnight(page: Page) {
  const at = await page.evaluate(() => {
    const n = new Date();
    return Math.min(new Date(n.getFullYear(), n.getMonth(), n.getDate(), 0, 1).getTime(), n.getTime());
  });
  await page.clock.setFixedTime(at);
}

/** The next /api/audit request that has these query parameters. */
const auditRequest = (page: Page, params: Record<string, string>) =>
  page.waitForRequest((r) => {
    const u = new URL(r.url());
    if (u.pathname !== "/api/audit") return false;
    const want = Object.entries(params);
    return want.every(([k, v]) => u.searchParams.get(k) === v) && [...u.searchParams.keys()].every((k) => k in params);
  });

/**
 * The next /api/audit request with exactly these parameters, repeated ones
 * in this order.
 */
const auditRequestAll = (page: Page, params: Record<string, string[]>) =>
  page.waitForRequest((r) => {
    const u = new URL(r.url());
    if (u.pathname !== "/api/audit") return false;
    const keys = [...new Set(u.searchParams.keys())];
    return keys.length === Object.keys(params).length && keys.every((k) => JSON.stringify(u.searchParams.getAll(k)) === JSON.stringify(params[k]));
  });

/** A filter's field (Carbon's MultiSelect), its menu, the text it shows and its tag's clear button. */
function choice(main: Locator, label: string) {
  const field = main.getByRole("combobox", { name: label });
  // The inner locator of has is relative to the outer one: from the page, not from main.
  const box = main.locator(".cds--multi-select", { has: main.page().getByRole("combobox", { name: label }) });
  return { field, box, menu: box.getByRole("listbox"), text: field.locator(".cds--list-box__label"), clear: box.getByRole("button", { name: "Auswahl leeren" }) };
}

/** The page's texts the helpers look for, by language. */
const texts = {
  de: { title: "Protokoll", from: "Von", to: "Bis", action: "Aktion", who: "Wer", long: ["Aufbewahrung und Legal Holds", "Benutzerverwaltung", "Manuelle Synchronisierungen"] },
  en: { title: "Log", from: "From", to: "To", action: "Action", who: "Who", long: ["Retention and legal holds", "User management", "Manual syncs"] },
};

async function open(page: Page, names = texts.de) {
  await page.goto("/?view=log");
  const main = page.getByRole("main");
  await expect(main.getByRole("heading", { name: names.title, level: 1 })).toBeVisible();
  const from = main.getByRole("textbox", { name: names.from });
  const to = main.getByRole("textbox", { name: names.to });
  await expect(from).not.toHaveValue("");
  return { main, from, to, calendar: page.locator(".flatpickr-calendar.open") };
}

/** Neither the page nor the Log's scroll container scrolls sideways. */
async function noSideScroll(page: Page) {
  expect(await sideScrolls(page), "the page scrolls sideways").toBe(false);
  const s = await sideScroll(page.locator(".accounts-page"));
  expect(s.scrollLeft, ".accounts-page scrollLeft").toBe(0);
  expect(s.scrollWidth, ".accounts-page scrollWidth").toBe(s.clientWidth);
}

type Box = { x: number; y: number; width: number; height: number };

/** The entries of an open filter menu: their labels' sizes and their place in the menu. */
const menuEntries = (c: ReturnType<typeof choice>) =>
  c.menu.locator(".cds--checkbox-label").evaluateAll((labels) =>
    labels.map((l) => {
      // The text is in Carbon's .cds--checkbox-label-text, a block that cuts
      // it with "…" (as the label and the option around it do). A range
      // over the text measures it as laid out, not as clipped.
      const text = l.querySelector(".cds--checkbox-label-text") ?? l;
      const range = document.createRange();
      range.selectNodeContents(text);
      const r = range.getBoundingClientRect();
      const m = l.closest(".cds--list-box__menu")!.getBoundingClientRect();
      return {
        text: l.textContent ?? "",
        // How far the text runs past its box or the label's; 0 when it is not cut.
        overflow: Math.max(0, text.scrollWidth - text.clientWidth, l.scrollWidth - l.clientWidth),
        height: l.getBoundingClientRect().height,
        line: parseFloat(getComputedStyle(l).lineHeight),
        inside: r.left >= m.left - 1 && r.right <= m.right + 1,
      };
    }),
  );

/**
 * Opens a filter's menu and checks that it shows every entry in full
 * (#486): each on one line, not cut and inside the menu; the menu at least
 * as wide as the field and on screen; the field keeps its box and still
 * cuts its text; nothing scrolls sideways. Closes the menu again and
 * returns its box.
 */
async function menuInFull(page: Page, c: ReturnType<typeof choice>): Promise<Box> {
  const before = (await c.box.boundingBox())!;
  await c.field.click();
  await expect(c.field).toHaveAttribute("aria-expanded", "true");
  await expect(c.menu.getByRole("option").first()).toBeVisible();
  const entries = await menuEntries(c);
  expect(entries.length, "the menu has entries").toBeGreaterThan(1);
  for (const e of entries) {
    expect(e.overflow, `${e.text} is not cut`).toBe(0);
    expect(e.height, `${e.text} is one line`).toBeLessThanOrEqual(1.5 * e.line);
    expect(e.inside, `${e.text} is inside the menu`).toBe(true);
  }
  const menu = (await c.menu.boundingBox())!;
  const field = (await c.box.boundingBox())!;
  expect(menu.width, "the menu is at least as wide as the field").toBeGreaterThanOrEqual(field.width - 1);
  for (const k of ["x", "y", "width", "height"] as const) expect(Math.abs(field[k] - before[k]), `the field's ${k}`).toBeLessThanOrEqual(1);
  expect(await c.text.evaluate((el) => getComputedStyle(el).textOverflow)).toBe("ellipsis");
  await expect(c.menu).toBeInViewport({ ratio: 1 });
  await noSideScroll(page);
  await page.keyboard.press("Escape");
  await expect(c.field).toHaveAttribute("aria-expanded", "false");
  return menu;
}
/** The boxes of From, To and the Action select. */
async function boxes(from: Locator, to: Locator, action: Locator): Promise<[Box, Box, Box]> {
  const box = async (l: Locator) => {
    const b = await l.boundingBox();
    expect(b).not.toBeNull();
    return b!;
  };
  return [await box(from), await box(to), await box(action)];
}

async function calendarOnScreen(page: Page, calendar: Locator) {
  await expect(calendar).toBeVisible();
  await expect(calendar).toHaveAttribute("aria-label", "Kalender");
  await expect(calendar).toBeInViewport({ ratio: 1 });
  await noSideScroll(page);
}

test.describe("in German", () => {
  test.use({ locale: "de-DE" });

  for (const size of [
    { name: "desktop 1280×800", viewport: { width: 1280, height: 800 } },
    { name: "phone 390×780", viewport: { width: 390, height: 780 } },
  ]) {
    test.describe(size.name, () => {
      test.use({ viewport: size.viewport });

      test("Von and Bis are text fields in the user's format that open Carbon's calendar on screen", async ({ page }) => {
        const { from, to, calendar } = await open(page);
        for (const field of [from, to]) {
          await expect(field).toHaveAttribute("type", "text");
          await expect(field).toHaveAttribute("placeholder", "TT.MM.JJJJ");
          await expect(field).toHaveAccessibleDescription("Format: TT.MM.JJJJ");
        }
        await expect(from).toHaveValue(/^\d{2}\.\d{2}\.\d{4}$/);
        await from.click();
        await calendarOnScreen(page, calendar);
        // Escape in the field closes the calendar.
        await page.keyboard.press("Escape");
        await expect(calendar).toHaveCount(0);
        await to.click();
        await calendarOnScreen(page, calendar);
        await page.keyboard.press("Escape");
        await expect(calendar).toHaveCount(0);
      });

      test("a picked range and a picked single day send since/until as local days; a typed past range shows no entries", async ({ page }) => {
        await justAfterMidnight(page);
        // Today's entry in the log, whatever the hour.
        expect((await page.request.get("/api/messages?q=log-local-days")).status()).toBe(200);
        const { main, from, to, calendar } = await open(page);
        const day = await today(page);
        const since = await startOf(page, await defaultSince(page));
        const [start, end] = [await startOf(page, day), await endOf(page, day)];
        // East of UTC, local midnight is 22:00 or 23:00 UTC of the day before.
        const [y, m, d] = day.split("-");
        const utcDayBefore = new Date(Date.UTC(Number(y), Number(m) - 1, Number(d) - 1)).toISOString().slice(0, 10);
        expect(start).toMatch(new RegExp(`^${utcDayBefore}T2[23]:00:00\\.000Z$`));
        // The calendar opens at From's month. The default From is 30 days
        // back, which can be two months back (on 1 March, and on 2 March in a
        // non-leap year), so go forward until today's cell is there, at most
        // twice. flatpickr redraws the month on the click itself.
        const todayCell = calendar.locator(".flatpickr-day.today:not(.prevMonthDay):not(.nextMonthDay)");
        const openAtToday = async () => {
          await from.click();
          await expect(calendar).toBeVisible();
          for (let i = 0; i < 2 && (await todayCell.count()) === 0; i++) await calendar.getByLabel("Nächster Monat").click();
          await expect(todayCell).toHaveCount(1);
        };
        // With the default From set, a click on today ends the range there.
        await openAtToday();
        const ended = auditRequest(page, { since, until: end });
        await todayCell.click();
        expect((await (await ended).response())?.status()).toBe(200);
        await expect(calendar).toHaveCount(0);
        // Emptied From, left with a click outside: open at the start, Bis
        // kept (#205; the epoch as since, not the server's 30 days). (Tab
        // moves into the calendar and commits nothing: #385.)
        const heading = main.getByRole("heading", { name: "Protokoll", level: 1 });
        const openStart = auditRequest(page, { since: "1970-01-01T00:00:00.000Z", until: end });
        await from.fill("");
        await heading.click();
        expect((await (await openStart).response())?.status()).toBe(200);
        await expect(from).toHaveValue("");
        await expect(to).toHaveValue(`${d}.${m}.${y}`);
        // Bis emptied too: no dates (the server's 30 days); focus is not taken back to Bis.
        const cleared = auditRequest(page, {});
        await to.fill("");
        await heading.click();
        await cleared;
        await expect(from).toHaveValue("");
        await expect(to).toHaveValue("");
        await expect(calendar).toHaveCount(0);
        await expect(to).not.toBeFocused();
        // A new range: today alone, then today as start and end.
        await openAtToday();
        const alone = auditRequest(page, { since: start });
        await todayCell.click();
        expect((await (await alone).response())?.status()).toBe(200);
        const picked = auditRequest(page, { since: start, until: end });
        await todayCell.click();
        expect((await (await picked).response())?.status()).toBe(200);
        await expect(calendar).toHaveCount(0);
        await expect(from).toHaveValue(`${d}.${m}.${y}`);
        await expect(to).toHaveValue(`${d}.${m}.${y}`);
        // Today's entries (at least the search above).
        await expect(main.getByRole("table", { name: "Protokoll" }).getByRole("row").nth(1)).toBeVisible();
        await noSideScroll(page);

        // Typed, committed with Enter as a user does.
        await from.fill("01.01.2020");
        await from.press("Enter");
        await to.fill("31.01.2020");
        const typed = auditRequest(page, { since: "2019-12-31T23:00:00.000Z", until: "2020-01-31T23:00:00.000Z" });
        await to.press("Enter");
        await typed;
        await expect(main.getByText("Keine Einträge in diesem Zeitraum.")).toBeVisible();
        await expect(from).toHaveValue("01.01.2020");
        await expect(to).toHaveValue("31.01.2020");
      });
    });
  }

  // The soft keyboard on a phone (#125): it shrinks the visual viewport and
  // nothing else, so flatpickr, which places its body-appended calendar under
  // the field, never learns of it and the keyboard covers the last rows.
  // Neither engine here has a soft keyboard, so window.visualViewport is a
  // stand-in whose height the test sets (the share of the screen the Pixel 7's
  // Gboard leaves, 423 of 783 px, measured in #143); the layout, the scroller,
  // flatpickr and every rect are real. The real keyboard is the device check.
  test.describe("a phone with a soft keyboard", () => {
    const { defaultBrowserType: _browser, ...iphone13 } = devices["iPhone 13"];
    test.use(iphone13);

    test.beforeEach(async ({ page }) => {
      await installStandIn(page);
    });

    /** The stand-in's height: the keyboard leaves this share of the screen. */
    const visibleOf = (page: Page, share: number) => page.evaluate((s) => Math.round(window.innerHeight * s), share);
    const keyboard = (page: Page, height: number) =>
      page.evaluate((h) => {
        (window as unknown as { standInHeight: number }).standInHeight = h;
        window.visualViewport!.dispatchEvent(new Event("resize"));
      }, height);
    /** The calendar, the start field and the page, as the layout has them now. */
    const measure = (page: Page) =>
      page.evaluate(() => {
        const c = document.querySelector(".flatpickr-calendar.open")!.getBoundingClientRect();
        const f = document.querySelector<HTMLElement>(".log-filters input")!.getBoundingClientRect();
        const h = document.querySelector(".cds--header")!.getBoundingClientRect();
        return {
          calendar: { top: c.top, bottom: c.bottom },
          field: { top: f.top, bottom: f.bottom },
          header: h.bottom,
          scrollTop: document.querySelector(".accounts-page")!.scrollTop,
          scrollY: window.scrollY,
          width: window.innerWidth,
          inset: document.documentElement.style.getPropertyValue("--app-keyboard-inset"),
        };
      });
    const gap = 8;
    /** Whether the open calendar lies over the field (as covers() in calendarClearance.ts). */
    const coversField = (field: Locator) =>
      field.evaluate((f) => {
        const c = document.querySelector(".flatpickr-calendar.open")!.getBoundingClientRect();
        const r = f.getBoundingClientRect();
        return Math.min(c.right, r.right) - Math.max(c.left, r.left) > 0 && Math.min(c.bottom, r.bottom) - Math.max(c.top, r.top) > 0;
      });

    /** The Log page at its top, "Bis" tapped, the calendar open. */
    async function openBis(page: Page) {
      const o = await open(page);
      await page.locator(".accounts-page").evaluate((el) => (el.scrollTop = 0));
      await o.to.tap();
      await expect(o.calendar).toBeVisible();
      // Past its opening slide (a CSS animation), so the rects are where it is laid out.
      await o.calendar.evaluate((el) => Promise.all(el.getAnimations().map((a) => a.finished)).then(() => undefined));
      return o;
    }

    test("the keyboard leaves room for header, field and calendar: scrolled, the calendar stays under the field", async ({ page }) => {
      const { calendar, from, to } = await openBis(page);
      const visible = await visibleOf(page, 0.75);
      const before = await measure(page);
      expect(before.calendar.bottom + gap, "the model covers the calendar").toBeGreaterThan(visible);
      await keyboard(page, visible);
      await expect.poll(async () => (await measure(page)).calendar.bottom).toBeLessThanOrEqual(visible - gap + 0.5);
      const m = await measure(page);
      expect(m.scrollTop, ".accounts-page scrolled").toBeGreaterThan(0);
      expect(m.field.top, "the field stays below the header").toBeGreaterThanOrEqual(m.header - 0.5);
      expect(Math.abs(m.calendar.top - m.field.bottom - (before.calendar.top - before.field.bottom)), "the calendar is as far under the field as before").toBeLessThanOrEqual(1);
      // Neither zoom, nor the window, nor the width moved.
      const inner = await page.evaluate(() => window.innerHeight);
      expect([m.scrollY, m.width, m.inset]).toEqual([0, before.width, `${inner - visible}px`]);
      expect(await page.evaluate(() => window.visualViewport!.scale)).toBe(1);
      await noSideScroll(page);

      // The range plugin opens again on a tap in the other field, with no
      // close between: the calendar is clear again, not back under the keyboard.
      await from.tap();
      await expect(calendar).toBeVisible();
      await expect.poll(async () => (await measure(page)).calendar.bottom).toBeLessThanOrEqual(visible - gap + 0.5);
      // Closed, the helper is gone: no inset, and a later resize scrolls nothing.
      await page.keyboard.press("Escape");
      await expect(calendar).toHaveCount(0);
      await expect.poll(() => page.evaluate(() => document.documentElement.style.getPropertyValue("--app-keyboard-inset"))).toBe("");
      // The tap in the other field opened the calendar a second time; both runs are over.
      expect(await page.evaluate(() => (window.visualViewport as unknown as { listeners: number }).listeners), "no listener stays on the visual viewport").toBe(0);
      const scrolled = (await page.locator(".accounts-page").evaluate((el) => el.scrollTop)) as number;
      await keyboard(page, await visibleOf(page, 0.5));
      expect(await page.locator(".accounts-page").evaluate((el) => el.scrollTop)).toBe(scrolled);
      await expect(to).toBeVisible();
    });

    test("the keyboard measured on the Pixel 7: header, field and calendar do not fit, the calendar is lifted over the field, and the last day can be tapped", async ({ page }) => {
      const { calendar, to } = await openBis(page);
      const visible = await visibleOf(page, 423 / 783);
      const before = await measure(page);
      // The calendar alone fits (336 + 2 gaps), header + field + calendar do not.
      expect(visible).toBeGreaterThanOrEqual(336 + 2 * gap);
      expect(before.calendar.bottom + gap, "the model covers the calendar").toBeGreaterThan(visible);
      await keyboard(page, visible);
      await expect.poll(async () => (await measure(page)).calendar.bottom).toBeLessThanOrEqual(visible - gap + 0.5);
      const m = await measure(page);
      expect(m.calendar.top).toBeGreaterThanOrEqual(0);
      expect(m.scrollTop, ".accounts-page scrolled to its limit").toBeGreaterThan(0);
      expect(m.field.top, "the field stays below the header").toBeGreaterThanOrEqual(m.header - 0.5);
      expect(m.calendar.top, "the calendar lies over the field").toBeLessThan(m.field.bottom);
      expect(m.scrollY).toBe(0);
      await noSideScroll(page);
      // flatpickr puts the calendar back under the field on a window resize
      // (Android's URL bar, rotation), which covers it again: the helper runs
      // after it. The visible height grows by 20 px without a visual viewport
      // event, so the calendar ends where the new height puts it only if the
      // helper ran after flatpickr's own placement (no wait for it: the end
      // state differs from the one before and from flatpickr's placement).
      await page.evaluate((h) => {
        (window as unknown as { standInHeight: number }).standInHeight = h;
        window.dispatchEvent(new Event("resize"));
      }, visible + 20);
      await expect.poll(async () => Math.abs((await measure(page)).calendar.bottom - (visible + 20 - gap)), { message: "the calendar ends 8 px above the new bottom" }).toBeLessThanOrEqual(0.5);
      // The last day of the last row is above the stand-in's (grown) bottom and a tap picks it.
      const last = calendar.locator(".flatpickr-day").last();
      const box = (await last.boundingBox())!;
      expect(box.y + box.height).toBeLessThanOrEqual(visible + 20);
      const day = await last.evaluate((el) => {
        const d = (el as unknown as { dateObj: Date }).dateObj;
        return `${String(d.getDate()).padStart(2, "0")}.${String(d.getMonth() + 1).padStart(2, "0")}.${d.getFullYear()}`;
      });
      await page.touchscreen.tap(box.x + box.width / 2, box.y + box.height / 2);
      await expect(to).toHaveValue(day);
      await expect(calendar).toHaveCount(0);

      // Bis again: the lifted calendar lies over it, so typing hides the
      // calendar and the typed text can be read (#205); a tap shows it again.
      await to.tap();
      await expect(calendar).toBeVisible();
      await expect.poll(() => coversField(to), { message: "precondition: the calendar lies over Bis" }).toBe(true);
      await caretToEnd(to);
      await page.keyboard.type("5");
      await expect(calendar).toBeHidden();
      await expect(to).toBeFocused();
      await expect(to).toHaveValue(/5$/);
      await to.tap();
      await expect(calendar).toBeVisible();
      await expect(to).toBeFocused();
    });

    test("a panned visual viewport (iOS pans to the focused field): the field is held below the view's top, not the screen's", async ({ page }) => {
      const { calendar } = await openBis(page);
      const [top, height] = [120, await visibleOf(page, 0.54)];
      await page.evaluate((t) => ((window as unknown as { standInTop: number }).standInTop = t), top);
      await keyboard(page, height);
      await expect.poll(async () => (await measure(page)).calendar.bottom).toBeLessThanOrEqual(top + height - gap + 0.5);
      const m = await measure(page);
      expect(m.field.top, "the field stays below the view's top").toBeGreaterThanOrEqual(top + gap - 0.5);
      expect(m.calendar.top, "the calendar stays inside the view").toBeGreaterThanOrEqual(top + gap - 0.5);
      await expect(calendar).toBeVisible();
    });

    test("leaving the page with the calendar open ends the helper: no inset, no listener", async ({ page }) => {
      const { calendar } = await openBis(page);
      await keyboard(page, await visibleOf(page, 0.75));
      await expect.poll(() => page.evaluate(() => document.documentElement.style.getPropertyValue("--app-keyboard-inset"))).not.toBe("");
      // The app's own navigation (urlState listens to popstate): the Log view unmounts.
      await page.evaluate(() => {
        window.history.pushState(null, "", "/?view=accounts");
        window.dispatchEvent(new PopStateEvent("popstate"));
      });
      await expect(page.getByRole("main").getByRole("heading", { name: "Protokoll", level: 1 })).toHaveCount(0);
      await expect(calendar).toHaveCount(0);
      await expect.poll(() => page.evaluate(() => document.documentElement.style.getPropertyValue("--app-keyboard-inset"))).toBe("");
      expect(await page.evaluate(() => (window.visualViewport as unknown as { listeners: number }).listeners)).toBe(0);
    });

    test("a short page has no room to scroll: the inset makes it, so the calendar still ends above the keyboard", async ({ page }) => {
      const { calendar } = await open(page);
      // Only the filters are left in the page: nothing below to scroll into.
      await page.locator(".accounts-page .page").evaluate((el) => {
        for (const c of Array.from(el.children)) if (!c.classList.contains("page-header") && !c.classList.contains("log-filters")) (c as HTMLElement).style.display = "none";
      });
      await page.locator(".accounts-page").evaluate((el) => (el.scrollTop = 0));
      const room = await page.locator(".accounts-page").evaluate((el) => el.scrollHeight - el.clientHeight);
      expect(room, "the page is short").toBeLessThan(40);
      await page.getByRole("main").getByRole("textbox", { name: "Bis" }).tap();
      await expect(calendar).toBeVisible();
      const visible = await visibleOf(page, 0.75);
      await keyboard(page, visible);
      await expect.poll(async () => (await measure(page)).calendar.bottom).toBeLessThanOrEqual(visible - gap + 0.5);
      expect((await measure(page)).scrollTop, "the inset gave scroll room").toBeGreaterThan(room);
    });

    test("a keyboard smaller than the calendar: the top stays on screen, the start field keeps focus and takes typed text", async ({ page }) => {
      const { calendar, from } = await open(page);
      await page.locator(".accounts-page").evaluate((el) => (el.scrollTop = 0));
      await from.tap();
      await expect(calendar).toBeVisible();
      const visible = 300;
      expect(visible, "the calendar alone does not fit").toBeLessThan(336 + 2 * gap);
      await keyboard(page, visible);
      await expect.poll(async () => Math.round((await measure(page)).calendar.top)).toBe(gap);
      await expect(from).toBeFocused();
      expect(await coversField(from), "precondition: the calendar lies over Von").toBe(true);
      await caretToEnd(from);
      await page.keyboard.type("5");
      await expect(from).toHaveValue(/5$/);
      // The calendar covers the field: hidden while typing (#205), still open.
      await expect(calendar).toBeHidden();
      await expect(from).toBeFocused();
      // The keyboard goes away: flatpickr puts the calendar back under Von,
      // which it no longer covers, and it shows again.
      await keyboard(page, await page.evaluate(() => window.innerHeight));
      await expect(calendar).toBeVisible();
      expect(await coversField(from), "the calendar no longer lies over Von").toBe(false);
      await expect(from).toBeFocused();
      // The keyboard again, then a tap on Von: shown, its top held at the gap.
      await keyboard(page, visible);
      await from.tap();
      await expect(calendar).toBeVisible();
      await expect.poll(async () => Math.round((await measure(page)).calendar.top)).toBe(gap);
    });
  });

  // A list request the browser cancelled (an Escape that settles a typed
  // date starts one inside its keydown) is asked for once more before an
  // error shows (pklnx/archivum#220; cancelledFetch.ts).
  test("a list request the browser cancelled is asked for once more: no alert, the list shows", async ({ page }) => {
    expect((await page.request.get("/api/messages?q=log-cancelled-request")).status()).toBe(200);
    await installCancelledFetch(page, "/api/audit");
    const asked = page.waitForRequest((r) => new URL(r.url()).pathname === "/api/audit");
    const { main } = await open(page);
    await asked;
    await expect(main.getByRole("table", { name: "Protokoll" }).getByRole("row").nth(1)).toBeVisible();
    await expect(main.getByRole("alert")).toHaveCount(0);
    expect(await cancelledURLs(page)).toHaveLength(1);
  });

  // Von and Bis show exactly the dates that are sent (#385). The fixture's
  // guards fail a test on an uncaught error (flatpickr's TypeError on main).
  test.describe("fields and query agree", () => {
    test.use({ viewport: { width: 1280, height: 800 } });

    // With Bis alone, a day picked in the calendar from Bis replaces Bis and
    // Von stays empty, also after a new Bis was typed (pklnx/archivum#220).
    test("Bis alone, a new Bis typed, then a day clicked: the day replaces Bis, Von stays empty", async ({ page }) => {
      const day = await today(page);
      const [y, m, d] = day.split("-") as [string, string, string];
      // A day of this month other than today.
      const pick = Number(d) === 1 ? 2 : 1;
      const picked = `${y}-${m}-${String(pick).padStart(2, "0")}`;
      await page.goto(`/?view=log&since=&until=${day}`);
      const main = page.getByRole("main");
      const from = main.getByRole("textbox", { name: "Von" });
      const to = main.getByRole("textbox", { name: "Bis" });
      const calendar = page.locator(".flatpickr-calendar.open");
      await expect(to).toHaveValue(`${d}.${m}.${y}`);
      await expect(from).toHaveValue("");
      await to.click();
      await expect(calendar).toBeVisible();
      await to.fill(`15.${m}.${y}`);
      await expect(calendar).toBeVisible();
      const sent = auditRequest(page, { since: "1970-01-01T00:00:00.000Z", until: await endOf(page, picked) });
      await calendar.locator(".flatpickr-day:not(.prevMonthDay):not(.nextMonthDay)", { hasText: new RegExp(`^${pick}$`) }).click();
      expect((await (await sent).response())?.status()).toBe(200);
      await expect(from).toHaveValue("");
      await expect(to).toHaveValue(`${String(pick).padStart(2, "0")}.${m}.${y}`);
      await expect(calendar).toHaveCount(0);
      await expect(page).toHaveURL(new RegExp(`[?&]since=(&|$)`));
    });

    /** Every /api/audit request from now on, as its query parameters. */
    function auditRequests(page: Page) {
      const seen: Record<string, string>[] = [];
      page.on("request", (r) => {
        const u = new URL(r.url());
        if (u.pathname === "/api/audit") seen.push(Object.fromEntries(u.searchParams));
      });
      return seen;
    }

    /** A range typed and committed with Enter: 01.01.2020 – 20.01.2020. */
    async function typedRange(page: Page, from: Locator, to: Locator) {
      await from.fill("01.01.2020");
      const start = auditRequest(page, { since: "2019-12-31T23:00:00.000Z" });
      await from.press("Enter");
      await start;
      await to.fill("20.01.2020");
      const range = auditRequest(page, { since: "2019-12-31T23:00:00.000Z", until: "2020-01-20T23:00:00.000Z" });
      await to.press("Enter");
      await range;
    }

    test("the default Von emptied, then Enter: no dates, focus stays in Von", async ({ page }) => {
      const { from, to } = await open(page);
      await from.fill("");
      const cleared = auditRequest(page, {});
      await from.press("Enter");
      await cleared;
      await expect(from).toHaveValue("");
      await expect(to).toHaveValue("");
      await expect(from).toBeFocused();
    });

    test("a typed future Von alone shows no entries, not an error (#468)", async ({ page }) => {
      const { main, from, to } = await open(page);
      await expect(to).toHaveValue("");
      await from.fill("01.01.2099");
      const future = auditRequest(page, { since: "2098-12-31T23:00:00.000Z" });
      await from.press("Enter");
      expect((await (await future).response())?.status()).toBe(200);
      await expect(main.getByText("Keine Einträge in diesem Zeitraum.")).toBeVisible();
      // The Log's error is an alert with text in main; the app shell keeps an empty one.
      await expect(main.getByRole("alert").filter({ hasText: /\S/ })).toHaveCount(0);
      await expect(from).toHaveValue("01.01.2099");
    });

    test("Von clicked, then a click outside: nothing sent, Von keeps the default day", async ({ page }) => {
      const { main, from, to, calendar } = await open(page);
      const shown = await from.inputValue();
      const since = await startOf(page, await defaultSince(page));
      const seen = auditRequests(page);
      await from.click();
      await expect(calendar).toBeVisible();
      await main.getByRole("heading", { name: "Protokoll", level: 1 }).click();
      await expect(calendar).toHaveCount(0);
      // The next change is the only request.
      const next = auditRequest(page, { since, action: "read" });
      const action = choice(main, "Aktion");
      await action.field.click();
      await action.menu.getByRole("option", { name: "Lesen" }).click();
      await next;
      expect(seen).toEqual([{ since, action: "read" }]);
      await expect(from).toHaveValue(shown);
      await expect(to).toHaveValue("");
    });

    test("a picked range, Bis emptied, then a click outside: an open end", async ({ page }) => {
      const { main, from, to, calendar } = await open(page);
      const sinceDay = await defaultSince(page);
      const since = await startOf(page, sinceDay);
      const until = await endOf(page, await today(page));
      // With the default Von, a click on today ends the range there (the
      // calendar opens at Von's month, up to two months back).
      const todayCell = calendar.locator(".flatpickr-day.today:not(.prevMonthDay):not(.nextMonthDay)");
      await from.click();
      await expect(calendar).toBeVisible();
      for (let i = 0; i < 2 && (await todayCell.count()) === 0; i++) await calendar.getByLabel("Nächster Monat").click();
      const picked = auditRequest(page, { since, until });
      await todayCell.click();
      await picked;
      await to.fill("");
      const ended = auditRequest(page, { since });
      await main.getByRole("heading", { name: "Protokoll", level: 1 }).click();
      await ended;
      await expect(from).toHaveValue(sinceDay.split("-").reverse().join("."));
      await expect(to).toHaveValue("");
    });

    test("after a typed Bis, a new start picked in the calendar keeps that Bis", async ({ page }) => {
      const { from, to, calendar } = await open(page);
      await typedRange(page, from, to);
      await to.fill("25.01.2020");
      const typed = auditRequest(page, { since: "2019-12-31T23:00:00.000Z", until: "2020-01-25T23:00:00.000Z" });
      await to.press("Enter");
      await typed;
      await from.click();
      const picked = auditRequest(page, { since: "2020-01-04T23:00:00.000Z", until: "2020-01-25T23:00:00.000Z" });
      await calendar.locator(".flatpickr-day:not(.prevMonthDay):not(.nextMonthDay)", { hasText: /^5$/ }).click();
      await picked;
      await expect(from).toHaveValue("05.01.2020");
      await expect(to).toHaveValue("25.01.2020");
    });

    // A Bis alone is open at the start (#205): the epoch as since, not the
    // server's 30 days back.
    const epoch = "1970-01-01T00:00:00.000Z";

    test("Von emptied with a Bis, then Enter: open at the start, in the address, and the same after a reload", async ({ page }) => {
      const { main, from, to } = await open(page);
      await typedRange(page, from, to);
      await from.fill("");
      const sent = auditRequest(page, { since: epoch, until: "2020-01-20T23:00:00.000Z" });
      await from.press("Enter");
      expect((await (await sent).response())?.status()).toBe(200);
      await expect(from).toHaveValue("");
      await expect(to).toHaveValue("20.01.2020");
      await expect(from).toBeFocused();
      await expect(page).toHaveURL(/\?view=log&since=&until=2020-01-20$/);
      await expect(main.getByRole("alert").filter({ hasText: /\S/ })).toHaveCount(0);
      const again = auditRequest(page, { since: epoch, until: "2020-01-20T23:00:00.000Z" });
      await page.reload();
      await again;
      await expect(main.getByRole("textbox", { name: "Von" })).toHaveValue("");
      await expect(main.getByRole("textbox", { name: "Bis" })).toHaveValue("20.01.2020");
    });

    test("Von emptied and left, then a day clicked: the calendar opens on Bis's month and the range is sorted", async ({ page }) => {
      const { main, from, to, calendar } = await open(page);
      await typedRange(page, from, to);
      await from.fill("");
      const openStart = auditRequest(page, { since: epoch, until: "2020-01-20T23:00:00.000Z" });
      await main.getByRole("heading", { name: "Protokoll", level: 1 }).click();
      await openStart;
      await expect(from).toHaveValue("");
      await expect(to).toHaveValue("20.01.2020");
      await from.click();
      await expect(calendar).toBeVisible();
      // January 2020, the 20th marked.
      await expect(calendar.locator(".flatpickr-day.selected:not(.prevMonthDay):not(.nextMonthDay)")).toHaveText("20");
      const picked = auditRequest(page, { since: "2020-01-14T23:00:00.000Z", until: "2020-01-20T23:00:00.000Z" });
      await calendar.locator(".flatpickr-day:not(.prevMonthDay):not(.nextMonthDay)", { hasText: /^15$/ }).click();
      await picked;
      await expect(calendar).toHaveCount(0);
      await expect(from).toHaveValue("15.01.2020");
      await expect(to).toHaveValue("20.01.2020");
    });
  });

  test("at 1280 px Von and Bis are cells of the filter row, beside Aktion and Wer", async ({ page }) => {
    await page.setViewportSize({ width: 1280, height: 800 });
    const { main, from, to } = await open(page);
    const action = choice(main, "Aktion").box;
    const who = choice(main, "Wer").box;
    const [f, t, a] = await boxes(from, to, action);
    const w = (await who.boundingBox())!;
    // One row, the fields' tops level, each field as wide and high as the others.
    expect(Math.abs(f.y - a.y), `Von ${JSON.stringify(f)}, Aktion ${JSON.stringify(a)}`).toBeLessThanOrEqual(1);
    expect(Math.abs(t.y - a.y)).toBeLessThanOrEqual(1);
    expect(Math.abs(w.y - a.y), `Wer ${JSON.stringify(w)}`).toBeLessThanOrEqual(1);
    expect(t.x).toBeGreaterThanOrEqual(f.x + f.width);
    expect(a.x).toBeGreaterThanOrEqual(t.x + t.width);
    expect(w.x).toBeGreaterThanOrEqual(a.x + a.width);
    expect(Math.abs(f.width - a.width), `Von ${JSON.stringify(f)}, Aktion ${JSON.stringify(a)}`).toBeLessThanOrEqual(2);
    expect(Math.abs(w.width - a.width)).toBeLessThanOrEqual(2);
    expect(Math.abs(f.height - a.height), `Von ${f.height}, Aktion ${a.height}`).toBeLessThanOrEqual(1);
  });

  test("at 390 px Von, Bis, Aktion and Wer are stacked full width", async ({ page }) => {
    await page.setViewportSize({ width: 390, height: 780 });
    const { main, from, to } = await open(page);
    const action = choice(main, "Aktion");
    const who = choice(main, "Wer");
    const [f, t, a] = await boxes(from, to, action.box);
    const w = (await who.box.boundingBox())!;
    expect(t.y).toBeGreaterThan(f.y + f.height);
    expect(a.y).toBeGreaterThan(t.y + t.height);
    expect(w.y).toBeGreaterThan(a.y + a.height);
    for (const [name, b] of [["Bis", t], ["Aktion", a], ["Wer", w]] as const) {
      expect(Math.abs(b.width - f.width), `Von ${f.width}, ${name} ${b.width}`).toBeLessThanOrEqual(2);
      expect(Math.abs(b.x - f.x), name).toBeLessThanOrEqual(1);
    }
    await noSideScroll(page);

    // Long names: the field stays one line and cuts its text; the open
    // menu stays within the field's width and on screen, nothing scrolls sideways.
    await action.field.click();
    for (const name of ["Aufbewahrung und Legal Holds", "Benutzerverwaltung", "Manuelle Synchronisierungen"]) {
      await action.menu.getByRole("option", { name }).click();
      await expect(action.menu.getByRole("option", { name })).toHaveAttribute("aria-selected", "true");
    }
    await expect(action.text).toHaveText("Benutzerverwaltung, Manuelle Synchronisierungen, Aufbewahrung und Legal Holds");
    const cut = await action.text.evaluate((el) => ({ scroll: el.scrollWidth, client: el.clientWidth, overflow: getComputedStyle(el).textOverflow }));
    expect(cut.scroll, "the text is longer than the field").toBeGreaterThan(cut.client);
    expect(cut.overflow).toBe("ellipsis");
    expect(Math.abs((await action.box.boundingBox())!.height - a.height), "one line").toBeLessThanOrEqual(1);
    const menu = (await action.menu.boundingBox())!;
    const field = (await action.box.boundingBox())!;
    expect(menu.x).toBeGreaterThanOrEqual(field.x - 1);
    expect(menu.x + menu.width).toBeLessThanOrEqual(field.x + field.width + 1);
    await action.menu.getByRole("option").last().scrollIntoViewIfNeeded();
    await expect(action.menu.getByRole("option").last()).toBeInViewport({ ratio: 1 });
    await noSideScroll(page);
    // Every entry can be seen in full (#486): none is cut or leaves the menu.
    const options = action.menu.getByRole("option");
    for (let i = 0; i < (await options.count()); i++) {
      await options.nth(i).scrollIntoViewIfNeeded();
      await expect(options.nth(i)).toBeInViewport({ ratio: 1 });
    }
    for (const e of await menuEntries(action)) {
      expect(e.overflow, `${e.text} is not cut`).toBe(0);
      expect(e.inside, `${e.text} is inside the menu`).toBe(true);
    }
    await noSideScroll(page);
    await page.keyboard.press("Escape");
    await expect(action.menu.getByRole("option")).toHaveCount(0);
  });

  test("at 390 px a user name longer than the menu wraps in the open Wer menu (#486)", async ({ page }) => {
    // The demo's names are short; one longer than a phone's width, without
    // a space, is added to the list the page loads.
    const long = "verena.oberhuber-mustermann.buchhaltung@example.org";
    await page.route(/\/api\/users$/, async (route) => {
      if (route.request().method() !== "GET") return route.fallback();
      const response = await route.fetch();
      const data = (await response.json()) as { users: { name: string }[] };
      data.users.push({ ...data.users[0]!, name: long });
      await route.fulfill({ response, json: data });
    });
    await page.setViewportSize({ width: 390, height: 780 });
    const { main } = await open(page);
    const who = choice(main, "Wer");
    await who.field.click();
    const option = who.menu.getByRole("option", { name: long });
    await option.scrollIntoViewIfNeeded();
    await expect(option).toBeInViewport({ ratio: 1 });
    const entry = (await menuEntries(who)).find((e) => e.text === long)!;
    expect(entry.height, "the long name takes more than one line").toBeGreaterThan(1.5 * entry.line);
    expect(entry.overflow, "the long name is not cut").toBe(0);
    expect(entry.inside, "the long name is inside the menu").toBe(true);
    const menu = (await who.menu.boundingBox())!;
    const field = (await who.box.boundingBox())!;
    expect(menu.x).toBeGreaterThanOrEqual(field.x - 1);
    expect(menu.x + menu.width).toBeLessThanOrEqual(field.x + field.width + 1);
    await noSideScroll(page);
    await page.keyboard.press("Escape");
    await expect(who.field).toHaveAttribute("aria-expanded", "false");
  });

  test("a menu in the last column grows to the left and stays on screen (#486)", async ({ page }) => {
    for (const width of [1056, 900, 672]) {
      await page.setViewportSize({ width, height: 800 });
      const { main } = await open(page);
      // The field whose end is nearest the end of the filter row.
      const end = (await main.locator(".log-filters").boundingBox())!;
      let last = choice(main, "Aktion");
      let gap = Infinity;
      for (const label of ["Aktion", "Wer"]) {
        const b = (await choice(main, label).box.boundingBox())!;
        const g = Math.abs(end.x + end.width - (b.x + b.width));
        if (g < gap) [last, gap] = [choice(main, label), g];
      }
      const menu = await menuInFull(page, last);
      expect(menu.x + menu.width, `the menu's end at ${width} px`).toBeLessThanOrEqual(width - 16 + 0.5);
      expect(menu.x, `the menu's start at ${width} px`).toBeGreaterThanOrEqual(16 - 0.5);
    }
  });

  test("Aktion and Wer take several values, kept in the address for a reload and for Back", async ({ page }) => {
    await page.setViewportSize({ width: 1280, height: 800 });
    // An opened message of today, by the demo admin.
    const list = await page.request.get("/api/messages?limit=1");
    expect(list.status()).toBe(200);
    const [msg] = ((await list.json()) as { messages: { id: string; subject: string }[] }).messages;
    expect((await page.request.get(`/api/messages/${msg!.id}`)).status()).toBe(200);

    const { main } = await open(page);
    const since = await startOf(page, await defaultSince(page));
    const action = choice(main, "Aktion");
    const who = choice(main, "Wer");
    await expect(action.text).toHaveText("Alle Aktionen");
    await expect(who.text).toHaveText("Alle");

    // Two groups, one at a time.
    await action.field.click();
    const one = auditRequestAll(page, { since: [since], action: ["read"] });
    await action.menu.getByRole("option", { name: "Lesen" }).click();
    await one;
    const two = auditRequestAll(page, { since: [since], action: ["search", "read"] });
    await action.menu.getByRole("option", { name: "Suchen" }).click();
    await two;
    await page.keyboard.press("Escape");
    await expect(action.text).toHaveText("Suchen, Lesen");
    // A user and the command line: entries of either. The actors come first.
    await who.field.click();
    await expect(who.menu.getByRole("option").nth(0)).toHaveText("Kommandozeile");
    await expect(who.menu.getByRole("option").nth(1)).toHaveText("API-Schlüssel");
    const user = auditRequestAll(page, { since: [since], action: ["search", "read"], user: ["demo"] });
    await who.menu.getByRole("option", { name: "demo", exact: true }).click();
    await user;
    const both = auditRequestAll(page, { since: [since], action: ["search", "read"], user: ["demo"], actor: ["cli"] });
    await who.menu.getByRole("option", { name: "Kommandozeile" }).click();
    expect((await (await both).response())?.status()).toBe(200);
    await page.keyboard.press("Escape");
    await expect(who.text).toHaveText("Kommandozeile, demo");
    // A screen reader reads each chosen value once (#478): in the field's
    // content, comma-separated, not also in Carbon's hidden span in the label
    // that names the combobox.
    await expect(action.field).toHaveAccessibleName(/^Aktion\s*Ausgewählte Einträge insgesamt: 2\b/);
    await expect(action.field).not.toHaveAccessibleName(/Suchen|Lesen/);
    await expect(action.text).toHaveText("Suchen, Lesen");
    await expect(who.field).toHaveAccessibleName(/^Wer\s*Ausgewählte Einträge insgesamt: 2\b/);
    await expect(who.field).not.toHaveAccessibleName(/Kommandozeile|\bdemo\b/);
    const address = "?view=log&action=search&action=read&user=demo&actor=cli";
    expect(new URL(page.url()).search).toBe(address);
    const link = main.getByRole("table", { name: "Protokoll" }).getByRole("link", { name: msg!.subject }).first();
    await expect(link).toBeVisible();

    // A reload: the same request, the same fields.
    const reloaded = auditRequestAll(page, { since: [since], action: ["search", "read"], user: ["demo"], actor: ["cli"] });
    await page.reload();
    await reloaded;
    await expect(action.text).toHaveText("Suchen, Lesen");
    await expect(who.text).toHaveText("Kommandozeile, demo");

    // A message opened from the Log, then Back.
    await link.click();
    await expect(page).toHaveURL(/\?m=[0-9a-f]{64}$/);
    const back = auditRequestAll(page, { since: [since], action: ["search", "read"], user: ["demo"], actor: ["cli"] });
    await page.goBack();
    await back;
    expect(new URL(page.url()).search).toBe(address);
    await expect(action.text).toHaveText("Suchen, Lesen");
    await expect(who.text).toHaveText("Kommandozeile, demo");

    // Emptied with the tags' clear buttons: no parameters.
    const noWho = auditRequestAll(page, { since: [since], action: ["search", "read"] });
    await who.clear.click();
    await noWho;
    const none = auditRequestAll(page, { since: [since] });
    await action.clear.click();
    await none;
    await expect(action.text).toHaveText("Alle Aktionen");
    await expect(who.text).toHaveText("Alle");
    expect(new URL(page.url()).search).toBe("?view=log");
  });

  test("Escape on the closed Aktion leaves it and keeps the choice; Delete clears it (#411)", async ({ page }) => {
    await page.setViewportSize({ width: 1280, height: 800 });
    const { main } = await open(page);
    const since = await startOf(page, await defaultSince(page));
    const action = choice(main, "Aktion");
    await expect(action.text).toHaveText("Alle Aktionen");
    let requests = 0;
    page.on("request", (r) => {
      if (new URL(r.url()).pathname === "/api/audit") requests++;
    });

    await action.field.click();
    const one = auditRequestAll(page, { since: [since], action: ["read"] });
    await action.menu.getByRole("option", { name: "Lesen" }).click();
    await one;
    const two = auditRequestAll(page, { since: [since], action: ["search", "read"] });
    await action.menu.getByRole("option", { name: "Suchen" }).click();
    await two;
    const settled = requests;
    const address = "?view=log&action=search&action=read";
    expect(new URL(page.url()).search).toBe(address);

    // The first Escape closes the menu, the focus stays on the field.
    await page.keyboard.press("Escape");
    await expect(action.menu.getByRole("option")).toHaveCount(0);
    await expect(action.field).toBeFocused();
    // The second leaves the field: the choice and the address stay.
    await page.keyboard.press("Escape");
    await expect(action.field).not.toBeFocused();
    await expect(action.text).toHaveText("Suchen, Lesen");
    expect(new URL(page.url()).search).toBe(address);

    // Delete on the field clears it; one request since the choice, so the Escapes sent none.
    await action.field.focus();
    const none = auditRequestAll(page, { since: [since] });
    await page.keyboard.press("Delete");
    await none;
    expect(requests).toBe(settled + 1);
    await expect(action.text).toHaveText("Alle Aktionen");
    expect(new URL(page.url()).search).toBe("?view=log");
  });

  // The customer group filter (#470, part 3), against the demo's two groups:
  // "Default" (demo, pat, jo) and "Lindqvist Design" (kim, lee, sam). The
  // one-group case (no filter, no request) is in LogPage.test.tsx.
  test.describe("with the demo's two customer groups", () => {
    const lindqvist = "Lindqvist Design";
    /** The demo's groups by name, from the API the page asks too. */
    async function demoGroups(page: Page) {
      const res = await page.request.get("/api/groups");
      expect(res.status()).toBe(200);
      const { groups } = (await res.json()) as { groups: { id: number; name: string }[] };
      return Object.fromEntries(groups.map((g) => [g.name, g.id]));
    }
    const groupField = (main: Locator) => main.getByRole("combobox", { name: "Gruppe" });

    test("at 1280 px Gruppe is a cell of the filter row between Aktion and Wer, and narrows Wer", async ({ page }) => {
      await page.setViewportSize({ width: 1280, height: 800 });
      const ids = await demoGroups(page);
      expect(Object.keys(ids)).toEqual(["Default", lindqvist]);
      const { main, from } = await open(page);
      const group = groupField(main);
      await expect(group).toBeVisible();
      await expect(group.locator("option")).toHaveText(["Alle Gruppen", "Default", lindqvist, "Ohne Gruppe"]);
      const action = choice(main, "Aktion");
      const who = choice(main, "Wer");
      const [f, a, g] = await boxes(from, action.box, group);
      const w = (await who.box.boundingBox())!;
      // Gruppe comes after Aktion and before Wer, as high as the others,
      // and as wide as Aktion.
      expect(g.x > a.x || g.y > a.y, `Gruppe ${JSON.stringify(g)} after Aktion ${JSON.stringify(a)}`).toBe(true);
      expect(w.x > g.x || w.y > g.y, `Wer ${JSON.stringify(w)} after Gruppe ${JSON.stringify(g)}`).toBe(true);
      expect(Math.abs(g.height - f.height), `Gruppe ${g.height}, Von ${f.height}`).toBeLessThanOrEqual(1);
      expect(Math.abs(g.width - a.width), `Gruppe ${g.width}, Aktion ${a.width}`).toBeLessThanOrEqual(2);
      if (Math.abs(g.y - a.y) <= 1) expect(g.x).toBeGreaterThanOrEqual(a.x + a.width);
      await noSideScroll(page);

      // The rows name their group in Wer: the demo admin's login is Default's.
      // Shown with Aktion and Wer set to it: that login is at the start of
      // the run, and unfiltered the entries of the tests before push it off
      // the first page (100 entries).
      const table = main.getByRole("table", { name: "Protokoll" });
      const since = await startOf(page, await defaultSince(page));
      const logins = auditRequestAll(page, { since: [since], action: ["login"], user: ["demo"] });
      await page.goto("/?view=log&action=login&user=demo");
      expect((await (await logins).response())?.status()).toBe(200);
      await expect(table.getByRole("row").filter({ hasText: "Angemeldet" }).filter({ hasText: "demo" }).first()).toContainText("Default");
      await open(page);

      // Lindqvist Design: its id is sent, Wer lists only its users.
      const chosen = auditRequestAll(page, { since: [since], group: [String(ids[lindqvist])] });
      await group.selectOption({ label: lindqvist });
      expect((await (await chosen).response())?.status()).toBe(200);
      expect(new URL(page.url()).search).toBe(`?view=log&customer=${ids[lindqvist]}`);
      await who.field.click();
      for (const name of ["kim", "lee", "sam"]) await expect(who.menu.getByRole("option", { name, exact: true })).toBeVisible();
      for (const name of ["demo", "pat", "jo"]) await expect(who.menu.getByRole("option", { name, exact: true })).toHaveCount(0);
      // With Wer as well: the entries of kim in that group.
      const kim = auditRequestAll(page, { since: [since], user: ["kim"], group: [String(ids[lindqvist])] });
      await who.menu.getByRole("option", { name: "kim", exact: true }).click();
      expect((await (await kim).response())?.status()).toBe(200);
      await page.keyboard.press("Escape");

      // A reload keeps both; Default drops kim, who is not in it.
      const reloaded = auditRequestAll(page, { since: [since], user: ["kim"], group: [String(ids[lindqvist])] });
      await page.reload();
      await reloaded;
      await expect(group).toHaveValue(String(ids[lindqvist]));
      await expect(who.text).toHaveText("kim");
      const def = auditRequestAll(page, { since: [since], group: [String(ids["Default"])] });
      await group.selectOption({ label: "Default" });
      await def;
      await expect(who.text).toHaveText("Alle");
      await expect(table.getByRole("row").filter({ hasText: "demo" }).first()).toContainText("Default");
      // No group: the entries before 1.4.0 and of the instance; Wer lists everyone.
      const none = auditRequestAll(page, { since: [since], group: ["none"] });
      await group.selectOption("none");
      expect((await (await none).response())?.status()).toBe(200);
      await who.field.click();
      for (const name of ["demo", "kim"]) await expect(who.menu.getByRole("option", { name, exact: true })).toBeVisible();
      await page.keyboard.press("Escape");
      const all = auditRequestAll(page, { since: [since] });
      await group.selectOption("");
      await all;
      expect(new URL(page.url()).search).toBe("?view=log");
    });

    test("at 390 px Gruppe is stacked full width between Aktion and Wer", async ({ page }) => {
      await page.setViewportSize({ width: 390, height: 780 });
      const { main, from } = await open(page);
      const group = groupField(main);
      await expect(group).toBeVisible();
      const [f, a, g] = await boxes(from, choice(main, "Aktion").box, group);
      const w = (await choice(main, "Wer").box.boundingBox())!;
      expect(g.y).toBeGreaterThan(a.y + a.height);
      expect(w.y).toBeGreaterThan(g.y + g.height);
      expect(Math.abs(g.width - f.width), `Von ${f.width}, Gruppe ${g.width}`).toBeLessThanOrEqual(2);
      expect(Math.abs(g.x - f.x)).toBeLessThanOrEqual(1);
      await noSideScroll(page);
    });
  });
});

for (const [locale, names] of [
  ["de-DE", texts.de],
  ["en-US", texts.en],
] as const) {
  test.describe(locale, () => {
    test.use({ locale });

    test("the open Aktion and Wer menus show every entry in full (#486)", async ({ page }) => {
      await page.setViewportSize({ width: 1280, height: 800 });
      const { main } = await open(page, names);
      const action = choice(main, names.action);
      const who = choice(main, names.who);
      await menuInFull(page, action);
      await menuInFull(page, who);

      // With the long groups picked, the field's text is longer than the field.
      await action.field.click();
      for (const name of names.long) {
        await action.menu.getByRole("option", { name }).click();
        await expect(action.menu.getByRole("option", { name })).toHaveAttribute("aria-selected", "true");
      }
      await page.keyboard.press("Escape");
      await expect(action.field).toHaveAttribute("aria-expanded", "false");
      const cut = await action.text.evaluate((el) => ({ scroll: el.scrollWidth, client: el.clientWidth }));
      expect(cut.scroll, "the text is longer than the field").toBeGreaterThan(cut.client);
      await menuInFull(page, action);
      await menuInFull(page, who);
    });
  });
}
