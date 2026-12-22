// The days of access by address in a time zone east or west of UTC
// (pklnx/archivum#128): the form starts from today in UTC, sends picked
// days unchanged as YYYY-MM-DD, and the list shows an entry's days as
// they are. Each zone runs in its own file (a date formatter keeps the
// zone it was made in), which sets TZ before its first formatter.
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterAll, afterEach, beforeAll, expect, it, vi } from "vitest";
import type { Account, AccountsResponse } from "../api";
import { AccountsPage } from "../AccountsPage";
import { addressTextFor } from "../addressText";
import { dateOfDay } from "../format";
import { applySettings, t } from "../i18n";

const a = addressTextFor("en");

const journal: Account = {
  name: "journal", kind: "smtp", enabled: true, removed: false, purging: false, purge: null, host: "", port: 0, tls: "tls",
  username: "", includedFolders: [], excludedFolders: [], syncInterval: "default", folders: [],
  goneMessages: 0, lastReconciledAt: null, addresses: ["archive@archive.example.com"], lastReceivedAt: null, fill: null, fills: [], firstReceived: null, sharedWith: [],
  sync: { state: "idle", lastRun: null, failureStreak: 0, failingSince: null, health: "ok", syncEvery: "6h0m0s", nextAt: null },
  addressAccess: [{ id: 1, user: "carol", address: "info@ex.com", from: "2026-01-01", until: "2026-03-14", shared: false, source: "manual" }],
};
const data: AccountsResponse = {
  accounts: [journal], shared: [], manage: true, syncInterval: "6h0m0s", syncIntervalMin: "5m0s", reconcileInterval: "", alertAfter: 3, smtp: { auth: "off" },
};

/**
 * The cases for zone at the instant now (an ISO time), whose day in UTC
 * is utcDay and in the zone another one; shown is how the list shows
 * carol's period (2026-01-01 to 2026-03-14) in en-US.
 */
export function addressZoneCases(zone: string, now: string, utcDay: string) {
  let bodies: unknown[];
  beforeAll(() => {
    vi.stubEnv("TZ", zone);
    applySettings({ language: "en", locale: "en-US" });
  });
  afterAll(() => {
    vi.unstubAllEnvs();
    applySettings({ language: "en", locale: "en" });
  });
  afterEach(() => {
    cleanup();
    vi.restoreAllMocks();
    vi.useRealTimers();
    document.querySelectorAll(".flatpickr-calendar").forEach((c) => c.remove());
  });

  function show() {
    bodies = [];
    vi.useFakeTimers({ toFake: ["Date"] });
    vi.setSystemTime(new Date(now));
    vi.spyOn(globalThis, "fetch").mockImplementation(async (_url, init) => {
      if (init?.method === "POST") {
        const body = JSON.parse(String(init.body));
        bodies.push(body);
        return new Response(JSON.stringify({ ...body, id: 2, shared: false, source: "manual" }), { status: 201, headers: { "Content-Type": "application/json" } });
      }
      return new Response(null, { status: 204 });
    });
    window.history.replaceState(null, "", "/?view=accounts&id=journal");
    render(<AccountsPage accounts={{ data, error: "", reload: () => {} }} admin={false} renamed={() => {}} showGone={() => {}} showAccount={() => {}} />);
    return within(screen.getByRole("region", { name: a.title }));
  }

  // Counter-proof: take the default from the local day (dayOfDate(new
  // Date())): the first day sent is the zone's day, not utcDay.
  it(`starts from today in UTC (${utcDay}) in ${zone} and sends it unchanged`, async () => {
    const s = show();
    fireEvent.change(s.getByLabelText(t.userName), { target: { value: "anna" } });
    fireEvent.change(s.getByLabelText(a.address), { target: { value: "anna@ex.com" } });
    fireEvent.click(s.getByRole("button", { name: a.add }));
    await waitFor(() => expect(bodies).toHaveLength(1));
    expect(bodies[0]).toEqual({ user: "anna", address: "anna@ex.com", from: utcDay, until: null });
  });

  // Counter-proof: send the days as instants (dateOfDay(d).toISOString()):
  // the body has times, a day off in one of the zones.
  it(`sends picked days unchanged as YYYY-MM-DD in ${zone}`, async () => {
    const s = show();
    fireEvent.change(s.getByLabelText(t.userName), { target: { value: "anna" } });
    fireEvent.change(s.getByLabelText(a.address), { target: { value: "anna@ex.com" } });
    type Picker = { _flatpickr: { setDate: (d: Date[], change: boolean) => void } };
    const from = s.getByLabelText(a.from) as unknown as Picker;
    const until = s.getByLabelText(a.until) as unknown as Picker;
    act(() => from._flatpickr.setDate([dateOfDay("2026-03-01")], true));
    act(() => until._flatpickr.setDate([dateOfDay("2026-03-31")], true));
    fireEvent.click(s.getByRole("button", { name: a.add }));
    await waitFor(() => expect(bodies).toHaveLength(1));
    expect(bodies[0]).toEqual({ user: "anna", address: "anna@ex.com", from: "2026-03-01", until: "2026-03-31" });
  });

  // Counter-proof: format the days with new Date("YYYY-MM-DD") (UTC
  // midnight): west of UTC the list shows Dec 31, 2025 to Mar 13, 2026.
  it(`shows an entry's days as they are in ${zone}`, () => {
    const s = show();
    // In the period column and in the lines under the user for a phone.
    expect(s.getAllByText("Jan 1, 2026 to Mar 14, 2026")).toHaveLength(2);
  });
}
