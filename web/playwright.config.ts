// End-to-end tests of the web UI against the demo server (tools/demo):
// made-up mail, a temporary database, no network. Run with `make web-e2e`.
// E2E_BROWSER picks the engine: chromium (the default), webkit
// (`pnpm e2e:webkit`, #398) or firefox (`pnpm e2e:firefox`, #134; only the
// tests tagged @firefox). One engine per run, because the run's demo has
// state the tests change: retention.spec.ts empties a folder, and a second
// project against the same demo would find it empty. CI runs each engine in
// its own job with its own demo.
import { defineConfig, devices } from "@playwright/test";
import { adminState } from "./e2e/global-setup";
import { imapPort, oauthPort, origin, port, setupPort } from "./e2e/demo";

const db = process.env.DEMO_DATABASE_URL;
if (!db) throw new Error("set DEMO_DATABASE_URL to a PostgreSQL URL of a user with CREATEDB");
const browser = process.env.E2E_BROWSER || "chromium";
if (browser !== "chromium" && browser !== "webkit" && browser !== "firefox") throw new Error(`E2E_BROWSER must be chromium, webkit or firefox, not ${JSON.stringify(browser)}`);

export default defineConfig({
  testDir: "e2e",
  // One demo server with shared state: one test at a time.
  workers: 1,
  fullyParallel: false,
  // No retries: a retry of the 2FA login would reuse its TOTP time step,
  // which the server rejects. A flaky test is fixed, not retried.
  retries: 0,
  forbidOnly: !!process.env.CI,
  timeout: 30_000,
  expect: { timeout: 10_000 },
  reporter: process.env.CI ? [["list"], ["github"]] : "list",
  globalSetup: "./e2e/global-setup.ts",
  use: {
    baseURL: origin,
    storageState: adminState,
    locale: "en-US",
    timezoneId: "Europe/Berlin",
    actionTimeout: 10_000,
    // No DOM snapshots: Playwright's DOM snapshotter runs script in every
    // frame of the page, and in a sandboxed frame without allow-scripts (the
    // mail frame) the browser blocks that and logs "Blocked script execution",
    // which the guards rightly fail on (#260). The rest of the trace stays.
    trace: { mode: "retain-on-failure", snapshots: { dom: false, aria: true, screen: true } },
  },
  projects: [
    browser === "chromium"
      ? {
          name: "chromium",
          use: {
            ...devices["Desktop Chrome"],
            launchOptions: { executablePath: process.env.CHROMIUM_PATH || undefined },
          },
        }
      : browser === "firefox"
        ? {
            name: "firefox",
            // Playwright's Firefox runs only the tests tagged @firefox (#134):
            // how much of the rest of the suite passes in it is not
            // established, and the click model and the guards were built for
            // two engines. Scoping is by tag, never test.skip.
            grep: /@firefox/,
            use: {
              ...devices["Desktop Firefox"],
              // As Desktop Chrome: the engine differs, not the pixel ratio.
              deviceScaleFactor: 1,
            },
          }
        : {
            name: "webkit",
            // Playwright's WebKit is the Linux port, not Safari. Tests it cannot
            // run are scoped by tag, never skipped per browser (#398):
            // @cdp uses the DevTools protocol, @chromium-layer tests the web
            // UI's own frame blocker, which WebKit does not run (#459),
            // @chromium-launch launches its own Chromium, and @cross-site-coop
            // navigates cross-site to a page with Cross-Origin-Opener-Policy,
            // which Playwright 1.65's WebKit driver fails with an internal
            // "Assertion error" (microsoft/playwright#44254; oauth.spec.ts).
            // @chromium-pan pans the visual viewport stand-in far below the
            // page's top, where WebKit moves the field with the pan (#205).
            // They still run in every chromium run.
            grepInvert: /@cdp|@chromium-layer|@chromium-launch|@cross-site-coop|@chromium-pan/,
            use: {
              ...devices["Desktop Safari"],
              // As Desktop Chrome: the engine differs, not the pixel ratio.
              deviceScaleFactor: 1,
              // No screencast frames either (#398 review, #343): Playwright adds
              // an inline style to the page for each action screenshot in
              // WebKit, which the app's CSP refuses and the guards fail on.
              // Only the trace's actions, network and console.
              trace: { mode: "retain-on-failure", snapshots: { dom: false, aria: true, screen: false } },
            },
        },
  ],
  webServer: {
    // The demo embeds internal/web/ui/dist when it is built, so the UI is
    // built first. A fresh demo per run: the tests change its data.
    command:
      `pnpm build && cd .. && go build -o bin/demo ./tools/demo && ` +
      `exec bin/demo -db "$DEMO_DATABASE_URL" -listen 127.0.0.1:${port} -imap-listen 127.0.0.1:${imapPort} -setup-listen 127.0.0.1:${setupPort} -oauth-listen 127.0.0.1:${oauthPort}`,
    url: `${origin}/healthz`,
    reuseExistingServer: false,
    timeout: 180_000,
    stdout: "pipe",
    // SIGTERM lets the demo drop its database and data directory.
    gracefulShutdown: { signal: "SIGTERM", timeout: 10_000 },
    env: { DEMO_DATABASE_URL: db },
  },
});
