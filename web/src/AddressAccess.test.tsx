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
import { resetTyping, speakDelay, typingPause } from "./spokenError";
import { recordDescriptionAtFocus } from "./test/focusDescription";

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
let answer: (url: string, method: string, body: unknown) => Response | Promise<Response> | undefined;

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
  for (const c of cleanups.splice(0)) c();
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
/** Sets Received from to days[0] and Received until to days[1] through their calendars (empty without). */
function pick(within: ReturnType<typeof section>, days: string[]) {
  for (const [i, label] of [a.from, a.until].entries()) {
    const fp = fpOf(within.getByLabelText(label));
    act(() => (days[i] ? fp.setDate([dateOfDay(days[i])], true) : fp.clear()));
  }
}
/** Focuses a day field (its calendar opens), shows the month of label and clicks that day in the calendar. */
function clickDay(field: HTMLElement, label: string) {
  act(() => field.focus());
  const fp = fpOf(field) as unknown as { jumpToDate: (d: Date) => void; open: () => void; isOpen: boolean; calendarContainer: HTMLElement };
  if (!fp.isOpen) act(() => fp.open());
  act(() => fp.jumpToDate(new Date(label)));
  const open = fp.calendarContainer;
  const day = [...(open?.querySelectorAll<HTMLElement>(".flatpickr-day:not(.prevMonthDay):not(.nextMonthDay)") ?? [])].find((d) => d.getAttribute("aria-label")?.endsWith(`, ${label}`));
  if (!day) throw new Error(`no day ${label} in an open calendar`);
  fireEvent.click(day);
  act(() => field.blur());
}
function fill(user: string, address: string) {
  fireEvent.change(section().getByLabelText(t.userName), { target: { value: user } });
  fireEvent.change(section().getByLabelText(a.address), { target: { value: address } });
}
const addButton = () => section().getByRole("button", { name: a.add });
let cleanups: (() => void)[] = [];
/**
 * Presses Edit and lets the edit form focus Received from: it does in a
 * microtask after Carbon's DatePicker has settled (pklnx/archivum#235).
 */
const openEdit = (button: HTMLElement) => act(async () => void fireEvent.click(button));
/** The next task: a message through a channel of its own. */
const nextTask = () =>
  new Promise<void>((resolve) => {
    const channel = new MessageChannel();
    channel.port1.onmessage = () => {
      channel.port1.close();
      resolve();
    };
    channel.port2.postMessage(0);
  });
/**
 * Waits for the first focus on an input that matches, then records until
 * the next task: its value and whether it has a calendar at the focus, every
 * write to its value, whether its flatpickr instance is still the one of the
 * focus, and whether the calendar is open then.
 */
function probeFocusUntilNextTask(match: (el: HTMLInputElement) => boolean) {
  return new Promise<{ value: string; calendar: boolean; writes: string[]; sameCalendar: boolean; openAfter: boolean }>((resolve) => {
    const record = (e: FocusEvent) => {
      const el = e.target as HTMLInputElement;
      if (!(el instanceof HTMLInputElement) || !match(el)) return;
      document.removeEventListener("focusin", record);
      const own = Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value")!;
      const writes: string[] = [];
      Object.defineProperty(el, "value", {
        configurable: true,
        get: () => own.get!.call(el),
        set: (v: string) => {
          writes.push(v);
          own.set!.call(el, v);
        },
      });
      const fp = fpOf(el) as unknown as { isOpen: boolean } | undefined;
      const atFocus = { value: el.value, calendar: !!fp };
      void nextTask().then(() => {
        delete (el as unknown as Record<string, unknown>).value;
        const now = fpOf(el) as unknown as { isOpen: boolean } | undefined;
        resolve({ ...atFocus, writes, sameCalendar: !!fp && now === fp, openAfter: !!now?.isOpen });
      });
    };
    document.addEventListener("focusin", record);
    cleanups.push(() => document.removeEventListener("focusin", record));
  });
}
/** A row's user (the row header's first line). */
const userOf = (row: HTMLElement) => row.querySelector("th .address-access__lines > span:first-child")?.textContent;
/** A row's cells from 42rem up (address, period); below, the same as lines under the user (app-narrow-only). */
const wide = (row: HTMLElement, i: 0 | 1) => within(row.querySelectorAll<HTMLElement>("td.app-wide-only")[i]!);
/** The section's own alert (Carbon's fields have empty ones for their counters). */
const alertText = (w: { getAllByRole: ReturnType<typeof section>["getAllByRole"] } = section()) => w.getAllByRole("alert").find((e) => e.tagName === "P")?.textContent;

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
    expect(rows.map(userOf)).toEqual(["carol", "dave", "bob"]);
    expect(wide(rows[0]!, 1).getByText(a.periodRange(localDay("2026-01-01"), localDay("2026-03-14")))).toBeTruthy();
    expect(wide(rows[1]!, 1).getByText(a.periodOpen(localDay("2026-03-10")))).toBeTruthy();
    // The two holders of info@ get the tag and the hint with their number; bob none.
    expect(wide(rows[0]!, 0).getByText(a.sharedTag)).toBeTruthy();
    expect(wide(rows[1]!, 0).getByText(a.sharedHint(2))).toBeTruthy();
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

  it.each(refusals)("shows %s", async (_name, res, field, text) => {
    answer = (_url, method) => (method === "POST" ? res.clone() : undefined);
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

  // pklnx/archivum#234: Safari with VoiceOver reads a field's error only
  // through aria-describedby, and only what is there when the focus lands.
  // Counter-proofs: fields.tsx re-exporting Carbon's TextInput (the error is
  // only in aria-errormessage), or setError without flushSync in add() (the
  // focus moves before the error is in the DOM): the recorded text lacks it.
  it.each(refusals.filter((r) => r[2] !== "form"))("%s: the field is described by its error when the focus lands on it", async (_name, res, field, text) => {
    answer = (_url, method) => (method === "POST" ? res.clone() : undefined);
    show(journal());
    fill("anna", "anna@ex.com");
    const atFocus = recordDescriptionAtFocus();
    fireEvent.click(addButton());
    await waitFor(() => expect(section().getByText(text)).toBeTruthy());
    const input = section().getByLabelText(field === "user" ? t.userName : a.address);
    expect(atFocus.get(input)).toContain(text);
  });
});

// pklnx/archivum#268: a refusal that moves the focus to a text field is said
// once more after it (spokenError.tsx), because VoiceOver reads that field's
// text over the error. Fake timers: the delay is moved on, never waited for.
describe("the error said again after the focus has moved", () => {
  beforeEach(() => {
    vi.useFakeTimers({ toFake: ["Date", "setTimeout", "clearTimeout", "performance"] });
    vi.setSystemTime(new Date("2026-05-04T09:00:00Z"));
    resetTyping();
  });
  const addForm = () => addButton().closest("form")!;
  /** The form's own region; each field with an error text has one of its own (fields.tsx). */
  const region = (form: HTMLElement) => form.querySelector(":scope > p[aria-live=assertive]")?.textContent;
  const pass = (ms: number) => act(() => void vi.advanceTimersByTime(ms));
  // Testing Library's waitFor needs the real setTimeout, so: a task at a time
  // (the mocked answer is on its way) until the text is there.
  const until = async (shown: () => boolean) => {
    for (let i = 0; i < 50 && !shown(); i++) await act(nextTask);
    expect(shown()).toBe(true);
  };
  const type = (field: HTMLElement, text: string) => {
    act(() => field.focus());
    fireEvent.input(field, { target: { value: text } });
  };
  const editForm = async () => {
    await openEdit(section().getByRole("button", { name: a.editLabel("bob", "bob@ex.com") }));
    return section().getByRole("form", { name: a.editLabel("bob", "bob@ex.com") });
  };
  /**
   * The focus is on the field while the region is still empty; after the
   * delay the region has the error. After typing the delay is typingPause.
   */
  const saidAfterFocus = (form: HTMLElement, label: string, text: string, delay = speakDelay) => {
    expect(document.activeElement).toBe(within(form).getByLabelText(label));
    pass(delay - 1);
    expect(region(form)).toBe("");
    pass(1);
    expect(region(form)).toBe(text);
  };
  const bob = () => journal({ addressAccess: [entry(1, "bob", "bob@ex.com", "2026-03-15", null)] });

  // Counter-proofs: drop the speak call in add()'s catch: all fail; call it
  // only for an error on a field: the ones under the form fail.
  it.each(refusals)("%s", async (_name, res, field, text) => {
    answer = (_url, method) => (method === "POST" ? res.clone() : undefined);
    show(journal());
    fill("anna", "anna@ex.com");
    expect(region(addForm())).toBe("");
    fireEvent.click(addButton());
    await until(() => section().queryByText(text) !== null);
    saidAfterFocus(addForm(), field === "address" ? a.address : t.userName, text);
  });

  // Counter-proofs: drop the speak call after focusDay in add(): the add
  // form's fail; in save(): the edit form's fail.
  const days: [string, "from" | "until", string, string][] = [
    ["a day in the wrong format", "from", "13/01/2026", "Format: mm/dd/yyyy"],
    ["a last day before the first", "until", "01/15/2020", a.errPeriod],
  ];
  it.each(days)("%s in the add form", (_name, field, typed, text) => {
    show(journal());
    fill("anna", "anna@ex.com");
    type(within(addForm()).getByLabelText(a[field]), typed);
    fireEvent.click(addButton());
    saidAfterFocus(addForm(), a[field], text, typingPause);
    expect(changes()).toEqual([]);
  });
  it.each(days)("%s in the edit form", async (_name, field, typed, text) => {
    show(bob());
    const form = await editForm();
    type(within(form).getByLabelText(a[field]), typed);
    fireEvent.click(within(form).getByRole("button", { name: t.save }));
    saidAfterFocus(form, a[field], text, typingPause);
    expect(region(addForm())).toBe("");
    expect(changes()).toEqual([]);
  });

  // The repeat ends with the error it repeats, also one still waiting.
  // Counter-proofs: drop the quiet call named in the case: that case fails,
  // both before and after the delay.
  type Step = [string, (edit: HTMLElement) => void];
  const ends: Step[] = [
    ["typing in User name", () => void fireEvent.change(section().getByLabelText(t.userName), { target: { value: "ann" } })],
    ["typing in Address", () => void fireEvent.change(section().getByLabelText(a.address), { target: { value: "ann@ex.com" } })],
    ["sending again", () => void fireEvent.click(addButton())],
    ["Edit", () => void fireEvent.click(section().getByRole("button", { name: a.editLabel("bob", "bob@ex.com") }))],
    ["Remove", () => void fireEvent.click(section().getByRole("button", { name: a.removeLabel("bob", "bob@ex.com") }))],
    ["a saved period", (edit) => void fireEvent.click(within(edit).getByRole("button", { name: t.save }))],
  ];
  const moments: ["before" | "after", number][] = [["before", speakDelay - 1], ["after", speakDelay]];
  it.each(ends.flatMap(([name, step]) => moments.map(([when, ms]) => [name, when, ms, step] as const)))("%s %s the delay ends it", async (name, _when, ms, step) => {
    let posts = 0;
    answer = (_url, method) => {
      // The second entry and the removal stay unanswered: what ends the repeat is the press.
      if (method === "POST") return posts++ === 0 ? refusals[0]![1].clone() : new Promise<Response>(() => {});
      if (method === "DELETE") return new Promise<Response>(() => {});
      if (method === "PATCH") return json(entry(1, "bob", "bob@ex.com", "2026-03-15", null));
      return undefined;
    };
    show(bob());
    const edit = await editForm();
    fill("anna", "anna@ex.com");
    fireEvent.click(addButton());
    await until(() => section().queryByText(t.shareNoUser("anna")) !== null);
    pass(ms);
    expect(region(addForm())).toBe(ms < speakDelay ? "" : t.shareNoUser("anna"));
    step(edit);
    if (name === "a saved period") await until(() => section().getByRole("status").textContent === a.changed);
    expect(region(addForm())).toBe("");
    pass(speakDelay);
    expect(region(addForm())).toBe("");
  });
  // Counter-proofs: drop the quiet call of clearError in each form (typing),
  // or the one after setDayError(null) in add() or save() (sending again).
  // The day is typed first, so the delay is typingPause.
  const typedMoments: typeof moments = [["before", typingPause - 1], ["after", typingPause]];
  const dayEnds = (["add", "edit"] as const).flatMap((which) => (["typing", "sending again"] as const).flatMap((how) => typedMoments.map(([when, ms]) => [how, which, when, ms] as const)));
  it.each(dayEnds)("%s in the %s form %s the delay ends a day's error", async (how, which, _when, ms) => {
    answer = (_url, method) => (method === "GET" ? undefined : new Promise<Response>(() => {}));
    show(bob());
    const edit = await editForm();
    fill("anna", "anna@ex.com");
    const form = which === "add" ? addForm() : edit;
    const send = () => void fireEvent.submit(form);
    const from = within(form).getByLabelText<HTMLInputElement>(a.from);
    const good = from.value;
    type(from, "13/01/2026");
    send();
    pass(ms);
    expect(region(form)).toBe(ms < typingPause ? "" : "Format: mm/dd/yyyy");
    if (how === "typing") {
      type(from, "03/16/2026");
    } else {
      // The good day back without an event: only sending can end the repeat.
      Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value")!.set!.call(from, good);
      send();
      expect(changes()).toHaveLength(1);
    }
    expect(region(form)).toBe("");
    pass(typingPause);
    expect(region(form)).toBe("");
  });

  // The normal flow (pklnx/archivum#241): VoiceOver says the typed word about
  // 1 s after the last key, over the error. The field has a region of its own,
  // so only one of the two may speak. Counter-proof: drop the last?.() in
  // useSpokenError's speak: two regions hold the error.
  it("the user typed and Enter at once: said when the typed word is over, by one region only", async () => {
    answer = (_url, method) => (method === "POST" ? refusals[0]![1].clone() : undefined);
    show(journal());
    fill("", "anna@ex.com");
    const field = section().getByLabelText(t.userName);
    type(field, "anna");
    fireEvent.keyDown(field, { key: "Enter" });
    fireEvent.submit(addForm());
    await until(() => section().queryByText(t.shareNoUser("anna")) !== null);
    const said = () => [...document.querySelectorAll("p[aria-live=assertive]")].map((r) => r.textContent).filter(Boolean);
    pass(typingPause - 1);
    expect(said()).toEqual([]);
    pass(1);
    expect(said()).toEqual([t.shareNoUser("anna")]);
  });

  // The focus stays on the button there, so nothing is read over the alert.
  // Counter-proof: a speak call in save()'s or remove()'s catch.
  it("not a refused period or a failed removal, which leave the focus on the button", async () => {
    answer = (_url, method) => (method === "GET" ? undefined : json({ error: "x", code: "limit" }, 409));
    show(bob());
    const form = await editForm();
    fireEvent.click(within(form).getByRole("button", { name: t.save }));
    await until(() => within(form).queryByText(a.errLimit) !== null);
    fireEvent.click(section().getByRole("button", { name: a.removeLabel("bob", "bob@ex.com") }));
    await until(() => within(addForm()).queryByText(a.errLimit) !== null);
    pass(speakDelay);
    expect(region(form)).toBe("");
    expect(region(addForm())).toBe("");
  });
});

describe("editing and removing", () => {
  const three = () => [entry(1, "carol", "info@ex.com", "2026-01-01", "2026-03-14"), entry(2, "dave", "info@ex.com", "2026-03-15", null), entry(3, "bob", "bob@ex.com", "2026-03-01", null)];

  it("changes a period in place, says so and gives the focus back to Edit", async () => {
    answer = (_url, method, body) => (method === "PATCH" ? json({ ...entry(3, "bob", "bob@ex.com", "2026-03-01", null), ...(body as object) }) : undefined);
    const { reload } = show(journal({ addressAccess: three() }));
    await openEdit(section().getByRole("button", { name: a.editLabel("bob", "bob@ex.com") }));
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
    expect(wide(row, 1).getByText(a.periodRange(localDay("2026-03-01"), localDay("2026-06-30")))).toBeTruthy();
    expect(document.activeElement).toBe(section().getByRole("button", { name: a.editLabel("bob", "bob@ex.com") }));
  });

  it("Cancel closes the period without a request, back to Edit", async () => {
    show(journal({ addressAccess: three() }));
    await openEdit(section().getByRole("button", { name: a.editLabel("carol", "info@ex.com") }));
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

// Received from and Received until are two fields with a calendar each:
// nothing sorts the days, and the form refuses a last day before the
// first itself (errPeriod), whether typed or picked in the calendar, in
// the add form and when a period is changed (PR #230 review, B1: a
// range picker moved the first day earlier). Counter-proof: drop the
// check `until < from` in readPeriod: the swapped period is sent and
// every case fails.
describe("a last day before the first", () => {
  beforeEach(() => {
    vi.useFakeTimers({ toFake: ["Date"] });
    vi.setSystemTime(new Date("2026-05-04T09:00:00Z"));
  });
  const values = (w: HTMLElement) => [a.from, a.until].map((l) => (within(w).getByLabelText(l) as HTMLInputElement).value);
  const typeDay = (field: HTMLElement, text: string, commit: "none" | "enter" | "blur") => {
    act(() => field.focus());
    fireEvent.input(field, { target: { value: text } });
    if (commit === "enter") fireEvent.keyDown(field, { key: "Enter", code: "Enter", keyCode: 13 });
    if (commit === "blur") act(() => field.blur());
  };
  const editForm = async (user: string, address: string) => {
    await openEdit(section().getByRole("button", { name: a.editLabel(user, address) }));
    return section().getByRole("form", { name: a.editLabel(user, address) });
  };
  const refused = async (form: HTMLElement, submit: string, shown: string[]) => {
    expect(values(form)).toEqual(shown);
    fireEvent.click(within(form).getByRole("button", { name: submit }));
    await waitFor(() => expect(alertText(within(form))).toBe(a.errPeriod));
    expect(document.activeElement).toBe(within(form).getByLabelText(a.until));
    expect(values(form)).toEqual(shown);
    expect(changes()).toEqual([]);
  };

  // The three cases of the review, picked in the calendar.
  it("is refused when picked in the calendar of a changed period with an open end (from Mar 15, until Mar 5)", async () => {
    show(journal({ addressAccess: [entry(3, "bob", "bob@ex.com", "2026-03-15", null)] }));
    const edit = await editForm("bob", "bob@ex.com");
    clickDay(within(edit).getByLabelText(a.until), "March 5, 2026");
    await refused(edit, t.save, ["03/15/2026", "03/05/2026"]);
  });

  it("is refused when picked in the calendar of a changed period with an end (Mar 15 to Mar 31, until Mar 5)", async () => {
    show(journal({ addressAccess: [entry(3, "bob", "bob@ex.com", "2026-03-15", "2026-03-31")] }));
    const edit = await editForm("bob", "bob@ex.com");
    clickDay(within(edit).getByLabelText(a.until), "March 5, 2026");
    await refused(edit, t.save, ["03/15/2026", "03/05/2026"]);
  });

  it("is refused when picked in the calendar of the add form (from today May 4, until May 1)", async () => {
    show(journal());
    fill("anna", "anna@ex.com");
    clickDay(section().getByLabelText(a.until), "May 1, 2026");
    await refused(addButton().closest("form")!, a.add, ["05/04/2026", "05/01/2026"]);
  });

  it("is refused when the first day is picked after the last", async () => {
    show(journal({ addressAccess: [entry(3, "bob", "bob@ex.com", "2026-03-15", "2026-03-31")] }));
    const edit = await editForm("bob", "bob@ex.com");
    clickDay(within(edit).getByLabelText(a.from), "April 10, 2026");
    await refused(edit, t.save, ["04/10/2026", "03/31/2026"]);
  });

  it.each<["none" | "enter" | "blur"]>([["none"], ["enter"], ["blur"]])("is refused when typed, committed by %s, in both forms", async (commit) => {
    show(journal({ addressAccess: [entry(3, "bob", "bob@ex.com", "2026-03-15", null)] }));
    fill("anna", "anna@ex.com");
    typeDay(section().getByLabelText(a.until), "01/15/2020", commit);
    await refused(addButton().closest("form")!, a.add, ["05/04/2026", "01/15/2020"]);
    const edit = await editForm("bob", "bob@ex.com");
    typeDay(within(edit).getByLabelText(a.until), "03/05/2026", commit);
    await refused(edit, t.save, ["03/15/2026", "03/05/2026"]);
  });

  it("sends a last day on the first day, and the days as they are shown", async () => {
    answer = (_url, method, body) => (method === "POST" ? json({ ...(body as object), id: 9, shared: false, source: "manual" }, 201) : undefined);
    show(journal());
    fill("anna", "anna@ex.com");
    clickDay(section().getByLabelText(a.until), "May 4, 2026");
    fireEvent.click(addButton());
    await waitFor(() => expect(changes()).toHaveLength(1));
    expect(changes()[0]!.body).toMatchObject({ from: "2026-05-04", until: "2026-05-04" });
  });

  it("says a day in the wrong format on its field, with the focus there, and sends nothing", async () => {
    show(journal());
    fill("anna", "anna@ex.com");
    typeDay(section().getByLabelText(a.until), "2026-13-01", "none");
    fireEvent.click(addButton());
    const until = section().getByLabelText(a.until);
    await waitFor(() => expect(until.getAttribute("aria-invalid")).toBe("true"));
    expect(document.activeElement).toBe(until);
    expect(changes()).toEqual([]);
  });
});

// A mistyped day stays as typed: flatpickr's own commit on blur, Enter or
// a press outside would empty it (an open end where a last day was meant,
// PR #230 delta review, B2) or move it to another day (02/30 → 02/01).
// The form then says the format on the field and sends nothing.
// Counter-proof: remove DayField's capture listeners: the field is emptied
// and an open end is sent (PATCH/POST until null), these fail.
describe("a mistyped day", () => {
  beforeEach(() => {
    vi.useFakeTimers({ toFake: ["Date"] });
    vi.setSystemTime(new Date("2026-05-04T09:00:00Z"));
  });
  type Commit = "blur" | "enter" | "press";
  const commitBy = (field: HTMLElement, submit: HTMLElement, how: Commit) => {
    if (how === "blur") act(() => field.blur());
    if (how === "enter") fireEvent.keyDown(field, { key: "Enter", code: "Enter", keyCode: 13 });
    if (how === "press") {
      // A press on the button: mousedown (flatpickr's outside press), then the blur.
      // flatpickr listens to touchstart in jsdom, mousedown in a browser.
      fireEvent.touchStart(submit);
      fireEvent.mouseDown(submit);
      act(() => field.blur());
    }
  };
  const typeIn = (field: HTMLElement, text: string) => {
    act(() => field.focus());
    fireEvent.input(field, { target: { value: text } });
  };
  const refusedFormat = async (form: HTMLElement, field: HTMLElement, submit: HTMLElement, text: string) => {
    expect((field as HTMLInputElement).value).toBe(text);
    fireEvent.click(submit);
    await waitFor(() => expect(field.getAttribute("aria-invalid")).toBe("true"));
    expect(within(form).getByText(`Format: mm/dd/yyyy`, { selector: ".cds--form-requirement" })).toBeTruthy();
    expect(document.activeElement).toBe(field);
    expect((field as HTMLInputElement).value).toBe(text);
    expect(changes()).toEqual([]);
  };

  it.each<[Commit]>([["blur"], ["enter"], ["press"]])("a last day with a two-digit year, committed by %s, is refused in both forms", async (how) => {
    show(journal({ addressAccess: [entry(3, "bob", "bob@ex.com", "2026-03-15", "2026-03-31")] }));
    fill("anna", "anna@ex.com");
    const add = addButton().closest("form")!;
    const until = within(add).getByLabelText(a.until);
    typeIn(until, "05/20/26");
    commitBy(until, addButton(), how);
    await refusedFormat(add, until, addButton(), "05/20/26");

    await openEdit(section().getByRole("button", { name: a.editLabel("bob", "bob@ex.com") }));
    const edit = section().getByRole("form", { name: a.editLabel("bob", "bob@ex.com") });
    const save = within(edit).getByRole("button", { name: t.save });
    const editUntil = within(edit).getByLabelText(a.until);
    typeIn(editUntil, "03/20/26");
    commitBy(editUntil, save, how);
    await refusedFormat(edit, editUntil, save, "03/20/26");
  });

  it("a day that does not exist is not moved to another day", async () => {
    show(journal({ addressAccess: [entry(3, "bob", "bob@ex.com", "2026-03-15", "2026-03-31")] }));
    await openEdit(section().getByRole("button", { name: a.editLabel("bob", "bob@ex.com") }));
    const edit = section().getByRole("form", { name: a.editLabel("bob", "bob@ex.com") });
    const until = within(edit).getByLabelText(a.until);
    typeIn(until, "02/30/2026");
    act(() => until.blur());
    await refusedFormat(edit, until, within(edit).getByRole("button", { name: t.save }), "02/30/2026");
  });

  // Counter-proof: send the days the fields last reported instead of their
  // text: 2026-03-20 is sent and this fails.
  it("judges the text shown, not the day typed before it", async () => {
    show(journal({ addressAccess: [entry(3, "bob", "bob@ex.com", "2026-03-15", "2026-03-31")] }));
    await openEdit(section().getByRole("button", { name: a.editLabel("bob", "bob@ex.com") }));
    const edit = section().getByRole("form", { name: a.editLabel("bob", "bob@ex.com") });
    const until = within(edit).getByLabelText(a.until);
    typeIn(until, "03/20/2026");
    typeIn(until, "03/20/202");
    await refusedFormat(edit, until, within(edit).getByRole("button", { name: t.save }), "03/20/202");
  });

  it("marks Received until invalid with the alert for a last day before the first", async () => {
    show(journal());
    fill("anna", "anna@ex.com");
    const until = section().getByLabelText(a.until);
    typeIn(until, "05/01/2026");
    fireEvent.click(addButton());
    await waitFor(() => expect(alertText()).toBe(a.errPeriod));
    expect(until.getAttribute("aria-invalid")).toBe("true");
  });
});

// Days that do not exist, or another format, stay as typed and are refused
// with the format on their field: flatpickr would roll them over into other
// days (45.13.2026 → 14.01.2027; 2026-12-01 in a dd.mm.yyyy field → a day
// in 2026, PR #230 device check). An unreadable first day gets the format,
// not errFrom (which is for an empty one). Counter-proof: remove DayField's
// capture listeners: the rolled-over days are sent and these fail.
describe("days that do not exist", () => {
  const cases: [lang: "en" | "de", field: "from" | "until", text: string][] = [
    ["en", "until", "13/45/2026"],
    ["en", "until", "02/30/2026"],
    ["en", "until", "11/31/2026"],
    ["en", "from", "13/45/2026"],
    ["en", "from", "2026-12-01"],
    ["de", "until", "45.13.2026"],
    ["de", "until", "31.11.2026"],
    ["de", "from", "45.13.2026"],
    ["de", "from", "2026-12-01"],
    ["de", "until", "30.02.2026"],
  ];
  it.each(cases)("%s: %s typed %s is refused with the format, in the add form and when a period is changed", async (lang, field, text) => {
    applySettings({ language: lang, locale: lang });
    const l = addressTextFor(lang);
    const format = lang === "de" ? "Format: TT.MM.JJJJ" : "Format: mm/dd/yyyy";
    const save = messagesFor(lang).save;
    show(journal({ addressAccess: [entry(3, "bob", "bob@ex.com", "2026-03-15", "2026-03-31")] }));
    const region = within(screen.getByRole("region", { name: l.title }));
    const label = field === "from" ? l.from : l.until;
    const check = async (form: HTMLElement, submit: HTMLElement) => {
      const input = within(form).getByLabelText(label) as HTMLInputElement;
      act(() => input.focus());
      fireEvent.input(input, { target: { value: text } });
      // flatpickr listens to touchstart in jsdom, mousedown in a browser.
      fireEvent.touchStart(submit);
      fireEvent.mouseDown(submit);
      act(() => input.blur());
      expect(input.value).toBe(text);
      fireEvent.click(submit);
      await waitFor(() => expect(input.getAttribute("aria-invalid")).toBe("true"));
      expect(input.closest(".cds--form-item")!.querySelector(".cds--form-requirement")?.textContent).toBe(format);
      expect(document.activeElement).toBe(input);
      expect(input.value).toBe(text);
      expect(changes()).toEqual([]);
    };
    fireEvent.change(region.getByLabelText(messagesFor(lang).userName), { target: { value: "anna" } });
    fireEvent.change(region.getByLabelText(l.address), { target: { value: "anna@ex.com" } });
    const add = region.getByRole("button", { name: l.add });
    await check(add.closest("form")!, add);
    await openEdit(region.getByRole("button", { name: l.editLabel("bob", "bob@ex.com") }));
    const edit = region.getByRole("form", { name: l.editLabel("bob", "bob@ex.com") });
    await check(edit, within(edit).getByRole("button", { name: save }));
  });
});

// Enter that confirms an IME composition is the IME's: no commit by
// Carbon or flatpickr, whose lenient parse would rewrite the composed day
// into another (loop review, B1). The text stays, the form says the format
// and sends nothing. Counter-proof: let the composition Enter through
// DayField's key listener (return without stopPropagation, as before):
// the rewritten, wider period is sent and these fail.
describe("Enter that ends an IME composition", () => {
  beforeEach(() => {
    answer = (_u, m, b) => (m === "PATCH" ? json({ ...entry(3, "bob", "bob@ex.com", "2026-03-15", "2026-03-31"), ...(b as object) }) : undefined);
    vi.useFakeTimers({ toFake: ["Date"] });
    vi.setSystemTime(new Date("2026-05-04T09:00:00Z"));
  });
  it.each([
    ["Safari's order (compositionend first)", { key: "Enter", code: "Enter", keyCode: 229, isComposing: false }],
    ["Chrome's order (still composing)", { key: "Process", code: "Enter", keyCode: 229, isComposing: true }],
  ])("keeps the composed text of Received from, %s", async (_name, init) => {
    show(journal({ addressAccess: [entry(3, "bob", "bob@ex.com", "2026-03-15", "2026-03-31")] }));
    await openEdit(section().getByRole("button", { name: a.editLabel("bob", "bob@ex.com") }));
    const edit = section().getByRole("form", { name: a.editLabel("bob", "bob@ex.com") });
    const from = within(edit).getByLabelText(a.from) as HTMLInputElement;
    act(() => from.focus());
    // A month typed with a Japanese IME: full-width digits.
    fireEvent.input(from, { target: { value: "\uff10\uff14/15/2026" } });
    fireEvent.keyDown(from, init);
    expect(from.value).toBe("\uff10\uff14/15/2026");
    fireEvent.click(within(edit).getByRole("button", { name: t.save }));
    await waitFor(() => expect(from.getAttribute("aria-invalid")).toBe("true"));
    expect(changes()).toEqual([]);
  });

  it("keeps the composed text of Received until (German), Safari's order", async () => {
    applySettings({ language: "de", locale: "de" });
    show(journal({ addressAccess: [entry(3, "bob", "bob@ex.com", "2026-03-15", "2026-03-31")] }));
    const de = addressTextFor("de");
    const w = within(screen.getByRole("region", { name: de.title }));
    await openEdit(w.getByRole("button", { name: de.editLabel("bob", "bob@ex.com") }));
    const edit = w.getByRole("form", { name: de.editLabel("bob", "bob@ex.com") });
    const until = within(edit).getByLabelText(de.until) as HTMLInputElement;
    act(() => until.focus());
    fireEvent.input(until, { target: { value: "\uff12\uff10.04.2026" } });
    fireEvent.keyDown(until, { key: "Enter", code: "Enter", keyCode: 229, isComposing: false });
    expect(until.value).toBe("\uff12\uff10.04.2026");
    fireEvent.click(within(edit).getByRole("button", { name: messagesFor("de").save }));
    await waitFor(() => expect(until.getAttribute("aria-invalid")).toBe("true"));
    expect(changes()).toEqual([]);
  });
});

// Each hint is under its own field and describes it (simulator check: both
// stood under Received until). Counter-proof: render both hints after the
// two fields again, or drop the aria-describedby: these fail.
describe("the hints of the days", () => {
  const describedBy = (input: HTMLElement) => (input.getAttribute("aria-describedby") ?? "").split(" ").map((x) => document.getElementById(x)?.textContent);
  const box = (input: HTMLElement) => input.closest(".address-access__day")!;
  it("are under their own fields in the add form, and stay with a field that is invalid", async () => {
    show(journal());
    const from = section().getByLabelText(a.from);
    const until = section().getByLabelText(a.until);
    expect(within(box(from) as HTMLElement).getByText(a.fromHelp)).toBeTruthy();
    expect(within(box(from) as HTMLElement).queryByText(a.untilHelp)).toBeNull();
    expect(within(box(until) as HTMLElement).getByText(a.untilHelp)).toBeTruthy();
    expect(within(box(until) as HTMLElement).queryByText(a.fromHelp)).toBeNull();
    expect(describedBy(from)).toContain(a.fromHelp);
    expect(describedBy(until)).toContain(a.untilHelp);
    expect(describedBy(until)).not.toContain(a.fromHelp);
    fill("anna", "anna@ex.com");
    act(() => until.focus());
    fireEvent.input(until, { target: { value: "05/20/26" } });
    fireEvent.click(addButton());
    await waitFor(() => expect(until.getAttribute("aria-invalid")).toBe("true"));
    expect(describedBy(until)).toEqual(expect.arrayContaining(["Format: mm/dd/yyyy", a.untilHelp]));
  });

  it("has only the last day's hint, under it, when a period is changed", async () => {
    show(journal({ addressAccess: [entry(3, "bob", "bob@ex.com", "2026-03-15", null)] }));
    await openEdit(section().getByRole("button", { name: a.editLabel("bob", "bob@ex.com") }));
    const edit = within(section().getByRole("form", { name: a.editLabel("bob", "bob@ex.com") }));
    const until = edit.getByLabelText(a.until);
    expect(within(box(until) as HTMLElement).getByText(a.untilHelp)).toBeTruthy();
    expect(describedBy(until)).toContain(a.untilHelp);
    expect(edit.queryByText(a.fromHelp)).toBeNull();
  });

  // Simulator observation (a first tap on Received until with the keyboard
  // open in Address only closed the keyboard): DayField does not take the
  // press or the focus: its listeners act only on its own open calendar.
  it("a press on Received until while Address has the focus focuses it and opens its calendar", () => {
    show(journal());
    const address = section().getByLabelText(a.address);
    const until = section().getByLabelText(a.until);
    act(() => address.focus());
    fireEvent.touchStart(until);
    const notPrevented = fireEvent.mouseDown(until);
    expect(notPrevented).toBe(true);
    act(() => until.focus());
    fireEvent.click(until);
    expect(document.activeElement).toBe(until);
    expect((fpOf(until) as unknown as { isOpen: boolean }).isOpen).toBe(true);
  });
});

describe("the edit form and the table on a phone", () => {
  // Counter-proof: Save disabled={busy} again: the focus falls to the body.
  it("keeps the focus on Save when the server refuses the period", async () => {
    let refuse: (r: Response) => void = () => {};
    answer = (_url, method) => (method === "PATCH" ? new Promise<Response>((r) => (refuse = r)) : undefined);
    show(journal({ removed: true, addressAccess: [entry(1, "carol", "info@ex.com", "2026-01-01", "2026-03-14")] }));
    await openEdit(section().getByRole("button", { name: a.editLabel("carol", "info@ex.com") }));
    const edit = within(section().getByRole("form", { name: a.editLabel("carol", "info@ex.com") }));
    pick(edit as ReturnType<typeof section>, ["2026-01-01", "2026-04-30"]);
    const save = edit.getByRole("button", { name: t.save });
    save.focus();
    fireEvent.click(save);
    expect(save.hasAttribute("disabled")).toBe(false);
    await act(async () => refuse(json({ error: "x", code: "widen" }, 409)));
    await waitFor(() => expect(alertText(edit)).toBe(a.errWiden));
    expect(document.activeElement).toBe(save);
  });

  // Counter-proof: render the form in a row of the table again (colSpan):
  // it is inside the table and these fail.
  it("is under the table and names the entry it changes", async () => {
    show(journal({ addressAccess: [entry(3, "bob", "bob@ex.com", "2026-03-01", null)] }));
    await openEdit(section().getByRole("button", { name: a.editLabel("bob", "bob@ex.com") }));
    const edit = section().getByRole("form", { name: a.editLabel("bob", "bob@ex.com") });
    expect(edit.closest("table")).toBeNull();
    expect(within(edit).getByRole("heading", { level: 3 }).textContent).toBe("bob · bob@ex.com");
    // The row stays, with its period.
    expect(wide(section().getByRole("row", { name: /bob/ }), 1).getByText(a.periodOpen(localDay("2026-03-01")))).toBeTruthy();
  });

  // pklnx/archivum#235 (a hypothesis until the retest with VoiceOver): the
  // press on Edit changes nothing on the button the focus leaves, and the
  // focus lands on "Received from" of the named form once Carbon's
  // DatePicker has settled: from the focus to the next task nothing writes
  // the field's value, its flatpickr instance stays the same and its
  // calendar stays closed. Counter-proofs: aria-expanded={editing === e.id}
  // on Edit again (an attribute record); PeriodForm focusing straight from
  // its passive effect (writes "" and the day again, a new instance) or its
  // layout effect (an empty field without a calendar at focus); focusDay
  // without close() (the calendar stays open).
  it("Edit has no expanded state; the press changes no attribute of Edit and focuses a settled Received from", async () => {
    show(journal({ addressAccess: [entry(3, "bob", "bob@ex.com", "2026-03-01", null)] }));
    const editButton = section().getByRole("button", { name: a.editLabel("bob", "bob@ex.com") });
    expect(editButton.hasAttribute("aria-expanded")).toBe(false);
    const probe = probeFocusUntilNextTask((el) => el.id.endsWith("-from") && !!el.closest("form.address-access__edit"));
    const observer = new MutationObserver(() => {});
    observer.observe(editButton, { attributes: true });
    editButton.focus();
    fireEvent.click(editButton);
    const records = observer.takeRecords();
    observer.disconnect();
    expect(records.map((r) => r.attributeName)).toEqual([]);
    expect(editButton.hasAttribute("aria-expanded")).toBe(false);
    const seen = await probe;
    const edit = within(section().getByRole("form", { name: a.editLabel("bob", "bob@ex.com") }));
    const from = edit.getByLabelText(a.from);
    expect(document.activeElement).toBe(from);
    expect(seen).toEqual({ value: "03/01/2026", calendar: true, writes: [], sameCalendar: true, openAfter: false });
  });

  // Counter-proof: drop app-narrow-only / app-wide-only, or breakable():
  // these fail.
  it("has the address and period as lines under the user for a phone, and breaks addresses only at @ and .", () => {
    show(journal({ addressAccess: [entry(3, "bob", "bob.smith@mail.ex.com", "2026-03-01", null)] }));
    const table = section().getByRole("table", { name: a.title });
    const headers = within(table).getAllByRole("columnheader");
    expect(headers.map((h) => h.classList.contains("app-wide-only"))).toEqual([false, true, true, false]);
    const row = within(table).getAllByRole("row")[1]!;
    const narrow = row.querySelector<HTMLElement>("th .app-narrow-only")!;
    expect(within(narrow).getByText("bob.smith@mail.ex.com")).toBeTruthy();
    expect(within(narrow).getByText(a.periodOpen(localDay("2026-03-01")))).toBeTruthy();
    const address = wide(row, 0).getByText("bob.smith@mail.ex.com");
    expect(address.innerHTML).toBe("bob<wbr>.smith@<wbr>mail<wbr>.ex<wbr>.com");
    expect(screen.getByRole("region", { name: a.title }).querySelector(".app-break-words")).toBeNull();
  });

  // Counter-proof: put the status line back at the end of the section:
  // it follows the add form and this fails.
  it("says what changed right under the table, before the forms", async () => {
    show(journal({ addressAccess: [entry(3, "bob", "bob@ex.com", "2026-03-01", null), entry(4, "carol", "c@ex.com", "2026-03-01", null)] }));
    fireEvent.click(section().getByRole("button", { name: a.removeLabel("bob", "bob@ex.com") }));
    const status = await section().findByText(a.removed("bob", "bob@ex.com"));
    const table = section().getByRole("table", { name: a.title });
    expect(table.closest(".cds--data-table-container")!.nextElementSibling).toBe(status);
  });
});

describe("a removed account", () => {
  it("lists its entries to shorten or remove them, without the form; a longer period gets its text", async () => {
    answer = (_url, method) => (method === "PATCH" ? json({ error: "x", code: "widen" }, 409) : undefined);
    show(journal({ removed: true, addressAccess: [entry(1, "carol", "info@ex.com", "2026-01-01", "2026-03-14")] }));
    expect(section().getByText(a.removedNote)).toBeTruthy();
    expect(section().queryByLabelText(t.userName)).toBeNull();
    expect(section().queryByRole("button", { name: a.add })).toBeNull();
    await openEdit(section().getByRole("button", { name: a.editLabel("carol", "info@ex.com") }));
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
    expect(region.getByRole("button", { name: "Entfernen: info@ex.com von carol" }).textContent).toBe("Entfernen");
    expect(region.getAllByText(de.periodOpen(localDay("2026-01-01")))).toHaveLength(2);
    fireEvent.change(region.getByLabelText(messagesFor("de").userName), { target: { value: "kim" } });
    fireEvent.change(region.getByLabelText(de.address), { target: { value: "kim@ex.com" } });
    fireEvent.click(region.getByRole("button", { name: de.add }));
    await waitFor(() => expect(region.getByText(messagesFor("de").shareNoUser("kim"))).toBeTruthy());
  });
});
