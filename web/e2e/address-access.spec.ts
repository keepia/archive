import { devices, type Browser, type Locator, type Page } from "@playwright/test";
import { origin, shareOwner, shareReader } from "./demo";
import { expect, test } from "./fixtures";
import { sideScrolls } from "./layout";
import { installStandIn, setView } from "./visualViewport";

// Access by address (pklnx/archivum#128, part 3), on the demo: the demo
// admin owns the journal account, pat reads jordan@example.com and jo
// alex@example.com by address (tools/demo, demoAddressAccess). The owner
// gives jo jordan@ too after the overlap warning, changes the period and
// removes it again; sam, of the other customer group, gets the answer for
// a name that does not exist. jo sees the journal in "Shared with you" with
// the addresses and finds its mail; the admin sees pat's entry on pat's
// page. Counter-proofs: let the overlap check never match (overlaps()
// false): the first test fails at the warning; drop demoAddressAccess from
// the demo: both fail at the listed entries.

async function logIn(page: Page, user: { name: string; password: string }) {
  const res = await page.context().request.post("/api/session", { data: { username: user.name, password: user.password }, headers: { Origin: origin } });
  expect(res.ok(), await res.text()).toBe(true);
}

/**
 * Records, for each element that gets the focus, the text its
 * aria-describedby names at that moment (pklnx/archivum#234).
 */
async function recordDescriptionAtFocus(page: Page) {
  await page.evaluate(() => {
    const seen: Record<string, string> = {};
    (window as unknown as { descriptionAtFocus: Record<string, string> }).descriptionAtFocus = seen;
    document.addEventListener("focusin", (e) => {
      const el = e.target as Element;
      const ids = (el.getAttribute("aria-describedby") ?? "").split(/\s+/).filter(Boolean);
      seen[el.id] = ids.map((id) => document.getElementById(id)?.textContent ?? "").join(" ");
    });
  });
}

const descriptionAtFocus = (page: Page, id: string) =>
  page.evaluate((id) => (window as unknown as { descriptionAtFocus: Record<string, string> }).descriptionAtFocus[id] ?? "", id);

type EditProbe = { filled: boolean; calendar: boolean; writes: string[]; sameCalendar: boolean; openAfter: boolean };

/**
 * Waits for the focus on Received from of an edit form, then records until
 * the next task: whether it is filled and has its calendar at the focus,
 * every write to its value, whether its flatpickr instance is still the one
 * of the focus, and whether its calendar is open then (pklnx/archivum#235).
 */
async function probeEditFocus(page: Page) {
  await page.evaluate(() => {
    type Fp = { isOpen: boolean };
    const w = window as unknown as { editProbe?: EditProbe };
    w.editProbe = undefined;
    const record = (e: FocusEvent) => {
      const el = e.target as HTMLInputElement & { _flatpickr?: Fp };
      if (!(el instanceof HTMLInputElement) || !el.id.endsWith("-from") || !el.closest("form.address-access__edit")) return;
      document.removeEventListener("focusin", record);
      const own = Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value")!;
      const writes: string[] = [];
      Object.defineProperty(el, "value", {
        configurable: true,
        get: () => own.get!.call(el),
        set: (v: string) => {
          writes.push(v);
          own.set!.call(el, v);
        },
      });
      const fp = el._flatpickr;
      const filled = el.value !== "";
      const channel = new MessageChannel();
      channel.port1.onmessage = () => {
        channel.port1.close();
        delete (el as unknown as Record<string, unknown>).value;
        w.editProbe = { filled, calendar: !!fp, writes, sameCalendar: !!fp && el._flatpickr === fp, openAfter: !!el._flatpickr?.isOpen };
      };
      channel.port2.postMessage(0);
    };
    document.addEventListener("focusin", record);
  });
}

async function editFocusProbe(page: Page): Promise<EditProbe> {
  const handle = await page.waitForFunction(() => (window as unknown as { editProbe?: EditProbe }).editProbe);
  return (await handle.jsonValue()) as EditProbe;
}

/** A page of its own for another user, in a context without the admin's session. */
async function pageOf(browser: Browser, user: { name: string; password: string }) {
  const ctx = await browser.newContext({ baseURL: origin, storageState: { cookies: [], origins: [] }, locale: "en-US", timezoneId: "Europe/Berlin" });
  const page = await ctx.newPage();
  await logIn(page, user);
  return page;
}

test("the owner gives an address after the overlap warning, changes its period and removes it; the reader sees it and its mail", async ({ page, browser, guards }) => {
  guards.allowHTTPError("/api/accounts/journal/address-access", 404);
  await page.goto("/?view=accounts&id=journal");
  const main = page.getByRole("main");
  await expect(main.getByRole("heading", { name: "journal", level: 1 })).toBeVisible();
  const section = main.getByRole("region", { name: "Access by address" });
  const table = section.getByRole("table", { name: "Access by address" });
  // The section's own status line: the overlap warning of the edit form is a
  // status too (WebKit), so not getByRole("status").
  const status = section.locator("p.address-access__status[role=status]");
  await expect(table.getByRole("row", { name: /pat jordan@example\.com/ })).toBeVisible();
  await expect(table.getByRole("row", { name: /jo alex@example\.com/ })).toBeVisible();

  // sam is in the demo's other customer group: the answer for a name that
  // does not exist, on the field, and in its description already when the
  // focus lands there, which is what VoiceOver reads (pklnx/archivum#234).
  // Sent with Enter on Add, the same in both engines' focus models. Then the
  // error is said again in the form's live region, which was in place and
  // empty before: VoiceOver reads the field's text over the first one
  // (pklnx/archivum#268). So the text is there twice: the error on the field
  // is Carbon's form requirement.
  // Counter-proofs: fields.tsx re-exporting Carbon's TextInput, or add()
  // setting the error without flushSync: the recorded text lacks it; add()
  // without its speak call: the region stays empty.
  const spoken = section.locator("form.address-access__form > p[aria-live=assertive]");
  await expect(spoken).toHaveText("");
  await section.getByLabel("User name").fill("sam");
  await section.getByLabel("Address", { exact: true }).fill("sam@example.com");
  await recordDescriptionAtFocus(page);
  await section.getByRole("button", { name: "Add" }).press("Enter");
  const noSam = "There is no user named “sam” in your group.";
  await expect(section.locator(".cds--form-requirement").filter({ hasText: noSam })).toBeVisible();
  await expect(section.getByLabel("User name")).toHaveAttribute("aria-invalid", "true");
  await expect(section.getByLabel("User name")).toBeFocused();
  await expect(section.getByLabel("User name")).toHaveAccessibleDescription(noSam);
  const userId = await section.getByLabel("User name").getAttribute("id");
  expect(await descriptionAtFocus(page, userId!)).toContain(noSam);
  await expect(spoken).toHaveText(noSam);

  // jo and jordan@, which pat holds from 30 days ago: the warning before Add.
  await section.getByLabel("User name").fill(shareReader.name);
  await section.getByLabel("Address", { exact: true }).fill("jordan@example.com");
  await expect(section.getByText("Someone else has this address in an overlapping period. Both see all of its mail.")).toBeVisible();
  await section.getByRole("button", { name: "Add" }).click();
  await expect(status).toHaveText("jo can now read the mail of jordan@example.com.");
  const added = table.getByRole("row", { name: /jo jordan@example\.com/ });
  await expect(added.getByText("Shared address", { exact: true }).filter({ visible: true })).toBeVisible();
  await expect(table.getByRole("row", { name: /pat jordan@example\.com/ }).getByText("Shared address", { exact: true }).filter({ visible: true })).toBeVisible();
  await expect(added.getByText(/^from /).filter({ visible: true })).toBeVisible();

  const jo = await pageOf(browser, shareReader);
  try {
    // jo: the journal in "Shared with you", by address, with both addresses.
    await jo.goto("/?view=accounts");
    const shared = jo.getByRole("table", { name: "Shared with you" }).getByRole("row").filter({ hasText: "journal" });
    await expect(shared.getByText("By address", { exact: true })).toBeVisible();
    const mine = shared.getByRole("list", { name: "Your addresses" });
    await expect(mine.getByRole("listitem").filter({ hasText: "alex@example.com" })).toBeVisible();
    await expect(mine.getByRole("listitem").filter({ hasText: "jordan@example.com" }).getByText("Others have this address too and see the same mail.")).toBeVisible();
    await expect(jo.getByText(/^You read the journal mail of your addresses here/)).toBeVisible();
    // Its mail: the copy alex@ sent to jordan@ (and the invoice to alex@).
    await jo.goto("/");
    await jo.getByRole("treeitem", { name: "journal · demo" }).click();
    const list = jo.getByRole("list", { name: "Messages" });
    await expect(list.getByRole("button", { name: /Lease renewal for the office/ })).toBeVisible();
    await expect(list.getByRole("button", { name: /Invoice 2026-114/ })).toBeVisible();
  } finally {
    await jo.context().close();
  }

  // The owner gives the entry a last day, in place. Edit carries no
  // expanded state, and the focus lands on Received from in the named form
  // once Carbon's DatePicker has settled: from the focus to the next task
  // nothing writes the field's value, its flatpickr instance stays and its
  // calendar stays closed (pklnx/archivum#235, a hypothesis until the retest
  // with VoiceOver). Counter-proofs: aria-expanded on Edit again; PeriodForm
  // focusing straight from its passive effect (the field is emptied and
  // refilled by a new instance after the focus).
  const editButton = added.getByRole("button", { name: "Edit: period of jordan@example.com for jo" });
  await probeEditFocus(page);
  await editButton.click();
  const edit = section.getByRole("form", { name: "Edit: period of jordan@example.com for jo" });
  await expect(edit.getByLabel("Received from")).toBeFocused();
  await expect(page.locator(":focus")).toHaveAccessibleName("Received from");
  expect(await page.locator(":focus").evaluate((el) => el.closest("form")?.getAttribute("aria-label"))).toBe("Edit: period of jordan@example.com for jo");
  expect(await editButton.getAttribute("aria-expanded")).toBeNull();
  expect(await editFocusProbe(page)).toEqual({ filled: true, calendar: true, writes: [], sameCalendar: true, openAfter: false });
  await expect(page.locator(".flatpickr-calendar.open")).toHaveCount(0);
  await edit.getByLabel("Received until").fill("12/31/2099");
  await edit.getByRole("button", { name: "Save" }).click();
  await expect(status).toHaveText("Period saved.");
  await expect(added.getByText(/ to Dec 31, 2099$/).filter({ visible: true })).toBeVisible();
  await expect(added.getByRole("button", { name: "Edit: period of jordan@example.com for jo" })).toBeFocused();

  // Remove: the status says so, and the focus goes to the next row's Remove.
  await added.getByRole("button", { name: "Remove: jordan@example.com from jo" }).click();
  await expect(status).toHaveText("jo can no longer read the mail of jordan@example.com.");
  await expect(table.getByRole("row", { name: /jo jordan@example\.com/ })).toHaveCount(0);
  await expect(page.locator(":focus")).toHaveAccessibleName(/^Remove: /);
  await expect(table.getByRole("row", { name: /pat jordan@example\.com/ }).getByText("Shared address", { exact: true })).toHaveCount(0);
});

test("an admin sees the access by address a user holds on the user's page, read only with Remove", async ({ page }) => {
  await page.goto(`/?view=users&id=${shareOwner.name}`);
  const section = page.getByRole("main").getByRole("region", { name: "Access by address" });
  await expect(section.getByText("Given by the owner of the journal account. You can remove this access; only the owner can give it.")).toBeVisible();
  const row = section.getByRole("table", { name: "Access by address" }).getByRole("row", { name: /demo\/journal/ });
  await expect(row.getByText("jordan@example.com", { exact: true }).filter({ visible: true })).toBeVisible();
  await expect(row.getByRole("button", { name: "Remove: jordan@example.com from pat" })).toBeVisible();
  await expect(section.getByRole("textbox")).toHaveCount(0);
});

// The day fields' native pattern is the locale's (pklnx/archivum#236):
// Carbon's default fits only m/d/Y, so a German day was :invalid and
// VoiceOver said "invalid data". Counter-proof: DayField without its
// pattern: the first check fails.
test.describe("de-DE, the day fields", () => {
  test.use({ locale: "de-DE" });

  test("a German day is valid in the add and the edit form, an American one is not", async ({ page }) => {
    await page.goto("/?view=accounts&id=journal");
    const section = page.getByRole("main").getByRole("region", { name: "Zugriff über Adressen" });
    const valid = (field: Locator) => field.evaluate((input) => (input as HTMLInputElement).validity.valid);
    const from = section.getByLabel("Empfangen ab").first();
    await expect(from).toHaveValue(/^\d{2}\.\d{2}\.\d{4}$/);
    expect(await valid(from)).toBe(true);
    await section.getByRole("button", { name: "Bearbeiten: Zeitraum von jordan@example.com für pat" }).click();
    const edit = section.getByRole("form", { name: "Bearbeiten: Zeitraum von jordan@example.com für pat" });
    await expect(edit.getByLabel("Empfangen ab")).toHaveValue(/^\d{2}\.\d{2}\.\d{4}$/);
    expect(await valid(edit.getByLabel("Empfangen ab"))).toBe(true);
    await edit.getByLabel("Empfangen bis").fill("31.12.2099");
    expect(await valid(edit.getByLabel("Empfangen bis"))).toBe(true);
    await edit.getByLabel("Empfangen bis").fill("12/31/2026");
    expect(await valid(edit.getByLabel("Empfangen bis"))).toBe(false);
    await edit.getByRole("button", { name: "Abbrechen" }).click();
  });
});

// Received from and Received until are two fields with a calendar each,
// and the form refuses a last day before the first itself, typed or
// picked in the calendar (PR #230 review, B1). Counter-proof: drop the
// check `until < from` in readPeriod: the entry is added and the test
// fails at the alert.
test("a last day before the first is refused, typed or picked in the calendar", async ({ page }) => {
  await page.goto("/?view=accounts&id=journal");
  const section = page.getByRole("main").getByRole("region", { name: "Access by address" });
  await section.getByLabel("User name").fill(shareReader.name);
  await section.getByLabel("Address", { exact: true }).fill("period@example.com");
  const from = await section.getByLabel("Received from").inputValue();
  const alert = section.getByRole("alert").filter({ hasText: "The last day must not be before the first." });

  // Typed.
  await section.getByLabel("Received until").fill("01/15/2020");
  await section.getByRole("button", { name: "Add" }).click();
  await expect(alert).toBeVisible();
  await expect(section.getByLabel("Received until")).toBeFocused();
  await expect(section.getByLabel("Received from")).toHaveValue(from);
  await expect(section.getByLabel("Received until")).toHaveValue("01/15/2020");

  // Picked in the calendar: a day before today (the first day starts at
  // today), the first of this month or of the last one.
  await section.getByLabel("Received until").fill("");
  await section.getByLabel("Received until").click();
  const calendar = page.locator(".flatpickr-calendar.open");
  if (new Date().getDate() === 1) await calendar.locator(".flatpickr-prev-month").click();
  await calendar.locator(".flatpickr-day:not(.prevMonthDay):not(.nextMonthDay)").first().click();
  const picked = await section.getByLabel("Received until").inputValue();
  expect(picked).not.toBe("");
  await section.getByRole("button", { name: "Add" }).click();
  await expect(alert).toBeVisible();
  await expect(section.getByLabel("Received from")).toHaveValue(from);
  await expect(section.getByLabel("Received until")).toHaveValue(picked);
  await expect(section.getByRole("row", { name: /period@example\.com/ })).toHaveCount(0);

  // Mistyped (a two-digit year): it stays as typed, the field says the
  // format, nothing is added; flatpickr's own commit on the press would
  // empty it into an open end (PR #230 delta review, B2). Counter-proof:
  // remove DayField's capture listeners: the entry is added with an open end.
  // With the calendar open, so the press on Add is a press outside it.
  await section.getByLabel("Received until").click();
  await expect(page.locator(".flatpickr-calendar.open")).toBeVisible();
  await section.getByLabel("Received until").fill("05/20/26");
  await section.getByRole("button", { name: "Add" }).click();
  await expect(section.getByLabel("Received until")).toHaveAttribute("aria-invalid", "true");
  await expect(section.getByLabel("Received until")).toHaveValue("05/20/26");
  await expect(section.getByText("Format: mm/dd/yyyy").filter({ visible: true }).first()).toBeVisible();
  await expect(section.getByRole("row", { name: /period@example\.com/ })).toHaveCount(0);
});

// On a phone the table fits the screen (the address and the period are
// lines under the user), the Period header is not covered, and the edit
// form is under the table, as wide as the screen (PR #230 check, D3, C4,
// C5). Counter-proof: the form in a colSpan row of the table and the
// accounts-table class again: the widths below exceed the screen.
test("on a phone the entries and the edit form fit the screen", async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 844 });
  await page.goto("/?view=accounts&id=journal");
  const section = page.getByRole("main").getByRole("region", { name: "Access by address" });
  const table = section.getByRole("table", { name: "Access by address" });
  const row = table.getByRole("row", { name: /pat/ });
  await expect(row.getByText("jordan@example.com", { exact: true }).filter({ visible: true })).toBeVisible();
  const container = table.locator("xpath=ancestor::div[contains(@class,'cds--data-table-content')]");
  const fits = await container.evaluate((el) => el.scrollWidth <= el.clientWidth);
  expect(fits).toBe(true);
  const remove = row.getByRole("button", { name: "Remove: jordan@example.com from pat" });
  await remove.scrollIntoViewIfNeeded();
  await expect(remove).toBeInViewport({ ratio: 1 });
  // No header covers another (the visually hidden Actions header covered
  // Period); below 42rem the User header is the only visible one before it.
  const user = await table.getByRole("columnheader").first().boundingBox();
  const actions = await table.getByRole("columnheader").last().boundingBox();
  expect(user!.x + user!.width).toBeLessThanOrEqual(actions!.x);
  await row.getByRole("button", { name: "Edit: period of jordan@example.com for pat" }).click();
  const edit = section.getByRole("form", { name: "Edit: period of jordan@example.com for pat" });
  await expect(edit.getByRole("heading", { name: "pat · jordan@example.com" })).toBeVisible();
  const box = await edit.boundingBox();
  expect(box!.x + box!.width).toBeLessThanOrEqual(390);
  const help = edit.getByText(/^Optional; this day is included\./);
  await help.scrollIntoViewIfNeeded();
  await expect(help).toBeInViewport({ ratio: 1 });
  await edit.getByRole("button", { name: "Cancel" }).click();
});

// The two days of the add form and of the edit form on phones and narrow
// windows, as the date ranges of pklnx/archivum#228: a full date ends 4 px
// before the calendar icon, each field ends inside the window, the two
// never overlap (side by side in 14rem columns where two fit, else one
// under the other), and nothing scrolls sideways. Counter-proof: without
// the field width rule of layout.css (Carbon's fixed 18rem field in a
// narrower column) the fields leave the window at 520 px; the width rule
// on the input alone (its wrapper shrinks to fit) leaves them narrower than
// their columns.
async function expectDaysFit(page: Page, days: Locator, width: number) {
  const inputs = days.locator(".cds--date-picker__input");
  await expect(inputs).toHaveCount(2);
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
      const icon = input.parentElement!.querySelector("svg")!.getBoundingClientRect();
      const column = input.closest(".address-access__day")!.getBoundingClientRect().width;
      return { text: input.value, textEnd: r.left + parseFloat(cs.paddingLeft) + w, icon: icon.left, left: r.left, right: r.right, top: r.top, bottom: r.bottom, column };
    }),
  );
  for (const f of fields) {
    expect(f.text).toHaveLength(10);
    expect(f.textEnd + 4, `the text ends 4 px before the icon: ${JSON.stringify(f)}`).toBeLessThanOrEqual(f.icon);
    expect(f.right, `the field ends inside the window: ${JSON.stringify(f)}`).toBeLessThanOrEqual(width);
    expect(f.right - f.left, `the field as wide as its column, at most 18rem: ${JSON.stringify(f)}`).toBeGreaterThanOrEqual(Math.min(288, f.column) - 0.5);
    expect(f.right - f.left).toBeLessThanOrEqual(Math.min(288, f.column) + 0.5);
  }
  const [a, b] = fields;
  const apart = a!.right <= b!.left || b!.right <= a!.left || a!.bottom <= b!.top || b!.bottom <= a!.top;
  expect(apart, `the fields overlap: ${JSON.stringify(fields)}`).toBe(true);
  expect(await sideScrolls(page), "the page scrolls sideways").toBe(false);
}

for (const lang of [
  { locale: "en-US", day: "12/31/2026", edit: "Edit: period of jordan@example.com for pat" },
  { locale: "de-DE", day: "31.12.2026", edit: "Bearbeiten: Zeitraum von jordan@example.com für pat" },
]) {
  for (const width of [320, 360, 390, 520, 1280]) {
    test.describe(`${width}×780, ${lang.locale}, the days of the forms`, () => {
      const { defaultBrowserType: _browser, ...iphone13 } = devices["iPhone 13"];
      test.use({ ...iphone13, viewport: { width, height: 780 }, screen: { width, height: 780 }, locale: lang.locale });

      test("each date ends 4 px before its icon, the fields fit and do not overlap", async ({ page }) => {
        await page.goto("/?view=accounts&id=journal");
        const add = page.locator(".address-access__days").first();
        await expect(add.locator(".cds--date-picker__input")).toHaveCount(2);
        for (const input of await add.locator(".cds--date-picker__input").all()) {
          await input.fill(lang.day);
          await input.press("Escape");
        }
        await expectDaysFit(page, add, width);
        await page.getByRole("button", { name: lang.edit }).click();
        const edit = page.locator(".address-access__edit .address-access__days");
        await edit.locator(".cds--date-picker__input").last().fill(lang.day);
        await edit.locator(".cds--date-picker__input").last().press("Escape");
        await expectDaysFit(page, edit, width);
      });
    });
  }
}

// On a phone with the keyboard open 365 px stay visible (measured on iOS
// 27.3): the 336 px calendar with its gaps and the field do not fit one
// above the other, so the calendar lies over Received until. It hides while
// the user types there; a tap on the field and ArrowDown show it again, and
// a calendar opened again shows until the user types (#205, typingCover).
// The keyboard is the visual viewport stand-in (visualViewport.ts); tagged
// @chromium-pan as the filter tests that pan it. Counter-proof: DayField
// without typingCover (no input listener): the calendar stays visible over
// the typed text.
test.describe("phone 390×780 with a soft keyboard, the days of the add form", () => {
  const { defaultBrowserType: _browser, ...iphone13 } = devices["iPhone 13"];
  test.use({ ...iphone13, viewport: { width: 390, height: 780 }, screen: { width: 390, height: 780 } });
  test.beforeEach(async ({ page }) => {
    await installStandIn(page);
  });

  test("typing under the calendar hides it; a tap and ArrowDown show it again", { tag: "@chromium-pan" }, async ({ page }) => {
    await page.goto("/?view=accounts&id=journal");
    const section = page.getByRole("main").getByRole("region", { name: "Access by address" });
    const until = section.getByLabel("Received until");
    const calendar = page.locator(".flatpickr-calendar.open");
    await until.scrollIntoViewIfNeeded();
    await until.tap();
    await expect(calendar).toBeVisible();
    await calendar.evaluate((el) => Promise.all(el.getAnimations().map((a) => a.finished)).then(() => undefined));
    // The keyboard leaves 365 px, the view panned so the field's bottom is
    // the gap above it, as the browser pans to a focused field.
    const field = (await until.boundingBox())!;
    const height = 365;
    const top = Math.max(0, Math.round(field.y + field.height + 8 - height));
    await setView(page, { top, height });
    const covered = () =>
      until.evaluate((input) => {
        const c = document.querySelector(".flatpickr-calendar.open")!.getBoundingClientRect();
        const f = input.getBoundingClientRect();
        return Math.min(c.bottom, f.bottom) - Math.max(c.top, f.top) > 0 && Math.min(c.right, f.right) - Math.max(c.left, f.left) > 0;
      });
    await expect.poll(covered, { message: "precondition: the calendar lies over the field" }).toBe(true);

    await page.keyboard.type("12/3");
    await expect(calendar).toBeHidden();
    await expect(until).toBeFocused();
    await expect(until).toHaveValue("12/3");

    // A tap on the field (the hidden calendar takes no tap) shows it.
    await until.tap();
    await expect(calendar).toBeVisible();
    await page.keyboard.type("1");
    await expect(calendar).toBeHidden();
    await page.keyboard.press("ArrowDown");
    await expect(calendar).toBeVisible();
    await expect(until).toBeFocused();

    // Escape closes it; opened again it shows until the user types.
    await page.keyboard.press("Escape");
    await expect(calendar).toHaveCount(0);
    await expect(until).toHaveValue("12/31");
    await until.tap();
    await expect(calendar).toBeVisible();
    await expect.poll(covered, { message: "over the field again" }).toBe(true);
    await expect(calendar).toBeVisible();
  });
});
