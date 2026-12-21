import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import type { Device } from "./deviceApi";
import { DeviceItems, DeviceSection, DeviceTable, deviceClient, deviceDetails } from "./Devices";
import { shortDate } from "./format";
import { t } from "./i18n";

const device: Device = {
  id: 1, name: "Mac", client: "archivum-mac", scopes: ["read", "sync"], createdAt: "2026-10-01T00:00:00Z",
  lastUsedAt: null, expiresAt: "2026-12-01T00:00:00Z", revokedAt: null, state: "active",
};
const revokedDevice: Device = { ...device, id: 2, name: "Old Mac", state: "revoked", revokedAt: "2026-10-02T00:00:00Z" };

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
});

describe("DeviceTable", () => {
  it("shows the app, state and use, and revokes only active devices after asking", () => {
    const revoke = vi.fn();
    render(<DeviceTable devices={[device, revokedDevice]} revoke={revoke} />);
    const header = screen.getAllByRole("columnheader").map((h) => h.textContent);
    expect(header).toEqual([t.colName, t.deviceColClient, t.colState, t.deviceColCreated, t.colLastUsed, t.colActions]);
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
    expect(calls).toEqual(["GET /api/profile/devices", "DELETE /api/profile/devices/1", "GET /api/profile/devices"]);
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
