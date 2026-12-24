// Revoking devices (pklnx/archivum#223) in the profile's Devices tab and on
// a user's page, against the demo server: each revoke is said in the
// section's status line with the device's (or the user's) name, the focus
// goes to the next active device's Revoke, else the previous one's, else to
// the section's name (the profile's Devices tab, the admin's heading), and
// the status line is the only live region. When a revoke and the reload after
// it both fail, the focus goes to the section's name too. After the user's own
// password change the devices' offline copies are locked, and their deletion
// can be requested, which the list still says after a reload
// (pklnx/archivum#283). Each test signs in
// three devices of a fresh user over the API, as archivum for Mac does
// (confirm with the password, then the code exchange without cookie or
// Origin; as docs/scripts/screenshots.mjs), with no loopback listener: the
// confirm's answer carries the redirect with the code. The user is removed
// after the test: it would stay in the users list the other specs look at.
import { createHash, randomBytes, randomUUID } from "node:crypto";
import { request as apiRequest, type APIRequestContext, type Locator, type Page } from "@playwright/test";
import { deviceClientOrigin, origin, unique } from "./demo";
import { expect, test } from "./fixtures";
import { adminState } from "./global-setup";

const headers = { Origin: origin };
const noSession = { cookies: [], origins: [] };
const deviceNames = ["Desk Mac", "Travel Mac", "Studio Mac"];

/** The users the running test created. */
const created: string[] = [];

test.afterEach(async ({ page }) => {
  // The page first: its requests about a removed user would fail.
  await page.close();
  const admin = await apiRequest.newContext({ baseURL: origin, storageState: adminState });
  try {
    for (const name of created.splice(0)) {
      // The server wants the JSON content type for a request without a body too.
      const removed = await admin.delete(`/api/users/${encodeURIComponent(name)}`, { headers: { ...headers, "Content-Type": "application/json" } });
      expect(removed.status(), await removed.text()).toBe(204);
    }
  } finally {
    await admin.dispose();
  }
});

/**
 * A new user (not an admin) with an own password and three signed-in
 * devices. admin creates the user; as signs in as it (its cookies are the
 * user's session from then on). lockedCopies: the devices keep an offline
 * copy, and the user then changes the password, which locks the copies.
 */
async function userWithDevices(admin: APIRequestContext, as: APIRequestContext, lockedCopies = false): Promise<string> {
  const groups = (await (await admin.get("/api/groups")).json()) as { groups: { id: number; name: string }[] };
  const group = groups.groups.find((g) => g.name === "Default")!;
  const added = await admin.post("/api/users", { data: { name: unique("devices"), admin: false, group: group.id }, headers });
  expect(added.status(), await added.text()).toBe(201);
  const user = (await added.json()) as { name: string; password: string };
  created.push(user.name);

  const login = await as.post("/api/session", { data: { username: user.name, password: user.password }, headers });
  expect(login.ok(), await login.text()).toBe(true);
  // Made at run time, so that no literal in the repository is a password.
  // The server refuses everything else until the generated one is changed.
  const password = `pw-${randomUUID()}`;
  const changed = await as.put("/api/profile/password", { data: { current: user.password, new: password }, headers });
  expect(changed.status(), await changed.text()).toBe(204);

  // No cookie, as the app: the test runner gives a new context the
  // config's storage state (the demo admin's) unless told otherwise.
  const app = await apiRequest.newContext({ storageState: noSession });
  try {
    for (const name of deviceNames) {
      const verifier = randomBytes(32).toString("base64url");
      const query = {
        client_id: "archivum-mac",
        redirect_uri: `${deviceClientOrigin}/callback`,
        code_challenge: createHash("sha256").update(verifier).digest("base64url"),
        code_challenge_method: "S256",
        scope: "read sync",
        state: "devices-spec",
        device_name: name,
      };
      const confirmed = await as.post("/api/device/authorize", { data: { ...query, currentPassword: password, code: "", offlineCopy: lockedCopies }, headers });
      expect(confirmed.status(), await confirmed.text()).toBe(200);
      const code = new URL(((await confirmed.json()) as { redirect: string }).redirect).searchParams.get("code")!;
      const token = await app.post(`${origin}/api/device/token`, {
        form: { grant_type: "authorization_code", code, redirect_uri: query.redirect_uri, client_id: query.client_id, code_verifier: verifier },
      });
      expect(token.status(), await token.text()).toBe(200);
    }
  } finally {
    await app.dispose();
  }
  if (lockedCopies) {
    const again = await as.put("/api/profile/password", { data: { current: password, new: `pw-${randomUUID()}` }, headers });
    expect(again.status(), await again.text()).toBe(204);
  }
  return user.name;
}

const revokeButton = (scope: Locator, name: string) => scope.getByRole("button", { name: `Revoke ${name}`, exact: true });

/** Confirms the revoke of a device in its dialog. */
async function revoke(page: Page, scope: Locator, name: string) {
  await revokeButton(scope, name).click();
  const dialog = page.getByRole("dialog", { name: `Revoke device “${name}”?` });
  await dialog.getByRole("button", { name: "Revoke", exact: true }).click();
  await expect(dialog).toBeHidden();
}

test.describe("in the profile", () => {
  // The test's page signs in as the new user.
  test.use({ storageState: noSession });

  test("revoking devices says which, and keeps the focus in the list, then on the Devices tab", async ({ page, browser }) => {
    const adminCtx = await browser.newContext({ baseURL: origin, storageState: adminState, locale: "en-US", timezoneId: "Europe/Berlin" });
    try {
      await userWithDevices(adminCtx.request, page.request);
    } finally {
      await adminCtx.close();
    }
    await page.goto("/?view=profile&tab=devices");
    const panel = page.getByRole("main").getByRole("tabpanel", { name: "Devices" });
    const nameCells = panel.locator("tbody tr td:first-child");
    await expect(nameCells).toHaveCount(3);
    // The server's order, as shown.
    const names = (await nameCells.allTextContents()).map((s) => s.trim());
    expect([...names].sort()).toEqual([...deviceNames].sort());
    const [first, middle, last] = names as [string, string, string];
    const status = panel.getByRole("status");
    const row = (name: string) => panel.getByRole("row").filter({ has: page.getByRole("cell", { name, exact: true }) });

    // The middle one: the focus on the next device's Revoke.
    await revoke(page, panel, middle);
    await expect(status).toHaveText(`“${middle}” is signed out.`);
    await expect(revokeButton(panel, last)).toBeFocused();
    await expect(row(middle).getByText("revoked", { exact: true })).toBeVisible();
    // The status line is the only live region of the panel.
    await expect(panel.locator("tbody")).toHaveAttribute("aria-live", "off");
    await expect(panel.getByRole("status")).toHaveCount(1);

    // The last active one: the status line is emptied at the confirm, then
    // says the new device; the focus on the previous device's Revoke.
    await status.evaluate((el) => {
      const seen: (string | null)[] = [];
      (window as unknown as { statusTexts: (string | null)[] }).statusTexts = seen;
      new MutationObserver(() => seen.push(el.textContent)).observe(el, { childList: true, subtree: true, characterData: true });
    });
    await revoke(page, panel, last);
    await expect(status).toHaveText(`“${last}” is signed out.`);
    expect(await page.evaluate(() => (window as unknown as { statusTexts: string[] }).statusTexts)).toEqual(["", `“${last}” is signed out.`]);
    await expect(revokeButton(panel, first)).toBeFocused();

    // No active device left: the focus on the Devices tab.
    await revoke(page, panel, first);
    await expect(status).toHaveText(`“${first}” is signed out.`);
    await expect(page.getByRole("tab", { name: "Devices" })).toBeFocused();
    await expect(panel.getByRole("button", { name: /^Revoke / })).toHaveCount(0);
  });
});

/** Requests the deletion of a device's locked offline copy in its dialog. */
async function deleteCopy(page: Page, scope: Locator, name: string) {
  await copyButton(scope, name).click();
  const dialog = page.getByRole("dialog", { name: `Delete the offline copy on “${name}”?` });
  await expect(dialog).toContainText("The app deletes the copy when it next reaches the archive.");
  await dialog.getByRole("button", { name: "Delete", exact: true }).click();
  await expect(dialog).toBeHidden();
}
const copyButton = (scope: Locator, name: string) => scope.getByRole("button", { name: `Delete offline copy ${name}`, exact: true });

test.describe("in the profile, after the own password change", () => {
  test.use({ storageState: noSession });

  test("the deletion of a locked offline copy can be requested, and the list still says so after a reload", async ({ page, browser }) => {
    const adminCtx = await browser.newContext({ baseURL: origin, storageState: adminState, locale: "en-US", timezoneId: "Europe/Berlin" });
    try {
      await userWithDevices(adminCtx.request, page.request, true);
    } finally {
      await adminCtx.close();
    }
    await page.goto("/?view=profile&tab=devices");
    const panel = page.getByRole("main").getByRole("tabpanel", { name: "Devices" });
    const nameCells = panel.locator("tbody tr td:first-child");
    await expect(nameCells).toHaveCount(3);
    const [first, second] = (await nameCells.allTextContents()).map((s) => s.trim()) as [string, string, string];
    const row = (name: string) => panel.getByRole("row").filter({ has: page.getByRole("cell", { name, exact: true }) });
    await expect(panel.getByRole("button", { name: /^Revoke / })).toHaveCount(0);
    await expect(panel.getByRole("button", { name: /^Delete offline copy / })).toHaveCount(3);

    await deleteCopy(page, panel, first);
    await expect(panel.getByRole("status")).toHaveText(`The offline copy on “${first}” will be deleted when the device connects.`);
    await expect(copyButton(panel, second)).toBeFocused();
    await expect(row(first).getByText("Deletion of offline copy requested", { exact: true })).toBeVisible();

    await page.reload();
    await expect(row(first).getByText("Deletion of offline copy requested", { exact: true })).toBeVisible();
    await expect(panel.getByText("Deletion of offline copy requested", { exact: true })).toHaveCount(1);
    await expect(panel.getByRole("button", { name: /^Delete offline copy / })).toHaveCount(2);
  });
});

test("an admin requests the deletion of a user's locked offline copy", async ({ page }) => {
  const userCtx = await apiRequest.newContext({ baseURL: origin, storageState: noSession });
  let user: string;
  try {
    user = await userWithDevices(page.request, userCtx, true);
  } finally {
    await userCtx.dispose();
  }
  await page.goto(`/?view=users&id=${encodeURIComponent(user)}`);
  const section = page.getByRole("main").getByRole("region", { name: "Devices" });
  const items = section.locator(".api-key-list__name");
  await expect(items).toHaveCount(3);
  const [first, second] = (await items.allTextContents()).map((s) => s.trim()) as [string, string, string];

  await deleteCopy(page, section, first);
  await expect(section.getByRole("status")).toHaveText(`The offline copy on “${first}” will be deleted when the device connects.`);
  await expect(copyButton(section, second)).toBeFocused();
  await page.reload();
  await expect(section.getByRole("listitem").filter({ hasText: first }).getByText("Deletion of offline copy requested", { exact: true })).toBeVisible();
  await expect(copyButton(section, first)).toHaveCount(0);
});

test("an admin revokes a user's device and then all, said with the names", async ({ page }) => {
  // Its own cookies: a login with the admin's cookie would end that session.
  const userCtx = await apiRequest.newContext({ baseURL: origin, storageState: noSession });
  let user: string;
  try {
    user = await userWithDevices(page.request, userCtx);
  } finally {
    await userCtx.dispose();
  }
  await page.goto(`/?view=users&id=${encodeURIComponent(user)}`);
  const section = page.getByRole("main").getByRole("region", { name: "Devices" });
  const items = section.locator(".api-key-list__name");
  await expect(items).toHaveCount(3);
  const [first, second] = (await items.allTextContents()).map((s) => s.trim()) as [string, string, string];
  const status = section.getByRole("status");

  await revoke(page, section, first);
  await expect(status).toHaveText(`“${first}” is signed out.`);
  await expect(revokeButton(section, second)).toBeFocused();
  await expect(section.getByRole("list")).not.toHaveAttribute("aria-live", /.*/);
  await expect(section.getByRole("status")).toHaveCount(1);

  await section.getByRole("button", { name: "Revoke all", exact: true }).click();
  const dialog = page.getByRole("dialog", { name: `Revoke all devices of “${user}”?` });
  await dialog.getByRole("button", { name: "Revoke all", exact: true }).click();
  await expect(dialog).toBeHidden();
  await expect(status).toHaveText(`Every device of “${user}” is signed out.`);
  await expect(section.getByRole("heading", { level: 2, name: "Devices" })).toBeFocused();
  await expect(section.getByRole("button")).toHaveCount(0);
});

test("a user's page keeps the focus when a revoke and the reload after it both fail", async ({ page, guards }) => {
  const userCtx = await apiRequest.newContext({ baseURL: origin, storageState: noSession });
  let user: string;
  try {
    user = await userWithDevices(page.request, userCtx);
  } finally {
    await userCtx.dispose();
  }
  await page.goto(`/?view=users&id=${encodeURIComponent(user)}`);
  const section = page.getByRole("main").getByRole("region", { name: "Devices" });
  await expect(section.locator(".api-key-list__name")).toHaveCount(3);

  // From here on the server is "down" for the devices: the DELETE and the GET.
  const path = `/api/users/${encodeURIComponent(user)}/devices`;
  await page.route(
    (url) => url.pathname === path || url.pathname.startsWith(`${path}/`),
    (route) => {
      guards.allowHTTPError(new URL(route.request().url()).pathname, 503);
      return route.fulfill({ status: 503, contentType: "application/json", body: JSON.stringify({ error: "down" }) });
    },
  );
  await revoke(page, section, deviceNames[0]!);
  await expect(section.getByRole("alert")).toHaveCount(2);
  await expect(section.getByRole("button")).toHaveCount(0);
  await expect(section.getByRole("heading", { level: 2, name: "Devices" })).toBeFocused();
  await expect(section.getByRole("status")).toHaveText("");
});
