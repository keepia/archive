import type { Locator, Page } from "@playwright/test";
import { openByKeyboard } from "./focusMoves";
import { origin, shareOwner, unique } from "./demo";
import { tabKeys } from "./engine";
import { expect, test } from "./fixtures";
import { menuAtRowEnd, rowsAligned, sideScrolls } from "./layout";

// The demo's second customer group (tools/demo): kim, lee and sam are in it,
// the demo admin, pat and jo in "Default" (#470).
const secondGroup = "Lindqvist Design";

/**
 * Makes the page a one-group instance (pklnx/archivum#118): GET /api/groups
 * answers only the demo's first group. The demo has two, and changing that
 * would change every other spec's data.
 */
async function onlyFirstGroup(page: Page) {
  await page.route(/\/api\/groups$/, async (route) => {
    if (route.request().method() !== "GET") return route.fallback();
    const response = await route.fetch();
    const body = (await response.json()) as { groups: unknown[] };
    return route.fulfill({ response, json: { groups: body.groups.slice(0, 1) } });
  });
}

/**
 * The demo creates its groups when it starts, so their "Created" column shows
 * a time until midnight and the longer date after it. This gives them all an
 * earlier day.
 */
async function groupsFromAnEarlierDay(page: Page) {
  await page.route(/\/api\/groups$/, async (route) => {
    if (route.request().method() !== "GET") return route.fallback();
    const response = await route.fetch();
    const body = (await response.json()) as { groups: object[] };
    return route.fulfill({ response, json: { ...body, groups: body.groups.map((g) => ({ ...g, createdAt: "2025-12-28T12:00:00Z" })) } });
  });
}

/** Adds a user in the group through the Add user dialog and closes the password panel. */
async function addUser(page: Page, name: string, group: string) {
  const main = page.getByRole("main");
  await main.getByRole("button", { name: "Add user" }).click();
  const add = page.getByRole("dialog", { name: "Add user" });
  await add.getByLabel("User name").fill(name);
  await add.getByLabel("Group").selectOption({ label: group });
  await add.getByRole("button", { name: "Add user" }).click();
  await expect(add).toHaveCount(0);
  await main.getByRole("status").filter({ hasText: `Password for ${name}` }).getByRole("button", { name: "Done" }).click();
}

test("add a user, copy the generated password, lock and unlock", async ({ page, context, browserName }) => {
  // Engine fact (#398): Playwright's WebKit knows only clipboard-read and
  // throws "Unknown permission: clipboard-write".
  await context.grantPermissions(browserName === "webkit" ? ["clipboard-read"] : ["clipboard-read", "clipboard-write"], { origin });
  const name = unique("e2e-user");
  await page.goto("/?view=users");
  const main = page.getByRole("main");
  await expect(main.getByRole("heading", { name: "Users", level: 1 })).toBeVisible();

  // Add user opens a Modal with the name, the group (the demo has two, #470)
  // and the role (User, Admin or Auditor, #393). Without a group it sends nothing.
  await main.getByRole("button", { name: "Add user" }).click();
  const add = page.getByRole("dialog", { name: "Add user" });
  await add.getByLabel("User name").fill(name);
  await expect(add.getByRole("radio", { name: "User" })).toBeChecked();
  await expect(add.getByRole("radio", { name: "Admin" })).not.toBeChecked();
  await add.getByRole("button", { name: "Add user" }).click();
  await expect(add.getByText("Choose a group.")).toBeVisible();
  await expect(add.getByLabel("Group")).toBeFocused();
  await add.getByLabel("Group").selectOption({ label: secondGroup });
  await add.getByRole("button", { name: "Add user" }).click();
  await expect(add).toHaveCount(0);

  // The password shows once, with a copy button.
  const generated = main.getByRole("status").filter({ hasText: `Password for ${name}` });
  await expect(generated).toBeVisible();
  const password = (await generated.getByRole("code").textContent())?.trim() ?? "";
  expect(password.length).toBeGreaterThanOrEqual(12);
  await generated.getByRole("button", { name: "Copy to clipboard" }).click();
  await expect.poll(() => page.evaluate(() => navigator.clipboard.readText())).toBe(password);
  await generated.getByRole("button", { name: "Done" }).click();
  await expect(generated).toHaveCount(0);

  const user = main.getByRole("row").filter({ has: page.getByText(name, { exact: true }) });
  await expect(user).toContainText("must change password");
  await expect(user.getByRole("cell", { name: secondGroup, exact: true })).toBeVisible();

  // Locking asks first; unlocking does not.
  await user.getByRole("button", { name: `Actions for ${name}` }).click();
  await page.getByRole("menuitem", { name: "Lock" }).click();
  const confirm = page.getByRole("dialog", { name: `Lock “${name}”?` });
  await expect(confirm).toBeVisible();
  await expect(user.getByText("locked", { exact: true })).toHaveCount(0);
  await confirm.getByRole("button", { name: "Lock" }).click();
  await expect(user.getByText("locked", { exact: true })).toBeVisible();
  await user.getByRole("button", { name: `Actions for ${name}` }).click();
  await page.getByRole("menuitem", { name: "Unlock" }).click();
  await expect(page.getByRole("dialog")).toHaveCount(0);
  await expect(user.getByText("locked", { exact: true })).toHaveCount(0);
  await expect(user).toContainText("must change password");

  // Removing from the row asks first; the row goes and the focus goes to the list's heading.
  await user.getByRole("button", { name: `Actions for ${name}` }).click();
  await page.getByRole("menuitem", { name: "Remove" }).click();
  const remove = page.getByRole("dialog", { name: `Remove “${name}”?` });
  await remove.getByRole("button", { name: "Remove" }).click();
  await expect(remove).toHaveCount(0);
  await expect(user).toHaveCount(0);
  await expect(main.getByRole("heading", { name: "Users", level: 1 })).toBeFocused();
});

// VoiceOver in Safari names the dialog and its empty first field only when
// the dialog has the focus first, all in the task of the key press
// (pklnx/archivum#254).
test("Add user by keyboard focuses the dialog, then the user name; Escape returns to the button", async ({ page }) => {
  await page.goto("/?view=users");
  const button = page.getByRole("main").getByRole("button", { name: "Add user" });
  const { moves } = await openByKeyboard(button);
  expect(moves.map((m) => m.target)).toEqual(["dialog", "User name"]);
  const add = page.getByRole("dialog", { name: "Add user" });
  await expect(add.getByLabel("User name")).toBeFocused();
  await page.keyboard.press("Escape");
  await expect(add).toHaveCount(0);
  await expect(button).toBeFocused();
});

test("a user's page: open it from the table, act from its menu, remove the user, back on the list", async ({ page }) => {
  const name = unique("e2e-detail");
  await page.goto("/?view=users");
  const main = page.getByRole("main");
  await addUser(page, name, "Default");

  // The name is the row's header and its link; the second line is for phones only.
  const row = main.getByRole("row").filter({ has: page.getByRole("rowheader", { name: new RegExp(`^${name}`) }) });
  await expect(row.locator(".users-table__more")).toBeHidden();
  await row.getByRole("link", { name, exact: true }).click();
  await expect(page).toHaveURL(new RegExp(`\\?view=users&id=${name}$`));
  const title = main.getByRole("heading", { name, level: 1 });
  await expect(title).toBeFocused();
  await expect(main.getByText("Created", { exact: true })).toBeVisible();
  await expect(main.getByRole("region", { name: "API keys" }).getByText("No API keys yet.")).toBeVisible();

  // The breadcrumb is a navigation landmark; back through it the focus is on the list's h1, and on the page's h1 again (#330, #335 R2).
  const crumbs = main.getByRole("navigation", { name: "Breadcrumb", exact: true });
  await crumbs.getByRole("link", { name: "Users", exact: true }).click();
  await expect(page).toHaveURL(/\?view=users$/);
  await expect(main.getByRole("heading", { name: "Users", level: 1 })).toBeFocused();
  await row.getByRole("link", { name, exact: true }).click();
  await expect(title).toBeFocused();

  // Lock from the page's menu: it asks first.
  const menu = main.getByRole("button", { name: `Actions for ${name}` });
  await menu.click();
  await page.getByRole("menuitem", { name: "Lock" }).click();
  const lock = page.getByRole("dialog", { name: `Lock “${name}”?` });
  await lock.getByRole("button", { name: "Lock" }).click();
  await expect(lock).toHaveCount(0);
  await expect(title.locator("..").getByText("locked", { exact: true })).toBeVisible();
  // The menu item that opened the dialog is gone; the focus goes back to the menu's button.
  await expect(menu).toBeFocused();

  // Remove asks in a danger dialog; afterwards the list replaces the page.
  await menu.click();
  await page.getByRole("menuitem", { name: "Remove" }).click();
  const remove = page.getByRole("dialog", { name: `Remove “${name}”?` });
  await remove.getByRole("button", { name: "Remove" }).click();
  await expect(page).toHaveURL(/\?view=users$/);
  await expect(main.getByRole("heading", { name: "Users", level: 1 })).toBeFocused();
  await expect(main.getByRole("link", { name, exact: true })).toHaveCount(0);
});

test("on a phone the users table and a user's page fit the width", async ({ page }) => {
  await page.setViewportSize({ width: 375, height: 800 });
  await page.goto("/?view=users");
  const main = page.getByRole("main");
  const row = main.getByRole("row").filter({ has: page.getByRole("rowheader", { name: /^kim/ }) });
  await expect(row.getByRole("link", { name: "kim", exact: true })).toBeVisible();
  const noSideScroll = () => page.evaluate(() => document.documentElement.scrollWidth <= document.documentElement.clientWidth);
  expect(await noSideScroll()).toBe(true);
  // The secondary columns give way to the second line under the name.
  await expect(main.getByRole("columnheader", { name: "Role" })).toBeHidden();
  await expect(row.locator(".users-table__more")).toBeVisible();
  await expect(row.locator(".users-table__more")).toHaveText(/^user · /);
  // The row's menu is on screen and opens.
  const menu = row.getByRole("button", { name: "Actions for kim" });
  await expect(menu).toBeInViewport({ ratio: 1 });
  await menu.click();
  await expect(page.getByRole("menuitem", { name: "Reset password" })).toBeInViewport();
  await page.keyboard.press("Escape");

  await row.getByRole("link", { name: "kim", exact: true }).click();
  await expect(main.getByRole("heading", { name: "kim", level: 1 })).toBeVisible();
  expect(await noSideScroll()).toBe(true);
  // The tiles wrap onto more than one line, each inside the window.
  const tiles = await main.locator(".app-summary__tile").evaluateAll((els) => els.map((el) => el.getBoundingClientRect()).map((r) => ({ top: r.top, left: r.left, right: r.right })));
  // Accounts, last login, 2FA, passkeys, created, and the group (#470);
  // the Accounts section (pklnx/archivum#118) is a table, not tiles.
  expect(tiles).toHaveLength(6);
  expect(new Set(tiles.map((r) => r.top)).size).toBeGreaterThan(1);
  for (const r of tiles) expect(r.left >= 0 && r.right <= 375).toBe(true);

  // pat's Accounts section with Switch on… (pklnx/archivum#118).
  await page.goto("/?view=users&id=pat");
  const accounts = main.getByRole("region", { name: "Accounts" });
  const switchOn = accounts.getByRole("button", { name: "Switch on… team" });
  await expect(switchOn).toBeVisible();
  expect(await noSideScroll()).toBe(true);
  // The three columns fit: the table does not scroll sideways in its box either.
  expect(await accounts.getByRole("table", { name: "Accounts" }).evaluate((t) => t.parentElement!.scrollWidth <= t.parentElement!.clientWidth)).toBe(true);
  // Scrolled to, the whole button is on screen: not cut off at the side.
  await switchOn.scrollIntoViewIfNeeded();
  await expect(switchOn).toBeInViewport({ ratio: 1 });

  // The Encryption section of a one-group instance.
  await onlyFirstGroup(page);
  await page.goto("/?view=users");
  await expect(main.getByRole("region", { name: "Encryption" })).toBeVisible();
  expect(await noSideScroll()).toBe(true);
});

// The cells of a row share one top alignment, the ⋮ too (#378), also in
// the groups table (#470).
test("the cells of a row in the users table share one top alignment", async ({ page }) => {
  await page.goto("/?view=users");
  await rowsAligned(page.getByRole("main").getByRole("table", { name: "Users" }), 2);
  await rowsAligned(page.getByRole("main").getByRole("table", { name: "Groups" }), 2);
});

// A user's page on a phone in German (#369): "Passwort zurücksetzen" and the
// menu share a line, the menu at its end, down to 320 px, with no sideways
// scroll. The UI follows the browser's language while the user's is "auto".
test.describe("in German", () => {
  test.use({ locale: "de-DE" });
  for (const width of [320, 375, 402]) {
    test(`at ${width} px a user's page keeps its menu at the end of the actions row`, async ({ page }) => {
      await page.setViewportSize({ width, height: 800 });
      await page.goto("/?view=users");
      const main = page.getByRole("main");
      await expect(main.getByRole("heading", { name: "Benutzer", level: 1 })).toBeVisible();
      const row = main.getByRole("row").filter({ has: page.getByRole("rowheader", { name: /^kim/ }) });
      await row.getByRole("link", { name: "kim", exact: true }).click();
      await expect(main.getByRole("heading", { name: "kim", level: 1 })).toBeVisible();
      await expect(main.locator(".page-header__actions").getByRole("button", { name: "Passwort zurücksetzen" })).toBeVisible();
      await menuAtRowEnd(page, main, /^Aktionen für kim$/);
    });
  }
});

// Customer groups (#470, part 2). The admin adds a group and a user in it,
// and moves a reader who has a share of pat's team into it: pat's share
// with that reader ends. A fresh reader, not jo, so the sharing test in
// accounts.spec.ts keeps its reader in pat's group.
test("add a group and a user in it, move a reader into it, and the owner's share with the reader ends", async ({ page, browser }) => {
  const group = unique("e2e-group");
  const member = unique("e2e-member");
  const reader = unique("e2e-reader");
  await page.goto("/?view=users");
  const main = page.getByRole("main");
  const groups = main.getByRole("region", { name: "Groups" });
  await expect(groups.getByRole("rowheader", { name: secondGroup, exact: true })).toBeVisible();

  await groups.getByRole("button", { name: "Add group" }).click();
  const add = page.getByRole("dialog", { name: "Add group" });
  await add.getByLabel("Group name").fill(group);
  await add.getByRole("button", { name: "Add group" }).click();
  await expect(add).toHaveCount(0);
  const groupRow = groups.getByRole("row").filter({ has: page.getByRole("rowheader", { name: group, exact: true }) });
  await expect(groupRow.getByRole("cell").first()).toHaveText("0");

  await addUser(page, member, group);
  await expect(main.getByRole("row").filter({ has: page.getByText(member, { exact: true }) }).getByRole("cell", { name: group, exact: true })).toBeVisible();
  await expect(groupRow.getByRole("cell").first()).toHaveText("1");
  await addUser(page, reader, "Default");

  // pat shares team with the reader, who is in pat's group.
  const ctx = await browser.newContext({ baseURL: origin, storageState: { cookies: [], origins: [] }, locale: "en-US", timezoneId: "Europe/Berlin" });
  try {
    const pat = await ctx.newPage();
    const login = await ctx.request.post("/api/session", { data: { username: shareOwner.name, password: shareOwner.password }, headers: { Origin: origin } });
    expect(login.ok(), await login.text()).toBe(true);
    const shared = await ctx.request.put(`/api/accounts/team/shares/${reader}`, { headers: { Origin: origin, "Content-Type": "application/json" } });
    expect(shared.status(), await shared.text()).toBe(204);
    await pat.goto("/?view=accounts&id=team");
    const shares = pat.getByRole("main").getByRole("region", { name: "Shared with" });
    await expect(shares.getByRole("button", { name: `Remove ${reader}` })).toBeVisible();

    // The admin moves the reader: the dialog says which shares end, the page how many did.
    const row = main.getByRole("row").filter({ has: page.getByText(reader, { exact: true }) });
    await row.getByRole("button", { name: `Actions for ${reader}` }).click();
    await page.getByRole("menuitem", { name: "Change group" }).click();
    const move = page.getByRole("dialog", { name: `Change the group of “${reader}”` });
    await expect(move).toContainText(`Shares, auditor grants and access by address between ${reader} and users of Default end.`);
    await move.getByLabel("New group").selectOption({ label: group });
    await move.getByRole("button", { name: "Change group" }).click();
    await expect(move).toHaveCount(0);
    await expect(main.getByRole("status")).toHaveText(`${reader} is now in ${group}. 1 share ended.`);
    await expect(row.getByRole("cell", { name: group, exact: true })).toBeVisible();
    await expect(groupRow.getByRole("cell").first()).toHaveText("2");

    // On pat's account page the share is gone.
    await pat.reload();
    await expect(pat.getByRole("main").getByRole("heading", { name: "team", level: 1 })).toBeVisible();
    await expect(shares.getByRole("button", { name: `Remove ${reader}` })).toHaveCount(0);
  } finally {
    await ctx.close();
  }

  // The filter shows the new group's users only.
  await main.getByLabel("Group", { exact: true }).selectOption({ label: group });
  await expect(main.getByRole("table", { name: "Users" }).getByRole("rowheader")).toHaveCount(2);
});

// The group's Encryption… dialog sends on Enter, in every engine (#132): its
// hidden submit button makes the result independent of what an engine does
// with Enter on a checkbox. The server's refusal is made here, so the group's
// settings never change.
test("Enter in the group's encryption dialog saves it", async ({ page, guards }) => {
  const sent: unknown[] = [];
  await page.route(/\/api\/groups\/\d+$/, async (route) => {
    if (route.request().method() !== "PATCH") return route.fallback();
    sent.push(route.request().postDataJSON());
    // allowHTTPError matches the exact path, which carries the group's id.
    guards.allowHTTPError(new URL(route.request().url()).pathname, 409);
    return route.fulfill({ status: 409, contentType: "application/json", body: JSON.stringify({ error: "the group is busy", code: "group_busy" }) });
  });
  await page.goto("/?view=users");
  const main = page.getByRole("main");
  const groups = main.getByRole("region", { name: "Groups" });
  await groups.getByRole("button", { name: `Actions for group ${secondGroup}` }).click();
  await page.getByRole("menuitem", { name: "Encryption…" }).click();
  const dialog = page.getByRole("dialog", { name: `Encryption of “${secondGroup}”` });
  const first = dialog.getByRole("checkbox", { name: "Encrypt new accounts" });
  await expect(first).toBeFocused();
  const was = await first.isChecked();
  await first.press("Space");
  await expect(first).toBeChecked({ checked: !was });
  await first.press("Enter");
  await expect(dialog.getByText("the group is busy")).toBeVisible();
  expect(sent).toEqual([{ encryptionDefault: !was }]);
  await dialog.getByRole("button", { name: "Cancel" }).click();
  await expect(dialog).toHaveCount(0);
});

// pklnx/archivum#247: "No offline copies" set with the keyboard alone and
// saved on the server; the groups table shows it, and the dialog again when
// opened later. The demo's group gets its setting back. Counter-proofs: send
// the setting as encryptionLocked: the column stays "Allowed"; leave the
// column out of the table: its header is not found.
test("a group rules out offline copies of its encrypted accounts, by keyboard", async ({ page, browserName }) => {
  let path = "";
  page.on("request", (r) => {
    if (r.method() === "PATCH") path = new URL(r.url()).pathname;
  });
  await page.goto("/?view=users");
  const table = page.getByRole("main").getByRole("table", { name: "Groups" });
  const row = table.getByRole("row").filter({ has: page.getByRole("rowheader", { name: secondGroup, exact: true }) });
  await expect(table.getByRole("columnheader", { name: "Offline copies of encrypted accounts" })).toBeVisible();
  const column = await table.getByRole("columnheader").allTextContents();
  // The row's first cell is its header, which is not a "cell".
  const cell = row.getByRole("cell").nth(column.indexOf("Offline copies of encrypted accounts") - 1);
  await expect(cell).toHaveText("Allowed");
  const menu = row.getByRole("button", { name: `Actions for group ${secondGroup}` });
  const dialog = page.getByRole("dialog", { name: `Encryption of “${secondGroup}”` });
  const box = dialog.getByRole("checkbox", { name: "No offline copies", exact: true });
  const { next } = await tabKeys(page, browserName);
  try {
    await menu.click();
    await page.getByRole("menuitem", { name: "Encryption…" }).click();
    await expect(dialog.getByRole("checkbox", { name: "Encrypt new accounts" })).toBeFocused();
    await page.keyboard.press(next);
    await expect(dialog.getByRole("checkbox", { name: "Do not allow switching encryption off" })).toBeFocused();
    await page.keyboard.press(next);
    await expect(box).toBeFocused();
    await expect(box).not.toBeChecked();
    await expect(dialog.getByText("Reading online stays possible.")).toBeVisible();
    await page.keyboard.press("Space");
    await expect(box).toBeChecked();
    await page.keyboard.press("Enter");
    await expect(dialog).toHaveCount(0);
    await expect(cell).toHaveText("Not allowed");
    await expect(menu).toBeFocused();

    await page.reload();
    await expect(cell).toHaveText("Not allowed");
    await menu.click();
    await page.getByRole("menuitem", { name: "Encryption…" }).click();
    await expect(box).toBeChecked();
  } finally {
    if (path !== "") expect((await page.request.patch(path, { data: { noOfflineCopies: false }, headers: { Origin: origin } })).status()).toBe(204);
  }
});

// pklnx/archivum#247: the third encryption column has a long heading. From
// 1280 px on, the headings wrap and every group's menu stays on screen; on a
// phone the dialog's three settings and its buttons fit without a sideways
// scroll. The groups are from an earlier day, so the table shows dates, which
// are wider than today's times. Counter-proofs: drop the .groups-table rules
// from layout.css: the table scrolls sideways at 1280 px in both languages;
// drop only the one for padding-inline-end: it does in German.
for (const lang of [
  { locale: "en-US", groups: "Groups", menu: `Actions for group ${secondGroup}`, item: "Encryption…", created: "Dec 28, 2025", box: "No offline copies", save: "Save" },
  { locale: "de-DE", groups: "Gruppen", menu: `Aktionen für Gruppe ${secondGroup}`, item: "Verschlüsselung…", created: "28.12.2025", box: "Keine Offline-Kopien", save: "Speichern" },
]) {
  test.describe(`the group encryption settings in ${lang.locale}`, () => {
    test.use({ locale: lang.locale });
    test("fit the table on a desktop and the dialog on a phone", async ({ page }) => {
      await groupsFromAnEarlierDay(page);
      await page.setViewportSize({ width: 1280, height: 800 });
      await page.goto("/?view=users");
      const table = page.getByRole("main").getByRole("table", { name: lang.groups });
      const menu = table.getByRole("button", { name: lang.menu });
      await expect(table.getByRole("row").filter({ has: page.getByRole("button", { name: lang.menu }) }).getByRole("cell", { name: lang.created, exact: true })).toBeVisible();
      await menu.scrollIntoViewIfNeeded();
      await expect(menu).toBeInViewport({ ratio: 1 });
      expect(await table.evaluate((t) => t.parentElement!.scrollWidth <= t.parentElement!.clientWidth), "the table fits its box").toBe(true);

      await page.setViewportSize({ width: 320, height: 780 });
      await menu.scrollIntoViewIfNeeded();
      await menu.click();
      await page.getByRole("menuitem", { name: lang.item }).click();
      const dialog = page.getByRole("dialog");
      await expect(dialog.getByRole("checkbox")).toHaveCount(3);
      const label = dialog.getByText(lang.box, { exact: true });
      await label.scrollIntoViewIfNeeded();
      await expect(label).toBeInViewport({ ratio: 1 });
      await expect(dialog.getByRole("button", { name: lang.save })).toBeInViewport({ ratio: 1 });
      expect(await dialog.evaluate((d) => [...d.querySelectorAll("*")].every((e) => e.scrollWidth <= e.clientWidth || getComputedStyle(e).overflowX === "visible" || e.clientWidth <= 1)), "nothing in the dialog scrolls sideways").toBe(true);
      expect(await sideScrolls(page), "the page scrolls sideways").toBe(false);
    });
  });
}

// pklnx/archivum#259: the groups and the users table can be wider than their
// box at any width, depending on the language and the data; the row menus
// stay on screen without scrolling sideways. Earlier dates, a long user name
// and a long group name make the tables wide at any time of day.
// Counter-proofs in layout.css: put the actions column's sticky rules back
// into `@media (max-width: 65.98rem)`: menus are cut off in German at 1056,
// 1100 and 1200 px in both tables, in English at 1056 and 1100 px in the
// users table; drop the menu cell's hover background: its colour differs from
// the hovered row's; drop its background: the cell is transparent.
const longName = "maximiliane.oberhausen-winterfeld";

/** Gives every user earlier dates, and kim a long name and a long group name. */
async function usersWithLongNames(page: Page) {
  await page.route(/\/api\/users$/, async (route) => {
    if (route.request().method() !== "GET") return route.fallback();
    const response = await route.fetch();
    const body = (await response.json()) as { users: { name: string; group: object }[] };
    const users = body.users.map((u) => ({
      ...u,
      createdAt: "2025-11-28T12:00:00Z",
      lastLoginAt: "2025-12-28T12:00:00Z",
      ...(u.name === "kim" && { name: longName, group: { ...u.group, name: "Hoffmann & Lindqvist Steuerberatungsgesellschaft mbH" } }),
    }));
    return route.fulfill({ response, json: { ...body, users } });
  });
}

/**
 * The row menus of a table one cannot reach without scrolling sideways: the
 * button leaves the table's box or the window, or something covers it. Rows
 * are scrolled to vertically only: scrollIntoViewIfNeeded on the button would
 * scroll the box sideways too and hide the fault.
 */
const menusOutOfReach = (table: Locator) =>
  table.evaluate((t) => {
    const box = t.parentElement!;
    const buttons = [...t.querySelectorAll("td.cds--table-column-menu button")];
    if (buttons.length < 2) return [`only ${buttons.length} row menus`];
    return buttons.flatMap((button) => {
      button.closest("tr")!.firstElementChild!.scrollIntoView({ block: "center", inline: "nearest" });
      box.scrollLeft = 0;
      const b = button.getBoundingClientRect();
      const c = box.getBoundingClientRect();
      const name = button.getAttribute("aria-labelledby") ? document.getElementById(button.getAttribute("aria-labelledby")!)?.textContent : button.textContent;
      const cut = Math.max(c.left - b.left, b.right - c.right, -b.left, b.right - document.documentElement.clientWidth);
      if (cut > 0.5) return [`${name}: cut off by ${Math.round(cut)} px`];
      if (b.top < 0 || b.bottom > window.innerHeight) return [`${name}: above or below the window`];
      const top = document.elementFromPoint((b.left + b.right) / 2, (b.top + b.bottom) / 2);
      return button.contains(top) ? [] : [`${name}: covered by ${top?.tagName}`];
    });
  });

/** The background of a row's menu cell, and the one its row shows next to it. */
const menuCellColours = (row: Locator) =>
  row.evaluate((tr) => {
    const painted = (el: Element | null) => {
      for (; el; el = el.parentElement) {
        const colour = getComputedStyle(el).backgroundColor;
        if (colour !== "transparent" && colour !== "rgba(0, 0, 0, 0)") return colour;
      }
      return "none";
    };
    const cell = tr.querySelector("td.cds--table-column-menu")!;
    return { cell: getComputedStyle(cell).backgroundColor, row: painted(cell.previousElementSibling) };
  });

for (const lang of [
  { locale: "en-US", users: "Users", groups: "Groups", created: "Dec 28, 2025", user: `Actions for ${longName}`, group: `Actions for group ${secondGroup}` },
  { locale: "de-DE", users: "Benutzer", groups: "Gruppen", created: "28.12.2025", user: `Aktionen für ${longName}`, group: `Aktionen für Gruppe ${secondGroup}` },
]) {
  test.describe(`the row menus of wide tables in ${lang.locale}`, () => {
    test.use({ locale: lang.locale });
    const wideTables = async (page: Page) => {
      await groupsFromAnEarlierDay(page);
      await usersWithLongNames(page);
      return [
        { name: "users", label: lang.users, menu: lang.user },
        { name: "groups", label: lang.groups, menu: lang.group },
      ].map(({ name, label, menu }) => {
        const table = page.getByRole("main").getByRole("table", { name: label, exact: true });
        const row = table.getByRole("row").filter({ has: page.getByRole("button", { name: menu, exact: true }) });
        return { name, table, row, button: row.getByRole("button", { name: menu, exact: true }) };
      });
    };

    test("stay on screen at every width", async ({ page }) => {
      const tables = await wideTables(page);
      const outOfReach: string[] = [];
      for (const width of [320, 672, 1055, 1056, 1100, 1200, 1239, 1280]) {
        await page.setViewportSize({ width, height: 800 });
        await page.goto("/?view=users");
        for (const t of tables) await expect(t.button).toBeVisible();
        // From 672 px on the groups table has its Created column.
        if (width >= 672) await expect(tables[1]!.row.getByRole("cell", { name: lang.created, exact: true })).toBeVisible();
        for (const t of tables) outOfReach.push(...(await menusOutOfReach(t.table)).map((m) => `${width} px, ${t.name}: ${m}`));
      }
      expect(outOfReach).toEqual([]);
    });

    // At 1100 px both tables are wider than their box in German, and the users table in English.
    test("look like their row and open by keyboard, in both themes", async ({ page }) => {
      const tables = await wideTables(page);
      await page.setViewportSize({ width: 1100, height: 800 });
      for (const [colorScheme, theme] of [
        ["light", /(^|\s)cds--white(\s|$)/],
        ["dark", /(^|\s)cds--g100(\s|$)/],
      ] as const) {
        await page.emulateMedia({ colorScheme });
        await page.goto("/?view=users");
        await expect(page.locator("html")).toHaveClass(theme);
        for (const t of tables) {
          const where = `${t.name}, ${colorScheme}`;
          const likeRow = async () => {
            const c = await menuCellColours(t.row);
            return c.cell === c.row;
          };
          await expect(t.button).toBeVisible();

          // The menu cell hides what scrolls under it and looks like its row, also hovered.
          await page.mouse.move(0, 0);
          await expect.poll(async () => (await menuCellColours(t.row)).cell, `${where}: the menu cell is opaque`).toMatch(/^rgb\(/);
          await expect.poll(likeRow, `${where}: the menu cell has the row's colour`).toBe(true);
          const rest = await menuCellColours(t.row);
          await t.row.getByRole("rowheader").hover();
          await expect.poll(async () => (await menuCellColours(t.row)).row, `${where}: the row changes its colour under the pointer`).not.toBe(rest.row);
          await expect.poll(likeRow, `${where}: the menu cell has the hovered row's colour`).toBe(true);

          // Scrolled to the end, the last data column ends where the menu column starts.
          const covered = await t.table.evaluate((table) => {
            const box = table.parentElement!;
            box.scrollLeft = box.scrollWidth;
            const menu = table.querySelector("td.cds--table-column-menu")!;
            const by = menu.previousElementSibling!.getBoundingClientRect().right - menu.getBoundingClientRect().left;
            box.scrollLeft = 0;
            return by;
          });
          expect(Math.abs(covered), `${where}: the menu column covers the last one by ${covered} px`).toBeLessThanOrEqual(0.5);

          // By keyboard: the focused button is in the box, which did not have to scroll, and Enter opens its menu.
          await t.button.focus();
          await expect(t.button).toBeFocused();
          const inside = await t.button.evaluate((b) => {
            const r = b.getBoundingClientRect();
            const box = b.closest("table")!.parentElement!;
            const c = box.getBoundingClientRect();
            return box.scrollLeft === 0 && r.left >= c.left - 0.5 && r.right <= c.right + 0.5;
          });
          expect(inside, `${where}: the focused button lies inside the box`).toBe(true);
          await page.keyboard.press("Enter");
          await expect(page.getByRole("menuitem").first()).toBeInViewport({ ratio: 1 });
          await page.keyboard.press("Escape");
          await expect(page.getByRole("menuitem")).toHaveCount(0);
        }
      }
    });
  });
}

// pklnx/archivum#118: with one group the Users page shows no groups, but an
// Encryption section opens the group's dialog without naming the group. The
// server's refusal is made here, so the demo's group never changes.
// Counter-proof: do not render the one-group section: the region is not found.
test("a one-group instance reaches the encryption dialog", async ({ page, guards }) => {
  await onlyFirstGroup(page);
  const sent: unknown[] = [];
  await page.route(/\/api\/groups\/\d+$/, async (route) => {
    if (route.request().method() !== "PATCH") return route.fallback();
    sent.push(route.request().postDataJSON());
    guards.allowHTTPError(new URL(route.request().url()).pathname, 409);
    return route.fulfill({ status: 409, contentType: "application/json", body: JSON.stringify({ error: "the group is busy", code: "group_busy" }) });
  });
  await page.goto("/?view=users");
  const main = page.getByRole("main");
  await expect(main.getByRole("heading", { name: "Users", level: 1 })).toBeVisible();
  const section = main.getByRole("region", { name: "Encryption" });
  await expect(section).toBeVisible();
  await expect(main.getByRole("region", { name: "Groups" })).toHaveCount(0);
  await expect(main.getByRole("columnheader", { name: "Group" })).toHaveCount(0);
  await expect(section.locator(".app-summary__tile")).toHaveCount(3);
  await expect(section.getByText("New accounts", { exact: true })).toBeVisible();
  await expect(section.getByText("Switching encryption off", { exact: true })).toBeVisible();
  await expect(section.getByText("Offline copies of encrypted accounts", { exact: true })).toBeVisible();

  const button = section.getByRole("button", { name: "Encryption…" });
  await button.click();
  const dialog = page.getByRole("dialog", { name: "Encryption settings" });
  await expect(dialog).toBeVisible();
  await expect(dialog).not.toContainText(/group/i);
  const first = dialog.getByRole("checkbox", { name: "Encrypt new accounts" });
  await expect(first).toBeFocused();
  const was = await first.isChecked();
  await first.press("Space");
  await expect(first).toBeChecked({ checked: !was });
  await first.press("Enter");
  await expect(dialog.getByText("the group is busy")).toBeVisible();
  expect(sent).toEqual([{ encryptionDefault: !was }]);
  await dialog.getByRole("button", { name: "Cancel" }).click();
  await expect(dialog).toHaveCount(0);
  await expect(button).toBeFocused();
});

// pklnx/archivum#118: pat's page lists pat's accounts from the real
// GET /api/users/pat/accounts; the switch itself is answered here, so the
// demo's account stays as other specs expect.
// Counter-proof: send no owner: the recorded URL differs.
test("an admin switches on encryption for another user's account", async ({ page }) => {
  const sent: { url: string; body: unknown }[] = [];
  let lists = 0;
  await page.route(/\/api\/accounts\/[^/]+\/encryption(\?.*)?$/, async (route) => {
    if (route.request().method() !== "PUT") return route.fallback();
    const url = new URL(route.request().url());
    sent.push({ url: url.pathname + url.search, body: route.request().postDataJSON() });
    return route.fulfill({ status: 200, contentType: "application/json", body: JSON.stringify({ encryption: "enabling", changed: true, separation: false }) });
  });
  page.on("request", (r) => {
    if (r.method() === "GET" && new URL(r.url()).pathname === "/api/users/pat/accounts") lists++;
  });
  await page.goto("/?view=users&id=pat");
  const main = page.getByRole("main");
  await expect(main.getByRole("heading", { name: "pat", level: 1 })).toBeVisible();
  const section = main.getByRole("region", { name: "Accounts" });
  const team = section.getByRole("row").filter({ has: page.getByRole("rowheader", { name: "team" }) });
  await expect(team.getByText("Off", { exact: true })).toBeVisible();
  await expect.poll(() => lists).toBe(1);
  await team.getByRole("button", { name: "Switch on… team" }).click();
  const dialog = page.getByRole("dialog", { name: "Switch on encryption for “team” of “pat”?" });
  await dialog.getByRole("button", { name: "Switch on", exact: true }).click();
  await expect(dialog).toHaveCount(0);
  expect(sent).toEqual([{ url: "/api/accounts/team/encryption?owner=pat", body: { on: true } }]);
  await expect.poll(() => lists).toBe(2);
  await expect(section.getByRole("heading", { name: "Accounts" })).toBeFocused();
});
