import type { Browser, Page, Request } from "@playwright/test";
import { oauthMailboxes, oauthOrigin, oauthUser, origin, shareReader, unique } from "./demo";
import { reportsCookieHeader } from "./engine";
import { accountRow, expect, test } from "./fixtures";

// Sign-in with Microsoft and Google (pklnx/archivum#3, part 5) against the
// demo's fake providers (tools/demo, oauth.go): morgan reconnects outlook,
// whose grant the provider refused, switches gmail from its app password
// to Google sign-in, and adds casey's mailbox. The fake provider is on
// 127.0.0.1, another site than the web UI on localhost: its redirect back
// to /oauth/callback is a cross-site navigation, which does not carry the
// SameSite=Strict session cookie; the page's own finish request does.
//
// The tests that come back from the provider run in Chromium and in
// Playwright's WebKit (#67). Playwright's WebKit reports no Cookie request
// header, so checkReturn reads the session cookie from the browser context
// there (engine.ts, reportsCookieHeader).

test.use({ storageState: { cookies: [], origins: [] } });

async function logIn(page: Page, user: { name: string; password: string }) {
  const res = await page.context().request.post("/api/session", { data: { username: user.name, password: user.password }, headers: { Origin: origin } });
  expect(res.ok(), await res.text()).toBe(true);
}

/** A page of its own for a second user, in a context without morgan's session. */
async function pageOf(browser: Browser, user: { name: string; password: string }) {
  const ctx = await browser.newContext({ baseURL: origin, storageState: { cookies: [], origins: [] }, locale: "en-US", timezoneId: "Europe/Berlin" });
  const page = await ctx.newPage();
  await logIn(page, user);
  return page;
}

/** The requests of the page from now on, with all their headers. */
function record(page: Page) {
  const seen: { request: Request; headers: Promise<Record<string, string>> }[] = [];
  page.on("request", (request) => seen.push({ request, headers: request.allHeaders() }));
  return async () => Promise.all(seen.map(async (s) => ({ url: s.request.url(), method: s.request.method(), body: s.request.postData() ?? "", headers: await s.headers })));
}

/** The session cookie (SameSite=Strict, internal/web/auth.go), by the end of its name. */
const session = /_session=/;
const sessionName = /_session$/;

/**
 * Checks the return from the provider: the redirect to /oauth/callback came
 * without the session cookie (cross-site, SameSite=Strict), the finish
 * request with it, and after the redirect no request but the finish carried
 * the code or the state, in its URL, a referrer or its body; only saving a
 * new account names the state, as its flow.
 *
 * Where Playwright reports no Cookie request header (WebKit, engine.ts),
 * the finish request's cookie is checked through the browser context: it
 * holds the SameSite=Strict session cookie for the web UI's origin, and the
 * finish request, same-site from the web UI's page, succeeded with it. The
 * check that the redirect came without the cookie passes trivially there,
 * as no request shows a Cookie header; Chromium keeps it meaningful.
 */
async function checkReturn(page: Page, browserName: string, requests: Awaited<ReturnType<ReturnType<typeof record>>>) {
  const back = requests.findIndex((r) => r.url.startsWith(`${origin}/oauth/callback?`));
  expect(back, "the provider's redirect back").toBeGreaterThanOrEqual(0);
  const callback = new URL(requests[back]!.url);
  const code = callback.searchParams.get("code")!;
  const state = callback.searchParams.get("state")!;
  expect(code).toContain("SECRET");
  expect(requests[back]!.headers.cookie ?? "").not.toMatch(session);
  const finishes = requests.filter((r) => r.url === `${origin}/api/oauth/flows/finish`);
  expect(finishes).toHaveLength(1);
  if (reportsCookieHeader(browserName)) {
    expect(finishes[0]!.headers.cookie).toMatch(session);
  } else {
    const cookies = await page.context().cookies(origin);
    expect(cookies.filter((c) => sessionName.test(c.name)).map((c) => c.sameSite), "the session cookie in the browser context").toEqual(["Strict"]);
  }
  expect(JSON.parse(finishes[0]!.body)).toEqual({ state, code });
  for (const r of requests.slice(back + 1)) {
    if (r === finishes[0]) continue;
    const save = r.method === "POST" && r.url === `${origin}/api/accounts`;
    if (save) expect(JSON.parse(r.body)).toMatchObject({ auth: "oauth2", flow: state });
    for (const secret of [code, state, encodeURIComponent(code)]) {
      expect(r.url, r.url).not.toContain(secret);
      expect(r.headers.referer ?? "", r.url).not.toContain(secret);
      if (!(save && secret === state)) expect(r.body, r.url).not.toContain(secret);
    }
  }
}

test("a refused sign-in: the share recipient sees Sign-in needed without actions, the owner Reconnect, which opens the provider", async ({ page, browser, guards }) => {
  guards.allowFakeProvider();
  await logIn(page, oauthUser);
  const jo = await pageOf(browser, shareReader);
  try {
    // jo reads outlook, shared by morgan: the tag, but nothing to do.
    await jo.goto("/?view=accounts");
    const shared = jo.getByRole("table", { name: "Shared with you" }).getByRole("row").filter({ hasText: "outlook" });
    await expect(shared.getByText("Sign-in needed", { exact: true })).toBeVisible();
    await expect(jo.getByRole("button", { name: "Reconnect" })).toHaveCount(0);
    await expect(jo.getByRole("button", { name: "Actions for outlook" })).toHaveCount(0);
  } finally {
    await jo.context().close();
  }

  await page.goto("/?view=accounts");
  const row = accountRow(page, "outlook");
  await expect(row.getByText("Sign-in needed", { exact: true })).toBeVisible();
  await row.getByRole("link", { name: "outlook", exact: true }).click();
  const main = page.getByRole("main");
  await expect(main.getByText(/^Microsoft no longer accepts this account's sign-in/)).toBeVisible();
  await main.getByRole("button", { name: "Reconnect" }).click();
  await expect(page).toHaveURL(new RegExp(`^${oauthOrigin}/microsoft/authorize\\?`));
  await expect(page.getByRole("heading", { name: "Sign in with Microsoft (demo)" })).toBeVisible();
});

test("the owner reconnects at the provider: connected again, the code and the state only in the finish request", async ({ page, browser, browserName, guards }) => {
  guards.allowFakeProvider();
  await logIn(page, oauthUser);
  const jo = await pageOf(browser, shareReader);
  try {
    await page.goto("/?view=accounts&id=outlook");
    const main = page.getByRole("main");
    await expect(main.getByText(/^Microsoft no longer accepts this account's sign-in/)).toBeVisible();

    const requests = record(page);
    await main.getByRole("button", { name: "Reconnect" }).click();
    await expect(page).toHaveURL(new RegExp(`^${oauthOrigin}/microsoft/authorize\\?`));
    await page.getByRole("link", { name: oauthMailboxes.outlook }).click();

    // Back on the account's page: connected again, and the sync that
    // started finds the mailbox's two messages.
    await expect(page).toHaveURL(`${origin}/?view=accounts&id=outlook`);
    await expect(main.getByRole("heading", { name: "outlook", level: 1 })).toBeVisible();
    await expect(main.getByText("outlook is connected again. A sync has started.")).toBeVisible();
    await expect(main.getByText("Sign-in needed", { exact: true })).toHaveCount(0);
    await expect(main.getByRole("button", { name: "Reconnect" })).toHaveCount(0);
    await expect(main.getByText(/^Last sync .*: 2 new$/)).toBeVisible();
    await checkReturn(page, browserName, await requests());

    // Back does not return to the code and the state.
    expect(await page.evaluate(() => location.href)).not.toContain("code=");

    // jo's tag is gone too.
    await jo.goto("/?view=accounts");
    await expect(jo.getByRole("table", { name: "Shared with you" }).getByRole("row").filter({ hasText: "outlook" })).toBeVisible();
    await expect(jo.getByText("Sign-in needed", { exact: true })).toHaveCount(0);
  } finally {
    await jo.context().close();
  }
});

test("a Gmail account with an app password offers the switch to Google sign-in", async ({ page }) => {
  await logIn(page, oauthUser);
  await page.goto("/?view=accounts&id=gmail");
  const main = page.getByRole("main");
  await expect(main.getByRole("heading", { name: "gmail", level: 1 })).toBeVisible();
  await main.getByRole("button", { name: "Actions for gmail" }).click();
  await page.getByRole("menuitem", { name: "Switch to Google sign-in" }).click();
  const dialog = page.getByRole("dialog");
  await expect(dialog.getByText(/^Sign in with Google as morgan@gmail\.example\. .* It cannot switch back to a password\.$/)).toBeVisible();
  await expect(dialog.getByRole("button", { name: "Sign in with Google" })).toBeVisible();
  await dialog.getByRole("button", { name: "Cancel" }).click();
  await expect(dialog).toHaveCount(0);
});

test("switch a Gmail account with an app password to Google sign-in", async ({ page, browserName, guards }) => {
  guards.allowFakeProvider();
  await logIn(page, oauthUser);
  await page.goto("/?view=accounts&id=gmail");
  const main = page.getByRole("main");
  await expect(main.getByRole("heading", { name: "gmail", level: 1 })).toBeVisible();
  await main.getByRole("button", { name: "Actions for gmail" }).click();
  await page.getByRole("menuitem", { name: "Switch to Google sign-in" }).click();
  const dialog = page.getByRole("dialog");
  const requests = record(page);
  await dialog.getByRole("button", { name: "Sign in with Google" }).click();
  await expect(page.getByRole("heading", { name: "Sign in with Google (demo)" })).toBeVisible();
  await page.getByRole("link", { name: oauthMailboxes.gmail }).click();

  await expect(page).toHaveURL(`${origin}/?view=accounts&id=gmail`);
  await expect(main.getByText("gmail signs in with Google now. A sync has started.")).toBeVisible();
  const connection = main.getByRole("region", { name: "Connection" });
  await expect(connection.getByText("Signs in with", { exact: true })).toBeVisible();
  await expect(connection.getByText("Google", { exact: true })).toBeVisible();
  await expect(connection.getByText("IMAP server", { exact: true })).toHaveCount(0);
  await expect(main.getByText(/^Last sync .*: 2 new$/)).toBeVisible();
  // Switched once: no way back.
  await main.getByRole("button", { name: "Actions for gmail" }).click();
  await expect(page.getByRole("menuitem", { name: "Switch to Google sign-in" })).toHaveCount(0);
  await page.keyboard.press("Escape");
  await checkReturn(page, browserName, await requests());
});

test("the Add account page offers sign-in with Microsoft and Google above the password form", async ({ page }) => {
  await logIn(page, oauthUser);
  await page.goto("/?view=accounts&add=1");
  const main = page.getByRole("main");
  await expect(main.getByRole("heading", { name: "Add account", level: 1 })).toBeVisible();
  await expect(main.getByRole("button", { name: "Sign in with Microsoft" })).toBeVisible();
  await expect(main.getByRole("button", { name: "Sign in with Google" })).toBeVisible();
  await expect(main.getByLabel("IMAP server", { exact: true })).toBeVisible();
});

test("add an account with Microsoft sign-in; a cancelled sign-in changes nothing", async ({ page, browserName, guards }) => {
  guards.allowFakeProvider();
  await logIn(page, oauthUser);
  await page.goto("/?view=accounts&add=1");
  const main = page.getByRole("main");
  await expect(main.getByRole("heading", { name: "Add account", level: 1 })).toBeVisible();

  // Cancelled at the provider: it sends the browser back with an error.
  await main.getByRole("button", { name: "Sign in with Google" }).click();
  await expect(page.getByRole("heading", { name: "Sign in with Google (demo)" })).toBeVisible();
  const cancelled = record(page);
  await page.getByRole("link", { name: "Cancel" }).click();
  await expect(main.getByText("The sign-in was cancelled or refused at the provider. Nothing was changed.")).toBeVisible();
  await expect(page).toHaveURL(`${origin}/?view=accounts`);
  expect((await cancelled()).filter((r) => r.url.includes("/api/oauth/flows/finish"))).toHaveLength(0);
  await main.getByRole("button", { name: "Back to accounts" }).click();
  await expect(main.getByRole("heading", { name: "Accounts", level: 1 })).toBeVisible();

  // Signed in as casey: the form asks for a name and the username.
  await main.getByRole("button", { name: "Add account" }).click();
  const requests = record(page);
  await main.getByRole("button", { name: "Sign in with Microsoft" }).click();
  await page.getByRole("link", { name: oauthMailboxes.casey }).click();
  await expect(page).toHaveURL(`${origin}/?view=accounts&add=1`);
  await expect(main.getByText("Signed in with Microsoft. Check the details and save the account.")).toBeVisible();
  await expect(main.getByLabel("Username", { exact: true })).toHaveValue(oauthMailboxes.casey);
  await expect(main.getByLabel("Name", { exact: true })).toHaveValue(oauthMailboxes.casey);
  await expect(main.getByLabel("IMAP server", { exact: true })).toHaveCount(0);
  await expect(main.getByLabel("Password", { exact: true })).toHaveCount(0);
  const name = unique("contoso");
  await main.getByLabel("Name", { exact: true }).fill(name);
  await main.getByRole("button", { name: "Save" }).click();

  await expect(page).toHaveURL(`${origin}/?view=accounts`);
  const row = accountRow(page, name);
  await expect(row.getByText(/^Last sync .*: 1 new$/)).toBeVisible();
  await checkReturn(page, browserName, await requests());
});
