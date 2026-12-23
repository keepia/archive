// Content encryption in the web UI (pklnx/archivum#111, part 3c of #51):
// the state in the accounts table and on the account's page, the progress
// and why the work waits, the switch on (not for an owner on a group store)
// and off (danger dialog with step-up and the typed name; disabled in a
// locked group), the groups table's default and lock, and the search
// notice. Each test names its counter-proof.
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { Account, AccountsResponse, Filter, ManagedUser, SharedAccount } from "./api";
import { nameMatches } from "./AccountEncryption";
import { AccountsPage } from "./AccountsPage";
import { encryptedInScope } from "./encryptedScope";
import { encryptionTextFor } from "./encryptionText";
import { accountsApi } from "./api";
import { applySettings, messagesFor, t } from "./i18n";
import { MessageList } from "./MessageList";
import type { CustomerGroup } from "./userAdminApi";
import { UsersPage } from "./UsersPage";
import { usersTextFor } from "./usersText";

const e = encryptionTextFor("en");

function account(name: string, more: Partial<Account> = {}): Account {
  return {
    name, kind: "imap", enabled: true, removed: false, purging: false, purge: null, host: "imap.example.com", port: 993, tls: "tls",
    username: `${name}@example.com`, includedFolders: [], excludedFolders: [], syncInterval: "default",
    folders: [{ name: "INBOX", messages: 4, lastSyncedAt: null, lastReconciledAt: null, delimiter: "/" }],
    goneMessages: 0, lastReconciledAt: null, addresses: [], lastReceivedAt: null, fill: null, fills: [], firstReceived: null, sharedWith: [],
    sync: { state: "idle", lastRun: null, failureStreak: 0, failingSince: null, health: "ok", syncEvery: "6h0m0s", nextAt: null },
    encryption: "off", encryptionProgress: null, encryptionLocked: false, ownStore: true,
    ...more,
  };
}

const data = (accounts: Account[], more: Partial<AccountsResponse> = {}): AccountsResponse => ({
  accounts, manage: true, shared: [], syncInterval: "6h0m0s", syncIntervalMin: "5m0s", reconcileInterval: "24h0m0s", alertAfter: 3, smtp: null, ...more,
});

let requests: { method: string; url: string; body: unknown }[];
const changes = () => requests.filter((r) => r.method !== "GET");
let answer: (url: string, method: string) => Response | undefined;
const json = (v: unknown, status = 200) => new Response(JSON.stringify(v), { status, headers: { "Content-Type": "application/json" } });

beforeEach(() => {
  requests = [];
  answer = () => undefined;
  vi.spyOn(globalThis, "fetch").mockImplementation(async (url, init) => {
    const method = init?.method ?? "GET";
    requests.push({ method, url: String(url), body: init?.body ? JSON.parse(String(init.body)) : undefined });
    const own = answer(String(url), method);
    if (own) return own;
    if (String(url).endsWith("/encryption") && method === "PUT") return json({ encryption: "disabling", changed: true });
    return new Response(null, { status: 204 });
  });
});

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
  window.history.replaceState(null, "", "/");
});

function show(url: string, d: AccountsResponse, { admin = false, twoFactor = false } = {}) {
  window.history.replaceState(null, "", url);
  const reload = vi.fn();
  const page = (d: AccountsResponse) => (
    <AccountsPage accounts={{ data: d, error: "", reload }} admin={admin} twoFactor={twoFactor} renamed={vi.fn()} showGone={vi.fn()} showAccount={vi.fn()} />
  );
  const view = render(page(d));
  return { reload, rerender: (next: AccountsResponse) => view.rerender(page(next)) };
}

const section = () => within(screen.getByRole("region", { name: e.title }));
const dialog = () => within(screen.getByRole("dialog"));
const row = (name: string) => screen.getByText(name, { exact: true, selector: ".accounts-table__name" }).closest("tr")!;

describe("the accounts table", () => {
  // Counter-proof: leave EncryptionTag out of the table's status cell, and
  // the Encrypted tag is not found.
  it("tags encrypted accounts and accounts being switched, not the others", () => {
    show("/?view=accounts", data([account("plain"), account("secret", { encryption: "on" }), account("moving", { encryption: "enabling" })]));
    expect(within(row("secret")).getByText(e.tagOn)).toBeTruthy();
    expect(within(row("moving")).getByText(e.tagEnabling)).toBeTruthy();
    expect(within(row("plain")).queryByText(e.tagOn)).toBeNull();
    expect(within(row("plain")).queryByText(e.tagEnabling)).toBeNull();
  });
});

describe("the account's page", () => {
  // Counter-proof: show the progress without waitingText, and the reason
  // and its count are missing.
  it("shows the state, the progress and why the work waits", () => {
    show(
      "/?view=accounts&id=mail",
      data([account("mail", { encryption: "enabling", encryptionProgress: { direction: "on", rowsTotal: 1200, rowsDone: 300, waiting: "file", waitingRows: 2 } })]),
    );
    expect(section().getByText(e.stateEnabling)).toBeTruthy();
    expect(section().getByText(e.progress("300", "1,200"))).toBeTruthy();
    expect(section().getByText(e.waitingFile("2"))).toBeTruthy();
    expect(section().getByRole("progressbar", { name: e.progressOn })).toBeTruthy();
    // Being switched on, the owner can switch it off again, not on.
    expect(section().getByRole("button", { name: e.switchOff })).toBeTruthy();
    expect(section().queryByRole("button", { name: e.switchOn })).toBeNull();
  });

  // Counter-proofs: drop `!ready` from primaryButtonDisabled (enable it
  // without the name), and the first expectation fails; drop `!ready` from
  // submit, and a form submitted before the name matches sends the request
  // (`changes()` is not empty; fireEvent.submit tests submit()'s guard, jsdom
  // does no implicit submission: Enter itself is the e2e test); drop
  // `disabled={!ready}` from the HiddenSubmit, and the hidden submit button
  // is enabled while Switch off is not; drop the HiddenSubmit, and the form
  // has no submit button; drop the password condition of ready, and Switch
  // off is enabled with the password empty.
  it("asks for the step-up and the typed name before switching off", async () => {
    const { reload } = show("/?view=accounts&id=mail", data([account("mail", { encryption: "on" })]), { twoFactor: true });
    expect(section().getByText(e.stateOn)).toBeTruthy();
    fireEvent.click(section().getByRole("button", { name: e.switchOff }));
    const off = () => dialog().getByRole("button", { name: e.offButton }) as HTMLButtonElement;
    expect(dialog().getByRole("heading", { name: e.offTitle("mail") })).toBeTruthy();
    fireEvent.change(dialog().getByLabelText(t.currentPassword), { target: { value: "secret password" } });
    fireEvent.change(dialog().getByLabelText(t.twoFactorCode), { target: { value: "123456" } });
    expect(off().disabled).toBe(true);
    const name = dialog().getByLabelText(e.typeName("mail"));
    // Enter submits through the form's hidden submit button, which follows
    // the visible one: a disabled default button stops implicit submission.
    const hidden = () => name.closest("form")!.querySelector<HTMLButtonElement>("button[type=submit]")!;
    expect(hidden().disabled).toBe(true);
    fireEvent.change(name, { target: { value: "mai" } });
    expect(off().disabled).toBe(true);
    expect(hidden().disabled).toBe(true);
    fireEvent.click(off());
    // The guard of submit() is the second line, past the disabled button.
    fireEvent.submit(name.closest("form")!);
    expect(changes()).toEqual([]);
    fireEvent.change(name, { target: { value: "mail" } });
    expect(off().disabled).toBe(false);
    expect(hidden().disabled).toBe(false);
    // The password (and the code with 2FA) must be filled in too.
    fireEvent.change(dialog().getByLabelText(t.currentPassword), { target: { value: "" } });
    expect(off().disabled).toBe(true);
    expect(hidden().disabled).toBe(true);
    fireEvent.submit(name.closest("form")!);
    expect(changes()).toEqual([]);
    fireEvent.change(dialog().getByLabelText(t.currentPassword), { target: { value: "secret password" } });
    fireEvent.change(dialog().getByLabelText(t.twoFactorCode), { target: { value: "" } });
    expect(off().disabled).toBe(true);
    fireEvent.change(dialog().getByLabelText(t.twoFactorCode), { target: { value: "123456" } });
    expect(off().disabled).toBe(false);
    fireEvent.click(off());
    await waitFor(() => expect(reload).toHaveBeenCalled());
    expect(changes()).toEqual([{ method: "PUT", url: "/api/accounts/mail/encryption", body: { on: false, currentPassword: "secret password", code: "123456" } }]);
    expect(screen.queryByRole("dialog")).toBeNull();
  });

  // Counter-proof: let the dialog close on a refusal (call done() in the
  // catch), and the error text is not in the dialog.
  it("keeps the dialog open with the reason when the password is wrong", async () => {
    answer = (url, method) => (url.endsWith("/encryption") && method === "PUT" ? json({ error: "current password is wrong" }, 401) : undefined);
    show("/?view=accounts&id=mail", data([account("mail", { encryption: "on" })]));
    fireEvent.click(section().getByRole("button", { name: e.switchOff }));
    expect(dialog().queryByLabelText(t.twoFactorCode)).toBeNull();
    fireEvent.change(dialog().getByLabelText(t.currentPassword), { target: { value: "wrong" } });
    fireEvent.change(dialog().getByLabelText(e.typeName("mail")), { target: { value: "mail" } });
    fireEvent.click(dialog().getByRole("button", { name: e.offButton }));
    expect(await dialog().findByText(t.wrongCurrentPassword)).toBeTruthy();
    expect((dialog().getByLabelText(t.currentPassword) as HTMLInputElement).value).toBe("");
  });

  // Counter-proof: drop disabled={locked} from Switch off…, and the button
  // is enabled.
  it("disables switching off in a locked group, with a note", () => {
    show("/?view=accounts&id=mail", data([account("mail", { encryption: "on", encryptionLocked: true })]));
    expect((section().getByRole("button", { name: e.switchOff }) as HTMLButtonElement).disabled).toBe(true);
    expect(section().getByText(e.lockedNote)).toBeTruthy();
  });

  // Counter-proof: drop `!admin` from groupStore, and the admin sees the
  // note instead of Switch on…; drop the groupStore condition from the
  // button, and the owner sees Switch on….
  it("hides Switch on for an owner on a group store, and shows it to an admin with the separation", async () => {
    show("/?view=accounts&id=team", data([account("team", { ownStore: false })]));
    expect(section().getByText(e.stateOff)).toBeTruthy();
    expect(section().queryByRole("button", { name: e.switchOn })).toBeNull();
    expect(section().getByText(e.groupStoreNote)).toBeTruthy();
    cleanup();

    answer = (url, method) => (url.endsWith("/encryption") && method === "PUT" ? json({ encryption: "enabling", changed: true, separation: true }) : undefined);
    const { reload } = show("/?view=accounts&id=team", data([account("team", { ownStore: false })]), { admin: true });
    expect(section().queryByText(e.groupStoreNote)).toBeNull();
    fireEvent.click(section().getByRole("button", { name: e.switchOn }));
    expect(dialog().getByText(e.onSeparate)).toBeTruthy();
    expect(dialog().getByText(e.onSearch)).toBeTruthy();
    fireEvent.click(dialog().getByRole("button", { name: e.onButton }));
    await waitFor(() => expect(reload).toHaveBeenCalled());
    expect(changes()).toEqual([{ method: "PUT", url: "/api/accounts/team/encryption", body: { on: true } }]);
  });

  // Counter-proof: drop the encryption_at_rest_off case of encryptionError,
  // and the server's English message shows instead.
  it("says why switching on was refused", async () => {
    answer = (url, method) =>
      url.endsWith("/encryption") && method === "PUT" ? json({ error: "encryption at rest is off", code: "encryption_at_rest_off" }, 409) : undefined;
    show("/?view=accounts&id=mail", data([account("mail")]));
    fireEvent.click(section().getByRole("button", { name: e.switchOn }));
    expect(dialog().queryByText(e.onSeparate)).toBeNull();
    fireEvent.click(dialog().getByRole("button", { name: e.onButton }));
    expect(await section().findByText(e.atRestOff)).toBeTruthy();
  });

  // Counter-proofs: drop the encryption_locked, encryption_owner_only or
  // retryAfter case of encryptionError, and the dialog shows the server's
  // English message (or "Failed: …") instead of the case's text.
  it.each([
    ["the group was locked meanwhile", 409, { error: "switching encryption off is locked", code: "encryption_locked" }, e.lockedNote],
    ["only the owner may", 403, { error: "only the owner can switch encryption off", code: "encryption_owner_only" }, e.ownerOnly],
    ["too many attempts", 429, { error: "too many failed attempts", retryAfter: 120 }, t.tooManyAttempts(120)],
  ])("shows in the dialog why switching off was refused: %s", async (_, status, body, text) => {
    answer = (url, method) => (url.endsWith("/encryption") && method === "PUT" ? json(body, status) : undefined);
    show("/?view=accounts&id=mail", data([account("mail", { encryption: "on" })]));
    fireEvent.click(section().getByRole("button", { name: e.switchOff }));
    fireEvent.change(dialog().getByLabelText(t.currentPassword), { target: { value: "secret password" } });
    fireEvent.change(dialog().getByLabelText(e.typeName("mail")), { target: { value: "mail" } });
    fireEvent.click(dialog().getByRole("button", { name: e.offButton }));
    expect(await dialog().findByText(text)).toBeTruthy();
  });

  // Counter-proof: drop the encryption_needs_admin case of encryptionError,
  // and the server's English message shows instead of the note.
  it("says that an admin switches on when the server finds the account on its group's storage", async () => {
    answer = (url, method) =>
      url.endsWith("/encryption") && method === "PUT"
        ? json({ error: "the account uses its group's message store", code: "encryption_needs_admin" }, 403)
        : undefined;
    show("/?view=accounts&id=mail", data([account("mail")]));
    fireEvent.click(section().getByRole("button", { name: e.switchOn }));
    fireEvent.click(dialog().getByRole("button", { name: e.onButton }));
    expect(await section().findByText(e.groupStoreNote)).toBeTruthy();
  });

  // Counter-proof: drop `!a.removed` from canAct, and the removed account
  // shows Switch off….
  it("shows only the state for a removed account", () => {
    show("/?view=accounts&id=mail", data([account("mail", { encryption: "on", removed: true })]));
    expect(section().getByText(e.stateOn)).toBeTruthy();
    expect(section().queryByRole("button")).toBeNull();
  });

  // Counter-proof: show the count line without the rowsTotal condition, and
  // "0 of 0 messages" is found.
  it("shows no count before the work has counted its messages", () => {
    show(
      "/?view=accounts&id=mail",
      data([account("mail", { encryption: "enabling", encryptionProgress: { direction: "on", rowsTotal: 0, rowsDone: 0, waiting: null, waitingRows: 0 } })]),
    );
    expect(section().getByRole("progressbar", { name: e.progressOn })).toBeTruthy();
    expect(section().queryByText(e.progress("0", "0"))).toBeNull();
  });

  // Counter-proof: drop the effect that focuses the heading, and the focus
  // is on the body once the reload replaced Switch off… by Switch on….
  it("moves the focus to the section's heading after a switch", async () => {
    const { reload, rerender } = show("/?view=accounts&id=mail", data([account("mail", { encryption: "on" })]));
    fireEvent.click(section().getByRole("button", { name: e.switchOff }));
    fireEvent.change(dialog().getByLabelText(t.currentPassword), { target: { value: "secret password" } });
    fireEvent.change(dialog().getByLabelText(e.typeName("mail")), { target: { value: "mail" } });
    fireEvent.click(dialog().getByRole("button", { name: e.offButton }));
    await waitFor(() => expect(reload).toHaveBeenCalled());
    rerender(data([account("mail", { encryption: "disabling" })]));
    expect(section().getByRole("button", { name: e.switchOn })).toBeTruthy();
    expect(document.activeElement).toBe(screen.getByRole("heading", { name: e.title }));
  });

  // Counter-proof: take the switch-off dialog's texts from
  // encryptionTextFor("en") instead of encryptionText(), and the German
  // label of the name field is not found.
  it("shows the texts in German", () => {
    applySettings({ language: "de", locale: "de" });
    try {
      const de = encryptionTextFor("de");
      show("/?view=accounts&id=mail", data([account("mail", { encryption: "on" })]));
      expect(screen.getByRole("region", { name: de.title })).toBeTruthy();
      expect(screen.getAllByText(de.tagOn).length).toBeGreaterThan(0);
      fireEvent.click(screen.getByRole("button", { name: de.switchOff }));
      expect(dialog().getByLabelText(de.typeName("mail"))).toBeTruthy();
      expect(dialog().getByLabelText(messagesFor("de").currentPassword)).toBeTruthy();
    } finally {
      applySettings({ language: "en", locale: "en" });
    }
  });
});

describe("the typed confirmation", () => {
  // Counter-proof: compare case-insensitively, and "Mail" confirms "mail".
  it("needs the exact name", () => {
    expect(nameMatches("mail", "mail")).toBe(true);
    expect(nameMatches(" mail ", "mail")).toBe(true);
    expect(nameMatches("Mail", "mail")).toBe(false);
    expect(nameMatches("", "mail")).toBe(false);
  });
});

describe("the search notice", () => {
  const shared = (key: string, encryption: Account["encryption"]): SharedAccount => {
    const [owner = "", name = ""] = key.split("/");
    return { key, name, owner, kind: "imap", enabled: true, removed: false, folders: [], encryption };
  };
  // Counter-proof: count only own accounts (drop the shared half), and the
  // shared encrypted account is missed.
  it("knows when the scope holds an encrypted account", () => {
    const d = data([account("plain"), account("secret", { encryption: "disabling" })], { shared: [shared("pat/team", "on"), shared("pat/open", "off")] });
    expect(encryptedInScope(d, "")).toBe(true);
    expect(encryptedInScope(d, "secret")).toBe(true);
    expect(encryptedInScope(d, "plain")).toBe(false);
    expect(encryptedInScope(d, "pat/team")).toBe(true);
    expect(encryptedInScope(d, "pat/open")).toBe(false);
    expect(encryptedInScope(data([account("plain")], { shared: [shared("pat/team", "on")] }), "")).toBe(true);
    expect(encryptedInScope(data([account("plain")]), "")).toBe(false);
    expect(encryptedInScope(null, "")).toBe(false);
  });

  // Counter-proof: show the notice without the text-search condition, and
  // the list without a query shows it.
  it("shows over the results only while a text search runs", async () => {
    vi.mocked(globalThis.fetch).mockImplementation(async () => json({ messages: [], nextCursor: null }));
    const base: Filter = {};
    const view = render(<MessageList filter={base} selected="" open={vi.fn()} encryptedNotice />);
    await screen.findByText(t.noMessages, { selector: ".empty-state__title" });
    expect(screen.queryByText(t.encryptedSearchNotice)).toBeNull();
    view.rerender(<MessageList filter={{ ...base, q: "rech" }} selected="" open={vi.fn()} encryptedNotice />);
    expect(await screen.findByText(t.encryptedSearchNotice)).toBeTruthy();
    view.rerender(<MessageList filter={{ ...base, q: "rech" }} selected="" open={vi.fn()} />);
    expect(screen.queryByText(t.encryptedSearchNotice)).toBeNull();
  });
});

describe("the groups table", () => {
  const group = (id: number, name: string, more: Partial<CustomerGroup> = {}): CustomerGroup => ({
    id, name, users: 1, accounts: 1, createdAt: "2026-10-01T00:00:00Z", quotaBytes: null, bytes: 0, state: "ok", deduplicate: false, waiting: false,
    deduplicateFixed: false, encryptionDefault: false, encryptionLocked: false, noOfflineCopies: false, ...more,
  });
  const admin: ManagedUser = {
    name: "alice", admin: true, locked: false, mustChangePassword: false, twoFactorEnabled: true, passkeys: 0, apiKeys: 0, accounts: 1,
    failingAccounts: 0, createdAt: "2026-10-01T00:00:00Z", lastLoginAt: null, self: true, group: { id: 1, name: "Default" },
  };
  const us = usersTextFor("en");

  // Counter-proof: send both settings in one PATCH, and the requests differ
  // (the API takes one field per request); leave out a setting's cell, and
  // its value is not found; send "no offline copies" as the lock, and the
  // requests differ.
  it("shows each group's settings and sets them in a dialog", async () => {
    let groups = [group(1, "Default"), group(2, "Meier", { encryptionDefault: true, noOfflineCopies: true })];
    window.history.replaceState(null, "", "/?view=users");
    vi.mocked(globalThis.fetch).mockImplementation(async (url, init) => {
      const method = init?.method ?? "GET";
      requests.push({ method, url: String(url), body: init?.body ? JSON.parse(String(init.body)) : undefined });
      if (url === "/api/users") return json({ users: [admin] });
      if (url === "/api/groups") return json({ groups });
      if (method === "PATCH") {
        const body = JSON.parse(String(init!.body)) as Record<string, boolean>;
        groups = groups.map((g) => (g.id === 1 ? { ...g, ...body } : g));
      }
      return new Response(null, { status: 204 });
    });
    render(<UsersPage />);
    const table = await screen.findByRole("table", { name: us.groupsTitle });
    expect(within(table).getByRole("columnheader", { name: us.colEncryptionDefault })).toBeTruthy();
    expect(within(table).getByRole("columnheader", { name: us.colEncryptionLock })).toBeTruthy();
    const meier = within(table).getByRole("rowheader", { name: "Meier" }).closest("tr")!;
    expect(within(meier).getByText(us.encryptionDefaultOn)).toBeTruthy();
    /** The text of a group's cell in the offline copies column. */
    const offlineCell = (row: HTMLElement) =>
      row.children[within(table).getAllByRole("columnheader").findIndex((h) => h.textContent === us.colOfflineCopies)]!.textContent;
    expect(offlineCell(meier)).toBe(us.offlineBlocked);
    const def = () => within(table).getByRole("rowheader", { name: "Default" }).closest("tr")!;
    expect(within(def()).getAllByText(us.encryptionAllowed)).toHaveLength(2);
    expect(offlineCell(def())).toBe(us.offlineAllowed);

    fireEvent.click(screen.getByRole("button", { name: us.groupActions("Default") }));
    fireEvent.click(screen.getByRole("menuitem", { name: us.groupEncryption }));
    expect(dialog().getByRole("heading", { name: us.groupEncryptionTitle("Default") })).toBeTruthy();
    fireEvent.click(dialog().getByLabelText(us.encryptionDefaultLabel));
    fireEvent.click(dialog().getByLabelText(us.encryptionLockLabel));
    expect(dialog().getByText(us.noOfflineCopiesHelp)).toBeTruthy();
    fireEvent.click(dialog().getByLabelText(us.noOfflineCopiesLabel));
    fireEvent.click(dialog().getByRole("button", { name: t.save }));
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    expect(changes()).toEqual([
      { method: "PATCH", url: "/api/groups/1", body: { encryptionDefault: true } },
      { method: "PATCH", url: "/api/groups/1", body: { encryptionLocked: true } },
      { method: "PATCH", url: "/api/groups/1", body: { noOfflineCopies: true } },
    ]);
    await waitFor(() => expect(within(def()).getByText(us.encryptionLocked)).toBeTruthy());
    expect(offlineCell(def())).toBe(us.offlineBlocked);
  });

  // Counter-proofs: compare with the group as it was opened instead of
  // what was saved (drop the update of `stored`), and the second Save sends
  // the default and the lock again; drop `changed()` after a partial failure, and the
  // table is not reloaded.
  it("after a partial failure, reloads the table and sends only what is still open", async () => {
    let answer = 409;
    let groupLoads = 0;
    window.history.replaceState(null, "", "/?view=users");
    vi.mocked(globalThis.fetch).mockImplementation(async (url, init) => {
      const method = init?.method ?? "GET";
      requests.push({ method, url: String(url), body: init?.body ? JSON.parse(String(init.body)) : undefined });
      if (url === "/api/users") return json({ users: [admin] });
      if (url === "/api/groups") {
        groupLoads++;
        return json({ groups: [group(1, "Default"), group(2, "Meier")] });
      }
      if (method === "PATCH" && String(init!.body).includes("noOfflineCopies") && answer !== 204) {
        return json({ error: "conflict", code: "conflict" }, answer);
      }
      return new Response(null, { status: 204 });
    });
    render(<UsersPage />);
    await screen.findByRole("table", { name: us.groupsTitle });
    const loadsBefore = groupLoads;
    fireEvent.click(screen.getByRole("button", { name: us.groupActions("Meier") }));
    fireEvent.click(screen.getByRole("menuitem", { name: us.groupEncryption }));
    fireEvent.click(dialog().getByLabelText(us.encryptionDefaultLabel));
    fireEvent.click(dialog().getByLabelText(us.encryptionLockLabel));
    fireEvent.click(dialog().getByLabelText(us.noOfflineCopiesLabel));
    fireEvent.click(dialog().getByRole("button", { name: t.save }));
    expect(await dialog().findByRole("alert")).toBeTruthy();
    await waitFor(() => expect(groupLoads).toBeGreaterThan(loadsBefore));
    answer = 204;
    requests = [];
    fireEvent.click(dialog().getByRole("button", { name: t.save }));
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    expect(changes()).toEqual([{ method: "PATCH", url: "/api/groups/2", body: { noOfflineCopies: true } }]);
  });

  // Counter-proof: drop the encryption_at_rest_off case, and the server's
  // English message shows instead.
  it("keeps the dialog open when the default needs encryption at rest", async () => {
    window.history.replaceState(null, "", "/?view=users");
    vi.mocked(globalThis.fetch).mockImplementation(async (url, init) => {
      const method = init?.method ?? "GET";
      requests.push({ method, url: String(url), body: undefined });
      if (url === "/api/users") return json({ users: [admin] });
      if (url === "/api/groups") return json({ groups: [group(1, "Default"), group(2, "Meier")] });
      if (method === "PATCH") return json({ error: "encryption at rest is off", code: "encryption_at_rest_off" }, 409);
      return new Response(null, { status: 204 });
    });
    render(<UsersPage />);
    await screen.findByRole("table", { name: us.groupsTitle });
    fireEvent.click(screen.getByRole("button", { name: us.groupActions("Meier") }));
    fireEvent.click(screen.getByRole("menuitem", { name: us.groupEncryption }));
    fireEvent.click(dialog().getByLabelText(us.encryptionDefaultLabel));
    fireEvent.click(dialog().getByRole("button", { name: t.save }));
    expect(await dialog().findByText(us.encryptionAtRestOff)).toBeTruthy();
  });

  /** Answers GET /api/groups with groups (500 for null) and applies each PATCH to group 1. */
  function serveGroups(initial: CustomerGroup[] | null) {
    let groups = initial;
    window.history.replaceState(null, "", "/?view=users");
    vi.mocked(globalThis.fetch).mockImplementation(async (url, init) => {
      const method = init?.method ?? "GET";
      requests.push({ method, url: String(url), body: init?.body ? JSON.parse(String(init.body)) : undefined });
      if (url === "/api/users") return json({ users: [admin] });
      if (url === "/api/groups") return groups === null ? json({ error: "failed" }, 500) : json({ groups });
      if (method === "PATCH" && groups) {
        const body = JSON.parse(String(init!.body)) as Record<string, boolean>;
        groups = groups.map((g) => (g.id === 1 ? { ...g, ...body } : g));
      }
      return new Response(null, { status: 204 });
    });
  }
  const encryptionRegion = () => screen.queryByRole("region", { name: e.title });
  /** The summary tile with this label: its value. */
  const tile = (label: string) => within(encryptionRegion()!).getByText(label).closest(".app-summary__tile")!.querySelector("dd")!.textContent;

  // pklnx/archivum#118: with one group the Users page shows no groups, but
  // an Encryption section opens the group's dialog, which names no group.
  // Counter-proofs: drop `single` on the modal: the dialog's name and the
  // no-"group" check fail; use encryptionLockHelp or noOfflineCopiesHelp for
  // single too: the no-"group" check fails; leave encryptionButton out of returnFocus: the
  // focus check fails.
  it("with one group, shows the Encryption section and a dialog that names no group", async () => {
    serveGroups([group(1, "Default")]);
    render(<UsersPage />);
    await waitFor(() => expect(encryptionRegion()).not.toBeNull());
    expect(screen.queryByRole("region", { name: us.groupsTitle })).toBeNull();
    expect(tile(us.colEncryptionDefault)).toBe(us.encryptionDefaultOff);
    expect(tile(us.colEncryptionLock)).toBe(us.encryptionAllowed);
    expect(tile(us.colOfflineCopies)).toBe(us.offlineAllowed);
    within(encryptionRegion()!).getByText(us.encryptionHelpSingle);

    const button = within(encryptionRegion()!).getByRole("button", { name: us.groupEncryption });
    fireEvent.click(button);
    const modal = screen.getByRole("dialog", { name: us.encryptionSingleTitle });
    expect(modal.textContent).not.toMatch(/group/i);
    expect(within(modal).getByText(us.encryptionLockHelpSingle)).toBeTruthy();
    expect(within(modal).getByText(us.noOfflineCopiesHelpSingle)).toBeTruthy();
    fireEvent.click(dialog().getByLabelText(us.encryptionLockLabel));
    fireEvent.click(dialog().getByLabelText(us.noOfflineCopiesLabel));
    fireEvent.click(dialog().getByRole("button", { name: t.save }));
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    expect(changes()).toEqual([
      { method: "PATCH", url: "/api/groups/1", body: { encryptionLocked: true } },
      { method: "PATCH", url: "/api/groups/1", body: { noOfflineCopies: true } },
    ]);
    await waitFor(() => expect(tile(us.colEncryptionLock)).toBe(us.encryptionLocked));
    expect(tile(us.colOfflineCopies)).toBe(us.offlineBlocked);
    await waitFor(() => expect(document.activeElement).toBe(within(encryptionRegion()!).getByRole("button", { name: us.groupEncryption })));
  });

  // The counter-check: with two groups the group's wording stays.
  // Counter-proof (with the zero-group test): show the section for
  // groups.length >= 1: this test fails; for groups.length <= 1: the
  // zero-group test fails.
  it("with two groups, shows no Encryption section, and the dialog names the group", async () => {
    serveGroups([group(1, "Default"), group(2, "Meier")]);
    render(<UsersPage />);
    await screen.findByRole("table", { name: us.groupsTitle });
    expect(encryptionRegion()).toBeNull();
    fireEvent.click(screen.getByRole("button", { name: us.groupActions("Default") }));
    fireEvent.click(screen.getByRole("menuitem", { name: us.groupEncryption }));
    const modal = screen.getByRole("dialog", { name: us.groupEncryptionTitle("Default") });
    expect(within(modal).getByText(us.encryptionLockHelp)).toBeTruthy();
    expect(within(modal).getByText(us.noOfflineCopiesHelp)).toBeTruthy();
    expect(us.encryptionLockHelp).toMatch(/group/);
  });

  it("without groups (the list failed), shows neither the Encryption nor the Groups section", async () => {
    serveGroups(null);
    render(<UsersPage />);
    await screen.findByRole("heading", { level: 1, name: t.usersTitle });
    await waitFor(() => expect(requests.some((r) => r.url === "/api/groups")).toBe(true));
    await screen.findByText("alice");
    expect(encryptionRegion()).toBeNull();
    expect(screen.queryByRole("region", { name: us.groupsTitle })).toBeNull();
  });

  // Counter-proof: drop the German encryptionSingleTitle (English text in
  // de): the German heading is not found.
  it("says it in German with one group, without the word group", async () => {
    applySettings({ language: "de", locale: "de" });
    try {
      const de = usersTextFor("de");
      serveGroups([group(1, "Default")]);
      render(<UsersPage />);
      const region = await screen.findByRole("region", { name: "Verschlüsselung" });
      fireEvent.click(within(region).getByRole("button", { name: de.groupEncryption }));
      const modal = screen.getByRole("dialog", { name: "Einstellungen zur Verschlüsselung" });
      expect(modal.textContent).not.toMatch(/gruppe/i);
      expect(within(modal).getByText(de.encryptionLockHelpSingle)).toBeTruthy();
      expect(within(modal).getByRole("checkbox", { name: "Keine Offline-Kopien" })).toBeTruthy();
      expect(within(modal).getByText(de.noOfflineCopiesHelpSingle)).toBeTruthy();
      expect(within(region).getByText("Offline-Kopien verschlüsselter Konten")).toBeTruthy();
    } finally {
      applySettings({ language: "en", locale: "en" });
    }
  });
});

describe("switching on for another user", () => {
  // pklnx/archivum#118: the user's page sends ?owner=. Counter-proof: drop
  // encodeURIComponent on the owner: the encoded-owner request differs.
  it("sends the owner as ?owner=, encoded, and nothing without one", async () => {
    await accountsApi.setEncryption("team", true, undefined, "bob");
    await accountsApi.setEncryption("a b", true, undefined, "ü b");
    await accountsApi.setEncryption("team", true);
    expect(changes()).toEqual([
      { method: "PUT", url: "/api/accounts/team/encryption?owner=bob", body: { on: true } },
      { method: "PUT", url: "/api/accounts/a%20b/encryption?owner=%C3%BC%20b", body: { on: true } },
      { method: "PUT", url: "/api/accounts/team/encryption", body: { on: true } },
    ]);
  });
});
