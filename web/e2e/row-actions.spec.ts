import type { Locator, Page } from "@playwright/test";
import { expect, test } from "./fixtures";
import { menuCellColours, menusOutOfReach, sideScrolls } from "./layout";

// pklnx/archivum#272: the tables with an actions column besides the users,
// groups and accounts tables (users.spec.ts) can be wider than their box too;
// their buttons stay on screen without scrolling sideways, and the Storage
// page's row menus show without hovering. The lists' answers get long names
// and earlier dates, so the tables are wide at any time of day; "Last used" is
// relative to now, so those times lie 340 days before the run.
// Counter-proofs: take app-row-actions off one container: "in reach" fails for
// its table (journal addresses and passkeys in German only; the account page's
// SMTP secrets fit without it). In layout.css: put the actions column's sticky
// rules into `@media (max-width: 65.98rem)`: "in reach" fails for the SMTP
// table in German at 1056 and 1100 px; drop the last cell's hover background,
// or its background: "look like their row" fails; drop the narrow button
// cell's padding: "fits beside" fails; drop the rule of device-copy-button:
// "fits beside" fails for the devices table; drop the wrap rule of
// address-access__table: "in reach" fails for it; drop only its part from
// 42rem on: "a short name" fails in English. Give device-note
// `white-space: nowrap`, or api-key-list__text `flex: none`: "the note of a
// requested deletion" fails. Drop overflowMenuOnHover on the
// Storage page: the opacity check fails.
const user = "maximiliane.oberhausen-winterfeld";
/** A user name with no place to break. */
const unbreakable = "maximilianeoberhausenwinterfeld";
const account = "steuerberatung-hoffmann-lindqvist-journal";
const group = { id: 2, name: "Hoffmann & Lindqvist Steuerberatungsgesellschaft mbH" };
const device = "MacBook Pro von Maximiliane Oberhausen-Winterfeld";
const created = "2025-11-28T12:00:00Z";
const day = 24 * 60 * 60 * 1000;

/** Two rows with an action in every table, with long names; `reader` is the user in Access by address. */
async function longLists(page: Page, reader = unbreakable) {
  const used = new Date(Date.now() - 340 * day).toISOString();
  const expires = new Date(Date.now() + 340 * day).toISOString();
  const credential = (id: number, kind: "login" | "journal", state: "active" | "expiring") => ({
    ...{ id, kind, state, hint: "WxYz", createdAt: created, expiresAt: state === "active" ? null : expires, lastUsedAt: used, revokedAt: null },
    ...{ account, username: "smtp-1234", owner: user, accountRemoved: id === 2 },
  });
  const credentials = [credential(1, "login", "active"), credential(2, "login", "expiring"), credential(3, "journal", "active"), credential(4, "journal", "expiring")];
  const rule = (id: number, folder: string) => ({
    ...{ id, accountId: 1, account, accountKind: "imap", accountRemoved: false, owner: user, group, folder, years: 10 },
    ...{ timeZone: "America/Argentina/Buenos_Aires", createdAt: created, createdBy: user },
    note: "§147 AO: Buchungsbelege und Jahresabschlussunterlagen der Steuerberatungsgesellschaft",
  });
  const hold = (id: number, name: string) => ({
    ...{ id, name, reason: "Prüfung", user: "", accountId: 1, account: "private", accountOwner: user, group: null, coveredGroup: group },
    ...{ filter: null, since: null, until: null, matchedAt: null, matched: null, createdAt: created, createdBy: user },
    ...{ releasedAt: null, releasedBy: "", releaseNote: "" },
  });
  const key = { hint: "WxYz", scopes: ["search", "read"], createdAt: created, expiresAt: expires, lastUsedAt: used, revokedAt: null, state: "active" };
  const signedIn = { client: "archivum-mac", scopes: ["read"], createdAt: created, lastUsedAt: used, lastFeedAt: used, expiresAt: expires, revokedAt: null, state: "active" };
  const twice = (row: object) => [1, 2].map((id) => ({ id, ...row }));

  /** Changes what the demo answers to a GET of the path. */
  const change = <T>(path: RegExp, edit: (body: T) => unknown) =>
    page.route(path, async (route) => {
      if (route.request().method() !== "GET") return route.fallback();
      const response = await route.fetch();
      return route.fulfill({ response, json: edit((await response.json()) as T) });
    });
  await change<object>(/\/api\/retention\/rules$/, (body) => ({ ...body, rules: [rule(901, "INBOX/Steuerberatung/Jahresabschluss 2025"), rule(902, "")] }));
  await change<object>(/\/api\/legal-holds$/, (body) => ({ ...body, holds: [hold(901, "Umsatzsteuer-Sonderprüfung 2025 Hoffmann & Lindqvist"), hold(902, "Audit")] }));
  await change<object>(/\/api\/admin\/smtp-credentials$/, (body) => ({ ...body, credentials }));
  await change<object>(/\/api\/accounts\/journal\/smtp-credentials$/, (body) => ({ ...body, credentials }));
  await change<object>(/\/api\/profile\/api-keys$/, (body) => ({ ...body, keys: twice({ ...key, name: "Datensicherung Steuerberatung Hoffmann" }) }));
  await change<object>(/\/api\/profile\/devices$/, (body) => {
    const [active, second] = twice({ ...signedIn, name: device, copyLocked: false, copyDeletionRequested: false });
    // The wider button, Delete offline copy, and the note of a requested deletion (pklnx/archivum#283).
    const revoked = { ...second, state: "revoked", revokedAt: used };
    return { ...body, devices: [active, { ...revoked, copyLocked: true }, { ...revoked, id: 3, copyDeletionRequested: true }] };
  });
  await change<object>(/\/api\/users\/pat\/devices$/, (body) => ({
    ...body,
    devices: twice({ ...signedIn, name: device, state: "revoked", revokedAt: used, copyLocked: true, copyDeletionRequested: true }),
  }));
  await change<object>(/\/api\/profile\/passkeys$/, (body) => ({ ...body, passkeys: twice({ name: device, createdAt: created, lastUsedAt: used }) }));
  await change<{ accounts: object[] }>(/\/api\/users\/pat\/accounts$/, (body) => ({ ...body, accounts: [...body.accounts, { ...body.accounts[0], name: "private" }] }));
  await change<{ accounts: { name: string }[] }>(/\/api\/accounts$/, (body) => ({
    ...body,
    accounts: body.accounts.map((a) =>
      a.name === "journal"
        ? { ...a, addressAccess: twice({ user: reader, address: `${user}@steuerberatung-hoffmann-lindqvist.example`, from: "2025-11-28", until: "2027-11-28", shared: true, source: "admin" }) }
        : a,
    ),
  }));
}

type Table = { path: string; tab?: string; label: string };

/** Opens the table's page and returns the table, loaded and in its fonts. */
async function open(page: Page, { path, tab, label }: Table) {
  await page.goto(path);
  const main = page.getByRole("main");
  if (tab) await main.getByRole("tab", { name: tab, exact: true }).click();
  const table = main.getByRole("table", { name: label, exact: true });
  await expect(table.locator("tbody td:last-child button").first()).toBeVisible();
  await page.evaluate(() => document.fonts.ready.then(() => true));
  return table;
}

const languages: { locale: string; note: string; tables: Record<"rules" | "holds" | "smtp" | "ownSmtp" | "journal" | "keys" | "devices" | "passkeys" | "accounts" | "address" | "storage", Table> }[] = [
  {
    locale: "en-US",
    note: "Deletion of offline copy requested",
    tables: {
      rules: { path: "/?view=retention", label: "Rules" },
      holds: { path: "/?view=retention&tab=holds", label: "Legal holds" },
      smtp: { path: "/?view=users", label: "SMTP secrets and journal addresses" },
      ownSmtp: { path: "/?view=accounts&id=journal", label: "SMTP secrets" },
      journal: { path: "/?view=accounts&id=journal", label: "Exchange Online journal addresses" },
      keys: { path: "/?view=profile", tab: "API keys", label: "API keys" },
      devices: { path: "/?view=profile", tab: "Devices", label: "Devices" },
      passkeys: { path: "/?view=profile", tab: "Sign-in & security", label: "Passkeys" },
      accounts: { path: "/?view=users&id=pat", label: "Accounts" },
      address: { path: "/?view=accounts&id=journal", label: "Access by address" },
      storage: { path: "/?view=storage", label: "Customer groups" },
    },
  },
  {
    locale: "de-DE",
    note: "Löschen der Offline-Kopie angefordert",
    tables: {
      rules: { path: "/?view=retention", label: "Regeln" },
      holds: { path: "/?view=retention&tab=holds", label: "Legal Holds" },
      smtp: { path: "/?view=users", label: "SMTP-Secrets und Journal-Adressen" },
      ownSmtp: { path: "/?view=accounts&id=journal", label: "SMTP-Secrets" },
      journal: { path: "/?view=accounts&id=journal", label: "Journal-Adressen für Exchange Online" },
      keys: { path: "/?view=profile", tab: "API-Schlüssel", label: "API-Schlüssel" },
      devices: { path: "/?view=profile", tab: "Geräte", label: "Geräte" },
      passkeys: { path: "/?view=profile", tab: "Anmeldung & Sicherheit", label: "Passkeys" },
      accounts: { path: "/?view=users&id=pat", label: "Konten" },
      address: { path: "/?view=accounts&id=journal", label: "Zugriff über Adressen" },
      storage: { path: "/?view=storage", label: "Kundengruppen" },
    },
  },
];

/** The table's scrolling box is wider inside than outside. */
const overflows = (table: Locator) => table.evaluate((t) => t.parentElement!.scrollWidth > t.parentElement!.clientWidth);

for (const { locale, note, tables } of languages) {
  test.describe(`the row actions in ${locale}`, () => {
    test.use({ locale });

    for (const [name, target] of Object.entries(tables)) {
      if (name === "storage") continue;
      test(`${name}: in reach at every width`, async ({ page }) => {
        await longLists(page);
        const outOfReach: string[] = [];
        for (const width of [320, 375, 672, 800, 1055, 1056, 1100, 1280]) {
          await page.setViewportSize({ width, height: 800 });
          const table = await open(page, target);
          outOfReach.push(...(await menusOutOfReach(table)).map((m) => `${width} px: ${m}`));
        }
        expect(outOfReach).toEqual([]);
      });
    }

    // A menu and a button; at 672 px both tables are wider than their box.
    for (const name of ["rules", "smtp"] as const) {
      test(`${name}: look like their row and open by keyboard, in both themes`, async ({ page }) => {
        await longLists(page);
        await page.setViewportSize({ width: 672, height: 800 });
        for (const [colorScheme, theme] of [
          ["light", /(^|\s)cds--white(\s|$)/],
          ["dark", /(^|\s)cds--g100(\s|$)/],
        ] as const) {
          await page.emulateMedia({ colorScheme });
          const table = await open(page, tables[name]);
          await expect(page.locator("html")).toHaveClass(theme);
          expect(await overflows(table), "the table is wider than its box").toBe(true);
          const row = table.locator("tbody tr").first();
          const button = row.locator("td:last-child").getByRole("button");
          const likeRow = async () => {
            const c = await menuCellColours(row);
            return c.cell === c.row;
          };

          // The cell hides what scrolls under it and looks like its row, also hovered.
          await page.mouse.move(0, 0);
          await expect.poll(async () => (await menuCellColours(row)).cell, `${colorScheme}: the cell is opaque`).toMatch(/^rgb\(/);
          await expect.poll(likeRow, `${colorScheme}: the cell has the row's colour`).toBe(true);
          const rest = await menuCellColours(row);
          await row.getByRole("rowheader").hover();
          await expect.poll(async () => (await menuCellColours(row)).row, `${colorScheme}: the row changes its colour under the pointer`).not.toBe(rest.row);
          await expect.poll(likeRow, `${colorScheme}: the cell has the hovered row's colour`).toBe(true);

          // Scrolled to the end, the last data column ends where the actions column starts.
          const covered = await row.evaluate((tr) => {
            const box = tr.closest("table")!.parentElement!;
            box.scrollLeft = box.scrollWidth;
            const cell = tr.lastElementChild!;
            const by = cell.previousElementSibling!.getBoundingClientRect().right - cell.getBoundingClientRect().left;
            box.scrollLeft = 0;
            return by;
          });
          expect(Math.abs(covered), `${colorScheme}: the actions column covers the last one by ${covered} px`).toBeLessThanOrEqual(0.5);

          // By keyboard: the focused button is in the box, which did not have to scroll, and Enter opens its menu or dialog.
          await button.focus();
          await expect(button).toBeFocused();
          const inside = await button.evaluate((b) => {
            const box = b.closest("table")!.parentElement!;
            const r = b.getBoundingClientRect();
            const c = box.getBoundingClientRect();
            return box.scrollLeft === 0 && r.left >= c.left - 0.5 && r.right <= c.right + 0.5;
          });
          expect(inside, `${colorScheme}: the focused button lies inside the box`).toBe(true);
          await page.keyboard.press("Enter");
          const opened = name === "rules" ? page.getByRole("menuitem") : page.getByRole("dialog");
          await expect(opened.first()).toBeInViewport({ ratio: 1 });
          await page.keyboard.press("Escape");
          await expect(opened).toHaveCount(0);
        }
      });
    }

    for (const [name, title] of [
      ["smtp", "SMTP"],
      ["devices", "devices"],
    ] as const) {
      test(`the first column of the ${title} table fits beside the actions at 320 px`, async ({ page }) => {
        await longLists(page);
        await page.setViewportSize({ width: 320, height: 800 });
        const table = await open(page, tables[name]);
        expect(await overflows(table), "the table is wider than its box").toBe(true);
        const covered = await table.locator("tbody tr").first().evaluate((tr) => tr.firstElementChild!.getBoundingClientRect().right - tr.lastElementChild!.getBoundingClientRect().left);
        expect(covered, "the actions column covers the first one").toBeLessThanOrEqual(0.5);
      });
    }

    test("the note of a requested deletion fits at 320 px", async ({ page }) => {
      await longLists(page);
      await page.setViewportSize({ width: 320, height: 800 });
      const table = await open(page, tables.devices);
      const inTable = table.getByText(note, { exact: true });
      await expect(inTable).toHaveCount(1);
      const { outside, covered, wider } = await inTable.evaluate((el) => {
        const range = document.createRange();
        range.selectNodeContents(el);
        const text = range.getBoundingClientRect();
        const cell = el.closest("td")!.getBoundingClientRect();
        const row = el.closest("tr")!;
        const box = el.closest("table")!.parentElement!.getBoundingClientRect();
        const actions = row.lastElementChild!.getBoundingClientRect();
        return {
          outside: Math.max(cell.left - text.left, text.right - cell.right),
          covered: row.firstElementChild!.getBoundingClientRect().right - actions.left,
          // What scrolls is seen between the box's start and the actions column.
          wider: text.width - (actions.left - box.left),
        };
      });
      expect(outside, "the note leaves its cell").toBeLessThanOrEqual(0.5);
      expect(covered, "the actions column covers the device's name").toBeLessThanOrEqual(0.5);
      expect(wider, "the note is wider than what shows beside the actions").toBeLessThanOrEqual(0.5);

      // The admin's list. The app shows the note without a button; with both, the least room is left.
      await page.goto("/?view=users&id=pat");
      const item = page.getByRole("main").getByRole("listitem").filter({ hasText: note }).first();
      await expect(item).toBeVisible();
      await page.evaluate(() => document.fonts.ready.then(() => true));
      const apart = await item.evaluate((li) => {
        const button = li.querySelector("button")!.getBoundingClientRect();
        const box = li.getBoundingClientRect();
        const texts = [...li.querySelectorAll(".api-key-list__text > *")].map((el) => {
          const range = document.createRange();
          range.selectNodeContents(el);
          return range.getBoundingClientRect();
        });
        return { lines: texts.length, gap: button.left - Math.max(...texts.map((r) => r.right)), end: box.right - button.right };
      });
      expect(apart.lines).toBe(3);
      expect(apart.gap, "the device's texts reach under its button").toBeGreaterThanOrEqual(0);
      expect(apart.end, "the button leaves the item").toBeGreaterThanOrEqual(0);
      expect(await sideScrolls(page), "the page scrolls sideways").toBe(false);
    });

    test("a short name in Access by address stays on one line", async ({ page }) => {
      await longLists(page, "demo");
      const lines: string[] = [];
      for (const width of [672, 800]) {
        await page.setViewportSize({ width, height: 800 });
        const table = await open(page, tables.address);
        lines.push(
          ...(await table.locator("tbody tr").evaluateAll((rows) =>
            rows.map((tr) => {
              const range = document.createRange();
              range.selectNodeContents(tr.querySelector("th .address-access__lines > span")!);
              return `${range.toString()}: ${new Set([...range.getClientRects()].map((r) => Math.round(r.top))).size}`;
            }),
          )).map((l) => `${width} px, ${l}`),
        );
      }
      expect(lines, "lines per name").toEqual(["672 px, demo: 1", "672 px, demo: 1", "800 px, demo: 1", "800 px, demo: 1"]);
    });

    test("the row menus on the Storage page show without hovering", async ({ page }) => {
      const table = await open(page, tables.storage);
      await page.mouse.move(0, 0);
      await expect(table.locator(":focus")).toHaveCount(0);
      const icons = table.locator("tbody td:last-child button svg");
      await expect(icons).toHaveCount(2);
      // What shows of an icon: its opacity times that of everything around it.
      const opacity = () =>
        icons.evaluateAll((all) =>
          all.map((icon) => {
            let shown = 1;
            for (let el: Element | null = icon; el; el = el.parentElement) shown *= Number(getComputedStyle(el).opacity);
            return shown;
          }),
        );
      await expect.poll(opacity).toEqual([1, 1]);
    });
  });
}
