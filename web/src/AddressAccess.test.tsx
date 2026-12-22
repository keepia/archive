// Access by address on the owner's journal account page (pklnx/archivum#128,
// part 3): the list with the shared-address tag, the form with its
// defaults, the first day it refuses itself, the overlap warning, every
// refusal of the server in its text, Edit in place, Remove with the focus
// and the status, and a removed account (shorten and remove only).
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { Account, AccountsResponse, AddressAccess } from "./api";
import { AccountsPage } from "./AccountsPage";
import { addressTextFor } from "./addressText";
import { dateOfDay, formatCount, localDay } from "./format";
import { applySettings, messagesFor, t } from "./i18n";

const a = addressTextFor("en");

function journal(more: Partial<Account> = {}): Account {
  return {
    name: "journal", kind: "smtp", enabled: true, removed: false, purging: false, purge: null, host: "", port: 0, tls: "tls",
    username: "", includedFolders: [], excludedFolders: [], syncInterval: "default",
    folders: [{ name: "JOURNAL", messages: 4, lastSyncedAt: null, lastReconciledAt: null, delimiter: "/" }],
    goneMessages: 0, lastReconciledAt: null, addresses: ["archive@archive.example.com"], lastReceivedAt: null, fill: null, fills: [], firstReceived: null, sharedWith: [],
    sync: { state: "idle", lastRun: null, failureStreak: 0, failingSince: null, health: "ok", syncEvery: "6h0m0s", nextAt: null },
    addressAccess: [],
    ...more,
  };
}

const entry = (id: number, user: string, address: string, from: string, until: string | null, shared = false): AddressAccess => ({
  id, user, address, from, until, shared, source: "manual",
});

const data = (accounts: Account[]): AccountsResponse => ({
  accounts, shared: [], manage: true, syncInterval: "6h0m0s", syncIntervalMin: "5m0s", reconcileInterval: "", alertAfter: 3, smtp: { auth: "off" },
});

const json = (v: unknown, status = 200) => new Response(JSON.stringify(v), { status, headers: { "Content-Type": "application/json" } });
let requests: { method: string; url: string; body: unknown }[];
let answer: (url: string, method: string, body: unknown) => Response | undefined;

beforeEach(() => {
  requests = [];
  answer = () => undefined;
  vi.spyOn(globalThis, "fetch").mockImplementation(async (url, init) => {
    const method = init?.method ?? "GET";
    const body = typeof init?.body === "string" ? JSON.parse(init.body) : undefined;
    requests.push({ method, url: String(url), body });
    return answer(String(url), method, body) ?? new Response(null, { status: 204 });
  });
});

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  vi.useRealTimers();
  applySettings({ language: "en", locale: "en" });
  window.history.replaceState(null, "", "/");
  document.querySelectorAll(".flatpickr-calendar").forEach((c) => c.remove());
});

function show(acc: Account) {
  window.history.replaceState(null, "", `/?view=accounts&id=${acc.name}`);
  const reload = vi.fn();
  render(<AccountsPage accounts={{ data: data([acc]), error: "", reload }} admin={false} renamed={() => {}} showGone={() => {}} showAccount={() => {}} />);
  return { reload };
}

const section = () => within(screen.getByRole("region", { name: a.title }));
const changes = () => requests.filter((r) => r.method !== "GET");
type Flatpickr = { setDate: (dates: Date[], change: boolean) => void; clear: () => void };
const fpOf = (input: HTMLElement) => (input as unknown as { _flatpickr: Flatpickr })._flatpickr;
/** Picks a range in the calendar of the picker whose start field is labelled label. */
function pick(within: ReturnType<typeof section>, days: string[]) {
  const from = within.getByLabelText(a.from);
  act(() => (days.length ? fpOf(from).setDate(days.map(dateOfDay), true) : fpOf(from).clear()));
}
function fill(user: string, address: string) {
  fireEvent.change(section().getByLabelText(t.userName), { target: { value: user } });
  fireEvent.change(section().getByLabelText(a.address), { target: { value: address } });
}
const addButton = () => section().getByRole("button", { name: a.add });
/** The section's own alert (Carbon's fields have empty ones for their counters). */
const alertText = (w: { getAllByRole: ReturnType<typeof section>["getAllByRole"] } = section()) => w.getAllByRole("alert").find((e) => e.tagName === "P")?.textContent;

describe("the list", () => {
  it("shows each entry with its user, address and period, and tags a shared address", () => {
    show(journal({
      addressAccess: [
        entry(1, "carol", "info@ex.com", "2026-01-01", "2026-03-14", true),
        entry(2, "dave", "info@ex.com", "2026-03-10", null, true),
        entry(3, "bob", "bob@ex.com", "2026-03-01", null),
      ],
    }));
    expect(section().getByText(a.note)).toBeTruthy();
    expect(section().getByText(a.coverage)).toBeTruthy();
    const table = within(section().getByRole("table", { name: a.title }));
    const rows = table.getAllByRole("row").slice(1);
    expect(rows.map((r) => within(r).getByRole("rowheader").textContent)).toEqual(["carol", "dave", "bob"]);
    expect(within(rows[0]!).getByText(a.periodRange(localDay("2026-01-01"), localDay("2026-03-14")))).toBeTruthy();
    expect(within(rows[1]!).getByText(a.periodOpen(localDay("2026-03-10")))).toBeTruthy();
    // The two holders of info@ get the tag and the hint with their number; bob none.
    expect(within(rows[0]!).getByText(a.sharedTag)).toBeTruthy();
    expect(within(rows[1]!).getByText(a.sharedHint(2))).toBeTruthy();
    expect(within(rows[2]!).queryByText(a.sharedTag)).toBeNull();
    // Edit and Remove name the entry; their visible texts are Edit and Remove.
    const edit = within(rows[2]!).getByRole("button", { name: a.editLabel("bob", "bob@ex.com") });
    expect(edit.textContent).toBe(t.edit);
    expect(within(rows[2]!).getByRole("button", { name: a.removeLabel("bob", "bob@ex.com") }).textContent).toBe(t.remove);
    expect(section().queryByText(a.none)).toBeNull();
  });

  it("says when no one has access, and how far the envelopes are while the keys are filled in", () => {
    show(journal({ addressKeysLeft: 12345 }));
    expect(section().getByText(a.none)).toBeTruthy();
    expect(section().getByText(a.waiting(formatCount(12345)))).toBeTruthy();
    cleanup();
    show(journal());
    expect(screen.queryByText(/indexed its envelopes/)).toBeNull();
  });

  it("is not on an imap account's page", () => {
    show(journal({ kind: "imap", addressAccess: undefined }));
    expect(screen.queryByRole("region", { name: a.title })).toBeNull();
  });
});

describe("adding", () => {
  beforeEach(() => {
    vi.useFakeTimers({ toFake: ["Date"] });
    vi.setSystemTime(new Date("2026-05-04T09:00:00Z"));
  });

  it("starts from today, sends the days as typed and an open end, then says so and empties the form", async () => {
    answer = (_url, method, body) => (method === "POST" ? json({ ...(body as object), id: 9, shared: false, source: "manual", address: "anna@ex.com" }, 201) : undefined);
    const { reload } = show(journal());
    expect(section().getByLabelText(a.from)).toHaveProperty("value", "05/04/2026");
    expect(section().getByLabelText(a.until)).toHaveProperty("value", "");
    expect(section().getByText(a.fromHelp)).toBeTruthy();
    expect(section().getByText(a.untilHelp)).toBeTruthy();
    expect(addButton()).toHaveProperty("disabled", true);
    fill(" anna ", " Anna@Ex.com ");
    fireEvent.click(addButton());
    await waitFor(() => expect(section().getByRole("status").textContent).toBe(a.added("anna", "anna@ex.com")));
    expect(changes()).toEqual([
      { method: "POST", url: "/api/accounts/journal/address-access", body: { user: "anna", address: "Anna@Ex.com", from: "2026-05-04", until: null } },
    ]);
    expect(reload).toHaveBeenCalled();
    expect(section().getByLabelText(t.userName)).toHaveProperty("value", "");
    expect(section().getByLabelText(a.address)).toHaveProperty("value", "");
    expect(document.activeElement).toBe(section().getByLabelText(t.userName));
  });

  it("sends a picked range with its last day", async () => {
    answer = (_url, method, body) => (method === "POST" ? json({ ...(body as object), id: 9, shared: false, source: "manual" }, 201) : undefined);
    show(journal());
    fill("anna", "anna@ex.com");
    pick(section(), ["2026-01-01", "2026-03-31"]);
    fireEvent.submit(addButton().closest("form")!);
    await waitFor(() => expect(changes()).toHaveLength(1));
    expect(changes()[0]!.body).toEqual({ user: "anna", address: "anna@ex.com", from: "2026-01-01", until: "2026-03-31" });
  });

  it("refuses an empty first day itself, with the hint on the field and the focus there", async () => {
    show(journal());
    fill("anna", "anna@ex.com");
    pick(section(), []);
    fireEvent.click(addButton());
    const from = section().getByLabelText(a.from);
    await waitFor(() => expect(from.getAttribute("aria-invalid")).toBe("true"));
    expect(section().getByText(a.errFrom)).toBeTruthy();
    expect(document.activeElement).toBe(from);
    expect(changes()).toEqual([]);
  });

  it("warns before adding an address another user holds in an overlapping period, not for the same user or another period", () => {
    show(journal({ addressAccess: [entry(1, "carol", "info@ex.com", "2026-01-01", "2026-03-14")] }));
    const warning = () => section().queryByText(a.overlapWarning);
    fill("dave", "INFO@ex.com");
    pick(section(), ["2026-03-14"]);
    expect(warning()).toBeTruthy();
    pick(section(), ["2026-03-15"]);
    expect(warning()).toBeNull();
    pick(section(), ["2026-02-01", "2026-02-02"]);
    expect(warning()).toBeTruthy();
    fill("carol", "info@ex.com");
    expect(warning()).toBeNull();
    expect(changes()).toEqual([]);
  });

  // Each refusal of the server in its text, under the field it is about or
  // under the form; the typed values stay to correct them.
  const refusals: [string, Response, "user" | "address" | "form", string][] = [
    ["an unknown user", json({ error: "no such user in your group" }, 404), "user", t.shareNoUser("anna")],
    ["owner", json({ error: "owner", code: "owner" }, 409), "user", a.errSelf],
    ["auditor", json({ error: "auditor", code: "auditor" }, 409), "user", a.errAuditor],
    ["receiving", json({ error: "receiving", code: "receiving" }, 409), "address", a.errReceiving],
    ["overlap", json({ error: "overlap", code: "overlap" }, 409), "address", a.errOverlap],
    ["an invalid address", json({ error: "invalid address: one address such as anna@example.com, printable ASCII" }, 400), "address", a.errAddress],
    ["not_smtp", json({ error: "x", code: "not_smtp" }, 409), "form", a.errNotSmtp],
    ["removed", json({ error: "x", code: "removed" }, 409), "form", a.errRemoved],
    ["limit", json({ error: "x", code: "limit" }, 409), "form", a.errLimit],
    ["changed", json({ error: "x", code: "changed" }, 409), "form", a.errChanged],
    ["widen", json({ error: "x", code: "widen" }, 409), "form", a.errWiden],
    ["a period that ends before it starts", json({ error: "the last day must not be before the first" }, 400), "form", a.errPeriod],
  ];
  it.each(refusals)("shows %s", async (_name, res, field, text) => {
    answer = (_url, method) => (method === "POST" ? res : undefined);
    show(journal());
    fill("anna", "anna@ex.com");
    fireEvent.click(addButton());
    await waitFor(() => expect(section().getByText(text)).toBeTruthy());
    if (field === "form") {
      expect(alertText()).toBe(text);
    } else {
      const input = section().getByLabelText(field === "user" ? t.userName : a.address);
      expect(input.getAttribute("aria-invalid")).toBe("true");
      expect(document.activeElement).toBe(input);
    }
    expect(section().getByLabelText(t.userName)).toHaveProperty("value", "anna");
    expect(section().getByLabelText(a.address)).toHaveProperty("value", "anna@ex.com");
    expect(section().getByRole("status").textContent).toBe("");
  });
});

describe("editing and removing", () => {
  const three = () => [entry(1, "carol", "info@ex.com", "2026-01-01", "2026-03-14"), entry(2, "dave", "info@ex.com", "2026-03-15", null), entry(3, "bob", "bob@ex.com", "2026-03-01", null)];

  it("changes a period in place, says so and gives the focus back to Edit", async () => {
    answer = (_url, method, body) => (method === "PATCH" ? json({ ...entry(3, "bob", "bob@ex.com", "2026-03-01", null), ...(body as object) }) : undefined);
    const { reload } = show(journal({ addressAccess: three() }));
    fireEvent.click(section().getByRole("button", { name: a.editLabel("bob", "bob@ex.com") }));
    const form = within(section().getByRole("form", { name: a.editLabel("bob", "bob@ex.com") }));
    expect(form.getByLabelText(a.from)).toHaveProperty("value", "03/01/2026");
    expect(document.activeElement).toBe(form.getByLabelText(a.from));
    pick(form as ReturnType<typeof section>, ["2026-03-01", "2026-06-30"]);
    fireEvent.click(form.getByRole("button", { name: t.save }));
    await waitFor(() => expect(section().getByRole("status").textContent).toBe(a.changed));
    expect(changes()).toEqual([{ method: "PATCH", url: "/api/address-access/3", body: { from: "2026-03-01", until: "2026-06-30" } }]);
    expect(reload).toHaveBeenCalled();
    // The row shows the saved period before the reload brings it.
    const row = section().getByRole("row", { name: /bob/ });
    expect(within(row).getByText(a.periodRange(localDay("2026-03-01"), localDay("2026-06-30")))).toBeTruthy();
    expect(document.activeElement).toBe(section().getByRole("button", { name: a.editLabel("bob", "bob@ex.com") }));
  });

  it("Cancel closes the period without a request, back to Edit", () => {
    show(journal({ addressAccess: three() }));
    fireEvent.click(section().getByRole("button", { name: a.editLabel("carol", "info@ex.com") }));
    fireEvent.click(section().getByRole("button", { name: t.cancel }));
    expect(section().queryByRole("form", { name: a.editLabel("carol", "info@ex.com") })).toBeNull();
    expect(document.activeElement).toBe(section().getByRole("button", { name: a.editLabel("carol", "info@ex.com") }));
    expect(changes()).toEqual([]);
  });

  it("removes an entry: the status says so and the focus goes to the next row's Remove, then the previous one's, then the user field", async () => {
    show(journal({ addressAccess: three() }));
    fireEvent.click(section().getByRole("button", { name: a.removeLabel("dave", "info@ex.com") }));
    await waitFor(() => expect(section().getByRole("status").textContent).toBe(a.removed("dave", "info@ex.com")));
    expect(section().queryByRole("button", { name: a.removeLabel("dave", "info@ex.com") })).toBeNull();
    expect(document.activeElement).toBe(section().getByRole("button", { name: a.removeLabel("bob", "bob@ex.com") }));
    // The last row: the previous one's Remove.
    fireEvent.click(section().getByRole("button", { name: a.removeLabel("bob", "bob@ex.com") }));
    await waitFor(() => expect(section().getByRole("status").textContent).toBe(a.removed("bob", "bob@ex.com")));
    expect(document.activeElement).toBe(section().getByRole("button", { name: a.removeLabel("carol", "info@ex.com") }));
    // No row left: the user field, never the body.
    fireEvent.click(section().getByRole("button", { name: a.removeLabel("carol", "info@ex.com") }));
    await waitFor(() => expect(section().getByText(a.none)).toBeTruthy());
    expect(document.activeElement).toBe(section().getByLabelText(t.userName));
    expect(changes().map((r) => `${r.method} ${r.url}`)).toEqual(["DELETE /api/address-access/2", "DELETE /api/address-access/3", "DELETE /api/address-access/1"]);
  });

  // Counter-proof: render the status only together with its text: the
  // check of the empty status while the DELETE is pending fails.
  it("opens with no status; from the first Remove on the status line is in place before its text", async () => {
    let release!: (r: Response) => void;
    answer = (_url, method) => (method === "DELETE" ? (new Promise<Response>((r) => (release = r)) as unknown as Response) : undefined);
    show(journal({ addressAccess: three() }));
    expect(section().queryByRole("status")).toBeNull();
    fireEvent.click(section().getByRole("button", { name: a.removeLabel("bob", "bob@ex.com") }));
    expect(section().getByRole("status").textContent).toBe("");
    release(new Response(null, { status: 204 }));
    await waitFor(() => expect(section().getByRole("status").textContent).toBe(a.removed("bob", "bob@ex.com")));
  });

  it("keeps a row whose removal fails, with the error", async () => {
    answer = (_url, method) => (method === "DELETE" ? json({ error: "not found" }, 404) : undefined);
    show(journal({ addressAccess: three() }));
    fireEvent.click(section().getByRole("button", { name: a.removeLabel("bob", "bob@ex.com") }));
    await waitFor(() => expect(alertText()).toBe(t.failed("not found")));
    expect(section().getByRole("button", { name: a.removeLabel("bob", "bob@ex.com") })).toBeTruthy();
  });
});

describe("a removed account", () => {
  it("lists its entries to shorten or remove them, without the form; a longer period gets its text", async () => {
    answer = (_url, method) => (method === "PATCH" ? json({ error: "x", code: "widen" }, 409) : undefined);
    show(journal({ removed: true, addressAccess: [entry(1, "carol", "info@ex.com", "2026-01-01", "2026-03-14")] }));
    expect(section().getByText(a.removedNote)).toBeTruthy();
    expect(section().queryByLabelText(t.userName)).toBeNull();
    expect(section().queryByRole("button", { name: a.add })).toBeNull();
    fireEvent.click(section().getByRole("button", { name: a.editLabel("carol", "info@ex.com") }));
    const form = within(section().getByRole("form", { name: a.editLabel("carol", "info@ex.com") }));
    pick(form as ReturnType<typeof section>, ["2026-01-01", "2026-04-30"]);
    fireEvent.click(form.getByRole("button", { name: t.save }));
    await waitFor(() => expect(alertText(form)).toBe(a.errWiden));
  });

  it("after the last Remove the focus goes to the section's heading, which stays", async () => {
    show(journal({ removed: true, addressAccess: [entry(1, "carol", "info@ex.com", "2026-01-01", "2026-03-14")] }));
    fireEvent.click(section().getByRole("button", { name: a.removeLabel("carol", "info@ex.com") }));
    await waitFor(() => expect(section().getByText(a.none)).toBeTruthy());
    expect(document.activeElement).toBe(section().getByRole("heading", { name: a.title }));
  });
});

describe("in German", () => {
  it("speaks German, also in the refusal of an unknown user", async () => {
    applySettings({ language: "de", locale: "de" });
    const de = addressTextFor("de");
    answer = (_url, method) => (method === "POST" ? json({ error: "no such user in your group" }, 404) : undefined);
    show(journal({ addressAccess: [entry(1, "carol", "info@ex.com", "2026-01-01", null)] }));
    const region = within(screen.getByRole("region", { name: "Zugriff über Adressen" }));
    expect(region.getByRole("button", { name: "info@ex.com von carol entfernen" }).textContent).toBe("Entfernen");
    expect(region.getByText(de.periodOpen(localDay("2026-01-01")))).toBeTruthy();
    fireEvent.change(region.getByLabelText(messagesFor("de").userName), { target: { value: "kim" } });
    fireEvent.change(region.getByLabelText(de.address), { target: { value: "kim@ex.com" } });
    fireEvent.click(region.getByRole("button", { name: de.add }));
    await waitFor(() => expect(region.getByText(messagesFor("de").shareNoUser("kim"))).toBeTruthy());
  });
});
