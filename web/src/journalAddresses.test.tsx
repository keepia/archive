// Exchange Online journal addresses in the web UI (keepia/archive#21,
// part 3): their section on an smtp account's page (list, a new address
// shown once with its journal rule, revoke, the setup lines and what keeps
// Exchange Online from delivering), kept apart from the SMTP secrets, their
// kind in the admins' list, the hint after a lock, and both languages.
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { Account, AccountsResponse, ManagedUser } from "./api";
import { AccountsPage } from "./AccountsPage";
import { shortDate } from "./format";
import { applySettings, languages, t } from "./i18n";
import { exchangeSetup, hostedHost, journalRuleLine } from "./journalSetup";
import type { AdminSMTPCredential, SMTPCredential } from "./smtpApi";
import { smtpText, smtpTextFor } from "./smtpText";
import { UsersPage } from "./UsersPage";

/** A journal address's part before the @, made at run time so that no literal looks like one. */
function madeUpLocalPart(): string {
  const alphabet = "abcdefghijklmnopqrstuvwxyz234567";
  return "journal-" + Array.from(crypto.getRandomValues(new Uint8Array(52)), (b) => alphabet[b % 32]).join("");
}

/** The SMTP server's host name: not the guide's hosted one, so that a section ignoring it shows. */
const host = "mx.archive.example";

function smtpAccount(): Account {
  return {
    name: "journal", kind: "smtp", enabled: true, removed: false, purging: false, purge: null, host: "", port: 0, tls: "tls", username: "",
    includedFolders: [], excludedFolders: [], syncInterval: "default", folders: [], goneMessages: 0, lastReconciledAt: null,
    addresses: ["archive@archive.local"], lastReceivedAt: null, fill: null, fills: [], firstReceived: null, sharedWith: [],
    sync: { state: "idle", lastRun: null, failureStreak: 0, failingSince: null, health: "ok", syncEvery: null, nextAt: null },
  };
}

const data = (smtp: AccountsResponse["smtp"]): AccountsResponse => ({
  accounts: [smtpAccount()], manage: true, shared: [], syncInterval: "6h0m0s", syncIntervalMin: "5m0s", reconcileInterval: "", alertAfter: 3, smtp,
});

const on: AccountsResponse["smtp"] = { auth: "required", microsoft: true, hostname: host };

function credential(id: number, kind: SMTPCredential["kind"], hint: string, more: Partial<SMTPCredential> = {}): SMTPCredential {
  return { id, kind, hint, createdAt: "2026-10-20T08:00:00Z", expiresAt: null, lastUsedAt: null, revokedAt: null, state: "active", ...more };
}

let requests: { method: string; url: string; body: string }[];
let listed: SMTPCredential[];
let all: AdminSMTPCredential[];
let local: string;
/** Whether the answer to a new journal address has the whole address (the SMTP server is on). */
let withAddress: boolean;
let lockAnswer: { smtpCredentialsActive: number; smtpJournalAddressesActive: number };
const json = (v: unknown, status = 200) => new Response(JSON.stringify(v), { status, headers: { "Content-Type": "application/json" } });
const changes = () => requests.filter((r) => r.method !== "GET");

beforeEach(() => {
  requests = [];
  listed = [credential(3, "login", "abcd"), credential(5, "journal", "q7rz")];
  all = [];
  local = madeUpLocalPart();
  withAddress = true;
  lockAnswer = { smtpCredentialsActive: 0, smtpJournalAddressesActive: 0 };
  vi.spyOn(globalThis, "fetch").mockImplementation(async (url, init) => {
    const method = init?.method ?? "GET";
    const u = String(url);
    requests.push({ method, url: u, body: init?.body ? String(init.body) : "" });
    if (method === "GET" && u === "/api/accounts/journal/smtp-credentials") return json({ username: "smtp-7", credentials: listed });
    if (method === "POST" && u === "/api/accounts/journal/smtp-credentials")
      return json(
        {
          username: "smtp-7", secret: local, ...(withAddress && { address: `${local}@${host}` }),
          credential: credential(6, "journal", local.slice(-4)), previous: [{ id: 5, expiresAt: "2026-10-30T08:00:00Z" }],
        },
        201,
      );
    if (method === "GET" && u === "/api/profile/2fa") return json({ enabled: false });
    if (method === "GET" && u === "/api/admin/smtp-credentials") return json({ credentials: all });
    if (method === "GET" && u === "/api/users") return json({ users });
    if (method === "GET" && u === "/api/groups") return json({ groups: [] });
    if (method === "GET" && u === "/api/api-keys") return json({ keys: [] });
    if (method === "PATCH" && u.startsWith("/api/users/")) return json(lockAnswer);
    return new Response(null, { status: 204 });
  });
});

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  window.history.replaceState(null, "", "/");
  localStorage.clear();
  sessionStorage.clear();
  applySettings({ language: "en", locale: "en" });
});

function accountPage(smtp: AccountsResponse["smtp"] = on, admin = true) {
  window.history.replaceState(null, "", "/?view=accounts&id=journal");
  render(<AccountsPage accounts={{ data: data(smtp), error: "", reload: () => {} }} admin={admin} renamed={() => {}} showGone={() => {}} showAccount={() => {}} />);
}

const region = (name: string) => within(screen.getByRole("region", { name }));
const dialog = () => within(screen.getByRole("dialog"));
const firstCells = (name: string) =>
  region(name)
    .getAllByRole("row")
    .slice(1)
    .map((r) => within(r).getAllByRole("cell")[0]!.textContent);

/** Opens New journal address, gives the password and creates it. */
async function createAddress() {
  const st = smtpText();
  const section = region(st.journalTitle);
  await section.findByText("journal-…q7rz");
  fireEvent.click(section.getByRole("button", { name: st.newJournal }));
  fireEvent.change(dialog().getByLabelText(t.currentPassword), { target: { value: "pw-of-the-admin" } });
  fireEvent.click(dialog().getByRole("button", { name: st.createJournal }));
  await waitFor(() => expect(dialog().getByText(st.journalCreated)).toBeTruthy());
}

describe("the journal addresses of an smtp account", () => {
  it("lists them apart from the secrets, with Revoke only for those that still work", async () => {
    const st = smtpText();
    listed = [
      credential(9, "journal", "efgh"),
      credential(8, "login", "abcd"),
      credential(7, "journal", "wxyz", { state: "expiring", expiresAt: "2026-10-27T08:00:00Z", lastUsedAt: "2026-10-21T08:00:00Z" }),
      credential(6, "journal", "mnop", { state: "revoked", revokedAt: "2026-10-19T08:00:00Z" }),
    ];
    accountPage();
    await region(st.journalTitle).findByText("journal-…efgh");
    expect(firstCells(st.journalTitle)).toEqual(["journal-…efgh", "journal-…wxyz", "journal-…mnop"]);
    expect(firstCells(st.title)).toEqual(["mas_…abcd"]);
    const rows = region(st.journalTitle).getAllByRole("row").slice(1);
    expect(rows.map((r) => within(r).getAllByRole("cell")[1]!.textContent)).toEqual(["active", "expiring", "revoked"].map(st.state));
    expect(region(st.journalTitle).getAllByRole("button", { name: /^Revoke/ }).map((b) => b.getAttribute("aria-label"))).toEqual([
      st.journalRevokeLabel("efgh"),
      st.journalRevokeLabel("wxyz"),
    ]);
    // Nothing of the path is blocked and the host name is known: no hint.
    for (const hint of [st.journalSmtpOff, st.journalAuthOff, st.journalMicrosoftOff, st.journalHostnameUnset])
      expect(screen.queryByText(hint)).toBeNull();
  });

  it("shows the Exchange Online lines with the SMTP server's host name", async () => {
    const st = smtpText();
    accountPage();
    const section = region(st.journalTitle);
    await section.findByText("journal-…q7rz");
    expect(section.getByText(st.journalSetup)).toBeTruthy();
    const lines = section.getByText(/^# Exchange Online PowerShell/);
    expect(lines.textContent).toBe(exchangeSetup(host));
    expect(lines.textContent).toContain(`-SmartHosts ${host} -TlsSettings DomainValidation -TlsDomain ${host}`);
    expect(lines.textContent).toContain(`-JournalEmailAddress "journal-…@${host}"`);
    expect(lines.textContent).not.toContain(hostedHost);
    expect(section.getByText(st.journalSetupNote(host), { exact: false })).toBeTruthy();
    expect(section.getByRole("link", { name: t.journalingGuide }).getAttribute("href")).toMatch(/journaling\.md#exchange-online$/);
  });

  it("shows the guide's host name while the SMTP server knows none", async () => {
    const st = smtpText();
    accountPage({ auth: "required", microsoft: true });
    const section = region(st.journalTitle);
    await section.findByText("journal-…q7rz");
    expect(section.getByText(/^# Exchange Online PowerShell/).textContent).toBe(exchangeSetup(hostedHost));
    expect(section.getByText(st.journalSetupNote(hostedHost), { exact: false })).toBeTruthy();
    // KEEPIA_ARCHIVE_SMTP_HOSTNAME is not set: the section says so (keepia/archive#85).
    expect(section.getByText(st.journalHostnameUnset)).toBeTruthy();
  });

  it("says what keeps Exchange Online from delivering", async () => {
    const st = smtpText();
    for (const [smtp, hint] of [
      [null, st.journalSmtpOff],
      [{ auth: "off" }, st.journalAuthOff],
      [{ auth: "required", microsoft: false, hostname: host }, st.journalMicrosoftOff],
    ] as const) {
      accountPage(smtp);
      expect(await region(st.journalTitle).findByText(hint)).toBeTruthy();
      // With the server off, that is the only reason given; the host name
      // note is for a server that runs without one.
      if (smtp === null) expect(screen.queryByText(st.journalHostnameUnset)).toBeNull();
      cleanup();
    }
  });

  it("is only on an admin's page", async () => {
    accountPage(on, false);
    await screen.findByRole("heading", { level: 1, name: "journal" });
    expect(screen.queryByRole("region", { name: smtpText().journalTitle })).toBeNull();
    expect(requests.filter((r) => r.url.includes("smtp-credentials"))).toEqual([]);
  });

  it("creates an address with the password and shows it once, only in the dialog", async () => {
    const st = smtpText();
    accountPage();
    await createAddress();
    // The grace choice is the journal address's: the account has a current one.
    expect(changes()).toEqual([
      {
        method: "POST", url: "/api/accounts/journal/smtp-credentials",
        body: JSON.stringify({ currentPassword: "pw-of-the-admin", code: "", graceDays: 7, kind: "journal" }),
      },
    ]);
    const address = `${local}@${host}`;
    expect(dialog().getByText(address)).toBeTruthy();
    expect(dialog().getByText(journalRuleLine(address))).toBeTruthy();
    expect(dialog().getByText(st.previousJournalExpires(shortDate("2026-10-30T08:00:00Z")))).toBeTruthy();
    // No user name and no password map line: they are a secret's.
    expect(dialog().queryByText("smtp-7")).toBeNull();
    expect(dialog().queryByText(st.mapLine)).toBeNull();
    // The list reloads behind the dialog; nothing outside it has the address.
    await waitFor(() => expect(requests.filter((r) => r.method === "GET" && r.url.endsWith("/smtp-credentials"))).toHaveLength(2));
    const outside = [...document.body.children].filter((el) => !el.querySelector("[role=dialog]"));
    expect(outside.map((el) => el.innerHTML).join("")).not.toContain(local);

    fireEvent.click(dialog().getByRole("button", { name: t.done }));
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    // Gone from the page, the URL, the history entry and the storage, and
    // no request ever carried it: only the answer to its creation had it.
    expect(document.body.innerHTML).not.toContain(local);
    expect(window.location.href).not.toContain(local);
    expect(JSON.stringify(window.history.state ?? null)).not.toContain(local);
    const stored = [localStorage, sessionStorage].flatMap((s) => Object.keys(s).map((k) => `${k}=${s.getItem(k) ?? ""}`));
    expect(stored.join("\n")).not.toContain(local);
    expect(requests.map((r) => `${r.url} ${r.body}`).join("\n")).not.toContain(local);
    // Opening the dialog again starts empty.
    fireEvent.click(region(st.journalTitle).getByRole("button", { name: st.newJournal }));
    expect(screen.getByRole("dialog").innerHTML).not.toContain(local);
  });

  it("drops the address when the dialog closes with Escape", async () => {
    accountPage();
    await createAddress();
    expect(dialog().getByText(`${local}@${host}`)).toBeTruthy();
    fireEvent.keyDown(screen.getByRole("dialog"), { key: "Escape" });
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    expect(document.body.innerHTML).not.toContain(local);
  });

  it("shows the part before the @ alone while the server knows no host name", async () => {
    const st = smtpText();
    withAddress = false;
    // The SMTP server off, and on without KEEPIA_ARCHIVE_SMTP_HOSTNAME (keepia/archive#85).
    for (const smtp of [null, { auth: "required", microsoft: true }] as const) {
      accountPage(smtp);
      await createAddress();
      expect(within(dialog().getByLabelText(st.journalLocalPart)).getByText(local)).toBeTruthy();
      expect(dialog().queryByText(st.journalRuleLine)).toBeNull();
      cleanup();
    }
  });

  it("offers the grace of the kind that has a current one", async () => {
    const st = smtpText();
    // A current journal address, no current secret: New secret has no
    // grace choice, New journal address has one.
    listed = [credential(5, "journal", "q7rz"), credential(3, "login", "abcd", { state: "revoked", revokedAt: "2026-10-19T08:00:00Z" })];
    accountPage();
    await region(st.journalTitle).findByText("journal-…q7rz");
    fireEvent.click(region(st.title).getByRole("button", { name: st.newSecret }));
    expect(dialog().queryByLabelText(st.grace)).toBeNull();
    fireEvent.click(dialog().getByRole("button", { name: t.cancel }));
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    fireEvent.click(region(st.journalTitle).getByRole("button", { name: st.newJournal }));
    expect((dialog().getByLabelText(st.journalGrace) as HTMLSelectElement).value).toBe("7");
    fireEvent.click(dialog().getByRole("button", { name: t.cancel }));
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());

    // And the reverse: a current secret only.
    cleanup();
    listed = [credential(3, "login", "abcd")];
    accountPage();
    expect(await region(st.journalTitle).findByText(st.journalNone)).toBeTruthy();
    fireEvent.click(region(st.journalTitle).getByRole("button", { name: st.newJournal }));
    expect(dialog().queryByLabelText(st.journalGrace)).toBeNull();
  });

  it("revokes an address after asking", async () => {
    const st = smtpText();
    accountPage();
    const section = region(st.journalTitle);
    await section.findByText("journal-…q7rz");
    fireEvent.click(section.getByRole("button", { name: st.journalRevokeLabel("q7rz") }));
    expect(dialog().getByText(st.journalRevokeTitle("q7rz"))).toBeTruthy();
    expect(dialog().getByText(st.journalRevokeText)).toBeTruthy();
    expect(changes()).toEqual([]);
    fireEvent.click(dialog().getByRole("button", { name: st.revoke }));
    await waitFor(() => expect(changes()).toEqual([{ method: "DELETE", url: "/api/accounts/journal/smtp-credentials/5", body: "" }]));
    expect(await section.findByText(st.journalRevoked("q7rz"))).toBeTruthy();
    expect(document.activeElement).toBe(screen.getByRole("heading", { level: 2, name: st.journalTitle }));
  });
});

function user(name: string, more: Partial<ManagedUser> = {}): ManagedUser {
  return {
    name, admin: false, locked: false, mustChangePassword: false, twoFactorEnabled: false, passkeys: 0, apiKeys: 0, accounts: 1,
    failingAccounts: 0, createdAt: "2026-10-01T00:00:00Z", lastLoginAt: null, self: false, group: { id: 1, name: "Default" }, ...more,
  };
}
const users = [user("alice", { admin: true, self: true }), user("bob")];

function admin(c: SMTPCredential): AdminSMTPCredential {
  return { ...c, account: "journal", username: "smtp-7", owner: "bob", accountRemoved: false };
}

describe("journal addresses on the Users page", () => {
  function usersPage(path = "/?view=users") {
    window.history.replaceState(null, "", path);
    render(<UsersPage />);
  }

  it("lists them with their kind next to the secrets, and revokes them", async () => {
    const st = smtpText();
    all = [admin(credential(3, "login", "abcd")), admin(credential(5, "journal", "q7rz"))];
    usersPage();
    const section = within(await screen.findByRole("region", { name: st.adminTitle }));
    const rows = section.getAllByRole("row").slice(1);
    expect(within(rows[0]!).getAllByRole("cell").map((c) => c.textContent)).toEqual(expect.arrayContaining([st.kind("login"), "mas_…abcd"]));
    expect(within(rows[1]!).getAllByRole("cell").map((c) => c.textContent)).toEqual(expect.arrayContaining([st.kind("journal"), "journal-…q7rz"]));
    fireEvent.click(section.getByRole("button", { name: st.journalRevokeLabel("q7rz") }));
    expect(dialog().getByText(st.journalRevokeTitle("q7rz"))).toBeTruthy();
    fireEvent.click(dialog().getByRole("button", { name: st.revoke }));
    await waitFor(() => expect(changes()).toEqual([{ method: "DELETE", url: "/api/admin/smtp-credentials/5", body: "" }]));
    expect(await section.findByText(st.journalRevoked("q7rz"))).toBeTruthy();
  });

  it("names the secrets and journal addresses that still work after a lock apart", async () => {
    const st = smtpText();
    all = [admin(credential(3, "login", "abcd")), admin(credential(5, "journal", "q7rz"))];
    lockAnswer = { smtpCredentialsActive: 3, smtpJournalAddressesActive: 1 };
    usersPage("/?view=users&id=bob");
    await screen.findByRole("heading", { level: 1, name: "bob" });
    fireEvent.click(screen.getByRole("button", { name: t.userActions("bob") }));
    fireEvent.click(screen.getByRole("menuitem", { name: t.lock }));
    fireEvent.click(dialog().getByRole("button", { name: t.lock }));
    const hint = await screen.findByText(st.lockHint("bob", 2, 1));
    expect(hint.textContent).toMatch(/^2 SMTP secrets and 1 journal address of smtp accounts/);
    cleanup();

    // Journal addresses alone are no secrets.
    lockAnswer = { smtpCredentialsActive: 1, smtpJournalAddressesActive: 1 };
    usersPage("/?view=users&id=bob");
    await screen.findByRole("heading", { level: 1, name: "bob" });
    fireEvent.click(screen.getByRole("button", { name: t.userActions("bob") }));
    fireEvent.click(screen.getByRole("menuitem", { name: t.lock }));
    fireEvent.click(dialog().getByRole("button", { name: t.lock }));
    expect((await screen.findByText(st.lockHint("bob", 0, 1))).textContent).toMatch(/^1 journal address of smtp accounts/);
  });
});

describe("journal address texts", () => {
  it("translates every text", () => {
    const en = smtpTextFor("en");
    for (const l of languages) {
      const other = smtpTextFor(l);
      expect(Object.keys(other).sort(), l).toEqual(Object.keys(en).sort());
      for (const key of Object.keys(en) as (keyof typeof en)[]) {
        expect(typeof other[key], `${l}.${key}`).toBe(typeof en[key]);
        if (typeof other[key] === "string") expect(other[key], `${l}.${key}`).not.toBe("");
        // The journal texts are new: none is left in English.
        if (l !== "en" && /^(journal|newJournal|createJournal|previousJournal|admin|colKind|colAddress|colCredential)/.test(key) && typeof other[key] === "string")
          expect(other[key], `${l}.${key}`).not.toBe(en[key]);
      }
    }
    expect(smtpTextFor("de").lockHint("bob", 2, 1)).toMatch(/^2 SMTP-Secrets und 1 Journal-Adresse von Journaling-Konten/);
  });

  it("shows the section in German", async () => {
    applySettings({ language: "de", locale: "de" });
    const de = smtpTextFor("de");
    accountPage({ auth: "required", microsoft: false, hostname: host });
    const section = within(await screen.findByRole("region", { name: de.journalTitle }));
    expect(await section.findByText("journal-…q7rz")).toBeTruthy();
    expect(section.getByText(de.journalIntro)).toBeTruthy();
    expect(section.getByText(de.journalMicrosoftOff)).toBeTruthy();
    expect(section.getByRole("button", { name: de.newJournal })).toBeTruthy();
    expect(section.getByRole("button", { name: de.journalRevokeLabel("q7rz") })).toBeTruthy();
    expect(section.getByText(de.journalSetup)).toBeTruthy();
    expect(section.queryByText(de.journalHostnameUnset)).toBeNull();
    cleanup();

    // Without KEEPIA_ARCHIVE_SMTP_HOSTNAME (keepia/archive#85).
    accountPage({ auth: "required", microsoft: true });
    const unset = within(await screen.findByRole("region", { name: de.journalTitle }));
    expect(unset.getByText(de.journalHostnameUnset)).toBeTruthy();
  });
});
