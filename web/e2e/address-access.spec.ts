import type { Browser, Page } from "@playwright/test";
import { origin, shareOwner, shareReader } from "./demo";
import { expect, test } from "./fixtures";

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
  await expect(table.getByRole("row", { name: /pat jordan@example\.com/ })).toBeVisible();
  await expect(table.getByRole("row", { name: /jo alex@example\.com/ })).toBeVisible();

  // sam is in the demo's other customer group: the answer for a name that
  // does not exist, on the field.
  await section.getByLabel("User name").fill("sam");
  await section.getByLabel("Address", { exact: true }).fill("sam@example.com");
  await section.getByRole("button", { name: "Add" }).click();
  await expect(section.getByText("There is no user named “sam” in your group.", { exact: true })).toBeVisible();
  await expect(section.getByLabel("User name")).toHaveAttribute("aria-invalid", "true");
  await expect(section.getByLabel("User name")).toBeFocused();

  // jo and jordan@, which pat holds from 30 days ago: the warning before Add.
  await section.getByLabel("User name").fill(shareReader.name);
  await section.getByLabel("Address", { exact: true }).fill("jordan@example.com");
  await expect(section.getByText("Someone else has this address in an overlapping period. Both see all of its mail.")).toBeVisible();
  await section.getByRole("button", { name: "Add" }).click();
  await expect(section.getByRole("status").filter({ hasText: "can now read" })).toHaveText("jo can now read the mail of jordan@example.com.");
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

  // The owner gives the entry a last day, in place.
  await added.getByRole("button", { name: "Change the period of jordan@example.com for jo" }).click();
  const edit = section.getByRole("form", { name: "Change the period of jordan@example.com for jo" });
  await expect(edit.getByLabel("Received from")).toBeFocused();
  await edit.getByLabel("Received until").fill("12/31/2099");
  await edit.getByRole("button", { name: "Save" }).click();
  await expect(section.getByRole("status")).toHaveText("Period saved.");
  await expect(added.getByText(/ to Dec 31, 2099$/).filter({ visible: true })).toBeVisible();
  await expect(added.getByRole("button", { name: "Change the period of jordan@example.com for jo" })).toBeFocused();

  // Remove: the status says so, and the focus goes to the next row's Remove.
  await added.getByRole("button", { name: "Remove jordan@example.com from jo" }).click();
  await expect(section.getByRole("status")).toHaveText("jo can no longer read the mail of jordan@example.com.");
  await expect(table.getByRole("row", { name: /jo jordan@example\.com/ })).toHaveCount(0);
  await expect(page.locator(":focus")).toHaveAccessibleName(/^Remove /);
  await expect(table.getByRole("row", { name: /pat jordan@example\.com/ }).getByText("Shared address", { exact: true })).toHaveCount(0);
});

test("an admin sees the access by address a user holds on the user's page, read only with Remove", async ({ page }) => {
  await page.goto(`/?view=users&id=${shareOwner.name}`);
  const section = page.getByRole("main").getByRole("region", { name: "Access by address" });
  await expect(section.getByText("Given by the owner of the journal account. You can remove this access; only the owner can give it.")).toBeVisible();
  const row = section.getByRole("table", { name: "Access by address" }).getByRole("row", { name: /demo\/journal/ });
  await expect(row.getByText("jordan@example.com", { exact: true }).filter({ visible: true })).toBeVisible();
  await expect(row.getByRole("button", { name: "Remove jordan@example.com from pat" })).toBeVisible();
  await expect(section.getByRole("textbox")).toHaveCount(0);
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
  const remove = row.getByRole("button", { name: "Remove jordan@example.com from pat" });
  await remove.scrollIntoViewIfNeeded();
  await expect(remove).toBeInViewport({ ratio: 1 });
  // No header covers another (the visually hidden Actions header covered
  // Period); below 42rem the User header is the only visible one before it.
  const user = await table.getByRole("columnheader").first().boundingBox();
  const actions = await table.getByRole("columnheader").last().boundingBox();
  expect(user!.x + user!.width).toBeLessThanOrEqual(actions!.x);
  await row.getByRole("button", { name: "Change the period of jordan@example.com for pat" }).click();
  const edit = section.getByRole("form", { name: "Change the period of jordan@example.com for pat" });
  await expect(edit.getByRole("heading", { name: "pat · jordan@example.com" })).toBeVisible();
  const box = await edit.boundingBox();
  expect(box!.x + box!.width).toBeLessThanOrEqual(390);
  const help = edit.getByText(/^Optional; this day is included\./);
  await help.scrollIntoViewIfNeeded();
  await expect(help).toBeInViewport({ ratio: 1 });
  await edit.getByRole("button", { name: "Cancel" }).click();
});
