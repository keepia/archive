// Shared accounts on the Accounts pages (#389, part 3): the owner's "Shared
// with" section on an account's page (share by exact user name, Remove),
// and the "Shared with you" table of the accounts other users shared.
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { Account, AccountsResponse, SharedAccount } from "./api";
import { AccountsPage } from "./AccountsPage";
import { day, localDay } from "./format";
import { addressTextFor } from "./addressText";
import { applySettings, messagesFor, t } from "./i18n";
import { recordDescriptionAtFocus } from "./test/focusDescription";

function account(name: string, more: Partial<Account> = {}): Account {
  return {
    name, kind: "imap", enabled: true, removed: false, purging: false, purge: null, host: "imap.example.com", port: 993, tls: "tls",
    username: `${name}@example.com`, includedFolders: [], excludedFolders: [], syncInterval: "default",
    folders: [{ name: "INBOX", messages: 4, lastSyncedAt: null, lastReconciledAt: null, delimiter: "/" }],
    goneMessages: 0, lastReconciledAt: null, addresses: [], lastReceivedAt: null, fill: null, fills: [], firstReceived: null, sharedWith: [],
    sync: { state: "idle", lastRun: null, failureStreak: 0, failingSince: null, health: "ok", syncEvery: "6h0m0s", nextAt: null },
    ...more,
  };
}

const sharedAccount = (owner: string, name: string, more: Partial<SharedAccount> = {}): SharedAccount => ({
  key: `${owner}/${name}`, name, owner, kind: "imap", enabled: true, removed: false,
  folders: [
    { name: "INBOX", messages: 3, lastSyncedAt: "2026-10-30T08:00:00Z", lastReconciledAt: null, delimiter: "/" },
    { name: "Sent", messages: 2, lastSyncedAt: "2026-10-30T09:00:00Z", lastReconciledAt: null, delimiter: "/" },
  ],
  ...more,
});

const data = (accounts: Account[], shared: SharedAccount[] = []): AccountsResponse => ({
  accounts, shared, manage: true, syncInterval: "6h0m0s", syncIntervalMin: "5m0s", reconcileInterval: "", alertAfter: 3, smtp: { auth: "off" },
});

const json = (v: unknown, status = 200) => new Response(JSON.stringify(v), { status, headers: { "Content-Type": "application/json" } });
let requests: { method: string; url: string }[];
let answer: (url: string, method: string) => Response | Promise<Response> | undefined;

beforeEach(() => {
  requests = [];
  answer = () => undefined;
  vi.spyOn(globalThis, "fetch").mockImplementation(async (url, init) => {
    const method = init?.method ?? "GET";
    requests.push({ method, url: String(url) });
    return answer(String(url), method) ?? new Response(null, { status: 204 });
  });
});

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  applySettings({ language: "en", locale: "en" });
  window.history.replaceState(null, "", "/");
});

function show(url: string, d: AccountsResponse) {
  window.history.replaceState(null, "", url);
  const reload = vi.fn();
  const showAccount = vi.fn();
  render(<AccountsPage accounts={{ data: d, error: "", reload }} admin={false} renamed={() => {}} showGone={() => {}} showAccount={showAccount} />);
  return { reload, showAccount };
}

const shares = () => within(screen.getByRole("region", { name: t.sharesTitle }));
const changes = () => requests.filter((r) => r.method !== "GET");

describe("Shared with, on the owner's account page", () => {
  it("lists the users with the day they got it, and Remove ends a share", async () => {
    const since = "2026-10-20T10:00:00Z";
    const { reload } = show("/?view=accounts&id=work", data([account("work", { sharedWith: [{ user: "pat", since }, { user: "jo", since }] })]));
    expect(shares().getByText(t.sharesNote)).toBeTruthy();
    expect(shares().getByText(t.sharesSince(day(since)), { selector: "li:first-child span span" })).toBeTruthy();
    const remove = shares().getByRole("button", { name: t.unshareLabel("pat") });
    expect(remove.textContent).toBe(t.remove);
    fireEvent.click(remove);
    await waitFor(() => expect(shares().getByRole("status").textContent).toBe(t.unshareDone("pat")));
    expect(changes()).toEqual([{ method: "DELETE", url: "/api/accounts/work/shares/pat" }]);
    expect(reload).toHaveBeenCalled();
    // The focus goes to the field, not to the body with the row gone.
    expect(document.activeElement).toBe(shares().getByLabelText(t.userName));
  });

  it("shares with the exact user name typed, with Enter or the button", async () => {
    const { reload } = show("/?view=accounts&id=my%20mail", data([account("my mail")]));
    expect(shares().getByText(t.sharesNone)).toBeTruthy();
    const share = shares().getByRole("button", { name: t.shareButton });
    expect(share).toHaveProperty("disabled", true);
    fireEvent.change(shares().getByLabelText(t.userName), { target: { value: " pat " } });
    fireEvent.submit(share.closest("form")!);
    await waitFor(() => expect(shares().getByRole("status").textContent).toBe(t.shareDone("pat")));
    expect(changes()).toEqual([{ method: "PUT", url: "/api/accounts/my%20mail/shares/pat" }]);
    expect(reload).toHaveBeenCalled();
    expect(shares().getByLabelText(t.userName)).toHaveProperty("value", "");
  });

  it("says when there is no such user, or the name is the owner's own", async () => {
    answer = (url, method) => (method === "PUT" ? (url.endsWith("/nobody") ? json({ error: "no such user" }, 404) : json({ error: "self" }, 400)) : undefined);
    show("/?view=accounts&id=work", data([account("work")]));
    const field = shares().getByLabelText(t.userName);
    fireEvent.change(field, { target: { value: "nobody" } });
    fireEvent.click(shares().getByRole("button", { name: t.shareButton }));
    await waitFor(() => expect(shares().getByText(t.shareNoUser("nobody"))).toBeTruthy());
    expect(field.getAttribute("aria-invalid")).toBe("true");
    // The name is kept to correct it.
    expect(field).toHaveProperty("value", "nobody");
    fireEvent.change(field, { target: { value: "me" } });
    fireEvent.click(shares().getByRole("button", { name: t.shareButton }));
    await waitFor(() => expect(shares().getByText(t.shareSelf)).toBeTruthy());
  });

  // The button is disabled while it sends, so the focus falls to the page
  // (pklnx/archivum#241). Counter-proofs: no focus() after a refusal: the
  // focus fails; setError without flushSync: the description fails.
  it("a refused share by button puts the focus on the field, described by its error", async () => {
    answer = (_url, method) => (method === "PUT" ? json({ error: "no such user" }, 404) : undefined);
    show("/?view=accounts&id=work", data([account("work")]));
    const field = shares().getByLabelText(t.userName);
    fireEvent.change(field, { target: { value: "nobody" } });
    const button = shares().getByRole("button", { name: t.shareButton });
    button.focus();
    const atFocus = recordDescriptionAtFocus();
    fireEvent.click(button);
    await waitFor(() => expect(document.activeElement).toBe(field));
    expect(atFocus.get(field)).toBe(t.shareNoUser("nobody"));
  });

  // Counter-proof: an unconditional focus().
  it("a refusal leaves a focus that has moved on where it is", async () => {
    let release!: (r: Response) => void;
    answer = (_url, method) => (method === "PUT" ? new Promise<Response>((r) => (release = r)) : undefined);
    const { reload } = show("/?view=accounts&id=work", data([account("work", { sharedWith: [{ user: "pat", since: "2026-10-20T10:00:00Z" }] })]));
    const field = shares().getByLabelText(t.userName);
    fireEvent.change(field, { target: { value: "nobody" } });
    fireEvent.submit(field.closest("form")!);
    const elsewhere = shares().getByRole("heading", { name: t.sharesTitle });
    elsewhere.focus();
    release(json({ error: "no such user" }, 404));
    await waitFor(() => expect(shares().getByText(t.shareNoUser("nobody"))).toBeTruthy());
    // The request is over, the focus decided.
    await waitFor(() => expect(reload).toHaveBeenCalled());
    await act(async () => {});
    expect(document.activeElement).toBe(elsewhere);
  });

  it("says that there is no such user in the owner's group, in English and German (#470)", () => {
    // The server gives one answer for an unknown name and for a user of
    // another group; the text must not suggest that the name is unknown
    // everywhere.
    expect(messagesFor("en").shareNoUser("kim")).toBe("There is no user named “kim” in your group.");
    expect(messagesFor("de").shareNoUser("kim")).toBe("In deiner Gruppe gibt es keinen Benutzer „kim“.");
  });

  it("lists a removed account's shares to end them, without the field", () => {
    show("/?view=accounts&id=old", data([account("old", { removed: true, sharedWith: [{ user: "pat", since: "2026-10-20T10:00:00Z" }] })]));
    expect(shares().getByText(t.sharesRemovedNote)).toBeTruthy();
    expect(shares().getByRole("button", { name: t.unshareLabel("pat") })).toBeTruthy();
    expect(shares().queryByLabelText(t.userName)).toBeNull();
  });

  it("is not there for an smtp account, nor for a removed one without shares", () => {
    show("/?view=accounts&id=journal", data([account("journal", { kind: "smtp", host: "", port: 0, username: "", addresses: ["a@archive.local"] }), account("old", { removed: true })]));
    expect(screen.queryByRole("region", { name: t.sharesTitle })).toBeNull();
    cleanup();
    show("/?view=accounts&id=old", data([account("old", { removed: true })]));
    expect(screen.queryByRole("region", { name: t.sharesTitle })).toBeNull();
  });

  it("speaks German", () => {
    applySettings({ language: "de", locale: "de" });
    const de = messagesFor("de");
    show("/?view=accounts&id=work", data([account("work", { sharedWith: [{ user: "pat", since: "2026-10-20T10:00:00Z" }] })]));
    const region = within(screen.getByRole("region", { name: "Geteilt mit" }));
    expect(region.getByRole("button", { name: "pat entfernen" }).textContent).toBe("Entfernen");
    expect(region.getByRole("button", { name: "Teilen" })).toBeTruthy();
    expect(region.getByText(de.sharesNote)).toBeTruthy();
  });
});

describe("Shared with you, on the accounts list", () => {
  it("lists the shared accounts with owner, type, messages and last sync, without a menu", () => {
    show("/?view=accounts", data([account("work")], [sharedAccount("anna", "work"), sharedAccount("ben", "old", { removed: true })]));
    const table = within(screen.getByRole("table", { name: t.sharedWithYou }));
    const rows = table.getAllByRole("row").slice(1);
    expect(rows).toHaveLength(2);
    const anna = within(rows[0]!);
    expect(anna.getByRole("link", { name: "work" }).getAttribute("href")).toBe("?account=anna%2Fwork");
    expect(anna.getByRole("cell", { name: "anna" })).toBeTruthy();
    expect(anna.getByRole("cell", { name: "5" })).toBeTruthy();
    // The newest of the folders' syncs (decision 15).
    expect(anna.getByText(/^Last sync /)).toBeTruthy();
    expect(anna.queryByRole("button", { name: /^Actions/ })).toBeNull();
    expect(within(rows[1]!).getByText(t.removed)).toBeTruthy();
    expect(screen.getByText(t.sharedWithYouNote)).toBeTruthy();
  });

  it("opens a shared account's mail by owner/name", () => {
    const { showAccount } = show("/?view=accounts", data([], [sharedAccount("anna", "work")]));
    // A user without own accounts still sees what was shared.
    expect(screen.getByText(t.noAccounts)).toBeTruthy();
    fireEvent.click(within(screen.getByRole("table", { name: t.sharedWithYou })).getByRole("link", { name: "work" }));
    expect(showAccount).toHaveBeenCalledWith("anna/work");
  });

  it("is not there without shared accounts", () => {
    show("/?view=accounts", data([account("work")]));
    expect(screen.queryByRole("table", { name: t.sharedWithYou })).toBeNull();
    expect(screen.queryByText(t.sharedWithYou)).toBeNull();
  });
});

// A journal account read by address (pklnx/archivum#128, part 3) in "Shared
// with you": the Access column, the reader's addresses and periods, the
// note for a shared address and the note under the table. Counter-proofs:
// show "Whole account" for every row: the journal row fails; leave out
// the reader note: its check fails; show othersToo for every address: the
// jordan@ check fails.
describe("Shared with you, an account read by address", () => {
  const ad = addressTextFor("en");
  const journal = sharedAccount("demo", "journal", {
    kind: "smtp",
    folders: [{ name: "JOURNAL", messages: 2, lastSyncedAt: null, lastReconciledAt: null, delimiter: "/" }],
    byAddress: true,
    addresses: [
      { address: "jordan@example.com", from: "2026-01-01", until: null, shared: false },
      { address: "info@example.com", from: "2026-02-01", until: "2026-02-28", shared: true },
    ],
  });

  it("says By address with the reader's addresses and periods, Whole account for a share, and what reading by address opens", () => {
    show("/?view=accounts", data([], [sharedAccount("anna", "work"), journal]));
    const table = within(screen.getByRole("table", { name: t.sharedWithYou }));
    expect(table.getByRole("columnheader", { name: ad.accessColumn })).toBeTruthy();
    const [work, row] = table.getAllByRole("row").slice(1).map((r) => within(r));
    expect(work!.getByRole("cell", { name: ad.wholeAccount })).toBeTruthy();
    expect(row!.getByRole("link", { name: "journal" }).getAttribute("href")).toBe("?account=demo%2Fjournal");
    expect(row!.getByText(ad.byAddress)).toBeTruthy();
    const list = within(row!.getByRole("list", { name: ad.yourAddresses }));
    const items = list.getAllByRole("listitem");
    expect(items.map((i) => i.querySelector("span")?.textContent)).toEqual(["jordan@example.com", "info@example.com"]);
    expect(within(items[0]!).getByText(ad.periodOpen(localDay("2026-01-01")))).toBeTruthy();
    expect(within(items[1]!).getByText(ad.periodRange(localDay("2026-02-01"), localDay("2026-02-28")))).toBeTruthy();
    expect(within(items[0]!).queryByText(ad.othersToo)).toBeNull();
    expect(within(items[1]!).getByText(ad.othersToo)).toBeTruthy();
    expect(screen.getByText(ad.readerNote)).toBeTruthy();
  });

  it("has no reader note without an account read by address", () => {
    show("/?view=accounts", data([], [sharedAccount("anna", "work")]));
    expect(screen.queryByText(ad.readerNote)).toBeNull();
  });

  it("speaks German", () => {
    applySettings({ language: "de", locale: "de" });
    const de = addressTextFor("de");
    show("/?view=accounts", data([], [journal]));
    expect(screen.getByRole("columnheader", { name: "Zugriff" })).toBeTruthy();
    expect(screen.getByText("Über Adressen")).toBeTruthy();
    expect(screen.getByRole("list", { name: "Deine Adressen" })).toBeTruthy();
    expect(screen.getByText(de.readerNote)).toBeTruthy();
  });
});
