// The filter button's popover with the lazy filter form and the date range
// (#286), in a real browser: jsdom does not model the order of the
// popover's, Carbon's and flatpickr's listeners, so these paths are proved
// here. The fixture's guards fail a test on any console error or CSP
// violation, which covers flatpickr's positioning under style-src 'self'.
import { devices, type Locator, type Page } from "@playwright/test";
import { isChunkOf } from "../scripts/lazyChunks.mjs";
import { expect, test } from "./fixtures";
import { focusOnBody, useClickModel } from "./clickModel";
import { clickIntoFrame, openLong } from "./mailFrame";
import { sideScrolls } from "./layout";
import { installStandIn, setView, standInListeners } from "./visualViewport";
import { caretToEnd } from "./engine";
import { cancelNext, cancelledURLs, installCancelledFetch } from "./cancelledFetch";

const fileOf = (path: string) => path.split("/").pop() ?? "";

/** The local day n days from today in the page's time zone, as YYYY-MM-DD. */
function dayFromToday(page: Page, n: number): Promise<string> {
  return page.evaluate((n) => {
    const d = new Date();
    d.setDate(d.getDate() + n);
    return `${d.getFullYear()}-${String(d.getMonth() + 1).padStart(2, "0")}-${String(d.getDate()).padStart(2, "0")}`;
  }, n);
}

/** The ISO day n days after day. */
function shiftedDay(day: string, n: number): string {
  const [y, m, d] = day.split("-").map(Number);
  const t = new Date(Date.UTC(y!, m! - 1, d! + n));
  return t.toISOString().slice(0, 10);
}

function parts(page: Page) {
  const button = page.getByRole("button", { name: "Filters", exact: true });
  const form = page.getByRole("group", { name: "Filters", exact: true });
  const since = form.getByRole("textbox", { name: "Since" });
  const calendar = page.locator(".flatpickr-calendar.open");
  return { button, form, since, calendar };
}

async function ready(page: Page, url = "/") {
  await page.goto(url);
  await expect(page.getByRole("list", { name: "Messages" }).getByRole("button").first()).toBeVisible();
}

/** A click outside the popover: into the search field, which the popover does not cover. */
async function outside(page: Page) {
  await page.getByRole("searchbox", { name: "Search mail" }).click({ position: { x: 8, y: 8 } });
}

/** Whether the box lies inside the viewport. */
async function inViewport(page: Page, el: Locator) {
  const box = await el.boundingBox();
  const vp = page.viewportSize()!;
  expect(box).not.toBeNull();
  expect(box!.x).toBeGreaterThanOrEqual(0);
  expect(box!.y).toBeGreaterThanOrEqual(0);
  expect(box!.x + box!.width).toBeLessThanOrEqual(vp.width);
  expect(box!.y + box!.height).toBeLessThanOrEqual(vp.height);
}

for (const size of [
  { name: "desktop 1280×800", viewport: { width: 1280, height: 800 } },
  { name: "phone 390×780", viewport: { width: 390, height: 780 } },
]) {
  test.describe(size.name, () => {
    test.use({ viewport: size.viewport });

    test("the form's chunk loads on first open; Escape on the button closes the popover", async ({ page }) => {
      await ready(page);
      const { button, form } = parts(page);
      await expect(form).toHaveCount(0);
      const chunk = page.waitForResponse((r) => isChunkOf(fileOf(new URL(r.url()).pathname), "FilterPanel"));
      await button.click();
      expect((await chunk).status()).toBe(200);
      await expect(form).toBeVisible();
      await inViewport(page, form);
      // The focus after the click is the engine's: Safari on macOS focuses no clicked button (pklnx/archivum#133).
      await page.keyboard.press("Escape");
      await expect(form).toHaveCount(0);
      await expect(button).toHaveAttribute("aria-expanded", "false");
      await expect(button).toBeFocused();
    });

    test("a click into Since keeps the popover open; Escape closes the calendar, then the popover", async ({ page }) => {
      await ready(page);
      const { button, form, since, calendar } = parts(page);
      await button.click();
      await since.click();
      await expect(calendar).toBeVisible();
      await expect(form).toBeVisible();
      await expect(since).toBeFocused();
      await inViewport(page, calendar);
      await page.keyboard.press("Escape");
      await expect(calendar).toHaveCount(0);
      await expect(form).toBeVisible();
      await expect(since).toBeFocused();
      await page.keyboard.press("Escape");
      await expect(form).toHaveCount(0);
      await expect(button).toBeFocused();
    });

    test("a key on a calendar day is the calendar's: j opens no message, Escape goes back to Since", async ({ page }) => {
      await ready(page);
      const { button, form, since, calendar } = parts(page);
      await button.click();
      await since.focus();
      await expect(calendar).toBeVisible();
      await page.keyboard.press("Tab");
      await expect(calendar.locator(".flatpickr-day:focus")).toHaveCount(1);
      await page.keyboard.press("j");
      await expect(page).not.toHaveURL(/[?&]m=/);
      await expect(page.getByRole("article")).toHaveCount(0);
      await page.keyboard.press("Escape");
      await expect(calendar).toHaveCount(0);
      await expect(form).toBeVisible();
      await expect(since).toBeFocused();
    });

    test("a range picked in the calendar and a preset give the search's after: and before:, and survive a reload", async ({ page }) => {
      await ready(page);
      const { button, form, since, calendar } = parts(page);
      await button.click();
      await since.click();
      // The 3rd to the 10th of the month shown (today's), the end inclusive.
      const days = calendar.locator(".flatpickr-day:not(.prevMonthDay):not(.nextMonthDay)");
      await days.nth(2).click();
      const ranged = page.waitForResponse((r) => {
        const u = new URL(r.url());
        return u.pathname === "/api/messages" && u.searchParams.has("after") && u.searchParams.has("before");
      });
      await days.nth(9).click();
      await expect(calendar).toHaveCount(0);
      await expect(form).toBeVisible();
      const month = (await dayFromToday(page, 0)).slice(0, 7);
      await expect(page).toHaveURL(new RegExp(`[?&]q=after%3A${month}-03(%20|\\+)before%3A${month}-11(&|$)`));
      // The API gets the local midnights with the page's offset of each day (#404).
      const response = await ranged;
      expect(response.status()).toBe(200);
      const sent = new URL(response.url()).searchParams;
      const midnight = (day: string) =>
        page.evaluate((day) => {
          const [y = 0, m = 1, d = 1] = day.split("-").map(Number);
          const offset = -new Date(y, m - 1, d).getTimezoneOffset();
          const abs = Math.abs(offset);
          const pad = (n: number) => String(n).padStart(2, "0");
          return `${day}T00:00:00${offset < 0 ? "-" : "+"}${pad(Math.floor(abs / 60))}:${pad(abs % 60)}`;
        }, day);
      expect(sent.get("after")).toBe(await midnight(`${month}-03`));
      expect(sent.get("before")).toBe(await midnight(`${month}-11`));
      await expect(form.getByRole("radio", { name: "Custom" })).toBeChecked();
      const tags = page.getByRole("list", { name: "Active filters" });
      await expect(tags.getByText(/^Date: .+ – .+$/)).toBeVisible();

      // A preset fills after: only; an outside click (into the search) closes the popover.
      await form.getByText("Last 30 days", { exact: true }).click();
      const since30 = await dayFromToday(page, -29);
      await expect(page).toHaveURL(new RegExp(`[?&]q=after%3A${since30}(&|$)`));
      await outside(page);
      await expect(form).toHaveCount(0);
      await page.reload();
      await button.click();
      await expect(form.getByRole("radio", { name: "Last 30 days" })).toBeChecked();
      await expect(form.getByRole("textbox", { name: "Since" })).not.toHaveValue("");
    });

    // A date in Until alone is a range open at the start (#205): before: only.
    test("Until typed alone, then a click beside: before: alone, its tag, and a reload keeps it", async ({ page }) => {
      await ready(page);
      const { button, form, since, calendar } = parts(page);
      const until = form.getByRole("textbox", { name: "Until" });
      await button.click();
      await until.click();
      await expect(calendar).toBeVisible();
      await until.fill("10/05/2026");
      // A press on the form beside the fields: settled, the popover stays.
      await form.locator("legend", { hasText: /^Date$/ }).click();
      await expect(calendar).toHaveCount(0);
      await expect(form).toBeVisible();
      await expect(page).toHaveURL(/[?&]q=before%3A2026-10-06(&|$)/);
      await expect(since).toHaveValue("");
      await expect(until).toHaveValue("10/05/2026");
      await expect(page.getByRole("list", { name: "Active filters" }).getByText(/^Date: … – Oct 5, 2026$/)).toBeVisible();
      await page.reload();
      await button.click();
      await expect(form.getByRole("textbox", { name: "Since" })).toHaveValue("");
      await expect(form.getByRole("textbox", { name: "Until" })).toHaveValue("10/05/2026");
      await expect(form.getByRole("radio", { name: "Custom" })).toBeChecked();
    });

    test("an outside click with the calendar open closes both", async ({ page }) => {
      await ready(page);
      const { button, form, since, calendar } = parts(page);
      await button.click();
      await since.click();
      await expect(calendar).toBeVisible();
      await outside(page);
      await expect(calendar).toHaveCount(0);
      await expect(form).toHaveCount(0);
    });

    test("Edit filters opens the popover at the first tag's field, also a second time", async ({ page }) => {
      await ready(page, "/?q=from%3Asam");
      const { form } = parts(page);
      const edit = page.getByRole("list", { name: "Active filters" }).getByRole("button", { name: "Edit filters" });
      await edit.click();
      await expect(form).toBeVisible();
      await expect(form.getByRole("textbox", { name: "From" })).toBeFocused();
      await page.keyboard.press("Escape");
      await expect(form).toHaveCount(0);
      await edit.click();
      await expect(form.getByRole("textbox", { name: "From" })).toBeFocused();
    });
  });
}

// Edit filters focuses a field while the popover is still opening. The
// popover is position: fixed and Carbon places it only after that commit, so
// the focus must not scroll the document: Chromium scrolled it sideways to
// reveal the field and the popover was then placed off the screen (#135).
// Only the horizontal edges are checked: the popover opens below the tag and
// may be taller than the window on a phone.
for (const width of [360, 412, 600]) {
  test.describe(`phone ${width}×780`, () => {
    test.use({ viewport: { width, height: 780 } });

    test("Edit filters keeps the page and the popover inside the window (#135)", async ({ page }) => {
      await ready(page, "/?q=from%3Asam");
      const { form } = parts(page);
      const content = page.locator(".filter-popover__content");
      const edit = page.getByRole("list", { name: "Active filters" }).getByRole("button", { name: "Edit filters" });
      const insideWindow = async () => {
        await expect(async () => {
          const page_ = await page.evaluate(() => ({
            scrollWidth: document.documentElement.scrollWidth,
            clientWidth: document.documentElement.clientWidth,
            scrollX: window.scrollX,
          }));
          const where = `${JSON.stringify(page_)}, popover ${JSON.stringify(await content.boundingBox())}`;
          expect(await sideScrolls(page), `the page scrolls sideways: ${where}`).toBe(false);
          expect(page_.scrollX, `the page is scrolled sideways: ${where}`).toBe(0);
          const box = await content.boundingBox();
          expect(box, "the popover has a box").not.toBeNull();
          expect(box!.x, `the popover's left edge: ${where}`).toBeGreaterThanOrEqual(0);
          expect(box!.x + box!.width, `the popover's right edge: ${where}`).toBeLessThanOrEqual(width);
        }).toPass({ timeout: 10_000 });
      };
      await edit.click();
      await expect(form).toBeVisible();
      await expect(form.getByRole("textbox", { name: "From" })).toBeFocused();
      await insideWindow();
      await page.keyboard.press("Escape");
      await expect(form).toHaveCount(0);
      await edit.click();
      await expect(form.getByRole("textbox", { name: "From" })).toBeFocused();
      await insideWindow();
    });
  });
}

// The soft keyboard on a phone (#150): the Since and Until fields sit low in
// the popover, so flatpickr opens the calendar above the field, and the
// browser pans the visual viewport to the focused field. The calendar's top,
// with the month header and its arrows, then lies above the view although
// its bottom is clear. Neither engine here has a soft keyboard, so
// window.visualViewport is a stand-in whose top and height the test sets
// (visualViewport.ts); the layout, flatpickr and every rect are real. The real
// keyboard is the device check.
test.describe("phone 390×664 with a soft keyboard", () => {
  const { defaultBrowserType: _browser, ...iphone13 } = devices["iPhone 13"];
  test.use(iphone13);
  const gap = 8;

  test.beforeEach(async ({ page }) => {
    await installStandIn(page);
  });

  /** The rects of the calendar, its header, the month label and the Until field, as the layout has them now. */
  const rects = (until: Locator) =>
    until.evaluate((field) => {
      const box = (el: Element | null) => {
        const r = el!.getBoundingClientRect();
        return { top: r.top, bottom: r.bottom, height: r.height };
      };
      return {
        calendar: box(document.querySelector(".flatpickr-calendar.open")),
        months: box(document.querySelector(".flatpickr-calendar.open .flatpickr-months")),
        label: box(document.querySelector(".flatpickr-calendar.open .flatpickr-current-month")),
        field: box(field),
      };
    });
  /** The month the calendar shows, as month and year. */
  const month = (calendar: Locator) =>
    calendar.locator(".flatpickr-current-month").evaluate((el) => {
      const m = el.querySelector<HTMLSelectElement>("select.flatpickr-monthDropdown-months");
      const y = el.querySelector<HTMLInputElement>("input.cur-year");
      return m && y ? `${m.value}/${y.value}` : (el.textContent ?? "");
    });

  test("a panned view with the keyboard open: the month header is inside the view and the next month can be tapped", async ({ page }) => {
    await ready(page);
    const { button, form, calendar } = parts(page);
    const until = form.getByRole("textbox", { name: "Until" });
    await button.tap();
    await expect(form).toBeVisible();
    await until.tap();
    await expect(calendar).toBeVisible();
    // Past its opening slide (a CSS animation), so the rects are where it is laid out.
    await calendar.evaluate((el) => Promise.all(el.getAnimations().map((a) => a.finished)).then(() => undefined));
    await expect(until).toBeFocused();

    // The browser pans the view to the focused field and the keyboard takes the rest.
    const before = await rects(until);
    const top = Math.round(before.calendar.top) + 11;
    const height = Math.max(Math.round(before.calendar.height) + 2 * gap, Math.ceil(before.field.bottom + gap - top));
    // Preconditions, so the test cannot pass without the defect: the calendar lies
    // above the field (its bottom ends at the field's row), its top is covered, its bottom is clear (the case in which
    // only a drop helps), and the focused field is inside the view.
    expect(before.calendar.bottom, `the calendar opens above the field: ${JSON.stringify(before)}`).toBeLessThanOrEqual(before.field.bottom);
    expect(before.calendar.top, "the calendar opens above the field").toBeLessThan(before.field.top);
    expect(before.calendar.top, "the calendar's top is covered").toBeLessThan(top + gap);
    expect(before.calendar.bottom + gap, "the calendar's bottom is clear").toBeLessThanOrEqual(top + height);
    expect(before.field.top, "the field is inside the view").toBeGreaterThanOrEqual(top);
    expect(before.field.bottom + gap, "the field is inside the view").toBeLessThanOrEqual(top + height);
    await setView(page, { top, height });

    await expect.poll(async () => (await rects(until)).calendar.top).toBeGreaterThanOrEqual(top + gap - 0.5);
    const after = await rects(until);
    expect(after.calendar.bottom).toBeLessThanOrEqual(top + height - gap + 0.5);
    for (const part of [after.months, after.label]) {
      expect(part.top).toBeGreaterThanOrEqual(top);
      expect(part.bottom).toBeLessThanOrEqual(top + height);
    }
    await expect(until).toBeFocused();
    await expect(page.locator(".filter-popover__content")).toBeVisible();

    // A month change by touch.
    const label = await month(calendar);
    const next = (await calendar.locator(".flatpickr-next-month").boundingBox())!;
    await page.touchscreen.tap(next.x + next.width / 2, next.y + next.height / 2);
    await expect.poll(() => month(calendar)).not.toBe(label);
    // The tap moves the focus into the calendar: it stays open, inside the view.
    await expect(calendar).toBeVisible();
    await expect(form).toBeVisible();
    const tapped = await rects(until);
    expect(tapped.calendar.top).toBeGreaterThanOrEqual(top);
    expect(tapped.calendar.bottom).toBeLessThanOrEqual(top + height);

    await page.keyboard.press("Escape");
    await expect(calendar).toHaveCount(0);
    await page.keyboard.press("Escape");
    await expect(form).toHaveCount(0);
    expect(await standInListeners(page), "no listener stays on the visual viewport").toBe(0);
  });

  /** The boxes of the open calendar and the field, for the messages of failed checks. */
  const boxes = (field: Locator) =>
    field.evaluate((f) => {
      const box = (el: Element) => {
        const r = el.getBoundingClientRect();
        return { left: r.left, right: r.right, top: r.top, bottom: r.bottom };
      };
      return { calendar: box(document.querySelector(".flatpickr-calendar.open")!), field: box(f) };
    });
  /** Whether the open calendar lies over the field (as covers() in calendarClearance.ts). */
  const covered = (field: Locator) =>
    field.evaluate((f) => {
      const c = document.querySelector(".flatpickr-calendar.open")!.getBoundingClientRect();
      const r = f.getBoundingClientRect();
      return Math.min(c.right, r.right) - Math.max(c.left, r.left) > 0 && Math.min(c.bottom, r.bottom) - Math.max(c.top, r.top) > 0;
    });
  /** The element at the start of the field's text (its padding plus 2 px, the middle of its height). */
  const atTextStart = (field: Locator) =>
    field.evaluate((f) => {
      const r = f.getBoundingClientRect();
      const x = r.left + parseFloat(getComputedStyle(f).paddingLeft) + 2;
      return document.elementFromPoint(x, r.top + r.height / 2) === f;
    });

  // No placement keeps both the whole calendar and the field in view (#205):
  // the calendar hides while the user types in the field it covers, and a
  // tap on the field, Tab or ArrowDown shows it again. The pan is derived
  // from each engine's layout (the fields' rows differ), so that the dropped
  // calendar ends below Until. A calendar that no longer covers the field
  // shows again: log.spec.ts, the start field under a keyboard smaller than
  // the calendar (here the calendar's top is held 8 px below the view's top,
  // so it covers the field row in every view). Tagged @chromium-pan: in
  // Playwright's WebKit the panned stand-in view moves the field with the
  // pan, so no pan puts the dropped calendar over Until (development docs).
  test("typing in Until under the dropped calendar hides it; a tap, Tab and ArrowDown show it again, and the date applies alone", { tag: "@chromium-pan" }, async ({ page }) => {
    await ready(page);
    const { button, form, since, calendar } = parts(page);
    const until = form.getByRole("textbox", { name: "Until" });
    await button.tap();
    await expect(form).toBeVisible();
    await until.tap();
    await expect(calendar).toBeVisible();
    await calendar.evaluate((el) => Promise.all(el.getAnimations().map((a) => a.finished)).then(() => undefined));
    // A panned view as in the test above, panned so far that the dropped
    // calendar's bottom ends 4 px below Until's, derived from the measured
    // rects. All rects and the view are relative to the layout viewport
    // (getBoundingClientRect and the stand-in's offsetTop).
    const before = await boxes(until);
    expect(before.calendar.bottom, `precondition: the calendar opens above Until: ${JSON.stringify(before)}`).toBeLessThanOrEqual(before.field.bottom);
    const top = Math.ceil(before.calendar.top + (before.field.bottom - before.calendar.bottom) + 4 - gap);
    const height = Math.max(Math.round(before.calendar.bottom - before.calendar.top) + 2 * gap, Math.ceil(before.field.bottom + gap - top));
    await setView(page, { top, height });
    await expect.poll(async () => (await boxes(until)).calendar.top, `the calendar is dropped into the view at ${top}`).toBeGreaterThanOrEqual(top + gap - 0.5);
    const now = await boxes(until);
    const measured = JSON.stringify({ view: { top, height }, before, now });
    expect(await covered(until), `precondition: the dropped calendar lies over Until: ${measured}`).toBe(true);
    expect(await atTextStart(until), `precondition: the calendar covers the text start: ${measured}`).toBe(false);

    // The page's format is en-US (mm/dd/yyyy).
    await page.keyboard.type("10/0");
    await expect(calendar).toBeHidden();
    await expect(until).toBeFocused();
    await expect(until).toHaveValue("10/0");
    expect(await atTextStart(until), "the typed text is not covered").toBe(true);

    // A tap on the field shows the calendar, inside the view.
    await until.tap();
    await expect(calendar).toBeVisible();
    await expect.poll(async () => (await rects(until)).calendar.top).toBeGreaterThanOrEqual(top + gap - 0.5);

    // The rest of the date, then Enter: before: alone and its tag.
    await caretToEnd(until);
    await page.keyboard.type("5/2026");
    await expect(calendar).toBeHidden();
    await until.press("Enter");
    await expect(calendar).toHaveCount(0);
    await expect(page).toHaveURL(/[?&]q=before%3A2026-10-06(&|$)/);
    await expect(since).toHaveValue("");
    await expect(until).toHaveValue("10/05/2026");
    await expect(page.getByRole("list", { name: "Active filters" }).getByText(/^Date: … – Oct 5, 2026$/)).toBeVisible();

    // Each edit below takes the last digit and types it again: the field
    // always reads 10/05/2026, so whatever settles it in between keeps the
    // date, and the edit still counts as typing.
    const retype = async () => {
      await caretToEnd(until);
      await page.keyboard.press("Backspace");
      await page.keyboard.type("6");
      await expect(until).toHaveValue("10/05/2026");
    };
    // Tab: shown before Carbon focuses a day, which then has focus.
    await until.tap();
    await expect(calendar).toBeVisible();
    await expect.poll(async () => (await rects(until)).calendar.top).toBeGreaterThanOrEqual(top + gap - 0.5);
    await retype();
    await expect(calendar).toBeHidden();
    await page.keyboard.press("Tab");
    await expect(calendar).toBeVisible();
    await expect(calendar.locator(".flatpickr-day:focus"), "Tab puts the focus on a day").toHaveCount(1);
    // Escape on the day closes the calendar (the popover stays): the date is kept.
    await page.keyboard.press("Escape");
    await expect(calendar).toHaveCount(0);
    await expect(form).toBeVisible();
    await expect(until).toHaveValue("10/05/2026");
    await expect(page).toHaveURL(/[?&]q=before%3A2026-10-06(&|$)/);

    // ArrowDown: shown, focus stays in the field. With the calendar closed,
    // nothing lies over Until, so the tap reaches it.
    await until.tap();
    await expect(calendar).toBeVisible();
    await expect.poll(async () => (await rects(until)).calendar.top).toBeGreaterThanOrEqual(top + gap - 0.5);
    await retype();
    await expect(calendar).toBeHidden();
    await page.keyboard.press("ArrowDown");
    await expect(calendar).toBeVisible();
    await expect(until).toBeFocused();

    // Escape settles the unchanged date: nothing else is applied.
    await page.keyboard.press("Escape");
    await expect(calendar).toHaveCount(0);
    await expect(until).toHaveValue("10/05/2026");
    await expect(page).toHaveURL(/[?&]q=before%3A2026-10-06(&|$)/);
    await page.keyboard.press("Escape");
    await expect(form).toHaveCount(0);
    expect(await standInListeners(page), "no listener stays on the visual viewport").toBe(0);
  });

  // The calendar's side of the field is decided in the visual viewport, not
  // by flatpickr from the window, which the keyboard does not change: below
  // where it fits there, else above where it fits there, else the side it
  // had, also across the range plugin's reopen on a tap; a close forgets it
  // (sideFor, pklnx/archivum#227). The views are derived from the field's
  // place: one where only below fits, then one where the calendar fits in
  // the view but on neither side. Tagged @chromium-pan for the reason above:
  // the views pan the stand-in far below the page's top.
  test("the calendar keeps its side across a tap where neither side fits, and a close forgets it", { tag: "@chromium-pan" }, async ({ page }) => {
    await ready(page);
    const { button, form, calendar } = parts(page);
    const until = form.getByRole("textbox", { name: "Until" });
    await button.tap();
    await expect(form).toBeVisible();
    await until.tap();
    await expect(calendar).toBeVisible();
    await calendar.evaluate((el) => Promise.all(el.getAnimations().map((a) => a.finished)).then(() => undefined));
    // The rects measure Since, the start field: the range plugin anchors the calendar there.
    const since = form.getByRole("textbox", { name: "Since" });
    const first = await rects(since);
    expect(first.calendar.top, `precondition: flatpickr puts the calendar above the field: ${JSON.stringify(first)}`).toBeLessThan(first.field.top);
    const h = Math.round(first.calendar.height);
    const below = (r: Awaited<ReturnType<typeof rects>>) => r.calendar.top > r.field.top;

    // Only below fits: moved below.
    const top = Math.round(first.field.top) - 20;
    await setView(page, { top, height: 20 + Math.round(first.field.height) + h + 2 * gap });
    await expect.poll(async () => below(await rects(since)), { message: "moved below the field" }).toBe(true);

    // The calendar fits in the view, but neither under the field nor above it:
    // it keeps its side, lifted until its bottom is the gap inside the view.
    const neither = { top: Math.round(first.field.top) - 150, height: 150 + Math.round(first.field.height) + 200 };
    expect(neither.height, "precondition: the calendar fits in the view").toBeGreaterThanOrEqual(h + 2 * gap);
    await setView(page, neither);
    const kept = neither.top + neither.height - gap - h;
    await expect.poll(async () => Math.round((await rects(since)).calendar.top)).toBe(kept);
    // A tap on Until: the range plugin opens the calendar again, flatpickr puts it above, the side stays.
    const at = (await until.boundingBox())!;
    await page.touchscreen.tap(at.x + at.width / 2, at.y + at.height / 2);
    await expect(calendar).toBeVisible();
    await page.evaluate(() => new Promise((r) => requestAnimationFrame(() => requestAnimationFrame(r))));
    await expect.poll(async () => Math.round((await rects(since)).calendar.top)).toBe(kept);

    // Escape closes the calendar and forgets the side: opened again in the
    // same view it is flatpickr's, above, moved down to the view's top plus the gap.
    await page.keyboard.press("Escape");
    await expect(calendar).toHaveCount(0);
    await expect(form).toBeVisible();
    await until.tap();
    await expect(calendar).toBeVisible();
    await expect.poll(async () => Math.round((await rects(since)).calendar.top)).toBe(neither.top + gap);
  });
});

// pklnx/archivum#220 and #227 on a desktop.
test.describe("desktop 1280×800, Until alone and cancelled requests", () => {
  test.use({ viewport: { width: 1280, height: 800 } });

  // With Until alone, a day picked in the calendar from Until replaces it
  // and Since stays empty, also after a new Until was typed (pklnx/archivum#220).
  test("Until alone, a new Until typed, then a day clicked: before: alone, the day replaces Until", async ({ page }) => {
    const day = await dayFromToday(page, 0);
    const [y, m, d] = day.split("-") as [string, string, string];
    // A day of this month other than today; before: is the day after it.
    const pick = Number(d) === 1 ? 2 : 1;
    await ready(page, `/?q=${encodeURIComponent(`before:${shiftedDay(day, 1)}`)}`);
    const { button, form, since, calendar } = parts(page);
    const until = form.getByRole("textbox", { name: "Until" });
    await button.click();
    await expect(until).toHaveValue(`${m}/${d}/${y}`);
    await until.click();
    await expect(calendar).toBeVisible();
    await until.fill(`${m}/15/${y}`);
    await expect(calendar).toBeVisible();
    await calendar.locator(".flatpickr-day:not(.prevMonthDay):not(.nextMonthDay)", { hasText: new RegExp(`^${pick}$`) }).click();
    await expect(calendar).toHaveCount(0);
    await expect(page).toHaveURL(new RegExp(`[?&]q=before%3A${y}-${m}-${String(pick + 1).padStart(2, "0")}(&|$)`));
    await expect(since).toHaveValue("");
    await expect(until).toHaveValue(`${m}/${String(pick).padStart(2, "0")}/${y}`);
  });

  // A list request the browser cancelled (an Escape that settles a typed
  // date starts one inside its keydown) is asked for once more before an
  // error shows (pklnx/archivum#220; cancelledFetch.ts).
  test("a list request the browser cancelled after a filter change is asked for once more: no error, the list shows", async ({ page }) => {
    await installCancelledFetch(page);
    await ready(page);
    const { button, form } = parts(page);
    await button.click();
    await cancelNext(page, "/api/messages");
    const asked = page.waitForResponse((r) => {
      const u = new URL(r.url());
      return u.pathname === "/api/messages" && u.searchParams.has("after");
    });
    await form.getByText("Last 30 days", { exact: true }).click();
    expect((await asked).status()).toBe(200);
    await expect(page.getByRole("list", { name: "Messages" }).getByRole("button").first()).toBeVisible();
    await expect(page.getByText(/^Could not load messages/)).toHaveCount(0);
    expect(await cancelledURLs(page)).toHaveLength(1);
  });

  // On a desktop the visual viewport is the window: the calendar stays where
  // flatpickr puts it, below the field where it fits on both sides
  // (sideFor, pklnx/archivum#227).
  test.describe("a window with room on both sides of Since", () => {
    test.use({ viewport: { width: 1280, height: 1200 } });

    test("the calendar opens below the field, where flatpickr puts it", async ({ page }) => {
      await ready(page);
      const { button, since, calendar } = parts(page);
      await button.click();
      await since.click();
      await expect(calendar).toBeVisible();
      await calendar.evaluate((el) => Promise.all(el.getAnimations().map((a) => a.finished)).then(() => undefined));
      // A frame for the clearance's first run.
      await page.evaluate(() => new Promise((r) => requestAnimationFrame(() => requestAnimationFrame(r))));
      const r = await since.evaluate((f) => {
        const c = document.querySelector(".flatpickr-calendar.open")!.getBoundingClientRect();
        const b = f.getBoundingClientRect();
        return { field: { top: b.top, bottom: b.bottom }, calendar: { top: c.top, height: c.height }, inner: window.innerHeight };
      });
      expect(r.field.top, `precondition: the calendar fits above: ${JSON.stringify(r)}`).toBeGreaterThanOrEqual(r.calendar.height);
      expect(r.field.bottom + r.calendar.height, "precondition: the calendar fits below").toBeLessThanOrEqual(r.inner);
      // Carbon's styles pull flatpickr's calendar onto the field's bottom edge.
      expect(Math.abs(r.calendar.top - r.field.bottom), `below the field, where flatpickr puts it: ${JSON.stringify(r)}`).toBeLessThanOrEqual(2.5);
    });
  });
});

test.describe("desktop, with a mail open", () => {
  test.use({ viewport: { width: 1280, height: 800 } });

  test("a click into the mail frame closes the popover, also with the calendar open (#349)", { tag: "@firefox" }, async ({ page }) => {
    await openLong(page);
    const { button, form, since, calendar } = parts(page);
    await button.click();
    await since.click();
    await expect(calendar).toBeVisible();
    await clickIntoFrame(page);
    await expect(form).toHaveCount(0);
    await expect(calendar).toHaveCount(0);
    await expect(button).toHaveAttribute("aria-expanded", "false");
  });
});

// Under the model of Safari's and Firefox's clicks (clickModel.ts), which
// focus no clicked button, radio or checkbox: the popover must not close on
// the blur that leaves the focus on the body (#335, S2).
test.describe("desktop, Safari and Firefox click model", () => {
  test.use({ viewport: { width: 1280, height: 800 } });

  test("a range picked in the calendar and a preset keep the popover open", async ({ page }) => {
    await useClickModel(page);
    await ready(page);
    const { button, form, since, calendar } = parts(page);
    await button.click();
    await expect(form).toBeVisible();
    await since.click();
    await expect(calendar).toBeVisible();
    const days = calendar.locator(".flatpickr-day:not(.prevMonthDay):not(.nextMonthDay)");
    await days.nth(2).click();
    await days.nth(9).click();
    await expect(calendar).toHaveCount(0);
    await expect(form).toBeVisible();
    const month = (await dayFromToday(page, 0)).slice(0, 7);
    await expect(page).toHaveURL(new RegExp(`[?&]q=after%3A${month}-03(%20|\\+)before%3A${month}-11(&|$)`));

    // A preset radio, pressed by hand: the mousedown leaves the focus on the body, so the model is active.
    await form.getByText("Last 30 days", { exact: true }).hover();
    await page.mouse.down();
    expect(await focusOnBody(page)).toBe(true);
    await page.mouse.up();
    await expect(form.getByRole("radio", { name: "Last 30 days" })).toBeChecked();
    await expect(page).toHaveURL(new RegExp(`[?&]q=after%3A${await dayFromToday(page, -29)}(&|$)`));
    await expect(form).toBeVisible();
  });
});

// With the user panel open, Edit filters closes the panel and opens the
// popover at its field (#335, S2): with the engine's own clicks (whatever focus
// it gives them), and under the click model, where the focus does not move, so
// no blur closes the panel and Edit filters must close it itself (`editFilters` in App.tsx). A mouse
// window narrower than 42rem, which keeps the panel (#488).
for (const model of [false, true]) {
  test.describe(model ? "narrow window, Safari and Firefox click model" : "narrow window 600×800", () => {
    test.use({ viewport: { width: 600, height: 800 } });

    test("with the user panel open, Edit filters closes it and opens the popover at its field", async ({ page }) => {
      if (model) await useClickModel(page);
      await ready(page, "/?q=from%3Asam");
      const { form } = parts(page);
      const user = page.getByRole("banner").getByRole("button", { name: /^User \(/ });
      const userPanel = page.locator(".cds--header-panel.app-user-panel");
      await user.click();
      await expect(user).toHaveAttribute("aria-expanded", "true");
      const edit = page.getByRole("list", { name: "Active filters" }).getByRole("button", { name: "Edit filters" });
      await edit.hover();
      await page.mouse.down();
      // Under the model the focus is on the body now, not on Edit filters. Without
      // the model it is whatever the engine gives a press (an engine fact, asserted
      // in user-panel.spec.ts), so nothing is asserted about it.
      if (model) expect(await focusOnBody(page)).toBe(true);
      await page.mouse.up();
      await expect(form).toBeVisible();
      await expect(form.getByRole("textbox", { name: "From" })).toBeFocused();
      await expect(user).toHaveAttribute("aria-expanded", "false");
      await expect(userPanel).not.toHaveClass(/cds--header-panel--expanded/);
    });
  });
}

test.describe("desktop 1280×800, the accessibility tree", () => {
  test.use({ viewport: { width: 1280, height: 800 } });

  // The names and descriptions a screen reader gets for the date range
  // (#332, #335 R3), in every engine.
  test("the presets are a group named Date, Since and Until describe their format", async ({ page }) => {
    await ready(page);
    const { button, form, since } = parts(page);
    await button.click();
    const presets = form.getByRole("group", { name: "Date", exact: true });
    await expect(presets.getByRole("radio")).toHaveCount(5);
    for (const name of ["Any time", "Last 7 days", "Last 30 days", "This year", "Custom"]) await expect(presets.getByRole("radio", { name })).toBeVisible();
    const until = form.getByRole("textbox", { name: "Until" });
    const placeholder = await since.getAttribute("placeholder");
    expect(placeholder).toBeTruthy();
    await expect(since).toHaveAccessibleDescription(`Format: ${placeholder}`);
    await expect(until).toHaveAccessibleDescription(`Format: ${placeholder}`);
  });

  // The calendar's label as Chromium's own accessibility tree exposes it,
  // read through the DevTools protocol (Chromium only, #398).
  test("the calendar has its label in Chromium's accessibility tree", { tag: "@cdp" }, async ({ page }) => {
    await ready(page);
    const { button, since } = parts(page);
    await button.click();
    await expect(since).toBeVisible();
    // Closed, the query finds no node.
    const cdp = await page.context().newCDPSession(page);
    const calendarNode = async () => {
      const { root } = await cdp.send("DOM.getDocument", { depth: 0 });
      const { nodeId } = await cdp.send("DOM.querySelector", { nodeId: root.nodeId, selector: ".flatpickr-calendar.open" });
      if (!nodeId) return null;
      const { nodes } = await cdp.send("Accessibility.getPartialAXTree", { nodeId, fetchRelatives: false });
      const node = nodes[0];
      return node ? { role: node.role?.value, name: node.name?.value, ignored: node.ignored } : null;
    };
    expect(await calendarNode()).toBeNull();
    await since.click();
    await expect(page.locator(".flatpickr-calendar.open")).toBeVisible();
    expect(await calendarNode()).toEqual({ role: "application", name: "Calendar", ignored: false });
    await cdp.detach();
  });
});

// No preset label breaks inside itself (#487), in English and German, from
// the widest desktop to the narrowest phone. 672 px is 42rem, the narrowest
// width with the horizontal group; the popover is 36rem wide at every
// horizontal width, so the row has the same room there as at 1280.
const presetLabels = {
  "en-US": { messages: "Messages", filters: "Filters", date: "Date", labels: ["Any time", "Last 7 days", "Last 30 days", "This year", "Custom"] },
  "de-DE": { messages: "Nachrichten", filters: "Filter", date: "Zeitraum", labels: ["Beliebig", "Letzte 7 Tage", "Letzte 30 Tage", "Dieses Jahr", "Benutzerdefiniert"] },
} as const;

for (const [locale, text] of Object.entries(presetLabels)) {
  test.describe(`preset labels, ${locale}`, () => {
    test.use({ locale });

    for (const size of [
      { name: "desktop 1280×800", viewport: { width: 1280, height: 800 }, horizontal: true },
      { name: "42rem 672×800", viewport: { width: 672, height: 800 }, horizontal: true },
      { name: "phone 390×780", viewport: { width: 390, height: 780 }, horizontal: false },
      { name: "phone 320×640", viewport: { width: 320, height: 640 }, horizontal: false },
    ]) {
      test.describe(size.name, () => {
        test.use({ viewport: size.viewport });

        test("every label stays on one line inside the popover", async ({ page }) => {
          await page.goto("/");
          await expect(page.getByRole("list", { name: text.messages }).getByRole("button").first()).toBeVisible();
          await page.getByRole("button", { name: text.filters, exact: true }).click();
          const form = page.getByRole("group", { name: text.filters, exact: true });
          const group = form.getByRole("group", { name: text.date, exact: true });
          await expect(group.getByRole("radio")).toHaveCount(5);
          const labels = group.locator(".cds--radio-button__label-text");
          await expect(labels).toHaveText([...text.labels]);

          const box = (await form.boundingBox())!;
          const tops: number[] = [];
          for (let i = 0; i < text.labels.length; i++) {
            const label = labels.nth(i);
            // The text's lines, counted from its line boxes: the distinct tops of its client rects.
            const lines = await label.evaluate((el) => {
              const range = document.createRange();
              range.selectNodeContents(el);
              const rows = new Set(Array.from(range.getClientRects(), (r) => Math.round(r.top)));
              return rows.size;
            });
            expect(lines, `"${text.labels[i]}" at ${size.name} is on one line`).toBe(1);
            const b = (await label.boundingBox())!;
            expect(b.x, `"${text.labels[i]}" starts inside the popover`).toBeGreaterThanOrEqual(box.x);
            expect(b.x + b.width, `"${text.labels[i]}" ends inside the popover`).toBeLessThanOrEqual(box.x + box.width);
            tops.push(b.y);
          }
          expect(await sideScrolls(page)).toBe(false);
          // The fix keeps the group horizontal where it was: the first two options share a row.
          if (size.horizontal) expect(tops[1]).toBe(tops[0]);
          else expect(tops[1]).toBeGreaterThan(tops[0]!);
        });
      });
    }
  });
}

// The date fields of the filter form on phones (pklnx/archivum#228): the
// 16 px date ends before the calendar icon and nothing scrolls sideways.
for (const lang of [
  { locale: "en-US", button: "Filters" },
  { locale: "de-DE", button: "Filter" },
]) {
  for (const width of [320, 360, 390]) {
    test.describe(`phone ${width}×780, ${lang.locale}, the filter form's dates`, () => {
      const { defaultBrowserType: _browser, ...iphone13 } = devices["iPhone 13"];
      test.use({ ...iphone13, viewport: { width, height: 780 }, screen: { width, height: 780 }, locale: lang.locale });

      test("each date ends 4 px before its icon, and nothing scrolls sideways", async ({ page }) => {
        await page.goto(`/?q=${encodeURIComponent("after:2024-03-15 before:2024-12-01")}`);
        await page.getByRole("button", { name: lang.button, exact: true }).tap();
        const inputs = page.locator(".search-filters .cds--date-picker__input");
        await expect(inputs).toHaveCount(2);
        await expect(inputs.first()).not.toHaveValue("");
        const fields = await inputs.evaluateAll((all) =>
          (all as HTMLInputElement[]).map((input) => {
            const cs = getComputedStyle(input);
            const r = input.getBoundingClientRect();
            const span = document.createElement("span");
            span.style.cssText = `position:absolute;visibility:hidden;white-space:pre;font:${cs.font};letter-spacing:${cs.letterSpacing}`;
            span.textContent = input.value;
            document.body.append(span);
            const w = span.getBoundingClientRect().width;
            span.remove();
            return { text: input.value, textEnd: r.left + parseFloat(cs.paddingLeft) + w, icon: input.parentElement!.querySelector("svg")!.getBoundingClientRect().left, right: r.right };
          }),
        );
        for (const f of fields) {
          expect(f.text).toHaveLength(10);
          expect(f.textEnd + 4, `the text ends 4 px before the icon: ${JSON.stringify(f)}`).toBeLessThanOrEqual(f.icon);
          expect(f.right, "the field ends inside the window").toBeLessThanOrEqual(width);
        }
        expect(await sideScrolls(page), "the page scrolls sideways").toBe(false);
      });
    });
  }
}
