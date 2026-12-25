import type { Browser, Locator, Page } from "@playwright/test";
import type { AccountsResponse } from "../src/api";
import { imapPort, origin, shareOwner, shareReader, spareLogin, unique } from "./demo";
import { accountRow, expect, test } from "./fixtures";
import { menuAtRowEnd, rowsAligned } from "./layout";

test("add an IMAP account, choose folders on its page, sync, remove it, delete it completely", async ({ page }) => {
  const name = unique("e2e");
  await page.goto("/?view=accounts");
  const main = page.getByRole("main");
  const listTitle = main.getByRole("heading", { name: "Accounts", level: 1 });
  await expect(listTitle).toBeVisible();

  // Adding is a page under Accounts, in the URL.
  await main.getByRole("button", { name: "Add account" }).click();
  await expect(page).toHaveURL(/\?view=accounts&add=1$/);
  await expect(main.getByRole("heading", { name: "Add account", level: 1 })).toBeFocused();
  await expect(main.getByRole("radio", { name: /^IMAP mailbox/ })).toBeChecked();
  await main.getByLabel("Name", { exact: true }).fill(name);
  await main.getByLabel("IMAP server", { exact: true }).fill("127.0.0.1");
  await main.getByLabel("Connection security").selectOption({ label: "None (insecure)" });
  await main.getByLabel("Port", { exact: true }).fill(String(imapPort));
  await main.getByLabel("Username", { exact: true }).fill(spareLogin.username);
  await main.getByLabel("Password", { exact: true }).fill(spareLogin.password);
  await main.getByRole("button", { name: "Save" }).click();

  // Saving checks the login, syncs the account (2 + 1 + 1 messages) and
  // returns to the list, where the account is a row of the table.
  await expect(page).toHaveURL(/\?view=accounts$/);
  const row = accountRow(page, name);
  await expect(row.getByRole("button", { name: "snapshot (IMAP)" })).toBeVisible();
  await expect(row.getByRole("cell", { name: "4", exact: true })).toBeVisible();
  await expect(row.getByText(/^Last sync .*: \d+ new$/)).toBeVisible();
  // The second line under the name is for phones only.
  await expect(row.locator(".accounts-table__more")).toBeHidden();

  // The name leads to the account's page.
  await row.getByRole("link", { name, exact: true }).click();
  await expect(page).toHaveURL(new RegExp(`\\?view=accounts&id=${name}$`));
  const title = main.getByRole("heading", { name, level: 1 });
  await expect(title).toBeFocused();
  await expect(main.getByRole("button", { name: "Sync", exact: true })).toBeVisible();
  await expect(main.getByRole("button", { name: "Check server" })).toHaveAttribute("title", /compare every folder/);
  const connection = main.getByRole("region", { name: "Connection" });
  await expect(connection.getByText(spareLogin.username, { exact: true })).toBeVisible();
  // Each section's Edit is described by its section's title; Edit puts the
  // focus on the form's first field, Cancel back on Edit (#333, #335 R4).
  for (const section of ["Connection", "Folders", "Schedule"]) {
    await expect(main.getByRole("region", { name: section }).getByRole("button", { name: "Edit" })).toHaveAccessibleDescription(section);
  }
  await connection.getByRole("button", { name: "Edit" }).click();
  await expect(connection.getByLabel("Name", { exact: true })).toBeFocused();
  await connection.getByRole("button", { name: "Cancel" }).click();
  await expect(connection.getByRole("button", { name: "Edit" })).toBeFocused();

  // Leave Trash out of the next syncs: Folders has its own Edit and Save.
  const folders = main.getByRole("region", { name: "Folders" });
  await folders.getByRole("button", { name: "Edit" }).click();
  await expect(folders.getByRole("checkbox", { name: "INBOX" })).toBeChecked();
  await expect(folders.getByRole("checkbox", { name: "Receipts" })).toBeChecked();
  // Meanwhile a choice in Schedule stays unsaved.
  const schedule = main.getByRole("region", { name: "Schedule" });
  await schedule.getByRole("button", { name: "Edit" }).click();
  await expect(schedule.getByLabel("Schedule")).toBeFocused();
  await schedule.getByLabel("Schedule").selectOption({ label: "Every 30 minutes" });
  // Carbon draws the box on the label, over the input: a person clicks that.
  const trash = folders.getByRole("checkbox", { name: "Trash" });
  await folders.locator(`label[for="${await trash.getAttribute("id")}"]`).click();
  await expect(trash).not.toBeChecked();
  await folders.getByRole("button", { name: "Save folder selection" }).click();
  await expect(folders.getByText("Saved.", { exact: true })).toBeVisible();
  await expect(folders.getByText("Not archived: Trash")).toBeVisible();
  // The page stays, and so does the unsaved schedule choice.
  await expect(page).toHaveURL(new RegExp(`\\?view=accounts&id=${name}$`));
  await expect(schedule.getByLabel("Schedule")).toHaveValue("30m0s");
  await schedule.getByRole("button", { name: "Cancel" }).click();
  await expect(schedule.getByRole("button", { name: "Edit" })).toBeFocused();

  // The selection is stored. A reload keeps the page; the breadcrumb leads back.
  await page.reload();
  await expect(title).toBeVisible();
  await expect(folders.getByText("Not archived: Trash")).toBeVisible();
  await folders.getByRole("button", { name: "Edit" }).click();
  await expect(folders.getByRole("checkbox", { name: "Trash" })).not.toBeChecked();
  await expect(folders.getByRole("checkbox", { name: "INBOX" })).toBeChecked();
  await main.getByRole("navigation", { name: "Breadcrumb" }).getByRole("link", { name: "Accounts" }).click();
  await expect(page).toHaveURL(/\?view=accounts$/);
  await expect(listTitle).toBeFocused();

  // A manual sync from the row's menu (its first item, #378) finds nothing
  // new; the archived mail stays, and the focus goes back to the row's ⋮.
  const synced = page.waitForResponse((r) => r.url().endsWith(`/api/accounts/${name}/sync`) && r.request().method() === "POST");
  const rowMenu = row.getByRole("button", { name: `Actions for ${name}` });
  await rowMenu.click();
  await expect(page.getByRole("menuitem").first()).toHaveText("Sync");
  await page.getByRole("menuitem", { name: "Sync", exact: true }).click();
  expect((await synced).ok()).toBe(true);
  await expect(rowMenu).toBeFocused();
  await expect(row.getByText(/^Last sync .*: 0 new$/)).toBeVisible();
  await expect(row.getByRole("cell", { name: "4", exact: true })).toBeVisible();

  // The account also shows in the mail view's folder tree, with its folders.
  const nav = page.getByRole("navigation", { name: "Main navigation" });
  const tree = page.getByRole("tree", { name: "Accounts and folders" });
  const accountNode = (label: RegExp) => tree.getByRole("treeitem", { name: label });
  await nav.getByRole("link", { name: "All mail" }).click();
  const node = accountNode(new RegExp(`^${name}$`));
  await expect(node).toHaveAttribute("aria-expanded", "true");
  await expect(node.getByRole("treeitem", { name: /^INBOX \d+$/ })).toBeVisible();
  await nav.getByRole("link", { name: "Accounts" }).click();
  await expect(page).toHaveURL(/\?view=accounts$/);

  // Removing is in the row's menu and asks first, in a danger dialog; the mail stays in the archive.
  const menu = row.getByRole("button", { name: `Actions for ${name}` });
  await menu.click();
  await page.getByRole("menuitem", { name: "Remove" }).click();
  const dialog = page.getByRole("dialog");
  await expect(dialog.getByRole("heading", { name: `Remove “${name}”?` })).toBeVisible();
  // The safe button has the focus.
  await expect(dialog.getByRole("button", { name: "Cancel" })).toBeFocused();
  const removing = page.waitForResponse((r) => r.url().endsWith(`/api/accounts/${name}`) && r.request().method() === "DELETE");
  await dialog.getByRole("button", { name: "Remove", exact: true }).click();
  expect((await removing).ok()).toBe(true);
  await expect(dialog).toHaveCount(0);
  // The row went: the focus is on the list's h1, not on the body.
  await expect(listTitle).toBeFocused();
  // The removed accounts open to show where it went. The demo's
  // old-provider is listed there already; the row must be ours.
  await expect(main.getByRole("button", { name: /^Removed accounts \(\d+\)$/ })).toHaveAttribute("aria-expanded", "true");
  const removedTable = main.getByRole("table", { name: "Removed accounts" });
  await expect(removedTable.getByRole("link", { name, exact: true })).toBeVisible();
  await expect(main.getByText("Removed. Its mail stays in the archive.")).toBeVisible();
  await nav.getByRole("link", { name: "All mail" }).click();
  await expect(accountNode(new RegExp(`^${name} removed$`))).toBeVisible();
  await nav.getByRole("link", { name: "Accounts" }).click();
  // Back on a fresh Accounts page, the removed accounts start folded.
  const removedAccounts = main.getByRole("button", { name: /^Removed accounts \(\d+\)$/ });
  await expect(removedAccounts).toHaveAttribute("aria-expanded", "false");
  await removedAccounts.click();
  await expect(removedAccounts).toHaveAttribute("aria-expanded", "true");

  // Deleting completely needs the exact count, typed into the dialog.
  await row.getByRole("button", { name: `Actions for ${name}` }).click();
  await page.getByRole("menuitem", { name: "Delete completely…" }).click();
  await expect(dialog.getByRole("heading", { name: `Delete “${name}” completely?` })).toBeVisible();
  const field = dialog.getByLabel(/^Type \d+ to confirm$/);
  await expect(field).toBeFocused();
  const label = (await dialog.getByText(/^Type \d+ to confirm$/).textContent()) ?? "";
  const count = label.match(/\d+/)?.[0] ?? "";
  // Its 4 messages are in no other account.
  expect(count).toBe("4");
  const confirm = dialog.getByRole("button", { name: "Delete completely", exact: true });
  await expect(confirm).toBeDisabled();
  await field.fill("5");
  await expect(confirm).toBeDisabled();
  await field.fill(count);
  await expect(confirm).toBeEnabled();
  const purging = page.waitForResponse((r) => r.url().endsWith(`/api/accounts/${name}/purge`) && r.request().method() === "POST");
  await confirm.click();
  expect((await purging).ok()).toBe(true);
  await expect(dialog).toHaveCount(0);
  // The server deletes in the background; then the row is gone, and the
  // focus that sat on its name goes to the accordion's button.
  await expect(row).toHaveCount(0);
  await expect(removedAccounts).toBeFocused();
  await nav.getByRole("link", { name: "All mail" }).click();
  await expect(accountNode(/^work$/)).toBeVisible();
  await expect(accountNode(new RegExp(`^${name}( removed)?$`))).toHaveCount(0);
});

test("the smtp account's page: the mail server setup from the row's menu, and the imports", async ({ page }) => {
  await page.goto("/?view=accounts");
  const main = page.getByRole("main");
  const row = accountRow(page, "journal");
  await row.getByRole("button", { name: "Actions for journal" }).click();
  await page.getByRole("menuitem", { name: "Mail server setup" }).click();
  await expect(page).toHaveURL(/\?view=accounts&id=journal$/);
  // The focus goes to that section, not to the page's h1.
  const setup = main.getByRole("heading", { name: "Mail server setup", level: 2 });
  await expect(setup).toBeFocused();
  // The demo's SMTP server wants a login (#395): the lines log in as the
  // account's user name, with a placeholder for the secret.
  const lines = main.getByRole("region", { name: "Mail server setup" });
  await expect(lines.getByText(/^Postfix with a login over TLS, recipient_bcc_maps/)).toBeVisible();
  await expect(lines.getByText(/\[archive\.customer\.example\]:587\s+smtp-\d+:mas_…/)).toBeVisible();
  const imports = main.getByRole("region", { name: "Imports from IMAP" });
  await imports.getByRole("button", { name: "Import existing mail from IMAP" }).click();
  await expect(page).toHaveURL(/\?view=accounts&import=journal$/);
  await expect(main.getByRole("heading", { name: "Import existing mail from IMAP", level: 1 })).toBeFocused();
});

test("on a phone the accounts table and an account's page fit the width", async ({ page }) => {
  await page.setViewportSize({ width: 375, height: 800 });
  await page.goto("/?view=accounts");
  const main = page.getByRole("main");
  const row = accountRow(page, "personal");
  await expect(row.getByRole("link", { name: "personal", exact: true })).toBeVisible();
  const noSideScroll = () => page.evaluate(() => document.documentElement.scrollWidth <= document.documentElement.clientWidth);
  expect(await noSideScroll()).toBe(true);
  // The secondary columns give way to the second line under the name.
  await expect(main.getByRole("columnheader", { name: "Last activity" })).toBeHidden();
  await expect(row.locator(".accounts-table__more")).toBeVisible();
  await expect(row.locator(".accounts-table__more")).toHaveText(/ messages · /);
  // The row's menu is on screen and opens.
  const menu = row.getByRole("button", { name: "Actions for personal" });
  await expect(menu).toBeInViewport({ ratio: 1 });
  await menu.click();
  await expect(page.getByRole("menuitem", { name: "Check server" })).toBeInViewport();
  await page.keyboard.press("Escape");

  await row.getByRole("link", { name: "personal", exact: true }).click();
  await expect(main.getByRole("heading", { name: "personal", level: 1 })).toBeVisible();
  expect(await noSideScroll()).toBe(true);
  // The tiles wrap onto more than one line, each inside the window.
  const tiles = await main.locator(".app-summary__tile").evaluateAll((els) => els.map((el) => el.getBoundingClientRect()).map((r) => ({ top: r.top, left: r.left, right: r.right })));
  expect(tiles.length).toBeGreaterThanOrEqual(3);
  expect(new Set(tiles.map((r) => r.top)).size).toBeGreaterThan(1);
  for (const r of tiles) expect(r.left >= 0 && r.right <= 375).toBe(true);
  await main.getByRole("region", { name: "Connection" }).getByRole("button", { name: "Edit" }).click();
  expect(await noSideScroll()).toBe(true);
});

// An account's page on a phone in German (#369): "Synchronisieren" and
// "Server prüfen" fill a line, and the menu stays at the end of the row, on
// the last button's line, not on a line of its own. The UI follows the
// browser's language while the user's language is "auto".
test.describe("in German", () => {
  test.use({ locale: "de-DE" });
  for (const width of [375, 402]) {
    test(`at ${width} px an account's page keeps its menu at the end of the actions row`, async ({ page }) => {
      await page.setViewportSize({ width, height: 800 });
      await page.goto("/?view=accounts");
      const main = page.getByRole("main");
      await expect(main.getByRole("heading", { name: "Konten", level: 1 })).toBeVisible();
      // The list row's menu starts with its Sync (#378).
      await accountRow(page, "personal").getByRole("button", { name: "Aktionen für personal" }).click();
      await expect(page.getByRole("menuitem").first()).toHaveText("Synchronisieren");
      await page.keyboard.press("Escape");
      await accountRow(page, "personal").getByRole("link", { name: "personal", exact: true }).click();
      await expect(main.getByRole("heading", { name: "personal", level: 1 })).toBeVisible();
      const actions = main.locator(".page-header__actions");
      await expect(actions.getByRole("button", { name: "Synchronisieren" })).toBeVisible();
      await expect(actions.getByRole("button", { name: "Server prüfen" })).toBeVisible();
      await menuAtRowEnd(page, main, /^Aktionen für personal$/);
      // The menu opens with its items on screen.
      await actions.getByRole("button", { name: "Aktionen für personal" }).click();
      const items = page.getByRole("menuitem");
      await expect(items).toHaveCount(2);
      for (const item of await items.all()) await expect(item).toBeInViewport({ ratio: 1 });
      await page.keyboard.press("Escape");
    });
  }
});

/** Whether the element is what the page hits at its own centre: on screen and covered by nothing. */
const onTop = (el: Locator) =>
  el.evaluate((e) => {
    const r = e.getBoundingClientRect();
    const hit = document.elementFromPoint(r.left + r.width / 2, r.top + r.height / 2);
    return !!hit && e.contains(hit);
  });

/** The table's sideways scroll box, scrolled to x (-1: its end). */
const scrollTable = (page: Page, x: number) =>
  page.locator(".accounts-table .cds--data-table-content").first().evaluate((e, x) => {
    e.scrollLeft = x === -1 ? e.scrollWidth : x;
    return { left: e.scrollLeft, scrolls: e.scrollWidth > e.clientWidth };
  }, x);

// A long account name on a phone (#333, #335 I7): the row's menu stays on
// screen and on top, and opens with Sync first (#378). At 375 and 320 px the
// name wraps and the table fits (Sync no longer takes room in the row, #378);
// at 280 px it scrolls sideways, and the actions column stays at the inline
// end at both ends of the scroll. The name is changed in the browser's copy
// of GET /api/accounts only; the server's data stays as it is.
for (const { width, scrolls } of [
  { width: 375, scrolls: false },
  { width: 320, scrolls: false },
  { width: 280, scrolls: true },
]) {
  test(`at ${width} px a row with a long account name keeps its menu in the sticky actions column`, async ({ page }) => {
    const long = "a-really-long-account-name-for-the-sticky-actions-column-600";
    expect(long).toHaveLength(60);
    await page.route(/\/api\/accounts$/, async (route) => {
      if (route.request().method() !== "GET") return route.fallback();
      const response = await route.fetch();
      const data = (await response.json()) as AccountsResponse;
      const personal = data.accounts.find((a) => a.name === "personal")!;
      personal.name = long;
      await route.fulfill({ response, json: data });
    });
    await page.setViewportSize({ width, height: 800 });
    await page.goto("/?view=accounts");
    const row = accountRow(page, long);
    await expect(row.getByRole("link", { name: long, exact: true })).toBeVisible();
    const menu = row.getByRole("button", { name: `Actions for ${long}` });
    // At 280 px the box scrolls sideways: only stickiness keeps the menu on screen.
    expect((await scrollTable(page, 0)).scrolls).toBe(scrolls);
    for (const x of scrolls ? [0, -1] : [0]) {
      const at = await scrollTable(page, x);
      if (x === -1) expect(at.left).toBeGreaterThan(0);
      await expect(menu).toBeInViewport({ ratio: 1 });
      expect(await onTop(menu), `on top at scrollLeft ${at.left}`).toBe(true);
    }
    await menu.click();
    await expect(page.getByRole("menuitem").first()).toHaveText("Sync");
    await expect(page.getByRole("menuitem", { name: "Sync", exact: true })).toBeInViewport({ ratio: 1 });
    await page.keyboard.press("Escape");
  });
}

/** The active accounts table's scroll box: whether it scrolls, down or sideways. */
const tableBox = (page: Page) =>
  page.locator(".accounts-table .cds--data-table-content").first().evaluate((e) => ({ height: e.scrollHeight, client: e.clientHeight, width: e.scrollWidth, clientWidth: e.clientWidth }));

// The accounts table is no vertical scroll box (#378): with one row or all
// of the demo's, at rest and with a tooltip open below the last row. The
// type tag's tooltip, inside the box, made it scroll and was clipped;
// WebKit (not run here) kept the box scrolling after it closed. The one-row
// list and the long name exist in the browser's copy of GET /api/accounts
// only; the server's data stays as it is. The last active row is an IMAP
// account, so it has a type tag with a tooltip.
const longName = "a-really-long-account-name-for-the-tooltip-of-the-row-menu-60";
for (const width of [1600, 1000]) {
  for (const rows of ["one", "all", "one, long name"] as const) {
    test(`at ${width} px the accounts table has no vertical scroll box, with ${rows} row(s), also with the last row's tooltips open`, async ({ page }) => {
      await page.route(/\/api\/accounts$/, async (route) => {
        if (route.request().method() !== "GET") return route.fallback();
        const response = await route.fetch();
        const data = (await response.json()) as AccountsResponse;
        const personal = data.accounts.find((a) => a.name === "personal")!;
        const others = data.accounts.filter((a) => a !== personal && (rows === "all" || a.removed));
        if (rows === "one, long name") personal.name = longName;
        data.accounts = [...others, personal];
        await route.fulfill({ response, json: data });
      });
      await page.setViewportSize({ width, height: 900 });
      await page.goto("/?view=accounts");
      const name = rows === "one, long name" ? longName : "personal";
      const table = page.getByRole("main").getByRole("table", { name: "Accounts" });
      const last = table.locator("tbody tr").last();
      await expect(last.getByRole("rowheader").getByRole("link", { name, exact: true })).toBeVisible();
      if (rows !== "all") await expect(table.locator("tbody tr")).toHaveCount(1);
      const fits = async (what: string) => {
        const box = await tableBox(page);
        expect(box.height, `${what}: ${JSON.stringify(box)}`).toBeLessThanOrEqual(box.client);
        if (width === 1600) expect(box.width, `${what}: ${JSON.stringify(box)}`).toBeLessThanOrEqual(box.clientWidth);
      };
      await fits("at rest");
      const tag = last.getByRole("button", { name: "snapshot (IMAP)" });
      await tag.hover();
      const hint = page.getByRole("tooltip", { name: /^Archives what is in the mailbox at each sync\./ });
      await expect(hint).toBeVisible();
      await fits("with the type tag's tooltip open");
      // The role is on Carbon's wrapper (as wide as the table); the box is its content.
      expect(await onTop(hint.locator(".cds--popover-content")), "the type tag's tooltip is on top").toBe(true);
      await last.getByRole("button", { name: `Actions for ${name}` }).hover();
      const label = page.getByRole("tooltip", { name: `Actions for ${name}` });
      await expect(label).toBeVisible();
      await expect(hint).toBeHidden();
      await fits("with the menu's tooltip open");
      expect(await onTop(label.locator(".cds--popover-content")), "the menu's tooltip is on top").toBe(true);
    });
  }
}

// The cells of a row share one top alignment, the ⋮ too, in the active and
// the removed accounts tables (#378).
test("the cells of a row in both accounts tables share one top alignment", async ({ page }) => {
  await page.goto("/?view=accounts");
  const main = page.getByRole("main");
  await rowsAligned(main.getByRole("table", { name: "Accounts" }), 2);
  await main.getByRole("button", { name: /^Removed accounts \(\d+\)$/ }).click();
  await rowsAligned(main.getByRole("table", { name: "Removed accounts" }));
});

/** Logs a user without 2FA in through the API, into the page's context. */
async function logIn(page: Page, user: { name: string; password: string }) {
  const res = await page.context().request.post("/api/session", { data: { username: user.name, password: user.password }, headers: { Origin: origin } });
  expect(res.ok(), await res.text()).toBe(true);
}

/** A page of its own for a second user, in a context without the admin's session. */
async function pageOf(browser: Browser, user: { name: string; password: string }) {
  const ctx = await browser.newContext({ baseURL: origin, storageState: { cookies: [], origins: [] }, locale: "en-US", timezoneId: "Europe/Berlin" });
  const page = await ctx.newPage();
  await logIn(page, user);
  return page;
}

// Shared accounts (#389, part 3). pat owns team; jo has no account. pat
// cannot share with kim, of another customer group (#470), and shares team
// with jo on its page, jo finds its mail in search and the
// folder tree, pat's Log shows jo's search without its terms, and after
// pat removes jo the same search finds nothing.
test.describe("sharing an account", () => {
  test.use({ storageState: { cookies: [], origins: [] } });

  test("the owner shares, the reader finds the mail, the owner's Log shows it, and after Remove the next search is empty", async ({ page, browser, guards }) => {
    guards.allowHTTPError("/api/accounts/team/shares/kim", 404);
    await logIn(page, shareOwner);
    await page.goto("/?view=accounts&id=team");
    const main = page.getByRole("main");
    await expect(main.getByRole("heading", { name: "team", level: 1 })).toBeVisible();
    const shares = main.getByRole("region", { name: "Shared with" });
    await expect(shares.getByText("Not shared with anyone.")).toBeVisible();
    await shares.getByLabel("User name").fill(shareReader.name);
    await shares.getByRole("button", { name: "Share" }).click();
    await expect(shares.getByRole("status")).toHaveText(`Shared with ${shareReader.name}.`);
    await expect(shares.getByRole("button", { name: `Remove ${shareReader.name}` })).toBeVisible();

    // jo: the account is in the folder tree as "team · pat", its mail in search.
    const jo = await pageOf(browser, shareReader);
    try {
      await jo.goto("/?q=moodboard");
      await expect(jo.getByRole("treeitem", { name: "team · pat" })).toBeVisible();
      const list = jo.getByRole("list", { name: "Messages" });
      await expect(list.getByRole("button", { name: /Spring campaign kickoff/ })).toHaveCount(1);
      // The account's mail without the search, addressed as pat/team.
      await jo.goto("/");
      await jo.getByRole("treeitem", { name: "team · pat" }).click();
      await expect(jo).toHaveURL(/[?&]account=pat%2Fteam(&|$)/);
      await expect(list.getByRole("button", { name: /Proofs for the flyers/ })).toBeVisible();
      await list.getByRole("button", { name: /Spring campaign kickoff/ }).click();
      const article = jo.getByRole("article");
      await article.getByRole("button", { name: "Details" }).click();
      await expect(article.getByText("team (pat) / INBOX", { exact: true })).toBeVisible();

      // pat's Log: jo's search over all mail, with the count and without the term.
      await page.goto("/?view=log&action=search");
      const log = main.getByRole("table", { name: "Log" });
      const row = log.getByRole("row").filter({ hasText: "jo's search showed 1 message of team" });
      await expect(row).toHaveCount(1);
      await expect(log.getByRole("columnheader", { name: "Who" })).toBeVisible();
      await expect(row.getByRole("cell", { name: "jo", exact: true })).toBeVisible();
      await expect(log).not.toContainText("moodboard");

      // pat ends the share; jo's next search finds nothing, and the tree has no account.
      await page.goto("/?view=accounts&id=team");
      await shares.getByRole("button", { name: `Remove ${shareReader.name}` }).click();
      await expect(shares.getByRole("status")).toHaveText(`${shareReader.name} can no longer read this account.`);
      await expect(shares.getByText("Not shared with anyone.")).toBeVisible();
      await jo.goto("/?q=moodboard");
      await expect(list.getByText("No messages match your search.")).toBeVisible();
      await expect(list.getByRole("button", { name: /Spring campaign kickoff/ })).toHaveCount(0);
      await expect(jo.getByRole("treeitem", { name: "team · pat" })).toHaveCount(0);

      // kim is in the demo's other customer group (#470): the answer is the
      // one for a name that does not exist, and nothing is shared.
      await shares.getByLabel("User name").fill("kim");
      await shares.getByRole("button", { name: "Share" }).click();
      // On the field: a live region holds the text too (pklnx/archivum#241).
      await expect(shares.locator(".cds--form-requirement")).toHaveText("There is no user named “kim” in your group.");
      await expect(shares.getByLabel("User name")).toHaveAttribute("aria-invalid", "true");
      await expect(shares.getByText("Not shared with anyone.")).toBeVisible();
    } finally {
      await jo.context().close();
    }
  });

  // VoiceOver in Safari says the typed word about 1 s after the last key, over
  // the error, so the field says its error again when that is over
  // (pklnx/archivum#241). The page's clock stands still, so a slow answer
  // changes nothing, and is moved on. Counter-proof: fields.tsx without the
  // handlers on the text field.
  test("an unknown user typed and sent with Enter: the error is on the field, and said again 2 s after the last key", async ({ page, guards }) => {
    guards.allowHTTPError("/api/accounts/team/shares/nobody", 404);
    await logIn(page, shareOwner);
    await page.clock.install();
    await page.goto("/?view=accounts&id=team");
    const shares = page.getByRole("main").getByRole("region", { name: "Shared with" });
    const field = shares.getByLabel("User name");
    const region = shares.locator("p[aria-live=assertive]");
    await expect(field).toBeVisible();
    await page.clock.pauseAt((await page.evaluate(() => Date.now())) + 1000);
    await field.pressSequentially("nobody");
    await field.press("Enter");
    const error = "There is no user named “nobody” in your group.";
    await expect(shares.locator(".cds--form-requirement")).toHaveText(error);
    await expect(field).toHaveAttribute("aria-invalid", "true");
    await expect(field).toHaveAccessibleDescription(error);
    await expect(field).toBeFocused();
    await page.clock.runFor(1999);
    await expect(region).toHaveText("");
    await page.clock.runFor(1);
    await expect(region).toHaveText(error);
  });
});
