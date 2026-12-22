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
  await expect(added.getByText("Shared address", { exact: true })).toBeVisible();
  await expect(table.getByRole("row", { name: /pat jordan@example\.com/ }).getByText("Shared address", { exact: true })).toBeVisible();
  await expect(added.getByText(/^from /)).toBeVisible();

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
  await edit.getByLabel("Received until").press("Enter");
  await edit.getByRole("button", { name: "Save" }).click();
  await expect(section.getByRole("status")).toHaveText("Period saved.");
  await expect(added.getByText(/ to Dec 31, 2099$/)).toBeVisible();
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
  await expect(row.getByText("jordan@example.com", { exact: true })).toBeVisible();
  await expect(row.getByRole("button", { name: "Remove jordan@example.com from pat" })).toBeVisible();
  await expect(section.getByRole("textbox")).toHaveCount(0);
});
