// Auditor access (#393 part 3) against the demo server: an owner grants
// access on the Auditor access page, and a fresh auditor with two grants
// goes through the first sign-in (own password, 2FA, the choice of a case)
// without a single refused request: until all three are done the server
// refuses everything else and records each refusal as auditor.denied
// (#441, coordinator note), so the UI must send nothing else.
import { devices, type APIRequestContext, type Browser, type BrowserContextOptions, type Page } from "@playwright/test";
import { origin, shareOwner, timeStep, totp, unique } from "./demo";
import { expect, test } from "./fixtures";
import { openByKeyboard } from "./focusMoves";
import { installStandIn, setView } from "./visualViewport";

const headers = { Origin: origin };
const context = { baseURL: origin, storageState: { cookies: [], origins: [] }, locale: "en-US", timezoneId: "Europe/Berlin" };

/** The admin's API (the suite's stored session): a new auditor login in the owner's group, with its generated password. */
async function newAuditor(admin: APIRequestContext): Promise<{ name: string; password: string }> {
  const groups = (await (await admin.get("/api/groups")).json()) as { groups: { id: number; name: string }[] };
  const group = groups.groups.find((g) => g.name === "Default")!;
  const res = await admin.post("/api/users", { data: { name: unique("stb"), auditor: true, group: group.id }, headers });
  expect(res.status(), await res.text()).toBe(201);
  return (await res.json()) as { name: string; password: string };
}

/** pat's API: pat owns team and has no 2FA. */
async function asOwner(browser: Browser): Promise<APIRequestContext> {
  const ctx = await browser.newContext(context);
  const res = await ctx.request.post("/api/session", { data: { username: shareOwner.name, password: shareOwner.password }, headers });
  expect(res.ok(), await res.text()).toBe(true);
  return ctx.request;
}

async function grant(owner: APIRequestContext, auditor: string, label: string) {
  const endsAt = new Date(Date.now() + 7 * 86_400_000).toISOString();
  const res = await owner.post("/api/auditor-grants", {
    data: { auditor, label, accounts: [{ name: "team", folders: null }], endsAt, currentPassword: shareOwner.password, code: "" },
    headers,
  });
  expect(res.status(), await res.text()).toBe(201);
}

/** The auditor's own entries, as the admin reads them. */
async function entriesOf(admin: APIRequestContext, user: string): Promise<{ action: string; details: Record<string, unknown> }[]> {
  const res = await admin.get(`/api/audit?user=${encodeURIComponent(user)}&since=2000-01-01T00:00:00Z`);
  expect(res.ok(), await res.text()).toBe(true);
  return ((await res.json()) as { entries: { action: string; details: Record<string, unknown> }[] }).entries;
}

test("a fresh auditor with two grants sets up the login and chooses a case without one refused request", async ({ page, browser }) => {
  const admin = page.context().request;
  const auditor = await newAuditor(admin);
  const owner = await asOwner(browser);
  await grant(owner, auditor.name, "Betriebsprüfung 2021–2023");
  await grant(owner, auditor.name, "Umsatzsteuer 2024");

  const ctx = await browser.newContext(context);
  const a = await ctx.newPage();
  // The fixture's guards watch the test's own context only; the auditor's
  // context records every refused answer here (the login page's 401 for
  // GET /api/session is by design).
  const refused: string[] = [];
  a.on("response", (r) => {
    if (r.url().includes("/api/") && r.status() >= 400 && !(r.url().endsWith("/api/session") && r.status() === 401)) refused.push(`${r.status()} ${r.url()}`);
  });
  try {
    await a.goto("/");
    await a.getByLabel("User name").fill(auditor.name);
    await a.getByLabel("Password", { exact: true }).fill(auditor.password);
    await a.getByRole("button", { name: "Log in" }).click();

    // The own password.
    await expect(a.getByRole("heading", { name: "Choose your own password" })).toBeVisible();
    await a.getByLabel("Current password", { exact: true }).fill(auditor.password);
    await a.getByLabel("New password", { exact: true }).fill("a-new-auditor-password-1");
    await a.getByLabel("Repeat new password", { exact: true }).fill("a-new-auditor-password-1");
    await a.getByRole("button", { name: "Change password" }).click();

    // The mandatory 2FA: the secret from the page, a code of the current step.
    await a.getByRole("button", { name: "Set up authenticator app" }).click();
    const secret = (await a.locator(".two-factor__key code").textContent())!.trim();
    await a.getByLabel("Authentication code").fill(totp(secret, timeStep()));
    await a.getByRole("button", { name: "Enable two-factor authentication" }).click();
    await a.getByRole("button", { name: "I have saved the codes" }).click();

    // Two grants: the auditor picks one.
    await expect(a.getByRole("heading", { name: "Choose an audit case" })).toBeVisible();
    await a.getByText("Umsatzsteuer 2024 (pat)").click();
    await a.getByRole("button", { name: "Open" }).click();
    await expect(a.getByText(/Read-only access to “Umsatzsteuer 2024” of pat/)).toBeVisible();
    // The case's mail: team, as pat/team.
    await expect(a.getByRole("treeitem", { name: "team · pat" })).toBeVisible();
    await expect(a.getByRole("list", { name: "Messages" }).getByRole("button").first()).toBeVisible();
    const nav = a.getByRole("navigation", { name: "Main navigation" });
    await expect(nav.getByRole("link")).toHaveText(["All mail", "Log", "Profile"]);
  } finally {
    await ctx.close();
  }

  const entries = await entriesOf(admin, auditor.name);
  // The setup reached the server (the choice is recorded), and nothing was refused.
  expect(entries.map((e) => e.action)).toContain("auditor.select");
  expect(entries.filter((e) => e.action === "auditor.denied")).toEqual([]);
  expect(refused).toEqual([]);
});

/** pat's page, logged in through the API. */
async function ownerPage(browser: Browser): Promise<Page> {
  const ctx = await browser.newContext(context);
  const page = await ctx.newPage();
  const res = await page.request.post("/api/session", { data: { username: shareOwner.name, password: shareOwner.password }, headers });
  expect(res.ok(), await res.text()).toBe(true);
  return page;
}

test("the owner grants access on the Auditor access page, is told about a name outside the group, and revokes", async ({ page, browser }) => {
  const auditor = await newAuditor(page.context().request);
  const p = await ownerPage(browser);
  // The uniform answer for a name that is no auditor of pat's group (kim is in another group).
  const notFound = p.waitForResponse((r) => r.url().endsWith("/api/auditor-grants") && r.request().method() === "POST");
  try {
    await p.goto("/");
    await p.getByRole("navigation", { name: "Main navigation" }).getByRole("link", { name: "Auditor access" }).click();
    const main = p.getByRole("main");
    await expect(main.getByRole("heading", { name: "Auditor access", level: 1 })).toBeVisible();
    await main.getByRole("button", { name: "Grant access" }).click();
    const dialog = p.getByRole("dialog");
    await dialog.getByLabel("Auditor's login name").fill("kim");
    await dialog.getByLabel("Case", { exact: true }).fill("Jahresabschluss 2025");
    await dialog.getByText("team", { exact: true }).click();
    await dialog.getByLabel("Current password", { exact: true }).fill(shareOwner.password);
    await dialog.getByRole("button", { name: "Grant access" }).click();
    expect((await notFound).status()).toBe(404);
    await expect(dialog.getByText("There is no auditor with this name in your customer group.")).toBeVisible();

    await dialog.getByLabel("Auditor's login name").fill(auditor.name);
    await dialog.getByLabel("Current password", { exact: true }).fill(shareOwner.password);
    await dialog.getByRole("button", { name: "Grant access" }).click();
    await expect(dialog).toBeHidden();
    await expect(main.getByText(`${auditor.name} can now read “Jahresabschluss 2025”.`)).toBeVisible();
    const row = main.getByRole("row").filter({ hasText: "Jahresabschluss 2025" });
    await expect(row.getByText("Active")).toBeVisible();
    await expect(row.getByText("No access yet")).toBeVisible();

    await row.getByRole("button", { name: "Actions for Jahresabschluss 2025" }).click();
    await p.getByRole("menuitem", { name: "Revoke" }).click();
    await p.getByRole("dialog").getByRole("button", { name: "Revoke" }).click();
    await expect(main.getByText("“Jahresabschluss 2025” is revoked.")).toBeVisible();
    await expect(row.getByText("Ended")).toBeVisible();
    await expect(row.getByText("Revoked by you.")).toBeVisible();
  } finally {
    await p.context().close();
  }
});

// VoiceOver in Safari read a calendar's year instead of the auditor field
// unless the dialog and then the field take the focus after Carbon's date
// pickers have rebuilt their calendars, still in the task of the key press
// (pklnx/archivum#254).
test("Grant access by keyboard focuses the dialog, then the auditor field, after the calendars were rebuilt", async ({ browser }) => {
  const p = await ownerPage(browser);
  try {
    await p.goto("/?view=auditors");
    const { moves, calendars, open } = await openByKeyboard(p.getByRole("main").getByRole("button", { name: "Grant access" }));
    expect(calendars).toBe(2);
    expect(moves.slice(-2)).toEqual([
      { target: "dialog", calendars: 2 },
      { target: "Auditor's login name", calendars: 2 },
    ]);
    expect(open).toBe(0);
    await expect(p.getByRole("dialog").getByLabel("Auditor's login name")).toBeFocused();
    await expect(p.locator(".flatpickr-calendar.open")).toHaveCount(0);
  } finally {
    await p.context().close();
  }
});

// Enter in a field of the grant dialog does what its button does (#132): it
// shows what is missing, and with everything filled in sends the request.
// The name "kim" is in another group, so the server refuses and nothing is
// created.
test("Enter in the grant dialog shows what is missing, then sends", async ({ browser }) => {
  const p = await ownerPage(browser);
  try {
    let posts = 0;
    p.on("request", (r) => {
      if (r.url().endsWith("/api/auditor-grants") && r.method() === "POST") posts++;
    });
    await p.goto("/?view=auditors");
    const main = p.getByRole("main");
    await main.getByRole("button", { name: "Grant access" }).click();
    const dialog = p.getByRole("dialog");
    const name = dialog.getByLabel("Auditor's login name");
    await expect(name).toBeFocused();
    await name.press("Enter");
    await expect(dialog.getByText("Enter the auditor's login name.")).toBeVisible();
    await expect(name).toBeFocused();
    expect(posts).toBe(0);

    await name.fill("kim");
    const label = dialog.getByLabel("Case", { exact: true });
    await label.fill("Jahresabschluss 2025");
    await dialog.getByText("team", { exact: true }).click();
    await dialog.getByLabel("Current password", { exact: true }).fill(shareOwner.password);
    await label.press("Enter");
    await expect(dialog.getByText("There is no auditor with this name in your customer group.")).toBeVisible();
    expect(posts).toBe(1);
    await dialog.getByRole("button", { name: "Cancel" }).click();
    await expect(dialog).toHaveCount(0);
  } finally {
    await p.context().close();
  }
});

// A Messages to day without a Messages from day would give access to all
// older mail: the grant dialog keeps the day, refuses the submit with a hint
// under Messages from, focuses that field with its calendar closed so the
// hint stays in view, and sends nothing (pklnx/archivum#213). With a from day
// the request goes out; kim is in another group, so the server refuses it
// and nothing is created.
test("a period with only Messages to is refused at Messages from, the hint in view, and nothing is sent", async ({ browser }) => {
  const p = await ownerPage(browser);
  try {
    const posts: Record<string, unknown>[] = [];
    p.on("request", (r) => {
      if (r.url().endsWith("/api/auditor-grants") && r.method() === "POST") posts.push(r.postDataJSON() as Record<string, unknown>);
    });
    await p.goto("/?view=auditors");
    const main = p.getByRole("main");
    await main.getByRole("button", { name: "Grant access" }).click();
    const dialog = p.getByRole("dialog");
    await dialog.getByLabel("Auditor's login name").fill("kim");
    await dialog.getByLabel("Case", { exact: true }).fill("Jahresabschluss 2025");
    await dialog.getByText("team", { exact: true }).click();
    await dialog.getByLabel("Current password", { exact: true }).fill(shareOwner.password);
    const from = dialog.getByLabel("Messages from");
    const to = dialog.getByLabel("Messages to");
    await to.fill("10/20/2025");
    await to.press("Enter");
    await expect(to).toHaveValue("10/20/2025");
    await dialog.getByRole("button", { name: "Grant access" }).click();

    await expect(from).toBeFocused();
    await expect(from).toHaveAttribute("aria-invalid", "true");
    await expect(from).toHaveAccessibleDescription(/Choose a first day too/);
    await expect(p.locator(".flatpickr-calendar.open")).toHaveCount(0);
    const hint = dialog.getByText("Choose a first day too: a last day alone would give access to all older messages.");
    await expect(hint).toBeVisible();
    // Fails when another element (an open calendar) takes the pointer there.
    await hint.click({ trial: true });
    // The hint under Messages from does not push Messages to down: both
    // fields stay on one line.
    const [fromBox, toBox] = [await from.boundingBox(), await to.boundingBox()];
    expect(Math.abs(fromBox!.y - toBox!.y)).toBeLessThanOrEqual(0.5);
    await expect(to).toHaveValue("10/20/2025");
    await expect(from).toHaveValue("");
    expect(posts).toEqual([]);

    // A click on the field opens the calendar again; a from day fixes the period.
    await from.click();
    await expect(p.locator(".flatpickr-calendar.open")).toHaveCount(1);
    await from.fill("01/01/2025");
    await from.press("Enter");
    await expect(hint).toBeHidden();
    const answer = p.waitForResponse((r) => r.url().endsWith("/api/auditor-grants") && r.request().method() === "POST");
    await dialog.getByRole("button", { name: "Grant access" }).click();
    expect((await answer).status()).toBe(404);
    await expect(dialog.getByText("There is no auditor with this name in your customer group.")).toBeVisible();
    expect(posts).toHaveLength(1);
    expect(posts[0]!.periodFrom).not.toBeNull();
    expect(posts[0]!.periodUntil).not.toBeNull();
    await dialog.getByRole("button", { name: "Cancel" }).click();
    await expect(dialog).toHaveCount(0);
  } finally {
    await p.context().close();
  }
});

// The grant dialog's date ranges on a phone (pklnx/archivum#227, #228).
const { defaultBrowserType: _browser, ...iphone13 } = devices["iPhone 13"];

/** The owner's page in a context of its own with these options (a phone, another language). */
async function ownerPageWith(browser: Browser, options: BrowserContextOptions): Promise<Page> {
  const ctx = await browser.newContext({ ...context, ...options });
  const page = await ctx.newPage();
  const res = await page.request.post("/api/session", { data: { username: shareOwner.name, password: shareOwner.password }, headers });
  expect(res.ok(), await res.text()).toBe(true);
  return page;
}

// No engine here has a soft keyboard: window.visualViewport is a stand-in
// whose height the test sets (visualViewport.ts); the layout, the dialog's
// scroll box, flatpickr and every rect are real. The real keyboard is the
// device check.
test("on a phone with the keyboard open, Access until stays above it: the dialog gets the room to scroll", async ({ browser }) => {
  const gap = 8;
  const p = await ownerPageWith(browser, iphone13);
  try {
    await installStandIn(p);
    await p.goto("/?view=auditors");
    await p.getByRole("main").getByRole("button", { name: "Grant access" }).tap();
    const dialog = p.getByRole("dialog");
    const until = dialog.getByLabel("Access until");
    const content = p.locator(".cds--modal-content");
    const padding = () => content.evaluate((el) => getComputedStyle(el).paddingBottom);
    // Carbon's own 3rem at the dialog's end while no calendar is open.
    expect(await padding()).toBe("48px");
    await until.tap();
    await expect(p.locator(".flatpickr-calendar.open")).toBeVisible();
    await expect(until).toBeFocused();
    const box = (await until.boundingBox())!;
    // The room the dialog has to scroll without the keyboard's inset.
    const room = await content.evaluate((el) => el.scrollHeight - el.clientHeight - el.scrollTop);
    // The keyboard covers the field and more than the dialog could scroll by itself.
    const visible = Math.round(box.y + box.height + gap - room - 24);
    expect(visible, `precondition: the keyboard leaves the dialog's top: ${JSON.stringify({ box, room })}`).toBeGreaterThan(box.y - 150);
    await setView(p, { top: 0, height: visible });
    await expect.poll(async () => {
      const b = (await until.boundingBox())!;
      return b.y + b.height;
    }, { message: "Access until ends the gap above the keyboard" }).toBeLessThanOrEqual(visible - gap + 0.5);
    const inner = await p.evaluate(() => window.innerHeight);
    expect(await padding()).toBe(`${48 + inner - visible}px`);
    await expect(until).toBeFocused();
  } finally {
    await p.context().close();
  }
});

/** The date fields of the dialog: each one's text end and icon start, the row it is in. */
const dateFields = (page: Page) =>
  page.locator(".cds--modal .cds--date-picker__input").evaluateAll((inputs) =>
    (inputs as HTMLInputElement[]).map((input) => {
      const cs = getComputedStyle(input);
      const r = input.getBoundingClientRect();
      // The text's own width: a hidden span with the field's font.
      const span = document.createElement("span");
      span.style.cssText = `position:absolute;visibility:hidden;white-space:pre;font:${cs.font};letter-spacing:${cs.letterSpacing}`;
      span.textContent = input.value || input.placeholder;
      document.body.append(span);
      const width = span.getBoundingClientRect().width;
      span.remove();
      const icon = input.parentElement!.querySelector("svg")!.getBoundingClientRect();
      return { id: input.id, text: input.value || input.placeholder, top: r.top, width: r.width, textEnd: r.left + parseFloat(cs.paddingLeft) + width, icon: icon.left };
    }),
  );

for (const lang of [
  { locale: "en-US", grant: "Grant access", from: "Messages from", to: "Messages to", day: "10/25/2026", hint: /^Choose a first day too/ },
  { locale: "de-DE", grant: "Zugriff geben", from: "Nachrichten vom", to: "Nachrichten bis", day: "25.10.2026", hint: /^Wähle auch einen ersten Tag/ },
]) {
  for (const width of [320, 360, 390]) {
    for (const hint of [false, true]) {
      test(`the grant dialog's dates at ${width} px, ${lang.locale}${hint ? ", with the hint under the first day" : ""}: the date ends before the icon, nothing scrolls sideways, ${width === 320 ? "one column" : "two columns"}`, async ({ browser }) => {
        const p = await ownerPageWith(browser, { ...iphone13, viewport: { width, height: 700 }, screen: { width, height: 700 }, locale: lang.locale });
        try {
          await p.goto("/?view=auditors");
          await p.getByRole("main").getByRole("button", { name: lang.grant }).tap();
          const dialog = p.getByRole("dialog");
          const to = dialog.getByLabel(lang.to, { exact: true });
          await to.fill(lang.day);
          await to.press("Enter");
          if (hint) {
            await dialog.getByRole("button", { name: lang.grant }).tap();
            await expect(dialog.getByText(lang.hint)).toBeVisible();
            // The focus is in the first day's field, its calendar closed (pklnx/archivum#213).
            await expect(p.locator(".flatpickr-calendar.open")).toHaveCount(0);
          } else {
            const from = dialog.getByLabel(lang.from, { exact: true });
            await from.fill(lang.day);
            await from.press("Enter");
            await expect(from).toHaveValue(lang.day);
          }
          await expect(dialog).toBeVisible();
          const fields = await dateFields(p);
          expect(fields).toHaveLength(4);
          for (const f of fields) {
            expect(f.text, `${f.id} holds a whole date`).toHaveLength(10);
            expect(f.textEnd + 4, `${f.id}: the text ends 4 px before the icon: ${JSON.stringify(f)}`).toBeLessThanOrEqual(f.icon);
          }
          const side = await p.evaluate(() => {
            const c = document.querySelector(".cds--modal-content")!;
            return { page: document.documentElement.scrollWidth - document.documentElement.clientWidth, dialog: c.scrollWidth - c.clientWidth };
          });
          expect(side, "nothing scrolls sideways").toEqual({ page: 0, dialog: 0 });
          // Each range: From and To on one row, or stacked.
          for (const [a, b] of [[fields[0]!, fields[1]!], [fields[2]!, fields[3]!]] as const) {
            if (width === 320) expect(b.top, `${b.id} under ${a.id}`).toBeGreaterThan(a.top + 20);
            else expect(Math.abs(b.top - a.top), `${a.id} and ${b.id} on one row`).toBeLessThanOrEqual(0.5);
          }
        } finally {
          await p.context().close();
        }
      });
    }
  }
}

test("on a desktop the grant dialog keeps Carbon's date fields", async ({ browser }) => {
  const p = await ownerPageWith(browser, { viewport: { width: 1280, height: 800 } });
  try {
    await p.goto("/?view=auditors");
    await p.getByRole("main").getByRole("button", { name: "Grant access" }).click();
    await expect(p.getByRole("dialog")).toBeVisible();
    const fields = await dateFields(p);
    expect(fields.map((f) => f.width)).toEqual([143.5, 143.5, 143.5, 143.5]);
  } finally {
    await p.context().close();
  }
});
