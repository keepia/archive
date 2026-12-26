// The owner's Auditor access page (#393 part 3): the grants with their
// states and last access, the grant dialog with its step-up and the
// server's refusals, Extend and Revoke. The server decides every rule; the
// page sends the owner's choice and shows the answer.
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { Account, AccountsResponse } from "./api";
import type { Grant } from "./auditorApi";
import { AuditorAccess, extensionDays } from "./AuditorAccess";
import { auditorTextFor } from "./auditorText";
import { dateOfDay, day, dayOfDate, relativeTime, shiftDay } from "./format";
import { applySettings, t } from "./i18n";
import { resetTyping, speakDelay, typingPause } from "./spokenError";
import { recordDescriptionAtFocus } from "./test/focusDescription";
import { cases, fieldsOf, focusOf, german, initialRange, picks, run, runAsync, watch } from "./test/dateRangeCases";

const a = auditorTextFor("en");
const local = (y: number, m: number, d: number) => new Date(y, m - 1, d).toISOString();
const minutesAgo = (n: number) => new Date(Date.now() - n * 60_000).toISOString();

function grant(id: number, more: Partial<Grant> = {}): Grant {
  return {
    id, owner: "pat", auditor: "stb-meyer", label: `Case ${id}`, periodFrom: null, periodUntil: null,
    startsAt: local(2026, 10, 1), endsAt: local(2026, 12, 1), createdAt: local(2026, 10, 1), revokedAt: null, revokeReason: null,
    state: "active", accounts: [{ name: "team", folders: null }], ...more,
  };
}

const grants: Grant[] = [
  grant(1, { label: "Betriebsprüfung 2021–2023", periodFrom: local(2021, 1, 1), periodUntil: local(2024, 1, 1), accounts: [{ name: "team", folders: ["INBOX", "Sent"] }] }),
  grant(2, { label: "Removed auditor", auditor: null, state: "revoked", revokedAt: local(2026, 10, 20), revokeReason: "user_removed" }),
  grant(3, { label: "Moved auditor", auditor: null, state: "revoked", revokedAt: local(2026, 10, 21), revokeReason: "group_change" }),
  grant(4, { label: "Locked", state: "suspended" }),
];

function imap(name: string, folders: string[], more: Partial<Account> = {}): Account {
  return {
    name, kind: "imap", enabled: true, removed: false, folders: folders.map((f) => ({ name: f, delimiter: "/", messages: 1, lastSyncedAt: null, lastReconciledAt: null })),
    ...more,
  } as Account;
}

const accounts: AccountsResponse = {
  accounts: [imap("team", ["INBOX", "Sent"]), imap("info", ["INBOX"]), imap("journal", ["JOURNAL"], { kind: "smtp" }), imap("old", ["INBOX"], { removed: true })],
  shared: [], manage: true, syncInterval: "", syncIntervalMin: "", reconcileInterval: "", alertAfter: 3, smtp: null,
};

let requests: { method: string; url: string; body: unknown }[];
/** The next answer to POST/PATCH of a grant, if not a success. */
let refusal: { status: number; error: string; code?: string } | null;
const changes = () => requests.filter((r) => r.method !== "GET");

const json = (v: unknown, status = 200) => new Response(v === null ? null : JSON.stringify(v), { status, headers: { "Content-Type": "application/json" } });

beforeEach(() => {
  applySettings({ language: "en", locale: "en" });
  requests = [];
  refusal = null;
  vi.spyOn(globalThis, "fetch").mockImplementation(async (url, init) => {
    const method = init?.method ?? "GET";
    const u = String(url);
    const body = init?.body ? JSON.parse(String(init.body)) : undefined;
    requests.push({ method, url: u, body });
    if (method === "GET" && u === "/api/auditor-grants") return json({ grants });
    if (method === "GET" && u.startsWith("/api/audit?grant=1&")) {
      // The operator's entry is newer; the auditor's own read is the last access.
      return json({ entries: [{ id: 2, at: minutesAgo(1), user: "operator", viaAuditor: true, viaShare: true }, { id: 1, at: minutesAgo(180), user: "stb-meyer", viaAuditor: true, viaShare: true }] });
    }
    if (method === "GET" && u.startsWith("/api/audit?grant=")) return json({ entries: [] });
    if ((method === "POST" || method === "PATCH") && refusal) return json({ error: refusal.error, code: refusal.code }, refusal.status);
    if (method === "POST") return json({ ...grant(9), ...body, accounts: body.accounts }, 201);
    if (method === "PATCH") return json({ ...grant(1), endsAt: body.endsAt });
    return json(null, 204);
  });
});

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
});

const dialog = () => within(screen.getByRole("dialog"));
const row = (label: string) => screen.getByText(label, { selector: ".users-table__name" }).closest("tr")!;

async function show(twoFactor = false) {
  render(<AuditorAccess twoFactor={twoFactor} accounts={accounts} />);
  await screen.findByText("Betriebsprüfung 2021–2023");
}

describe("the grant list", () => {
  it("shows each grant's accounts, period, window, state and the auditor's last access", async () => {
    await show();
    const first = within(row("Betriebsprüfung 2021–2023"));
    expect(first.getByText("stb-meyer")).toBeTruthy();
    expect(first.getByText("team: INBOX, Sent", { selector: ".app-break-words" })).toBeTruthy();
    expect(first.getByText(`${day(local(2021, 1, 1))} – ${day(local(2023, 12, 31))}`)).toBeTruthy();
    expect(first.getAllByText(`${day(local(2026, 10, 1))} – ${day(local(2026, 11, 30))}`).length).toBeGreaterThan(0);
    expect(first.getByText(a.state("active"))).toBeTruthy();
    // The auditor's read, not the operator's later entry.
    await waitFor(() => expect(requests.some((r) => r.url === "/api/audit?grant=1&action=login&action=search&action=read")).toBe(true));
    expect(await first.findByText(relativeTime(minutesAgo(180)))).toBeTruthy();
    expect(row("Locked").textContent).toContain(a.suspendedHint);
    await waitFor(() => expect(within(row("Locked")).getByText(a.neverAccessed)).toBeTruthy());
  });

  it("keeps ended grants as history with their reason, and without the name of an auditor who left or was removed", async () => {
    await show();
    const removed = within(row("Removed auditor"));
    expect(removed.getByText(a.state("revoked"))).toBeTruthy();
    expect(removed.getByText(a.reason("user_removed"))).toBeTruthy();
    expect(removed.getByText(a.auditorGone("user_removed"))).toBeTruthy();
    const moved = within(row("Moved auditor"));
    expect(moved.getByText(a.reason("group_change"))).toBeTruthy();
    expect(moved.getByText(a.auditorGone("group_change"))).toBeTruthy();
    // Nothing to do with an ended grant.
    expect(removed.queryByRole("button", { name: a.actions("Removed auditor") })).toBeNull();
    expect(within(row("Locked")).getByRole("button", { name: a.actions("Locked") })).toBeTruthy();
  });
});

describe("the grant dialog", () => {
  it("offers the own imap accounts only, and sends the chosen scope with the step-up", async () => {
    await show(true);
    fireEvent.click(screen.getByRole("button", { name: a.grant }));
    const d = dialog();
    // No journal (M1) and no removed account.
    expect(d.queryByLabelText("journal")).toBeNull();
    expect(d.queryByLabelText("old")).toBeNull();
    // Nothing is sent without a name, a case and an account.
    fireEvent.click(d.getByRole("button", { name: a.grant }));
    expect(changes()).toEqual([]);
    expect(d.getByText(a.auditorRequired)).toBeTruthy();
    expect(d.getByText(a.accountsRequired)).toBeTruthy();

    fireEvent.change(d.getByLabelText(a.auditorName), { target: { value: " stb-meyer " } });
    fireEvent.change(d.getByLabelText(a.label), { target: { value: "Betriebsprüfung 2021–2023" } });
    fireEvent.click(d.getByLabelText("team"));
    fireEvent.click(d.getByLabelText("info"));
    // team: only INBOX; info: all folders, also later ones.
    fireEvent.click(d.getAllByLabelText(a.allFoldersLater)[0]!);
    fireEvent.click(d.getByRole("button", { name: a.grant }));
    expect(d.getByText(a.foldersRequired)).toBeTruthy();
    expect(changes()).toEqual([]);
    fireEvent.click(d.getByLabelText("INBOX", { selector: `[id$="-folder-team-INBOX"]` }));
    fireEvent.change(d.getByLabelText(a.currentPassword, { selector: "input" }), { target: { value: "pat-password" } });
    fireEvent.change(d.getByLabelText(a.code), { target: { value: "123456" } });
    fireEvent.click(d.getByRole("button", { name: a.grant }));

    await waitFor(() => expect(changes()).toHaveLength(1));
    const today = dayOfDate(new Date());
    expect(changes()[0]).toEqual({
      method: "POST",
      url: "/api/auditor-grants",
      body: {
        auditor: "stb-meyer",
        label: "Betriebsprüfung 2021–2023",
        accounts: [
          { name: "team", folders: ["INBOX"] },
          { name: "info", folders: null },
        ],
        periodFrom: null,
        periodUntil: null,
        // Starts now; ends after the 28th day (decision 6), at the owner's local midnight.
        startsAt: null,
        endsAt: dateOfDay(shiftDay(today, 28)).toISOString(),
        currentPassword: "pat-password",
        code: "123456",
      },
    });
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    expect(screen.getByText(a.created("Betriebsprüfung 2021–2023", "stb-meyer"))).toBeTruthy();
  });

  it("says that there is no such auditor in the group, as the server answers for every unknown or foreign name", async () => {
    refusal = { status: 404, error: "no such auditor in your group" };
    await show();
    fireEvent.click(screen.getByRole("button", { name: a.grant }));
    const d = dialog();
    fireEvent.change(d.getByLabelText(a.auditorName), { target: { value: "kim" } });
    fireEvent.change(d.getByLabelText(a.label), { target: { value: "Audit" } });
    fireEvent.click(d.getByLabelText("team"));
    fireEvent.change(d.getByLabelText(a.currentPassword, { selector: "input" }), { target: { value: "pat-password" } });
    fireEvent.click(d.getByRole("button", { name: a.grant }));
    expect(await d.findByText(a.noAuditor)).toBeTruthy();
    // No 2FA on: no code field, and none sent.
    expect(d.queryByLabelText(a.code)).toBeNull();
    expect((changes()[0]!.body as { code: string }).code).toBe("");
    // The password is asked again.
    expect((d.getByLabelText(a.currentPassword, { selector: "input" }) as HTMLInputElement).value).toBe("");
  });

  // On the auditor field, which is filled, the label's error would never be
  // read (pklnx/archivum#241). Counter-proof: focus the auditor field, as before.
  it.each([["Enter", (d: ReturnType<typeof dialog>) => fireEvent.submit(d.getByLabelText(a.auditorName).closest("form")!)], ["the button", (d: ReturnType<typeof dialog>) => fireEvent.click(d.getByRole("button", { name: a.grant }))]])(
    "with only the label missing, %s puts the focus on it, described by its error",
    async (_name, send) => {
      await show();
      fireEvent.click(screen.getByRole("button", { name: a.grant }));
      const d = dialog();
      fireEvent.change(d.getByLabelText(a.auditorName), { target: { value: "stb-meyer" } });
      fireEvent.click(d.getByLabelText("team"));
      act(() => d.getByLabelText(a.auditorName).focus());
      const atFocus = recordDescriptionAtFocus();
      send(d);
      const label = d.getByLabelText(a.label);
      expect(document.activeElement).toBe(label);
      expect(atFocus.get(label)).toBe(a.labelRequired);
      expect(changes()).toEqual([]);
    },
  );

  it("shows the server's other refusals in words", async () => {
    refusal = { status: 401, error: "the current password is wrong" };
    await show();
    fireEvent.click(screen.getByRole("button", { name: a.grant }));
    const d = dialog();
    fireEvent.change(d.getByLabelText(a.auditorName), { target: { value: "stb-meyer" } });
    fireEvent.change(d.getByLabelText(a.label), { target: { value: "Audit" } });
    fireEvent.click(d.getByLabelText("team"));
    fireEvent.click(d.getByRole("button", { name: a.grant }));
    expect(await d.findByText(t.wrongCurrentPassword)).toBeTruthy();
    refusal = { status: 400, error: "invalid grant: a grant lasts at most 365 days" };
    fireEvent.click(d.getByRole("button", { name: a.grant }));
    expect(await d.findByText(a.tooLong)).toBeTruthy();
  });
});

// VoiceOver in Safari names the auditor field only when the dialog and then
// the field take the focus after Carbon's date pickers have rebuilt their
// calendars (pklnx/archivum#254).
describe("the grant dialog's first focus", () => {
  const calendars = () => [...document.querySelectorAll(".flatpickr-calendar")];
  let moves: { target: EventTarget | null; calendars: Element[] }[];
  const record = (e: FocusEvent) => moves.push({ target: e.target, calendars: calendars() });
  beforeEach(() => {
    calendars().forEach((c) => c.remove());
    moves = [];
    document.addEventListener("focusin", record);
  });
  afterEach(() => document.removeEventListener("focusin", record));

  // The order alone would not do: without the microtask the same moves come,
  // but before the rebuild. Counter-proofs: GrantModal without the effect;
  // its body without queueMicrotask.
  it("dialog, then auditor field, after the calendars were rebuilt", async () => {
    await show();
    fireEvent.click(screen.getByRole("button", { name: a.grant }));
    // The microtask the press queued.
    await act(async () => {});
    const final = calendars();
    expect(final).toHaveLength(2);
    const [box, field] = moves.slice(-2);
    expect(box!.target).toBe(screen.getByRole("dialog"));
    expect(field!.target).toBe(dialog().getByLabelText(a.auditorName));
    expect(box!.calendars).toHaveLength(2);
    expect(box!.calendars.every((c, i) => c === final[i]), "the calendars of the open dialog").toBe(true);
    expect(document.activeElement).toBe(field!.target);
  });

  // Counter-proof: the effect without its check of the current focus.
  it("a focus moved meanwhile stays", async () => {
    await show();
    fireEvent.click(screen.getByRole("button", { name: a.grant }));
    // In the same task as the press, before its microtask runs.
    const label = dialog().getByLabelText(a.label);
    label.focus();
    await act(async () => {});
    expect(document.activeElement).toBe(label);
    expect(moves.at(-1)!.target).toBe(label);
  });
});

// The grant dialog's message period keeps a To alone in its field
// (`openStart`), and the dialog refuses it on submit (pklnx/archivum#213):
// the rows of the shared case table whose result differs without an open
// start (`closedRange`) run against the period with their open-start
// result, and against the validity window ("Zugriff ab / bis"), which keeps
// the #385 rule (an empty From means no dates), with `closedRange`. In
// German, from the same initial range.
describe("the grant dialog's message period", () => {
  let watching: ReturnType<typeof watch>;
  beforeEach(() => {
    applySettings({ language: "de", locale: "de" });
    watching = watch();
  });
  afterEach(() => {
    watching.stop();
    document.querySelectorAll(".flatpickr-calendar").forEach((c) => c.remove());
  });

  const de = auditorTextFor("de");
  type Flatpickr = { setDate: (dates: Date[], change: boolean) => void; isOpen: boolean };
  const fpOf = (input: HTMLInputElement) => (input as unknown as { _flatpickr: Flatpickr })._flatpickr;
  async function open(twoFactor = false) {
    await show(twoFactor);
    fireEvent.click(screen.getByRole("button", { name: de.grant }));
    const d = dialog();
    const other = () => d.getByLabelText(de.auditorName);
    const pickerOf = (start: string, end: string) => {
      const from = () => d.getByLabelText(start) as HTMLInputElement;
      return { picker: { from, to: () => d.getByLabelText(end) as HTMLInputElement, other }, fp: () => fpOf(from()) };
    };
    return { d, period: pickerOf(de.periodFrom, de.periodUntil), valid: pickerOf(de.validFrom, de.validUntil) };
  }
  // Escape in a field of the dialog also closes the dialog (Carbon's Modal),
  // so Es2 has nothing left to check here.
  const closed = cases.filter((c) => c.closedRange && !picks(c) && !c.steps.some((s) => s[0] === "escape"));

  it("covers the rows B, D, E and G", () => {
    expect(closed.map((c) => c.name.split(" ")[0])).toEqual(["B", "D", "E", "G"]);
  });

  it.each(closed)("$name (the period: the To stays)", async (c) => {
    const { period: { picker, fp } } = await open();
    // The initial range as a pick, so the steps start from it.
    const initial = initialRange[c.initial];
    act(() => fp().setDate([initial.start, initial.end].filter(Boolean).map(dateOfDay), true));
    expect([picker.from().value, picker.to().value]).toEqual(fieldsOf(initial));
    run(picker, c.steps);
    await waitFor(() => expect([picker.from().value, picker.to().value]).toEqual(fieldsOf(c.range!)));
    expect(document.activeElement).toBe(focusOf(picker, c.focus));
    expect(watching.errors).toEqual([]);
  });

  it.each(closed)("$name (the validity window: without an open start)", async (c) => {
    const { valid: { picker } } = await open();
    const initial = initialRange[c.initial];
    // The window starts with both days set, and a pick of one day would
    // keep the old end (the range plugin remembers it): typed instead.
    run(picker, [["type", "from", german(initial.start)], ["type", "to", german(initial.end)], ["leave", "outside"]]);
    expect([picker.from().value, picker.to().value]).toEqual(fieldsOf(initial));
    run(picker, c.steps);
    await waitFor(() => expect([picker.from().value, picker.to().value]).toEqual(fieldsOf(c.closedRange!)));
    expect(document.activeElement).toBe(focusOf(picker, c.focus));
    expect(watching.errors).toEqual([]);
  });

  // A day picked in the calendar (pklnx/archivum#220): every row in the
  // period, whose start may stay open; the rows with `closedRange` also in
  // the validity window, where the first pick is the start.
  const pickRows = cases.filter(picks);

  it.each(pickRows)("$name (the period)", async (c) => {
    const { period: { picker, fp } } = await open();
    const initial = initialRange[c.initial];
    // A pick of a To alone would be a start: typed instead.
    if (c.initial === "end") run(picker, [["type", "to", german(initial.end)], ["leave", "outside"]]);
    else if (initial.start) act(() => fp().setDate([initial.start, initial.end].filter(Boolean).map(dateOfDay), true));
    expect([picker.from().value, picker.to().value]).toEqual(fieldsOf(initial));
    await runAsync(picker, c.steps);
    // Before Carbon's Modal checks the focus from a 0 ms timer: it took the
    // day the pick focused, which the calendar has replaced since, for focus
    // outside the dialog. In a browser that day takes focus on the press and
    // the timer runs before the click (test/dateRangeCases.ts, pick).
    expect(document.activeElement).toBe(focusOf(picker, c.focus));
    await waitFor(() => expect([picker.from().value, picker.to().value]).toEqual(fieldsOf(c.range!)));
    expect(fp().isOpen, "calendar open").toBe(c.open ?? false);
    expect(watching.errors).toEqual([]);
  });

  it.each(pickRows.filter((c) => c.closedRange))("$name (the validity window: the first pick is the start)", async (c) => {
    const { valid: { picker, fp } } = await open();
    const initial = initialRange[c.initial];
    // Emptied, the range plugin forgets the old dates from a 10 ms timer
    // (rangePlugin.js onChange), long before a user's next tap: run at once.
    vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
    try {
      run(picker, [["type", "from", german(initial.start)], ["type", "to", german(initial.end)], ["leave", "outside"]]);
      act(() => { vi.runAllTimers(); });
    } finally {
      vi.useRealTimers();
    }
    expect([picker.from().value, picker.to().value]).toEqual(["", ""]);
    await runAsync(picker, c.steps);
    await waitFor(() => expect([picker.from().value, picker.to().value]).toEqual(fieldsOf(c.closedRange!)));
    expect(fp().isOpen, "calendar open").toBe(!c.closedRange!.end);
    expect(watching.errors).toEqual([]);
  });

  it("From emptied with a To set: the To stays", async () => {
    const { period: { picker, fp } } = await open();
    act(() => fp().setDate([new Date(2026, 9, 1), new Date(2026, 9, 20)], true));
    run(picker, [["type", "from", ""], ["leave", "outside"]]);
    await waitFor(() => expect([picker.from().value, picker.to().value]).toEqual(["", "20.10.2026"]));
    // A To typed alone afterwards stays too.
    run(picker, [["type", "to", "05.10.2026"], ["enter", "to"]]);
    await waitFor(() => expect([picker.from().value, picker.to().value]).toEqual(["", "05.10.2026"]));
    expect(watching.errors).toEqual([]);
  });

  /** Name, case and account: everything but the period is valid. */
  function fill(d: ReturnType<typeof dialog>, name = "stb-meyer") {
    fireEvent.change(d.getByLabelText(de.auditorName), { target: { value: name } });
    fireEvent.change(d.getByLabelText(de.label), { target: { value: "Prüfung 2025" } });
    fireEvent.click(d.getByLabelText("team"));
  }
  const calendarsOpen = () => document.querySelectorAll(".flatpickr-calendar.open").length;

  it("refuses a period with only a last day, says why at Messages from, keeps the hint in view, and sends nothing", async () => {
    const { d, period: { picker, fp } } = await open();
    fill(d);
    run(picker, [["type", "to", "20.10.2025"], ["leave", "outside"]]);
    await waitFor(() => expect([picker.from().value, picker.to().value]).toEqual(["", "20.10.2025"]));
    // What a screen reader gets at the moment of focus.
    const atFocus: { invalid: string | null; description: string | undefined }[] = [];
    picker.from().addEventListener("focus", (e) => {
      const input = e.target as HTMLInputElement;
      const described = input.getAttribute("aria-describedby");
      atFocus.push({ invalid: input.getAttribute("aria-invalid"), description: described ? document.getElementById(described)?.textContent ?? undefined : undefined });
    });
    fireEvent.click(d.getByRole("button", { name: de.grant }));
    // The calendar's onClose settles one effect after close(): wait for it.
    await waitFor(() => expect(fp().isOpen).toBe(false));
    await waitFor(() => expect(calendarsOpen()).toBe(0));
    expect(changes()).toEqual([]);
    expect(d.getByText(de.periodStartRequired)).toBeTruthy();
    const from = picker.from();
    expect(from.getAttribute("aria-invalid")).toBe("true");
    expect(document.getElementById(from.getAttribute("aria-describedby")!)?.textContent).toBe(de.periodStartRequired);
    expect(atFocus).toEqual([{ invalid: "true", description: de.periodStartRequired }]);
    expect(document.activeElement).toBe(from);
    // The To day is kept, the From stays empty, and the hint stays.
    expect([picker.from().value, picker.to().value]).toEqual(["", "20.10.2025"]);
    expect(d.getByText(de.periodStartRequired)).toBeTruthy();
    expect(changes()).toEqual([]);
    expect(watching.errors).toEqual([]);
    // A click on the field opens the calendar again.
    fireEvent.click(from);
    expect(fp().isOpen).toBe(true);
  });

  // The first day is no field of our wrappers, so the form says its error
  // (pklnx/archivum#241). Fake timers from the code on: the pause is moved
  // on, never waited for; the date picker is set up with the real ones.
  describe("a missing first day, with the code typed and Enter at once", () => {
    afterEach(() => void vi.useRealTimers());
    const pass = (ms: number) => act(() => void vi.advanceTimersByTime(ms));
    const said = () => [...document.querySelectorAll("p[aria-live=assertive]")].map((r) => r.textContent).filter(Boolean);
    async function sendWithCode() {
      const opened = await open(true);
      const { d, period: { picker } } = opened;
      fill(d);
      run(picker, [["type", "to", "20.10.2025"], ["leave", "outside"]]);
      await waitFor(() => expect([picker.from().value, picker.to().value]).toEqual(["", "20.10.2025"]));
      vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout", "performance"] });
      resetTyping();
      const code = d.getByLabelText(de.code);
      act(() => code.focus());
      fireEvent.input(code, { target: { value: "123456" } });
      fireEvent.keyDown(code, { key: "Enter" });
      const send = () => void fireEvent.submit(code.closest("form")!);
      send();
      expect(document.activeElement).toBe(picker.from());
      return { ...opened, send };
    }

    // Counter-proof: drop the speak call.
    it("its error is said when the pause after the last key is over, by one region only", async () => {
      await sendWithCode();
      pass(typingPause - 1);
      expect(said()).toEqual([]);
      pass(1);
      expect(said()).toEqual([de.periodStartRequired]);
    });

    // Counter-proof: drop the quiet call in the period's onChange.
    it.each([["waiting", typingPause - 1], ["said", typingPause]])("choosing a first day ends it (%s)", async (_when, ms) => {
      const { period: { fp } } = await sendWithCode();
      pass(ms);
      act(() => fp().setDate([new Date(2025, 9, 1), new Date(2025, 9, 20)], true));
      expect(said()).toEqual([]);
      pass(typingPause);
      expect(said()).toEqual([]);
    });

    // Counter-proof: drop the quiet call at the start of submit.
    it("the next submit ends it when something else is missing", async () => {
      const { d, send } = await sendWithCode();
      pass(typingPause);
      expect(said()).toEqual([de.periodStartRequired]);
      fireEvent.change(d.getByLabelText(de.label), { target: { value: "" } });
      send();
      expect(document.activeElement).toBe(d.getByLabelText(de.label));
      pass(speakDelay);
      expect(said()).toEqual([]);
    });
  });

  it("the hint appears only after a submit and goes once the period is fixed", async () => {
    const first = await open();
    fill(first.d);
    const p = first.period.picker;
    run(p, [["type", "to", "20.10.2025"], ["leave", "outside"]]);
    await waitFor(() => expect(p.to().value).toBe("20.10.2025"));
    expect(first.d.queryByText(de.periodStartRequired)).toBeNull();
    fireEvent.click(first.d.getByRole("button", { name: de.grant }));
    expect(first.d.getByText(de.periodStartRequired)).toBeTruthy();
    // A From day fixes it.
    run(p, [["type", "from", "01.10.2025"], ["enter", "from"]]);
    await waitFor(() => expect(first.d.queryByText(de.periodStartRequired)).toBeNull());
    fireEvent.click(first.d.getByRole("button", { name: de.grant }));
    await waitFor(() => expect(changes()).toHaveLength(1));
    expect(changes()[0]!.body).toMatchObject({ periodFrom: dateOfDay("2025-10-01").toISOString(), periodUntil: dateOfDay("2025-10-21").toISOString() });
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());

    // Emptying the To day fixes it too: all dates.
    const second = await openAgain();
    fill(second.d);
    const q = second.period.picker;
    run(q, [["type", "to", "20.10.2025"], ["leave", "outside"]]);
    await waitFor(() => expect(q.to().value).toBe("20.10.2025"));
    fireEvent.click(second.d.getByRole("button", { name: de.grant }));
    expect(second.d.getByText(de.periodStartRequired)).toBeTruthy();
    expect(changes()).toHaveLength(1);
    run(q, [["type", "to", ""], ["leave", "outside"]]);
    await waitFor(() => expect(second.d.queryByText(de.periodStartRequired)).toBeNull());
    fireEvent.click(second.d.getByRole("button", { name: de.grant }));
    await waitFor(() => expect(changes()).toHaveLength(2));
    expect(changes()[1]!.body).toMatchObject({ periodFrom: null, periodUntil: null });
    // No request ever left with a last day alone.
    expect(changes().filter((r) => (r.body as { periodFrom: unknown; periodUntil: unknown }).periodFrom === null && (r.body as { periodUntil: unknown }).periodUntil !== null)).toEqual([]);
    expect(watching.errors).toEqual([]);
  });

  /** The dialog opened again on the page that is already shown. */
  async function openAgain() {
    fireEvent.click(screen.getByRole("button", { name: de.grant }));
    const d = dialog();
    const from = () => d.getByLabelText(de.periodFrom) as HTMLInputElement;
    return { d, period: { picker: { from, to: () => d.getByLabelText(de.periodUntil) as HTMLInputElement, other: () => d.getByLabelText(de.auditorName) }, fp: () => fpOf(from()) } };
  }

  it("focus goes to the first wrong thing in form order", async () => {
    // (a) The name is missing and the period is open: the auditor field first.
    const first = await open();
    fireEvent.change(first.d.getByLabelText(de.label), { target: { value: "Prüfung 2025" } });
    fireEvent.click(first.d.getByLabelText("team"));
    run(first.period.picker, [["type", "to", "20.10.2025"], ["leave", "outside"]]);
    await waitFor(() => expect(first.period.picker.to().value).toBe("20.10.2025"));
    fireEvent.click(first.d.getByRole("button", { name: de.grant }));
    expect(document.activeElement).toBe(first.d.getByLabelText(de.auditorName));
    expect(first.d.getByText(de.auditorRequired)).toBeTruthy();
    expect(first.d.getByText(de.periodStartRequired)).toBeTruthy();
    expect(changes()).toEqual([]);
    fireEvent.click(first.d.getByRole("button", { name: t.cancel }));
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());

    // (b) The period is open and the last day of access is emptied: the
    // period comes first in the form.
    const second = await openAgain();
    fill(second.d);
    const valid = { from: () => second.d.getByLabelText(de.validFrom) as HTMLInputElement, to: () => second.d.getByLabelText(de.validUntil) as HTMLInputElement, other: () => second.d.getByLabelText(de.auditorName) };
    run(second.period.picker, [["type", "to", "20.10.2025"], ["leave", "outside"]]);
    run(valid, [["type", "to", ""], ["leave", "outside"]]);
    await waitFor(() => expect([second.period.picker.to().value, valid.to().value]).toEqual(["20.10.2025", ""]));
    fireEvent.click(second.d.getByRole("button", { name: de.grant }));
    await waitFor(() => expect(second.period.fp().isOpen).toBe(false));
    await waitFor(() => expect(calendarsOpen()).toBe(0));
    expect(document.activeElement).toBe(second.period.picker.from());
    expect(second.d.getByText(de.periodStartRequired)).toBeTruthy();
    expect(second.d.getByText(de.validRequired)).toBeTruthy();
    expect(changes()).toEqual([]);
    expect(watching.errors).toEqual([]);
  });
});

describe("extend and revoke", () => {
  // Counter-proof: drop the HiddenSubmit from ExtendModal, and the form has
  // no submit button (Enter then sends nothing with 2FA; jsdom does no
  // implicit submission, so only its existence and state are checked here).
  it("extends to a chosen later day with the step-up", async () => {
    await show();
    fireEvent.click(within(row("Betriebsprüfung 2021–2023")).getByRole("button", { name: a.actions("Betriebsprüfung 2021–2023") }));
    fireEvent.click(screen.getByRole("menuitem", { name: a.extend }));
    const d = dialog();
    expect(d.getByText(a.extendText(day(local(2026, 11, 30))))).toBeTruthy();
    const select = d.getByLabelText(a.newLastDay) as HTMLSelectElement;
    const days = extensionDays(grants[0]!.endsAt);
    expect([...select.options].map((o) => o.value)).toEqual(days);
    fireEvent.change(select, { target: { value: days[1] } });
    const hidden = select.closest("form")!.querySelector<HTMLButtonElement>("button[type=submit]");
    expect(hidden).not.toBeNull();
    expect(hidden!.disabled).toBe(false);
    fireEvent.change(d.getByLabelText(a.currentPassword, { selector: "input" }), { target: { value: "pat-password" } });
    fireEvent.click(d.getByRole("button", { name: a.extend }));
    await waitFor(() =>
      expect(changes()).toEqual([
        { method: "PATCH", url: "/api/auditor-grants/1", body: { endsAt: dateOfDay(shiftDay(days[1]!, 1)).toISOString(), currentPassword: "pat-password", code: "" } },
      ]),
    );
  });

  it("explains a refused extension of a revoked grant", async () => {
    refusal = { status: 409, error: "the grant was revoked; create a new one" };
    await show();
    fireEvent.click(within(row("Locked")).getByRole("button", { name: a.actions("Locked") }));
    fireEvent.click(screen.getByRole("menuitem", { name: a.extend }));
    fireEvent.click(dialog().getByRole("button", { name: a.extend }));
    expect(await dialog().findByText(a.revokedAlready)).toBeTruthy();
  });

  it("does not take credentials changed meanwhile for an SMTP account", async () => {
    refusal = { status: 409, error: "your password, 2FA or passkeys were changed meanwhile; try again", code: "credentials_changed" };
    await show();
    fireEvent.click(within(row("Locked")).getByRole("button", { name: a.actions("Locked") }));
    fireEvent.click(screen.getByRole("menuitem", { name: a.extend }));
    fireEvent.click(dialog().getByRole("button", { name: a.extend }));
    expect(await dialog().findByText(t.credentialsChanged)).toBeTruthy();
  });

  it("revokes only after the confirmation", async () => {
    await show();
    fireEvent.click(within(row("Betriebsprüfung 2021–2023")).getByRole("button", { name: a.actions("Betriebsprüfung 2021–2023") }));
    fireEvent.click(screen.getByRole("menuitem", { name: a.revoke }));
    const d = dialog();
    expect(d.getByText(a.revokeText("stb-meyer"))).toBeTruthy();
    expect(changes()).toEqual([]);
    fireEvent.click(d.getByRole("button", { name: a.revoke }));
    await waitFor(() => expect(changes()).toEqual([{ method: "DELETE", url: "/api/auditor-grants/1", body: undefined }]));
    expect(await screen.findByText(a.revoked("Betriebsprüfung 2021–2023"))).toBeTruthy();
  });
});

describe("extensionDays", () => {
  const now = new Date(2026, 10, 4, 12);
  it("offers four weeks, three and six months after the end, and the latest day 365 days from today", () => {
    const end = new Date(2026, 11, 1).toISOString(); // last day Nov 30
    expect(extensionDays(end, now)).toEqual(["2026-12-28", "2027-03-01", "2027-05-31", "2027-11-03"]);
  });
  it("never offers more than 365 days from today, nor a day before the current end", () => {
    const end = new Date(2027, 9, 1).toISOString(); // last day Sep 30, 2027
    expect(extensionDays(end, now)).toEqual(["2027-10-28", "2027-11-03"]);
    expect(extensionDays(new Date(2027, 10, 4).toISOString(), now)).toEqual([]);
  });
  it("counts from today for an expired grant", () => {
    expect(extensionDays(new Date(2026, 9, 1).toISOString(), now)[0]).toBe("2026-12-02");
  });
});
