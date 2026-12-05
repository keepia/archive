// Sign-in with Microsoft or Google on the Accounts pages (keepia/archive#3,
// part 5): the provider choice on the Add account page, the return to
// /oauth/callback (the address cleaned before anything is sent, the finish
// request sent once), the new account's form, the "Sign-in needed" tag with
// Reconnect for the owner only, the switch of a Gmail password account to
// Google sign-in, and the edit form of an account that signs in with a
// provider.
import { StrictMode } from "react";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { Account, AccountsResponse, SharedAccount } from "./api";
import { AccountsPage } from "./AccountsPage";
import { applySettings, messagesFor, t } from "./i18n";
import { readCallback, takeReturned } from "./oauthCallback";
import { browser, resetReturn } from "./oauthFlow";

function account(name: string, more: Partial<Account> = {}): Account {
  return {
    name, kind: "imap", enabled: true, removed: false, purging: false, purge: null, host: "imap.example.com", port: 993, tls: "tls",
    username: `${name}@example.com`, includedFolders: [], excludedFolders: [], syncInterval: "default",
    folders: [{ name: "INBOX", messages: 4, lastSyncedAt: null, lastReconciledAt: null, delimiter: "/" }],
    goneMessages: 0, lastReconciledAt: null, addresses: [], lastReceivedAt: null, fill: null, fills: [], firstReceived: null, sharedWith: [],
    sync: { state: "idle", lastRun: null, failureStreak: 0, failingSince: null, health: "ok", syncEvery: "6h0m0s", nextAt: null },
    auth: "password", provider: null, reconnectNeeded: false, switchTo: null,
    ...more,
  };
}

/** An account that signs in with Microsoft, its grant refused unless more says otherwise. */
const outlook = (more: Partial<Account> = {}) =>
  account("outlook", {
    host: "outlook.office365.com", username: "morgan@outlook.example", auth: "oauth2", provider: "microsoft", reconnectNeeded: true,
    sync: { state: "idle", lastRun: null, failureStreak: 3, failingSince: "2026-12-01T08:00:00Z", health: "failing", syncEvery: "6h0m0s", nextAt: null },
    ...more,
  });

const shared = (name: string, more: Partial<SharedAccount> = {}): SharedAccount => ({
  key: `pat/${name}`, name, owner: "pat", kind: "imap", enabled: true, removed: false, folders: [], auth: "password", provider: null, reconnectNeeded: false,
  ...more,
});

const providers = [
  { id: "microsoft" as const, name: "Microsoft" },
  { id: "google" as const, name: "Google" },
];

const data = (accounts: Account[], more: Partial<AccountsResponse> = {}): AccountsResponse => ({
  accounts, shared: [], manage: true, syncInterval: "6h0m0s", syncIntervalMin: "5m0s", reconcileInterval: "", alertAfter: 3, smtp: null,
  oauthProviders: providers, ...more,
});

const json = (v: unknown, status = 200) => new Response(JSON.stringify(v), { status, headers: { "Content-Type": "application/json" } });
/** The requests, with the address of the page at the moment each was sent. */
let requests: { method: string; url: string; body: unknown; page: string }[];
let answer: (url: string, method: string, body: unknown) => Response | Promise<Response | undefined> | undefined;
let opened: string[];
const authorizeUrl = "https://login.example/authorize?state=S";

beforeEach(() => {
  requests = [];
  opened = [];
  answer = () => undefined;
  vi.spyOn(browser, "open").mockImplementation((url) => void opened.push(url));
  vi.spyOn(globalThis, "fetch").mockImplementation(async (url, init) => {
    const method = init?.method ?? "GET";
    const body = init?.body ? JSON.parse(String(init.body)) : undefined;
    requests.push({ method, url: String(url), body, page: window.location.href });
    const own = await answer(String(url), method, body);
    if (own) return own;
    if (String(url).endsWith("/api/oauth/flows")) return json({ authorizeUrl });
    return new Response(null, { status: 204 });
  });
});

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  applySettings({ language: "en", locale: "en" });
  takeReturned();
  resetReturn();
  sessionStorage.clear();
  window.history.replaceState(null, "", "/");
});

const finishes = () => requests.filter((r) => r.url.endsWith("/api/oauth/flows/finish"));
const begins = () => requests.filter((r) => r.url.endsWith("/api/oauth/flows"));

function page(d: AccountsResponse, reload = vi.fn()) {
  return <AccountsPage accounts={{ data: d, error: "", reload }} admin={false} renamed={() => {}} showGone={() => {}} showAccount={() => {}} />;
}

function show(url: string, d: AccountsResponse, strict = false) {
  window.history.replaceState(null, "", url);
  const reload = vi.fn();
  const view = render(strict ? <StrictMode>{page(d, reload)}</StrictMode> : page(d, reload));
  return { reload, view };
}

/** The provider sends the browser back to /oauth/callback with query; main.tsx then runs readCallback first. */
function returnFromProvider(query: string) {
  window.history.replaceState(null, "", `/oauth/callback?${query}`);
  readCallback();
}

const menuButton = (name: string) => screen.getByRole("button", { name: t.userActions(name) });
const row = (name: string) => screen.getByText(name, { exact: true, selector: ".accounts-table__name" }).closest("tr")!;

describe("the provider choice", () => {
  it("offers a button per configured provider on the Add account page and opens the provider in the same tab", async () => {
    show("/?view=accounts&add=1", data([]));
    const ms = screen.getByRole("button", { name: "Sign in with Microsoft" });
    expect(screen.getByRole("button", { name: "Sign in with Google" })).toBeTruthy();
    // The password form stays below for every other mailbox.
    expect(screen.getByLabelText(t.fieldHost)).toBeTruthy();
    fireEvent.click(ms);
    await waitFor(() => expect(opened).toEqual([authorizeUrl]));
    expect(begins().map((r) => r.body)).toEqual([{ provider: "microsoft" }]);
    expect(JSON.parse(sessionStorage.getItem("keepia-archive.oauth-sign-in")!)).toEqual({ provider: "microsoft" });
  });

  it("shows only the configured providers, and none without any", () => {
    show("/?view=accounts&add=1", data([], { oauthProviders: [providers[1]!] }));
    expect(screen.queryByRole("button", { name: "Sign in with Microsoft" })).toBeNull();
    expect(screen.getByRole("button", { name: "Sign in with Google" })).toBeTruthy();
    cleanup();
    show("/?view=accounts&add=1", data([], { oauthProviders: [] }));
    expect(screen.queryByRole("button", { name: /^Sign in with/ })).toBeNull();
  });

  it("says why a start is refused and opens nothing", async () => {
    answer = (url) =>
      url.endsWith("/api/oauth/flows") ? json({ error: "open the archive at https://archive.example to sign in with Google", code: "oauth_origin" }, 409) : undefined;
    show("/?view=accounts&add=1", data([]));
    fireEvent.click(screen.getByRole("button", { name: "Sign in with Google" }));
    expect(await screen.findByText(t.oauthOrigin)).toBeTruthy();
    expect(opened).toEqual([]);
    expect(screen.getByRole("button", { name: "Sign in with Google" })).not.toHaveProperty("disabled", true);
  });

  it("opens only an http(s) address", async () => {
    answer = (url) => (url.endsWith("/api/oauth/flows") ? json({ authorizeUrl: "javascript:alert(1)" }) : undefined);
    show("/?view=accounts&add=1", data([]));
    fireEvent.click(screen.getByRole("button", { name: "Sign in with Google" }));
    expect(await screen.findByText(t.oauthRefused)).toBeTruthy();
    expect(opened).toEqual([]);
  });

  it("is in German too", () => {
    applySettings({ language: "de", locale: "de" });
    show("/?view=accounts&add=1", data([]));
    expect(screen.getByRole("button", { name: "Mit Microsoft anmelden" })).toBeTruthy();
    expect(screen.getByRole("button", { name: "Mit Google anmelden" })).toBeTruthy();
  });
});

describe("the return to /oauth/callback", () => {
  it("cleans the address and the history entry before anything else runs", () => {
    const replace = vi.spyOn(window.history, "replaceState");
    returnFromProvider("code=code-SECRET-1&state=state-SECRET-1");
    expect(replace).toHaveBeenCalledWith(null, "", "/?view=accounts");
    expect(window.location.href).not.toMatch(/SECRET|code=|state=/);
    expect(takeReturned()).toEqual({ kind: "code", code: "code-SECRET-1", state: "state-SECRET-1" });
    // Handed over once.
    expect(takeReturned()).toBeNull();
    // Any other page is left alone.
    replace.mockClear();
    window.history.replaceState(null, "", "/?view=accounts&code=x&state=y");
    replace.mockClear();
    readCallback();
    expect(replace).not.toHaveBeenCalled();
    expect(takeReturned()).toBeNull();
  });

  it("sends the finish request once, from the cleaned address, also under StrictMode and after a remount", async () => {
    sessionStorage.setItem("keepia-archive.oauth-sign-in", JSON.stringify({ provider: "microsoft" }));
    let release!: () => void;
    const held = new Promise<void>((r) => (release = r));
    answer = async (url) => {
      if (!url.endsWith("/finish")) return undefined;
      await held;
      return json({ result: "pending", provider: "microsoft", username: "casey@contoso.example", suggestedName: "casey@contoso.example", suggestedExclusions: [] });
    };
    returnFromProvider("code=code-SECRET-1&state=state-SECRET-1");
    const { view } = show(window.location.pathname + window.location.search, data([]), true);
    expect(await screen.findByText(t.oauthFinishing)).toBeTruthy();
    expect(screen.getByRole("heading", { level: 1, name: t.oauthReturnTitle })).toBeTruthy();
    // Left and opened again while the request is on its way.
    view.unmount();
    show("/?view=accounts", data([]), true);
    expect(await screen.findByText(t.oauthFinishing)).toBeTruthy();
    expect(finishes()).toHaveLength(1);
    expect(finishes()[0]!.body).toEqual({ state: "state-SECRET-1", code: "code-SECRET-1" });
    expect(finishes()[0]!.page).toBe(`${window.location.origin}/?view=accounts`);
    // No other request carried the code or the state.
    for (const r of requests.filter((r) => !r.url.endsWith("/finish"))) expect(JSON.stringify(r)).not.toMatch(/SECRET/);
    await act(async () => release());
    // The new account's form follows, in place of the Add account page's history entry.
    expect(await screen.findByLabelText(t.fieldUsername)).toBeTruthy();
    expect(window.location.search).toBe("?view=accounts&add=1");
    expect(finishes()).toHaveLength(1);
    expect(sessionStorage.getItem("keepia-archive.oauth-sign-in")).toBeNull();
  });

  it("sends nothing again after a reload of the cleaned address", async () => {
    returnFromProvider("code=code-SECRET-1&state=state-SECRET-1");
    answer = (url) => (url.endsWith("/finish") ? json({ result: "reconnected", provider: "microsoft", account: "outlook" }) : undefined);
    show("/?view=accounts", data([outlook({ reconnectNeeded: false })]));
    await waitFor(() => expect(finishes()).toHaveLength(1));
    cleanup();
    // A reload starts the page's modules afresh: the address has no code
    // and no state, so there is nothing to send.
    expect(window.location.href).not.toMatch(/SECRET|code=|state=/);
    vi.resetModules();
    await import("./oauthCallback"); // reads the address, as main.tsx does first
    const flow = await import("./oauthFlow");
    flow.startReturn();
    flow.startReturn();
    expect(finishes()).toHaveLength(1);
  });

  it("saves the new account with the flow: username prefilled and editable, and the folder question", async () => {
    sessionStorage.setItem("keepia-archive.oauth-sign-in", JSON.stringify({ provider: "microsoft" }));
    answer = (url, method, body) => {
      if (url.endsWith("/finish")) {
        return json({ result: "pending", provider: "microsoft", username: "casey@contoso.example", suggestedName: "casey@contoso.example", suggestedExclusions: ["Junk Email"] });
      }
      if (url.endsWith("/api/accounts") && method === "POST") {
        const b = body as { confirmFolders?: boolean };
        return b.confirmFolders
          ? json({ name: "contoso" }, 201)
          : json({ error: "the server marks these folders as trash or spam", suggestedExclusions: ["Junk Email"] }, 409);
      }
      return undefined;
    };
    returnFromProvider("code=code-SECRET-1&state=state-SECRET-1");
    const { reload } = show("/?view=accounts", data([]));
    const username = (await screen.findByLabelText(t.fieldUsername)) as HTMLInputElement;
    expect(screen.getByText(t.oauthSignedIn("Microsoft"))).toBeTruthy();
    expect(username.value).toBe("casey@contoso.example");
    expect((screen.getByLabelText(t.fieldName) as HTMLInputElement).value).toBe("casey@contoso.example");
    // No server and no password: they come with the sign-in.
    expect(screen.queryByLabelText(t.fieldHost)).toBeNull();
    expect(screen.queryByLabelText(t.fieldPassword)).toBeNull();
    fireEvent.change(screen.getByLabelText(t.fieldName), { target: { value: "contoso" } });
    fireEvent.change(username, { target: { value: "casey.morgan@contoso.example" } });
    fireEvent.click(screen.getByRole("button", { name: t.save }));
    fireEvent.click(await screen.findByRole("button", { name: t.saveWithout }));
    await waitFor(() => expect(window.location.search).toBe("?view=accounts"));
    const saves = requests.filter((r) => r.url.endsWith("/api/accounts") && r.method === "POST").map((r) => r.body);
    const base = { auth: "oauth2", flow: "state-SECRET-1", name: "contoso", username: "casey.morgan@contoso.example" };
    expect(saves).toEqual([base, { ...base, confirmFolders: true, excludedFolders: ["Junk Email"] }]);
    expect(reload).toHaveBeenCalled();
    // The sign-in is used up: the Add account page shows the choice again.
    fireEvent.click(screen.getByRole("button", { name: t.addAccount }));
    expect(screen.getByRole("button", { name: "Sign in with Microsoft" })).toBeTruthy();
  });

  it("returns to the account after a reconnect and says so", async () => {
    sessionStorage.setItem("keepia-archive.oauth-sign-in", JSON.stringify({ provider: "microsoft", account: "outlook" }));
    answer = (url) => (url.endsWith("/finish") ? json({ result: "reconnected", provider: "microsoft", account: "outlook" }) : undefined);
    returnFromProvider("code=code-SECRET-1&state=state-SECRET-1");
    const { reload } = show("/?view=accounts", data([outlook({ reconnectNeeded: false })]));
    expect(await screen.findByText(t.reconnected("outlook"))).toBeTruthy();
    expect(window.location.search).toBe("?view=accounts&id=outlook");
    expect(screen.getByRole("heading", { level: 1, name: "outlook" })).toBeTruthy();
    expect(reload).toHaveBeenCalled();
  });

  it("explains a refusal, offers to sign in again and leads back to the account", async () => {
    sessionStorage.setItem("keepia-archive.oauth-sign-in", JSON.stringify({ provider: "microsoft", account: "outlook" }));
    answer = (url) =>
      url.endsWith("/finish")
        ? json({ error: "this sign-in belongs to another mailbox; sign in as morgan@outlook.example", code: "oauth_other_mailbox" }, 409)
        : undefined;
    returnFromProvider("code=code-SECRET-1&state=state-SECRET-1");
    show("/?view=accounts", data([outlook()]));
    expect(await screen.findByText(t.oauthOtherMailbox("morgan@outlook.example"))).toBeTruthy();
    fireEvent.click(screen.getByRole("button", { name: t.oauthSignInAgain }));
    await waitFor(() => expect(opened).toEqual([authorizeUrl]));
    expect(begins().map((r) => r.body)).toEqual([{ provider: "microsoft", account: "outlook" }]);
    fireEvent.click(screen.getByRole("button", { name: t.oauthBackToAccount("outlook") }));
    expect(window.location.search).toBe("?view=accounts&id=outlook");
    expect(screen.getByRole("heading", { level: 1, name: "outlook" })).toBeTruthy();
  });

  it("names the other failures in the user's language", async () => {
    applySettings({ language: "de", locale: "de" });
    answer = (url) => (url.endsWith("/finish") ? json({ error: "not found", code: "oauth_flow" }, 404) : undefined);
    returnFromProvider("code=c&state=s");
    show("/?view=accounts", data([]));
    expect(await screen.findByText(messagesFor("de").oauthFlowGone)).toBeTruthy();
    fireEvent.click(screen.getByRole("button", { name: messagesFor("de").oauthBackToAccounts }));
    expect(screen.getByRole("heading", { level: 1, name: messagesFor("de").accountsTitle })).toBeTruthy();
  });

  it("sends nothing when the provider sends back an error, and says that nothing changed", async () => {
    returnFromProvider("error=access_denied&state=state-SECRET-1");
    show("/?view=accounts", data([]));
    expect(await screen.findByText(t.oauthDenied)).toBeTruthy();
    expect(finishes()).toHaveLength(0);
  });
});

describe("Sign-in needed and Reconnect", () => {
  it("tags the owner's account and offers Reconnect in its menu and on its page", async () => {
    show("/?view=accounts", data([outlook(), account("work")]));
    expect(within(row("outlook")).getByText("Sign-in needed")).toBeTruthy();
    // The refusal says why the syncs fail: no "failing" tag beside it.
    expect(within(row("outlook")).queryByText(t.tagFailing)).toBeNull();
    expect(within(row("work")).queryByText("Sign-in needed")).toBeNull();
    fireEvent.click(menuButton("work"));
    expect(screen.queryByRole("menuitem", { name: "Reconnect" })).toBeNull();
    fireEvent.keyDown(document.activeElement!, { key: "Escape" });
    cleanup();

    show("/?view=accounts&id=outlook", data([outlook()]));
    const reconnect = screen.getByRole("button", { name: "Reconnect" });
    expect(reconnect.className).toMatch(/cds--btn--primary/);
    expect(screen.getByRole("button", { name: t.syncNow }).className).toMatch(/cds--btn--tertiary/);
    expect(screen.getByText(t.signInNeededNote("Microsoft"))).toBeTruthy();
    fireEvent.click(reconnect);
    await waitFor(() => expect(opened).toEqual([authorizeUrl]));
    expect(begins().map((r) => r.body)).toEqual([{ provider: "microsoft", account: "outlook" }]);
    expect(JSON.parse(sessionStorage.getItem("keepia-archive.oauth-sign-in")!)).toEqual({ provider: "microsoft", account: "outlook" });
  });

  it("goes away once the account is reconnected", () => {
    const { view } = show("/?view=accounts&id=outlook", data([outlook()]));
    expect(screen.getByRole("button", { name: "Reconnect" })).toBeTruthy();
    view.rerender(page(data([outlook({ reconnectNeeded: false })])));
    expect(screen.queryByRole("button", { name: "Reconnect" })).toBeNull();
    expect(screen.queryByText("Sign-in needed")).toBeNull();
    expect(screen.getByRole("button", { name: t.syncNow }).className).toMatch(/cds--btn--primary/);
  });

  it("offers Reconnect in the row's menu only while the provider refuses the sign-in, and reloads nothing once the page leaves", async () => {
    const mail = account("mail", { auth: "oauth2", provider: "microsoft", host: "outlook.office365.com" });
    const { reload } = show("/?view=accounts", data([outlook(), mail]));
    // A provider account whose sign-in works: no Reconnect.
    fireEvent.click(menuButton("mail"));
    expect(screen.getByRole("menuitem", { name: t.syncNow })).toBeTruthy();
    expect(screen.queryByRole("menuitem", { name: "Reconnect" })).toBeNull();
    fireEvent.keyDown(document.activeElement!, { key: "Escape" });

    fireEvent.click(menuButton("outlook"));
    fireEvent.click(screen.getByRole("menuitem", { name: "Reconnect" }));
    await waitFor(() => expect(opened).toEqual([authorizeUrl]));
    expect(begins().map((r) => r.body)).toEqual([{ provider: "microsoft", account: "outlook" }]);
    // The page is on its way to the provider: no reload, which the
    // navigation would cancel. Another action still reloads; its reload is
    // the only one.
    fireEvent.click(menuButton("mail"));
    fireEvent.click(screen.getByRole("menuitem", { name: t.syncNow }));
    await waitFor(() => expect(reload).toHaveBeenCalled());
    expect(reload).toHaveBeenCalledTimes(1);
  });

  it("shows a share recipient the tag, but no action", () => {
    show("/?view=accounts", data([], { shared: [shared("outlook", { auth: "oauth2", provider: "microsoft", reconnectNeeded: true }), shared("team")] }));
    const table = within(screen.getByRole("table", { name: t.sharedWithYou }));
    const rowOf = (name: string) => table.getByText(name, { exact: true }).closest("tr")!;
    expect(within(rowOf("outlook")).getByText("Sign-in needed")).toBeTruthy();
    expect(within(rowOf("team")).queryByText("Sign-in needed")).toBeNull();
    // No menu and no Reconnect: only the owner can sign in again. (The
    // row's one button is the type tag's tooltip.)
    expect(within(rowOf("outlook")).getAllByRole("button").map((b) => b.textContent)).toEqual([t.sourceSnapshot]);
    expect(screen.queryByRole("button", { name: t.userActions("outlook") })).toBeNull();
    expect(screen.queryByRole("button", { name: "Reconnect" })).toBeNull();
  });

  it("is in German too", () => {
    applySettings({ language: "de", locale: "de" });
    show("/?view=accounts&id=outlook", data([outlook()]));
    expect(screen.getByText("Anmeldung nötig")).toBeTruthy();
    expect(screen.getByRole("button", { name: "Erneut verbinden" })).toBeTruthy();
  });
});

describe("switching a Gmail account to Google sign-in", () => {
  it("asks first, then signs in with Google for the account", async () => {
    show("/?view=accounts&id=gmail", data([account("gmail", { host: "imap.gmail.com", username: "morgan@gmail.example", switchTo: "google" })]));
    fireEvent.click(menuButton("gmail"));
    fireEvent.click(screen.getByRole("menuitem", { name: t.switchToGoogle }));
    const dialog = within(screen.getByRole("dialog"));
    expect(dialog.getByText(t.switchText("morgan@gmail.example"))).toBeTruthy();
    expect(begins()).toHaveLength(0);
    fireEvent.click(dialog.getByRole("button", { name: t.switchConfirm }));
    await waitFor(() => expect(opened).toEqual([authorizeUrl]));
    expect(begins().map((r) => r.body)).toEqual([{ provider: "google", account: "gmail" }]);
  });

  it("is offered only where the server allows it", () => {
    show("/?view=accounts", data([account("gmail", { switchTo: "google" }), account("work")]));
    fireEvent.click(menuButton("work"));
    expect(screen.queryByRole("menuitem", { name: t.switchToGoogle })).toBeNull();
    fireEvent.keyDown(document.activeElement!, { key: "Escape" });
    fireEvent.click(menuButton("gmail"));
    fireEvent.click(screen.getByRole("menuitem", { name: t.switchToGoogle }));
    // The row's menu asks too.
    expect(within(screen.getByRole("dialog")).getByRole("button", { name: t.switchConfirm })).toBeTruthy();
    expect(begins()).toHaveLength(0);
  });
});

describe("an account that signs in with a provider", () => {
  it("shows the provider instead of the server and changes only its name", async () => {
    show("/?view=accounts&id=outlook", data([outlook({ reconnectNeeded: false })]));
    const connection = within(screen.getByRole("region", { name: "Connection" }));
    expect(connection.getByText(t.fieldSignIn)).toBeTruthy();
    expect(connection.getByText("Microsoft")).toBeTruthy();
    expect(connection.queryByText(t.fieldHost)).toBeNull();
    fireEvent.click(connection.getByRole("button", { name: t.edit }));
    expect(connection.queryByLabelText(t.fieldHost)).toBeNull();
    expect(connection.queryByLabelText(t.fieldPort)).toBeNull();
    expect(connection.queryByLabelText(t.fieldTLS)).toBeNull();
    expect(connection.queryByLabelText(t.fieldPassword)).toBeNull();
    expect(connection.queryByLabelText(t.fieldUsername)).toBeNull();
    expect(connection.getByText(t.oauthEditNote("Microsoft"))).toBeTruthy();
    fireEvent.change(connection.getByLabelText(t.fieldName), { target: { value: "mail" } });
    fireEvent.click(connection.getByRole("button", { name: t.save }));
    await waitFor(() => expect(requests.filter((r) => r.method === "PATCH")).toHaveLength(1));
    expect(requests.find((r) => r.method === "PATCH")!.body).toEqual({ name: "mail" });
  });
});
