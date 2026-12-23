import { createHash, randomBytes } from "node:crypto";
import { createServer, type Server } from "node:http";
import { request as apiRequest, type Page } from "@playwright/test";
import { deviceClientOrigin, deviceClientPort, origin, shareReader } from "./demo";
import { expect, test } from "./fixtures";

// Device sign-in (#184, part 3): archivum for Mac opens the system browser
// at /device/authorize with its request and listens on a loopback port for
// the redirect with the code. This spec plays the app: it listens on
// deviceClientOrigin, opens the page without a session, logs in as jo,
// confirms with the password, receives the code with its state unchanged,
// and exchanges it for tokens as the app does (a form POST, no cookie, no
// Origin). The device's token reads the archive and nothing an admin may, and
// with the offline copy the page named (#245) it checks for changes, which the
// profile then shows.
//
// jo has no 2FA, so the step-up is the password alone; the 2FA code and the
// passkey are unit tests (DeviceSignIn.test.tsx). A real passkey with Touch
// ID is a manual check.

test.use({ storageState: { cookies: [], origins: [] } });

test.beforeEach(({ guards }) => {
  guards.allowHTTPError("/api/session", 401);
  guards.allowDeviceClient();
});

/** What the app's listener received: the path and query of each request. */
interface Listener {
  /** Settles with the first request's path and query. */
  called: Promise<URL>;
  close: () => Promise<void>;
}

/** Listens on the device client's port as the app does, and answers with a short page. */
async function listen(): Promise<Listener> {
  let resolve!: (u: URL) => void;
  const called = new Promise<URL>((r) => (resolve = r));
  const server: Server = createServer((req, res) => {
    resolve(new URL(req.url ?? "/", deviceClientOrigin));
    res.writeHead(200, { "content-type": "text/html; charset=utf-8" }).end("<!doctype html><title>archivum</title><p>You can close this window.</p>");
  });
  await new Promise<void>((done, fail) => server.once("error", fail).listen(deviceClientPort, "127.0.0.1", done));
  return {
    called,
    close: () =>
      new Promise((done) => {
        server.closeAllConnections();
        server.close(() => done());
      }),
  };
}

/** A PKCE pair: a random verifier and its S256 challenge. */
function pkce() {
  const verifier = randomBytes(32).toString("base64url");
  return { verifier, challenge: createHash("sha256").update(verifier).digest("base64url") };
}

/** The app's request; the state has characters that must come back as they are. */
function authorizeURL(challenge: string, more: Record<string, string> = {}) {
  const q = new URLSearchParams({
    client_id: "archivum-mac",
    redirect_uri: `${deviceClientOrigin}/callback`,
    code_challenge: challenge,
    code_challenge_method: "S256",
    scope: "read sync",
    state: "x&code=y#z+=",
    device_name: "Jo's Mac",
    ...more,
  });
  return `/device/authorize?${q.toString()}`;
}

async function logIn(page: Page, user: { name: string; password: string }) {
  await page.getByLabel("User name").fill(user.name);
  await page.getByLabel("Password", { exact: true }).fill(user.password);
  await page.getByRole("button", { name: "Log in" }).click();
}

test("signs in a device: login, matching code, password, redirect with the code, token exchange", async ({ page }) => {
  const app = await listen();
  try {
    const { verifier, challenge } = pkce();
    await page.goto(authorizeURL(challenge));
    // The request left the address bar before anything rendered.
    await expect(page).toHaveURL(`${origin}/?view=device-sign-in`);
    await expect(page.getByText("Log in to sign in the device.")).toBeVisible();
    await logIn(page, shareReader);

    await expect(page.getByRole("heading", { name: "Sign in a device" })).toBeVisible();
    await expect(page.getByText("“Jo's Mac” (archivum for Mac) wants to access your archive.")).toBeVisible();
    await expect(page.getByText(`You are logged in as ${shareReader.name}.`)).toBeVisible();
    // The matching code: eight digits in two groups, as the app shows them.
    await expect(page.getByText(/^\d{4} \d{4}$/)).toBeVisible();
    await expect(page.getByRole("listitem").filter({ hasText: "read and search your mail, and keep an offline copy of your own accounts" })).toBeVisible();
    await page.getByLabel("Current password", { exact: true }).fill(shareReader.password);
    await page.getByRole("button", { name: "Sign in device" }).click();

    const callback = await app.called;
    await expect(page).toHaveURL(new RegExp(`^${deviceClientOrigin}/callback\\?`));
    expect(callback.pathname).toBe("/callback");
    expect(callback.searchParams.getAll("state")).toEqual(["x&code=y#z+="]);
    expect(callback.searchParams.getAll("code")).toHaveLength(1);
    expect(callback.searchParams.has("error")).toBe(false);

    // The app's token request: no cookie, no Origin, the code with the verifier.
    const client = await apiRequest.newContext({ baseURL: origin });
    try {
      const token = await client.post("/api/device/token", {
        form: {
          grant_type: "authorization_code",
          code: callback.searchParams.get("code")!,
          redirect_uri: `${deviceClientOrigin}/callback`,
          client_id: "archivum-mac",
          code_verifier: verifier,
        },
      });
      expect(token.status(), await token.text()).toBe(200);
      const tokens = (await token.json()) as { access_token: string; refresh_token: string; token_type: string; scope: string };
      expect(tokens.token_type).toBe("Bearer");
      expect(tokens.refresh_token).not.toBe("");
      const bearer = { Authorization: `Bearer ${tokens.access_token}` };
      expect((await client.get("/api/accounts", { headers: bearer })).status()).toBe(200);
      expect((await client.get("/api/users", { headers: bearer })).status()).toBe(403);
      // The page's confirm allowed the offline copy: the first check gives a cursor.
      const check = await client.get("/api/offline/changes", { headers: bearer });
      expect(check.status(), await check.text()).toBe(200);
      expect(((await check.json()) as { cursor: string }).cursor).not.toBe("");
      // The code is used up: a second exchange is refused.
      const again = await client.post("/api/device/token", {
        form: {
          grant_type: "authorization_code",
          code: callback.searchParams.get("code")!,
          redirect_uri: `${deviceClientOrigin}/callback`,
          client_id: "archivum-mac",
          code_verifier: verifier,
        },
      });
      expect(again.status()).toBe(400);
      // jo's device in the profile, with the check (the second use of the
      // code signed it out). On a page of its own: Playwright's WebKit fails
      // with an assertion when this one leaves the app's listener again.
      const profile = await page.context().newPage();
      await profile.goto("/?view=profile&tab=devices");
      const table = profile.getByRole("table", { name: "Devices" });
      await expect(table.getByRole("columnheader", { name: "Offline copy checked" })).toBeVisible();
      const column = (await table.getByRole("columnheader").allTextContents()).indexOf("Offline copy checked");
      expect(column).toBeGreaterThan(0);
      const cell = table.getByRole("row").filter({ hasText: "Jo's Mac" }).first().getByRole("cell").nth(column);
      await expect(cell).toBeVisible();
      await expect(cell).not.toHaveText("never");
    } finally {
      await client.dispose();
    }
  } finally {
    await app.close();
  }
});

test("refuses a request with another redirect without a form, and Cancel returns access_denied", async ({ page }) => {
  const app = await listen();
  try {
    await page.goto("/");
    await logIn(page, shareReader);
    await expect(page.getByRole("navigation").first()).toBeVisible();

    // Another redirect than this computer's loopback: no form, no way back.
    await page.goto(authorizeURL(pkce().challenge, { redirect_uri: "https://evil.example/callback" }));
    await expect(page.getByRole("alert")).toContainText("This sign-in link is not valid. Start the sign-in again in the app.");
    await expect(page.getByLabel("Current password", { exact: true })).toHaveCount(0);
    await expect(page.getByRole("button", { name: "Cancel" })).toHaveCount(0);

    // A valid request, then Cancel: the app gets access_denied and its state.
    await page.goto(authorizeURL(pkce().challenge));
    await expect(page.getByText(/^\d{4} \d{4}$/)).toBeVisible();
    await page.getByRole("button", { name: "Cancel" }).click();
    const callback = await app.called;
    expect(callback.pathname).toBe("/callback");
    expect([...callback.searchParams.keys()]).toEqual(["error", "state"]);
    expect(callback.searchParams.get("error")).toBe("access_denied");
    expect(callback.searchParams.get("state")).toBe("x&code=y#z+=");
  } finally {
    await app.close();
  }
});
