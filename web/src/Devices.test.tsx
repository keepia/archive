import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { Tab, TabList, TabPanel, TabPanels, Tabs } from "@carbon/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import type { Device } from "./deviceApi";
import { DeviceItems, DeviceSection, DeviceTable, deviceClient, deviceDetails } from "./Devices";
import { day, relativeTime, shortDate } from "./format";
import { applySettings, t } from "./i18n";

const device: Device = {
  id: 1, name: "Mac", client: "archivum-mac", scopes: ["read", "sync"], createdAt: "2026-10-01T00:00:00Z",
  lastUsedAt: null, lastFeedAt: null, expiresAt: "2026-12-01T00:00:00Z", revokedAt: null, state: "active",
  copyLocked: false, copyDeletionRequested: false,
};
const revokedDevice: Device = { ...device, id: 2, name: "Old Mac", state: "revoked", revokedAt: "2026-10-02T00:00:00Z" };

/** Signed out by the user's own password change: its offline copy is locked. */
const lockedDevice: Device = { ...revokedDevice, id: 5, name: "Lost Mac", expiresAt: "2026-11-30T12:00:00Z", copyLocked: true };

const revokeButton = (name: string) => ({ name: `${t.deviceRevoke} ${name}` });

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
});

describe("deviceClient", () => {
  it("names the known apps in the UI's language, and another by the server's label", () => {
    expect(deviceClient("archivum-mac")).toBe(t.deviceClientMac);
    expect(deviceClient("archivum-windows", "archivum for Windows")).toBe(t.deviceClientWindows);
    expect(deviceClient("other", "Other app")).toBe("Other app");
    expect(deviceClient("other")).toBe("other");
  });
});

describe("deviceDetails", () => {
  it("names the app, a state that does not work, the sign-in and the use", () => {
    expect(deviceDetails(device)).toBe([t.deviceClientMac, t.deviceCreated(shortDate(device.createdAt)), t.deviceNeverUsed].join(" · "));
    expect(deviceDetails(revokedDevice)).toContain(` · ${t.deviceState("revoked")} · `);
  });

  it("names the offline copy's last check only when there was one", () => {
    const lastFeedAt = "2026-10-05T00:00:00Z";
    expect(deviceDetails({ ...device, lastFeedAt }).split(" · ").at(-1)).toBe(`offline copy checked ${relativeTime(lastFeedAt)}`);
    expect(deviceDetails(device)).not.toContain("offline");
    applySettings({ language: "de", locale: "de" });
    try {
      expect(deviceDetails({ ...device, lastFeedAt })).toContain(" · Offline-Kopie geprüft ");
    } finally {
      applySettings({ language: "en", locale: "en" });
    }
  });
});

describe("DeviceTable", () => {
  it("shows when the offline copy was last checked, or never", () => {
    const lastFeedAt = "2026-10-05T00:00:00Z";
    render(<DeviceTable devices={[device, { ...device, id: 3, lastFeedAt }]} revoke={vi.fn()} />);
    const column = screen.getAllByRole("columnheader").findIndex((h) => h.textContent === "Offline copy checked");
    const cells = screen.getAllByRole("row").slice(1).map((r) => within(r).getAllByRole("cell")[column]!.textContent);
    expect(cells).toEqual(["never", relativeTime(lastFeedAt)]);
  });

  it("shows the app, state and use, and revokes only active devices after asking", () => {
    const revoke = vi.fn();
    render(<DeviceTable devices={[device, revokedDevice]} revoke={revoke} />);
    const header = screen.getAllByRole("columnheader").map((h) => h.textContent);
    expect(header).toEqual([t.colName, t.deviceColClient, t.colState, t.deviceColCreated, t.colLastUsed, t.deviceColChecked, t.colActions]);
    const rows = screen.getAllByRole("row").slice(1);
    expect(within(rows[0]!).getByText(t.deviceClientMac)).toBeTruthy();
    expect(within(rows[0]!).getByText(t.deviceState("active"))).toBeTruthy();
    expect(within(rows[0]!).getByText(t.deviceNeverUsed)).toBeTruthy();
    expect(within(rows[1]!).getByText(t.deviceState("revoked"))).toBeTruthy();
    expect(within(rows[1]!).queryByRole("button")).toBeNull();

    fireEvent.click(within(rows[0]!).getByRole("button", revokeButton("Mac")));
    expect(revoke).not.toHaveBeenCalled();
    const dialog = screen.getByRole("dialog", { name: t.deviceRevokeTitle("Mac") });
    expect(dialog.closest(".cds--modal")!.className).toContain("cds--modal--danger");
    expect(within(dialog).getByText(t.deviceRevokeText)).toBeTruthy();
    fireEvent.click(within(dialog).getByRole("button", { name: t.cancel }));
    expect(revoke).not.toHaveBeenCalled();

    fireEvent.click(within(rows[0]!).getByRole("button", revokeButton("Mac")));
    fireEvent.click(within(screen.getByRole("dialog")).getByRole("button", { name: t.deviceRevoke }));
    expect(revoke).toHaveBeenCalledTimes(1);
    expect(revoke).toHaveBeenCalledWith(device);
  });
});

describe("DeviceItems", () => {
  it("offers revoking only active devices, after asking", () => {
    const revoke = vi.fn();
    render(<DeviceItems devices={[device, revokedDevice]} revoke={revoke} />);
    expect(screen.getAllByRole("button")).toHaveLength(1);
    expect(screen.getByText("Old Mac")).toBeTruthy();
    fireEvent.click(screen.getByRole("button", revokeButton("Mac")));
    expect(revoke).not.toHaveBeenCalled();
    const dialog = screen.getByRole("dialog", { name: t.deviceRevokeTitle("Mac") });
    expect(dialog.closest(".cds--modal")!.className).toContain("cds--modal--danger");
    fireEvent.click(within(dialog).getByRole("button", { name: t.deviceRevoke }));
    expect(revoke).toHaveBeenCalledWith(device);
  });
});

// Counter-proofs: show the button for every signed-out device (hasAction):
// "Old Mac" has one; leave the note out: it is missing.
describe.each([
  ["DeviceTable", DeviceTable],
  ["DeviceItems", DeviceItems],
])("%s with a locked offline copy (pklnx/archivum#283)", (_, List) => {
  it("offers to delete the copy, only there, and asks in its own words", () => {
    const revoke = vi.fn();
    render(<List devices={[revokedDevice, lockedDevice]} revoke={revoke} />);
    expect(screen.getAllByRole("button").map((b) => b.getAttribute("aria-label"))).toEqual(["Delete offline copy Lost Mac"]);
    fireEvent.click(screen.getByRole("button"));
    const dialog = screen.getByRole("dialog", { name: "Delete the offline copy on “Lost Mac”?" });
    expect(within(dialog).getByText(t.deviceDeleteCopyText(day(lockedDevice.expiresAt)))).toBeTruthy();
    expect(within(dialog).queryByText(t.deviceRevokeText)).toBeNull();
    fireEvent.click(within(dialog).getByRole("button", { name: t.cancel }));
    expect(revoke).not.toHaveBeenCalled();
    fireEvent.click(screen.getByRole("button", { name: "Delete offline copy Lost Mac" }));
    fireEvent.click(within(screen.getByRole("dialog")).getByRole("button", { name: "Delete" }));
    expect(revoke).toHaveBeenCalledExactlyOnceWith(lockedDevice);
  });

  it("notes a requested deletion at the device, without a button", () => {
    render(<List devices={[revokedDevice, { ...lockedDevice, copyLocked: false, copyDeletionRequested: true }]} revoke={vi.fn()} />);
    expect(screen.queryByRole("button")).toBeNull();
    const note = screen.getByText("Deletion of offline copy requested");
    expect(note.closest("tr, li")!.textContent).toContain("Lost Mac");
  });
});

describe("DeviceSection", () => {
  /** Answers the profile's device requests and records them. */
  function serve(lists: Device[][], revokeStatus = 204) {
    const calls: string[] = [];
    const json = (body: unknown, status = 200) => new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } });
    vi.spyOn(globalThis, "fetch").mockImplementation(async (input, init) => {
      const call = `${init?.method ?? "GET"} ${String(input)}`;
      calls.push(call);
      if (call === "GET /api/profile/devices") return json({ max: 20, devices: lists.shift() ?? [] });
      if (call === "DELETE /api/profile/devices/1") {
        return revokeStatus === 204 ? new Response(null, { status: 204 }) : json({ error: "boom" }, revokeStatus);
      }
      throw new Error(`unexpected request ${call}`);
    });
    return calls;
  }

  it("explains devices, lists them, and revokes one after asking", async () => {
    const calls = serve([[device], [{ ...device, state: "revoked", revokedAt: "2026-10-03T00:00:00Z" }]]);
    render(<DeviceSection />);
    await screen.findByText("Mac");
    expect(screen.getByText(t.devicesText)).toBeTruthy();
    expect(screen.getByText(t.devicesSignedOutOn)).toBeTruthy();
    fireEvent.click(screen.getByRole("button", revokeButton("Mac")));
    fireEvent.click(within(screen.getByRole("dialog")).getByRole("button", { name: t.deviceRevoke }));
    await waitFor(() => expect(screen.getByText(t.deviceState("revoked"))).toBeTruthy());
    expect(screen.getByRole("status").textContent).toBe(t.deviceRevoked("Mac"));
    await waitFor(() => expect(calls).toEqual(["GET /api/profile/devices", "DELETE /api/profile/devices/1", "GET /api/profile/devices"]));
    expect(screen.queryByRole("button", revokeButton("Mac"))).toBeNull();
  });

  it("says when there are no devices", async () => {
    serve([[]]);
    render(<DeviceSection />);
    expect(await screen.findByText(t.deviceNone)).toBeTruthy();
    expect(screen.queryByRole("table")).toBeNull();
  });

  it("shows a failed revoke and the list as it is", async () => {
    serve([[device], [device]], 500);
    render(<DeviceSection />);
    await screen.findByText("Mac");
    fireEvent.click(screen.getByRole("button", revokeButton("Mac")));
    fireEvent.click(within(screen.getByRole("dialog")).getByRole("button", { name: t.deviceRevoke }));
    expect(await screen.findByText(t.failed("boom"))).toBeTruthy();
    expect(screen.getByRole("button", revokeButton("Mac"))).toBeTruthy();
  });
});

describe("DeviceSection revokes (pklnx/archivum#223)", () => {
  const mac = (id: number, name: string): Device => ({ ...device, id, name });
  /** The devices the server holds; a DELETE revokes one, of an already revoked device it answers 404. */
  let server: Device[];
  /** DELETEs that wait until their promise resolves, by device id; "list": the GETs of the list. */
  let held: Map<number | "list", Promise<void>>;
  /** DELETEs whose answer waits after the server has revoked the device, by device id. */
  let late: typeof held;
  /** DELETEs that fail, by device id: what the server's list becomes meanwhile (or stays). */
  let failing: Map<number, () => void>;
  let calls: string[];

  /** Holds a DELETE (or, with late, only its answer) or the list, and returns its release. */
  function hold(id: number | "list", by = held): () => void {
    let release!: () => void;
    by.set(id, new Promise<void>((r) => (release = r)));
    return release;
  }

  function start(devices: Device[]) {
    server = devices;
    held = new Map();
    late = new Map();
    failing = new Map();
    calls = [];
    const json = (body: unknown, status = 200) => new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } });
    vi.spyOn(globalThis, "fetch").mockImplementation(async (input, init) => {
      const call = `${init?.method ?? "GET"} ${String(input)}`;
      calls.push(call);
      if (call === "GET /api/profile/devices") {
        await held.get("list");
        return json({ max: 20, devices: server });
      }
      const del = /^DELETE \/api\/profile\/devices\/(\d+)$/.exec(call);
      if (del) {
        const id = Number(del[1]);
        await held.get(id);
        const fail = failing.get(id);
        if (fail) {
          fail();
          return json({ error: "boom" }, 500);
        }
        const found = server.find((d) => d.id === id);
        if (found?.copyLocked) {
          server = server.map((d) => (d.id === id ? { ...d, copyLocked: false, copyDeletionRequested: true } : d));
          return new Response(null, { status: 204 });
        }
        if (found?.state !== "active") return json({ error: "not found" }, 404);
        server = server.map((d) => (d.id === id ? { ...d, state: "revoked", revokedAt: "2026-10-03T00:00:00Z" } : d));
        await late.get(id);
        return new Response(null, { status: 204 });
      }
      throw new Error(`unexpected request ${call}`);
    });
    // The profile's tabs, so the panel is named by its tab.
    render(
      <Tabs>
        <TabList aria-label="Profile">
          <Tab>{t.devices}</Tab>
        </TabList>
        <TabPanels>
          <TabPanel>
            <DeviceSection />
          </TabPanel>
        </TabPanels>
      </Tabs>,
    );
  }

  /** Opens a device's dialog from its focused Revoke button, as a click in a browser does. */
  function ask(name: string) {
    const button = screen.getByRole("button", revokeButton(name));
    button.focus();
    fireEvent.click(button);
    return screen.getByRole("dialog", { name: t.deviceRevokeTitle(name) });
  }
  function confirm(name: string) {
    fireEvent.click(within(ask(name)).getByRole("button", { name: t.deviceRevoke }));
  }
  const rowOf = (name: string) => screen.getByText(name, { selector: ".profile-table__name" }).closest("tr")!;
  const deletes = () => calls.filter((c) => c.startsWith("DELETE"));

  it("says which device was revoked and puts the focus on the next device's Revoke", async () => {
    start([mac(1, "iMac"), mac(2, "Mac"), mac(3, "MacBook")]);
    await screen.findByText("Mac");
    confirm("Mac");
    await waitFor(() => expect(screen.getByRole("status").textContent).toBe(t.deviceRevoked("Mac")));
    expect(document.activeElement).toBe(screen.getByRole("button", revokeButton("MacBook")));
    expect(within(rowOf("Mac")).getByText(t.deviceState("revoked"))).toBeTruthy();
    // The status line is the only live region: the table's body is not.
    expect(screen.getByRole("table").querySelector("tbody")!.getAttribute("aria-live")).toBe("off");
    expect(screen.getAllByRole("status")).toHaveLength(1);
    await waitFor(() => expect(calls.filter((c) => c.startsWith("GET"))).toHaveLength(2));
    expect(document.activeElement).toBe(screen.getByRole("button", revokeButton("MacBook")));
  });

  // Counter-proof: say deviceRevoked for every device: the status line differs;
  // look only for active devices after the answer (next): the focus goes to
  // the tab; make acted() return the locked device as it is: with the list
  // held, its button stays and the note is missing.
  it("requests the deletion of a locked copy, says so, notes it and moves the focus on (pklnx/archivum#283)", async () => {
    start([{ ...lockedDevice, id: 1, name: "Lost Mac" }, mac(2, "Old"), { ...lockedDevice, id: 3, name: "Other Mac" }].map((d) => (d.id === 2 ? { ...d, state: "revoked" as const } : d)));
    await screen.findByText("Lost Mac");
    const release = hold("list");
    const button = screen.getByRole("button", { name: "Delete offline copy Lost Mac" });
    button.focus();
    fireEvent.click(button);
    fireEvent.click(within(screen.getByRole("dialog")).getByRole("button", { name: t.deviceDeleteCopyConfirm }));
    await waitFor(() => expect(screen.getByRole("status").textContent).toBe("The offline copy on “Lost Mac” will be deleted when the device connects."));
    // Before the list is there again.
    expect(within(rowOf("Lost Mac")).getByText(t.deviceCopyDeletionRequested)).toBeTruthy();
    expect(within(rowOf("Lost Mac")).queryByRole("button")).toBeNull();
    expect(document.activeElement).toBe(screen.getByRole("button", { name: "Delete offline copy Other Mac" }));
    release();
    await waitFor(() => expect(calls.filter((c) => c.startsWith("GET"))).toHaveLength(2));
    expect(deletes()).toEqual(["DELETE /api/profile/devices/1"]);
    expect(within(rowOf("Lost Mac")).getByText(t.deviceCopyDeletionRequested)).toBeTruthy();
  });

  it("puts the focus on the previous device's Revoke after the last active device", async () => {
    start([mac(1, "iMac"), mac(2, "Mac"), { ...mac(3, "Old Mac"), state: "revoked" }]);
    await screen.findByText("Mac");
    confirm("Mac");
    await waitFor(() => expect(screen.getByRole("status").textContent).toBe(t.deviceRevoked("Mac")));
    expect(document.activeElement).toBe(screen.getByRole("button", revokeButton("iMac")));
  });

  it("puts the focus on the Devices tab when no active device is left", async () => {
    start([mac(1, "Mac")]);
    await screen.findByText("Mac");
    confirm("Mac");
    await waitFor(() => expect(screen.getByRole("status").textContent).toBe(t.deviceRevoked("Mac")));
    expect(document.activeElement).toBe(screen.getByRole("tab", { name: t.devices }));
  });

  it("has the status line in place and empty before the answer, and empties it at each confirm", async () => {
    start([mac(1, "iMac"), mac(2, "Mac"), mac(3, "MacBook")]);
    await screen.findByText("Mac");
    expect(screen.queryByRole("status")).toBeNull();
    let release = hold(2);
    confirm("Mac");
    await waitFor(() => expect(deletes()).toEqual(["DELETE /api/profile/devices/2"]));
    expect(screen.getByRole("status").textContent).toBe("");
    release();
    await waitFor(() => expect(screen.getByRole("status").textContent).toBe(t.deviceRevoked("Mac")));

    release = hold(1);
    confirm("iMac");
    await waitFor(() => expect(deletes()).toHaveLength(2));
    expect(screen.getByRole("status").textContent).toBe("");
    release();
    await waitFor(() => expect(screen.getByRole("status").textContent).toBe(t.deviceRevoked("iMac")));
  });

  it("shows a failed revoke after the status line, says nothing there, and leaves the focus on the button", async () => {
    start([mac(1, "iMac"), mac(2, "Mac")]);
    failing.set(2, () => {});
    await screen.findByText("Mac");
    confirm("Mac");
    const alert = await screen.findByRole("alert");
    expect(alert.textContent).toBe(t.failed("boom"));
    await waitFor(() => expect(calls.filter((c) => c.startsWith("GET"))).toHaveLength(2));
    const status = screen.getByRole("status");
    expect(status.textContent).toBe("");
    expect(document.activeElement).toBe(screen.getByRole("button", revokeButton("Mac")));
    // After the table, before the error.
    expect(screen.getByRole("table").compareDocumentPosition(status) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    expect(status.compareDocumentPosition(alert) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
  });

  it("sends one request when the same device is confirmed twice", async () => {
    start([mac(1, "iMac"), mac(2, "Mac")]);
    await screen.findByText("Mac");
    const release = hold(2);
    confirm("Mac");
    await waitFor(() => expect(deletes()).toHaveLength(1));
    confirm("Mac");
    release();
    await waitFor(() => expect(screen.getByRole("status").textContent).toBe(t.deviceRevoked("Mac")));
    await waitFor(() => expect(calls.filter((c) => c.startsWith("GET"))).toHaveLength(2));
    expect(deletes()).toEqual(["DELETE /api/profile/devices/2"]);
    expect(screen.queryByRole("alert")).toBeNull();
  });

  it("leaves the focus in another device's dialog when an answer comes late", async () => {
    start([mac(1, "iMac"), mac(2, "Mac"), mac(3, "MacBook")]);
    await screen.findByText("Mac");
    const release = hold(2);
    confirm("Mac");
    await waitFor(() => expect(deletes()).toHaveLength(1));
    const dialog = ask("MacBook");
    const cancel = within(dialog).getByRole("button", { name: t.cancel });
    cancel.focus();
    release();
    await waitFor(() => expect(screen.getByRole("status").textContent).toBe(t.deviceRevoked("Mac")));
    expect(within(rowOf("Mac")).getByText(t.deviceState("revoked"))).toBeTruthy();
    expect(document.activeElement).toBe(cancel);
    await waitFor(() => expect(calls.filter((c) => c.startsWith("GET"))).toHaveLength(2));
    expect(document.activeElement).toBe(cancel);
  });

  it("puts the focus on the Devices tab when a failed revoke's button is gone after the reload", async () => {
    start([mac(1, "Mac")]);
    // Revoked elsewhere meanwhile: the reloaded list has no Revoke for it.
    failing.set(1, () => {
      server = server.map((d) => ({ ...d, state: "revoked" }));
    });
    await screen.findByText("Mac");
    const reload = hold("list");
    confirm("Mac");
    await screen.findByRole("alert");
    // Until the list is reloaded, the button is there and has the focus.
    expect(document.activeElement).toBe(screen.getByRole("button", revokeButton("Mac")));
    reload();
    await waitFor(() => expect(screen.queryByRole("button", revokeButton("Mac"))).toBeNull());
    await waitFor(() => expect(document.activeElement).toBe(screen.getByRole("tab", { name: t.devices })));
  });

  it("puts the focus on the Devices tab when the reload shows the newly focused device as no longer active", async () => {
    start([mac(1, "iMac"), mac(2, "Mac"), mac(3, "MacBook")]);
    await screen.findByText("Mac");
    // Expired meanwhile: the answer moves the focus to its Revoke, which the reload takes away.
    server = server.map((d) => (d.id === 3 ? { ...d, state: "expired" } : d));
    const reload = hold("list");
    confirm("Mac");
    await waitFor(() => expect(document.activeElement).toBe(screen.getByRole("button", revokeButton("MacBook"))));
    reload();
    await waitFor(() => expect(within(rowOf("MacBook")).getByText(t.deviceState("expired"))).toBeTruthy());
    expect(screen.getByRole("status").textContent).toBe(t.deviceRevoked("Mac"));
    await waitFor(() => expect(document.activeElement).toBe(screen.getByRole("tab", { name: t.devices })));
  });

  it("skips a device revoked while the answer was pending when it chooses the next Revoke", async () => {
    start([mac(1, "iMac"), mac(2, "Mac"), mac(3, "MacBook")]);
    await screen.findByText("Mac");
    const release = hold(1);
    confirm("iMac");
    await waitFor(() => expect(deletes()).toHaveLength(1));
    // A device added meanwhile shows that the second revoke's reload is done.
    server = [...server, mac(4, "Mac mini")];
    confirm("Mac");
    await screen.findByText("Mac mini");
    expect(screen.getByRole("status").textContent).toBe(t.deviceRevoked("Mac"));
    // The focus back on the first one's button, which its answer takes away.
    screen.getByRole("button", revokeButton("iMac")).focus();
    release();
    await waitFor(() => expect(screen.getByRole("status").textContent).toBe(t.deviceRevoked("iMac")));
    expect(document.activeElement).toBe(screen.getByRole("button", revokeButton("MacBook")));
  });

  // Counter-proof: empty the set of revoked devices in useEffect.
  it("moves the focus on when an answer comes right after another revoke's reload is shown", async () => {
    start([mac(1, "iMac"), mac(2, "Mac"), mac(3, "MacBook")]);
    await screen.findByText("Mac");
    const release = hold(1);
    confirm("iMac");
    await waitFor(() => expect(deletes()).toHaveLength(1));
    const reload = hold("list");
    confirm("Mac");
    await waitFor(() => expect(calls.filter((c) => c.startsWith("GET"))).toHaveLength(2));
    // The observer runs right after the reloaded list is in the page, before
    // React's later effects: the answer comes there.
    server = [...server, mac(4, "Mac mini")];
    const lastReload = hold("list");
    let answered = 0;
    const observer = new MutationObserver(() => {
      if (answered > 0 || !screen.queryByText("Mac mini")) return;
      answered++;
      screen.getByRole("button", revokeButton("iMac")).focus();
      release();
    });
    observer.observe(document.body, { childList: true, subtree: true });
    reload();
    // The last reload waits: what is shown now is from the answer alone.
    await waitFor(() => expect(calls.filter((c) => c.startsWith("GET"))).toHaveLength(3));
    observer.disconnect();
    expect(answered).toBe(1);
    expect(screen.getByRole("status").textContent).toBe(t.deviceRevoked("iMac"));
    expect(document.activeElement).toBe(screen.getByRole("button", revokeButton("MacBook")));
    expect(within(rowOf("iMac")).getByText(t.deviceState("revoked"))).toBeTruthy();
    // Without the added device again: shows when the last reload is done.
    server = server.filter((d) => d.id !== 4);
    lastReload();
    await waitFor(() => expect(screen.queryByText("Mac mini")).toBeNull());
    expect(document.activeElement).toBe(screen.getByRole("button", revokeButton("MacBook")));
  });

  it("leaves a focus lost with another revoke's reload to the revoke that still runs", async () => {
    start([mac(1, "iMac"), mac(2, "Mac"), mac(3, "MacBook")]);
    await screen.findByText("Mac");
    const answer = hold(1, late);
    confirm("iMac");
    await waitFor(() => expect(deletes()).toHaveLength(1));
    const release = hold(2);
    confirm("Mac");
    await waitFor(() => expect(deletes()).toHaveLength(2));
    screen.getByRole("button", revokeButton("iMac")).focus();
    release();
    // The reload after the second revoke already shows the first one's device revoked.
    await waitFor(() => expect(within(rowOf("iMac")).getByText(t.deviceState("revoked"))).toBeTruthy());
    expect(screen.getByRole("status").textContent).toBe(t.deviceRevoked("Mac"));
    answer();
    await waitFor(() => expect(screen.getByRole("status").textContent).toBe(t.deviceRevoked("iMac")));
    expect(document.activeElement).toBe(screen.getByRole("button", revokeButton("MacBook")));
  });

  it("revokes a device on a second try after a failure", async () => {
    start([mac(1, "iMac"), mac(2, "Mac")]);
    // A device added meanwhile shows that the reload is done.
    failing.set(2, () => {
      server = [...server, mac(3, "MacBook")];
    });
    await screen.findByText("Mac");
    confirm("Mac");
    await screen.findByText("MacBook");
    failing.delete(2);
    confirm("Mac");
    await waitFor(() => expect(screen.getByRole("status").textContent).toBe(t.deviceRevoked("Mac")));
    expect(deletes()).toEqual(["DELETE /api/profile/devices/2", "DELETE /api/profile/devices/2"]);
    expect(screen.queryByRole("alert")).toBeNull();
  });
});
