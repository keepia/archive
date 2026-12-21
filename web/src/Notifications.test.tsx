import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { t } from "./i18n";
import type { Notifications } from "./notificationsApi";
import { notifyText } from "./notifyText";
import { ProfilePage } from "./Profile";

const n = notifyText("en");

const json = (body: unknown, status = 200) => new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } });
const empty: Notifications = {
  available: true,
  email: null,
  confirmed: false,
  confirmedAt: null,
  bounced: false,
  pendingEmail: null,
  codeExpiresAt: null,
};
const confirmedA: Notifications = { ...empty, email: "a@example.com", confirmed: true, confirmedAt: "2026-11-13T09:00:00Z" };

describe("Profile → Notifications (#397, part 5)", () => {
  let state: Notifications;
  let requests: { method: string; url: string; body?: unknown }[];
  let relayFails: boolean;

  beforeEach(() => {
    state = { ...empty };
    requests = [];
    relayFails = false;
    vi.stubGlobal("PublicKeyCredential", function PublicKeyCredential() {});
    vi.spyOn(globalThis, "fetch").mockImplementation(async (input, init) => {
      const method = init?.method ?? "GET";
      const url = String(input);
      const body = init?.body ? JSON.parse(String(init.body)) : undefined;
      requests.push({ method, url, body });
      switch (`${method} ${url}`) {
        case "GET /api/profile/notifications":
          return json(state);
        case "PUT /api/profile/notifications":
          // As the server: the address waits, also when the code mail is refused.
          state = { ...state, pendingEmail: body.email, codeExpiresAt: "2026-11-13T10:30:00Z" };
          if (relayFails) return json({ error: "the code could not be sent", code: "mail_failed" }, 502);
          return json(state);
        case "POST /api/profile/notifications/confirm":
          if (body.code !== "ABC DEF") return json({ error: "wrong code", code: "wrong_code" }, 400);
          state = {
            ...state,
            email: state.pendingEmail,
            confirmed: true,
            confirmedAt: "2026-11-13T10:05:00Z",
            bounced: false,
            pendingEmail: null,
            codeExpiresAt: null,
          };
          return json(state);
        case "DELETE /api/profile/notifications":
          state = { ...empty };
          return new Response(null, { status: 204 });
        case "DELETE /api/profile/notifications/pending":
          state = { ...state, pendingEmail: null, codeExpiresAt: null };
          return new Response(null, { status: 204 });
        case "GET /api/profile/2fa":
          return json({ enabled: true, required: true, admin: true, setupPending: false });
        case "GET /api/profile/passkeys":
          return json({ available: false, origin: "", max: 10, passkeys: [] });
        case "GET /api/profile/api-keys":
          return json({ max: 10, keys: [] });
        case "GET /api/profile/devices":
          return json({ max: 20, devices: [] });
      }
      throw new Error(`unexpected request ${method} ${url}`);
    });
  });
  afterEach(() => {
    cleanup();
    vi.unstubAllGlobals();
    vi.restoreAllMocks();
  });

  it("is not asked for or shown for members", async () => {
    render(<ProfilePage name="kim" />);
    await screen.findByRole("tab", { name: t.apiKeys });
    expect(screen.queryByRole("tab", { name: n.tab })).toBeNull();
    expect(requests.some((r) => r.url === "/api/profile/notifications")).toBe(false);
  });

  it("stays hidden for admins while alert mail is off on the server", async () => {
    state = { ...empty, available: false };
    render(<ProfilePage name="admin" admin />);
    await waitFor(() => expect(requests.some((r) => r.url === "/api/profile/notifications")).toBe(true));
    expect(screen.queryByRole("tab", { name: n.tab })).toBeNull();
  });

  it("lets an admin set, confirm and remove the address", async () => {
    render(<ProfilePage name="admin" admin />);
    fireEvent.click(await screen.findByRole("tab", { name: n.tab }));
    const email = screen.getByLabelText(n.email);
    fireEvent.change(email, { target: { value: " admin@example.com " } });
    fireEvent.click(screen.getByRole("button", { name: n.sendCode }));
    await screen.findByText(n.codeSentNow("admin@example.com"));
    const put = requests.find((r) => r.method === "PUT");
    expect(put?.body).toEqual({ email: "admin@example.com", language: "en" });
    expect(screen.getByText(/The new address admin@example.com waits for its code/)).toBeTruthy();

    const code = screen.getByLabelText(n.code);
    const form = code.closest("form")!;
    // One primary action in the tab: confirming, while a code waits.
    expect(form.closest('[role="tabpanel"]')!.querySelectorAll(".cds--btn--primary")).toHaveLength(1);
    fireEvent.change(code, { target: { value: "ZZZ ZZZ" } });
    fireEvent.click(within(form).getByRole("button", { name: n.confirm }));
    await screen.findByText(n.wrongCode);
    fireEvent.change(code, { target: { value: "ABC DEF" } });
    fireEvent.click(within(form).getByRole("button", { name: n.confirm }));
    await screen.findByText(n.confirmedNow);
    expect(screen.getByText(n.stateConfirmed)).toBeTruthy();
    expect(screen.queryByLabelText(n.code)).toBeNull();

    fireEvent.click(screen.getByRole("button", { name: n.remove }));
    await screen.findByText(n.removed);
    expect(requests.some((r) => r.method === "DELETE" && r.url === "/api/profile/notifications")).toBe(true);
    expect(screen.queryByRole("button", { name: n.remove })).toBeNull();
  });

  it("shows a new address waiting beside the confirmed one, and cancels it (pklnx/archivum#15)", async () => {
    state = { ...confirmedA, pendingEmail: "b@example.com", codeExpiresAt: "2026-11-13T10:30:00Z" };
    render(<ProfilePage name="admin" admin />);
    fireEvent.click(await screen.findByRole("tab", { name: n.tab }));
    // Both addresses: the active one with its state, the new one with the code form.
    expect(screen.getByText(n.stateConfirmed)).toBeTruthy();
    expect(screen.getByText(n.confirmed("a@example.com"))).toBeTruthy();
    expect(screen.getByText(/The new address b@example.com waits for its code/)).toBeTruthy();
    expect((screen.getByLabelText(n.email) as HTMLInputElement).value).toBe("b@example.com");
    const code = screen.getByLabelText(n.code);
    const panel = code.closest('[role="tabpanel"]')!;
    expect(panel.querySelectorAll(".cds--btn--primary")).toHaveLength(1);
    expect(screen.getByRole("button", { name: n.remove })).toBeTruthy();

    fireEvent.click(screen.getByRole("button", { name: n.cancel }));
    await screen.findByText(n.cancelled);
    expect(requests.some((r) => r.method === "DELETE" && r.url === "/api/profile/notifications/pending")).toBe(true);
    expect(requests.some((r) => r.method === "DELETE" && r.url === "/api/profile/notifications")).toBe(false);
    expect(screen.queryByLabelText(n.code)).toBeNull();
    expect(screen.queryByRole("button", { name: n.cancel })).toBeNull();
    expect(screen.getByText(n.confirmed("a@example.com"))).toBeTruthy();
    expect((screen.getByLabelText(n.email) as HTMLInputElement).value).toBe("a@example.com");
  });

  it("confirms a new address in place of the confirmed one", async () => {
    state = { ...confirmedA, pendingEmail: "b@example.com", codeExpiresAt: "2026-11-13T10:30:00Z" };
    render(<ProfilePage name="admin" admin />);
    fireEvent.click(await screen.findByRole("tab", { name: n.tab }));
    const code = screen.getByLabelText(n.code);
    fireEvent.change(code, { target: { value: "ABC DEF" } });
    fireEvent.click(within(code.closest("form")!).getByRole("button", { name: n.confirm }));
    await screen.findByText(n.confirmedNow);
    expect(screen.getByText(n.confirmed("b@example.com"))).toBeTruthy();
    expect(screen.queryByText(/waits for its code/)).toBeNull();
  });

  it("offers to cancel a new address whose code expired", async () => {
    state = { ...confirmedA, pendingEmail: "b@example.com" };
    render(<ProfilePage name="admin" admin />);
    fireEvent.click(await screen.findByRole("tab", { name: n.tab }));
    expect(screen.getByText(n.pendingExpired("b@example.com"))).toBeTruthy();
    expect(screen.queryByLabelText(n.code)).toBeNull();
    expect(screen.getByRole("button", { name: n.resend })).toBeTruthy();
    fireEvent.click(screen.getByRole("button", { name: n.cancel }));
    await screen.findByText(n.cancelled);
    expect(screen.queryByText(n.pendingExpired("b@example.com"))).toBeNull();
  });

  it("reads the state again after the relay refused the code mail", async () => {
    state = { ...confirmedA };
    relayFails = true;
    render(<ProfilePage name="admin" admin />);
    fireEvent.click(await screen.findByRole("tab", { name: n.tab }));
    fireEvent.change(screen.getByLabelText(n.email), { target: { value: "b@example.com" } });
    fireEvent.click(screen.getByRole("button", { name: n.sendCode }));
    await screen.findByText(n.mailFailed);
    // The new address waits on the server; the tab shows it and lets the admin cancel it.
    await screen.findByText(/The new address b@example.com waits for its code/);
    expect(requests.filter((r) => r.method === "GET" && r.url === "/api/profile/notifications")).toHaveLength(2);
    expect(screen.getByText(n.confirmed("a@example.com"))).toBeTruthy();
    expect(screen.getByRole("button", { name: n.cancel })).toBeTruthy();
    expect(screen.getByText(n.mailFailed)).toBeTruthy();
  });

  it("shows when the relay refused the address", async () => {
    state = { ...empty, email: "admin@example.com", bounced: true };
    render(<ProfilePage name="admin" admin />);
    fireEvent.click(await screen.findByRole("tab", { name: n.tab }));
    expect(screen.getByText(n.bounced)).toBeTruthy();
    expect((screen.getByLabelText(n.email) as HTMLInputElement).value).toBe("admin@example.com");
  });
});
