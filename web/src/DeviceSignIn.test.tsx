import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { UNAUTHORIZED_EVENT } from "./api";
import type { DevicePreview } from "./deviceApi";
import { endDeviceSignIn, pendingDeviceSignIn, readDeviceRequest, type DeviceRequest } from "./deviceAuthorize";
import { DeviceIntro, DeviceSignIn, browser, cancelURL, isCanonicalRedirect, isLoopbackRedirect } from "./DeviceSignIn";
import { applySettings, t } from "./i18n";
import { Root } from "./Root";

// The confirm page of a device sign-in (#184, part 3).

const request: DeviceRequest = {
  client_id: "archivum-mac",
  redirect_uri: "http://127.0.0.1:18190/callback",
  code_challenge: "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM",
  code_challenge_method: "S256",
  scope: "read sync",
  // Characters that must arrive as they are: & and = and # and +.
  state: "x&code=y#z+=",
  device_name: "Pat's Mac",
};

const preview: DevicePreview = {
  client: "archivum-mac", clientLabel: "archivum for Mac", deviceName: "Pat's Mac", scopes: ["read", "sync"],
  matchingCode: "1234 5678", user: "pat", twoFactor: false, passkeys: false,
};

type Answer = { status: number; body?: unknown };
let calls: { call: string; body: unknown }[];

/** Answers requests from a queue per "METHOD path" and records them; anything else fails the test. */
function serve(queue: Record<string, Answer[]>) {
  calls = [];
  vi.spyOn(globalThis, "fetch").mockImplementation(async (input, init) => {
    const call = `${init?.method ?? "GET"} ${String(input)}`;
    calls.push({ call, body: init?.body ? JSON.parse(String(init.body)) : undefined });
    const next = queue[call]?.shift();
    if (!next) throw new Error(`unexpected request ${call}`);
    return new Response(next.body === undefined ? null : JSON.stringify(next.body), {
      status: next.status,
      headers: { "Content-Type": "application/json" },
    });
  });
}

/** Puts a request in memory as the address /device/authorize?… would. */
function arrive(r: Partial<DeviceRequest> = {}) {
  const q = new URLSearchParams({ ...request, ...r });
  readDeviceRequest({ pathname: "/device/authorize", search: `?${q.toString()}` }, { replaceState: () => {} });
}

// Typed as browser.assign, so mockImplementation takes it.
const assign = vi.fn<(url: string) => void>();

beforeEach(() => {
  applySettings({ language: "en", locale: "en" });
  window.history.replaceState(null, "", "/?view=device-sign-in");
  assign.mockReset();
  vi.spyOn(browser, "assign").mockImplementation(assign);
});

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
  delete (navigator as { credentials?: unknown }).credentials;
  endDeviceSignIn();
});

/** The intro sentence as a whole: the device's name is an element of its own in it. */
const intro = () => document.querySelector("bdi")?.closest("p")?.textContent;

const password = () => screen.getByLabelText(t.currentPassword, { selector: "input" }) as HTMLInputElement;
const alertText = () =>
  screen
    .queryAllByRole("alert")
    .map((a) => a.textContent)
    .filter(Boolean)
    .join("|");

describe("isLoopbackRedirect", () => {
  it("takes only the app's callback on this computer", () => {
    for (const ok of ["http://127.0.0.1:18190/callback", "http://[::1]:1/callback", "http://127.0.0.1:65535/callback?code=a&state=b"]) {
      expect(isLoopbackRedirect(ok), ok).toBe(true);
    }
    for (const bad of [
      "https://127.0.0.1:18190/callback",
      "http://localhost:18190/callback",
      "http://127.0.0.1/callback",
      "http://127.0.0.1:0/callback",
      "http://127.0.0.1:018190/callback",
      "http://127.0.0.1:65536/callback",
      "http://127.0.0.1:18190/callback/x",
      "http://127.0.0.1:18190/callback#x",
      "http://127.0.0.1:18190@evil.example/callback",
      "http://user@127.0.0.1:18190/callback",
      "http://127.0.0.1.evil.example:80/callback",
      "javascript:alert(1)//http://127.0.0.1:1/callback",
      " http://127.0.0.1:18190/callback",
    ]) {
      expect(isLoopbackRedirect(bad), bad).toBe(false);
    }
  });
});

describe("isCanonicalRedirect", () => {
  it("takes the server's form only: no query", () => {
    expect(isCanonicalRedirect("http://127.0.0.1:18190/callback")).toBe(true);
    expect(isCanonicalRedirect("http://[::1]:65535/callback")).toBe(true);
    for (const bad of ["http://127.0.0.1:18190/callback?x=1", "http://127.0.0.1:18190/callback?", "http://127.0.0.1:65536/callback", "http://127.0.0.1:18190/callback#x"]) {
      expect(isCanonicalRedirect(bad), bad).toBe(false);
    }
  });
});

describe("DeviceIntro", () => {
  it("keeps a name that imitates the app's label inside its own isolated element", () => {
    const name = "Mac” (archivum for Mac) \u05e9";
    const { container } = render(<DeviceIntro name={name} client="archivum for Windows" />);
    const bdi = container.querySelector("strong > bdi")!;
    expect(bdi.textContent).toBe(name);
    expect(container.querySelector("p")!.textContent).toBe(t.deviceIntro(name, "archivum for Windows"));
    // The server's label is outside the name's element.
    expect(bdi.textContent).not.toContain("archivum for Windows");
  });
});

describe("cancelURL", () => {
  it("sends access_denied and the state escaped, so the state cannot add parameters", () => {
    const url = new URL(cancelURL(request));
    expect(`${url.origin}${url.pathname}`).toBe("http://127.0.0.1:18190/callback");
    expect([...url.searchParams.keys()]).toEqual(["error", "state"]);
    expect(url.searchParams.get("error")).toBe("access_denied");
    expect(url.searchParams.get("state")).toBe(request.state);
    expect(url.hash).toBe("");
  });
});

describe("DeviceSignIn", () => {
  it("says to start again when no request waits, and asks the server nothing", async () => {
    serve({});
    render(<DeviceSignIn />);
    expect(screen.getByRole("heading", { name: t.deviceTitle })).toBeTruthy();
    expect(screen.getByText(t.deviceStartAgain)).toBeTruthy();
    expect(screen.queryByRole("textbox")).toBeNull();
    fireEvent.click(screen.getByRole("button", { name: t.backToMailLabel }));
    expect(window.location.search).toBe("");
    expect(calls).toEqual([]);
  });

  it("shows the app, the user, the scopes and the matching code, and signs in with the password", async () => {
    arrive();
    serve({
      "POST /api/device/authorize/preview": [{ status: 200, body: preview }],
      "POST /api/device/authorize": [{ status: 200, body: { redirect: "http://127.0.0.1:18190/callback?code=c0de&state=x%26code%3Dy%23z%2B%3D" } }],
    });
    render(<DeviceSignIn />);
    expect(await screen.findByText(t.deviceSignedInAs("pat"))).toBeTruthy();
    expect(intro()).toBe(t.deviceIntro("Pat's Mac", t.deviceClientMac));
    expect(screen.getByText("read and search your mail, and keep an offline copy of your own accounts")).toBeTruthy();
    expect(screen.getByText(t.deviceScopeSync)).toBeTruthy();
    expect(screen.queryByText(t.deviceScopeAnnotate)).toBeNull();
    expect(screen.getByText("1234 5678")).toBeTruthy();
    expect(screen.getByText(t.deviceConfirmPassword)).toBeTruthy();
    // Without 2FA no code field; without passkeys no passkey button.
    expect(screen.queryByLabelText(t.twoFactorCode)).toBeNull();
    expect(screen.queryByRole("button", { name: t.deviceConfirmPasskey })).toBeNull();
    expect(password().autocomplete).toBe("current-password");

    fireEvent.change(password(), { target: { value: "pat-password" } });
    fireEvent.click(screen.getByRole("button", { name: t.deviceSubmit }));
    await waitFor(() => expect(assign).toHaveBeenCalledTimes(1));
    expect(assign).toHaveBeenCalledWith("http://127.0.0.1:18190/callback?code=c0de&state=x%26code%3Dy%23z%2B%3D");
    expect(calls.map((c) => c.body)).toEqual([request, { ...request, currentPassword: "pat-password", code: "", offlineCopy: true }]);
    // The request is used: a second visit finds nothing.
    expect(pendingDeviceSignIn()).toBeNull();
  });

  it("allows the offline copy only when the page names it: with the scope read, never from the link (#245)", async () => {
    window.history.replaceState(null, "", `/device/authorize?${new URLSearchParams({ ...request, scope: "sync", offlineCopy: "true" }).toString()}`);
    readDeviceRequest();
    serve({
      "POST /api/device/authorize/preview": [{ status: 200, body: { ...preview, scopes: ["sync"] } }],
      "POST /api/device/authorize": [{ status: 200, body: { redirect: "http://127.0.0.1:18190/callback?code=c0de&state=s" } }],
    });
    render(<DeviceSignIn />);
    expect(await screen.findByText(t.deviceScopeSync)).toBeTruthy();
    expect(document.body.textContent).not.toContain("offline copy");
    fireEvent.change(password(), { target: { value: "pat-password" } });
    fireEvent.click(screen.getByRole("button", { name: t.deviceSubmit }));
    await waitFor(() => expect(assign).toHaveBeenCalledTimes(1));
    expect(calls.map((c) => c.body)).toEqual([{ ...request, scope: "sync" }, { ...request, scope: "sync", currentPassword: "pat-password", code: "", offlineCopy: false }]);
  });

  it("asks for the 2FA code with the password when 2FA is on", async () => {
    arrive();
    serve({
      "POST /api/device/authorize/preview": [{ status: 200, body: { ...preview, twoFactor: true } }],
      "POST /api/device/authorize": [
        { status: 401, body: { error: "invalid two-factor code" } },
        { status: 401, body: { error: "the current password is wrong" } },
      ],
    });
    render(<DeviceSignIn />);
    expect(await screen.findByText(t.apiKeyConfirm2FA)).toBeTruthy();
    const code = screen.getByLabelText(t.twoFactorCode) as HTMLInputElement;
    expect(code.autocomplete).toBe("one-time-code");
    fireEvent.change(password(), { target: { value: "pat-password" } });
    fireEvent.change(code, { target: { value: "123456" } });
    fireEvent.click(screen.getByRole("button", { name: t.deviceSubmit }));
    await waitFor(() => expect(alertText()).toContain(t.invalidTwoFactor));
    // The password and the code are cleared after a failure.
    expect(password().value).toBe("");
    expect(code.value).toBe("");
    expect(calls[1]!.body).toEqual({ ...request, currentPassword: "pat-password", code: "123456", offlineCopy: true });

    fireEvent.change(password(), { target: { value: "wrong" } });
    fireEvent.change(code, { target: { value: "123456" } });
    fireEvent.click(screen.getByRole("button", { name: t.deviceSubmit }));
    await waitFor(() => expect(alertText()).toContain(t.wrongCurrentPassword));
    expect(assign).not.toHaveBeenCalled();
  });

  it("goes back to the app with access_denied and the state on Cancel", async () => {
    arrive();
    serve({ "POST /api/device/authorize/preview": [{ status: 200, body: preview }] });
    render(<DeviceSignIn />);
    fireEvent.click(await screen.findByRole("button", { name: t.cancel }));
    expect(assign).toHaveBeenCalledWith("http://127.0.0.1:18190/callback?error=access_denied&state=x%26code%3Dy%23z%2B%3D");
    expect(pendingDeviceSignIn()).toBeNull();
    expect(calls.map((c) => c.call)).toEqual(["POST /api/device/authorize/preview"]);
  });

  it("refuses a request the server refuses, with no form and no way back to the app", async () => {
    arrive();
    serve({ "POST /api/device/authorize/preview": [{ status: 400, body: { error: "invalid redirect_uri" } }] });
    render(<DeviceSignIn />);
    await waitFor(() => expect(alertText()).toContain(t.deviceInvalid));
    expect(screen.queryByLabelText(t.currentPassword)).toBeNull();
    expect(screen.queryByRole("button", { name: t.cancel })).toBeNull();
    expect(screen.queryByRole("button", { name: t.deviceSubmit })).toBeNull();
    expect(screen.getByRole("button", { name: t.backToMailLabel })).toBeTruthy();
  });

  it("does not even ask the server about a redirect that is not this computer's", async () => {
    arrive({ redirect_uri: "https://evil.example/callback" });
    serve({});
    render(<DeviceSignIn />);
    expect(alertText()).toContain(t.deviceInvalid);
    expect(screen.queryByRole("button", { name: t.cancel })).toBeNull();
    expect(calls).toEqual([]);
    expect(assign).not.toHaveBeenCalled();
  });

  it("does not follow an answer that leads off this computer", async () => {
    arrive();
    serve({
      "POST /api/device/authorize/preview": [{ status: 200, body: preview }],
      "POST /api/device/authorize": [{ status: 200, body: { redirect: "https://evil.example/callback?code=c0de" } }],
    });
    render(<DeviceSignIn />);
    fireEvent.change(await screen.findByLabelText(t.currentPassword, { selector: "input" }), { target: { value: "pat-password" } });
    fireEvent.click(screen.getByRole("button", { name: t.deviceSubmit }));
    await waitFor(() => expect(alertText()).toContain(t.deviceInvalid));
    expect(assign).not.toHaveBeenCalled();
  });

  it("refuses an auditor login, with Cancel back to the app", async () => {
    arrive();
    serve({ "POST /api/device/authorize/preview": [{ status: 403, body: { error: "not available to auditors" } }] });
    render(<DeviceSignIn />);
    await waitFor(() => expect(alertText()).toContain(t.deviceAuditor));
    expect(screen.queryByLabelText(t.currentPassword)).toBeNull();
    fireEvent.click(screen.getByRole("button", { name: t.cancel }));
    expect(assign).toHaveBeenCalledWith(cancelURL(request));
  });

  it("does not cancel to a redirect the server never checked: in the auditor state only its exact form (review of #197)", async () => {
    arrive({ redirect_uri: "http://127.0.0.1:18190/callback?x=1" });
    serve({ "POST /api/device/authorize/preview": [{ status: 403, body: { error: "not available to auditors" } }] });
    render(<DeviceSignIn />);
    await waitFor(() => expect(alertText()).toContain(t.deviceAuditor));
    fireEvent.click(screen.getByRole("button", { name: t.cancel }));
    expect(assign).not.toHaveBeenCalled();
    expect(alertText()).toContain(t.deviceInvalid);
    expect(screen.queryByRole("button", { name: t.cancel })).toBeNull();
  });

  it("names the device limit with a way to the devices, and keeps the request for later", async () => {
    arrive();
    serve({
      "POST /api/device/authorize/preview": [{ status: 200, body: preview }],
      "POST /api/device/authorize": [{ status: 409, body: { error: "you already have 20 devices; revoke one first" } }],
    });
    render(<DeviceSignIn />);
    fireEvent.change(await screen.findByLabelText(t.currentPassword, { selector: "input" }), { target: { value: "pat-password" } });
    fireEvent.click(screen.getByRole("button", { name: t.deviceSubmit }));
    await waitFor(() => expect(alertText()).toContain(t.deviceLimit(20)));
    expect(screen.queryByLabelText(t.currentPassword)).toBeNull();
    expect(screen.getByRole("button", { name: t.cancel })).toBeTruthy();
    fireEvent.click(screen.getByRole("button", { name: t.deviceLimitLink }));
    expect(window.location.search).toBe("?view=profile&tab=devices");
    expect(pendingDeviceSignIn()).toEqual(request);
    expect(assign).not.toHaveBeenCalled();
  });

  it("keeps the form and the request when the credentials were changed meanwhile", async () => {
    arrive();
    serve({
      "POST /api/device/authorize/preview": [{ status: 200, body: preview }],
      "POST /api/device/authorize": [
        { status: 409, body: { error: "your password, 2FA or passkeys were changed meanwhile; try again", code: "credentials_changed" } },
      ],
    });
    render(<DeviceSignIn />);
    fireEvent.change(await screen.findByLabelText(t.currentPassword, { selector: "input" }), { target: { value: "pat-password" } });
    fireEvent.click(screen.getByRole("button", { name: t.deviceSubmit }));
    await waitFor(() => expect(alertText()).toContain(t.credentialsChanged));
    expect(password().value).toBe("");
    expect(screen.getByRole("button", { name: t.deviceSubmit })).toBeTruthy();
    expect(pendingDeviceSignIn()).toEqual(request);
    expect(assign).not.toHaveBeenCalled();
  });

  it("tells the open sign-ins' 429 from the login limits'", async () => {
    arrive();
    serve({
      "POST /api/device/authorize/preview": [{ status: 200, body: preview }],
      "POST /api/device/authorize": [
        { status: 429, body: { error: "too many sign-ins are waiting for their app; try again later", code: "device_signins_open", retryAfter: 60 } },
        { status: 429, body: { error: "too many attempts", retryAfter: 30 } },
      ],
    });
    render(<DeviceSignIn />);
    fireEvent.change(await screen.findByLabelText(t.currentPassword, { selector: "input" }), { target: { value: "pat-password" } });
    fireEvent.click(screen.getByRole("button", { name: t.deviceSubmit }));
    await waitFor(() => expect(alertText()).toContain(t.deviceTooMany));
    // The form stays, with Cancel.
    fireEvent.change(password(), { target: { value: "pat-password" } });
    fireEvent.click(screen.getByRole("button", { name: t.deviceSubmit }));
    await waitFor(() => expect(alertText()).toContain(t.tooManyAttempts(30)));
    expect(screen.getByRole("button", { name: t.cancel })).toBeTruthy();
  });

  it("leaves an ended session to the login gate and keeps the request", async () => {
    arrive();
    serve({ "POST /api/device/authorize/preview": [{ status: 401, body: { error: "login required" } }] });
    const gate = vi.fn();
    window.addEventListener(UNAUTHORIZED_EVENT, gate);
    try {
      render(<DeviceSignIn />);
      await waitFor(() => expect(gate).toHaveBeenCalled());
    } finally {
      window.removeEventListener(UNAUTHORIZED_EVENT, gate);
    }
    expect(screen.queryByRole("alert")).toBeNull();
    expect(screen.queryByLabelText(t.currentPassword)).toBeNull();
    expect(pendingDeviceSignIn()).toEqual(request);
  });

  it("confirms with a passkey", async () => {
    vi.stubGlobal("PublicKeyCredential", function PublicKeyCredential() {});
    const get = vi.fn(async () => ({
      type: "public-key",
      id: "AQ",
      rawId: new Uint8Array([1]).buffer,
      response: { clientDataJSON: new Uint8Array([2]).buffer, authenticatorData: new Uint8Array([3]).buffer, signature: new Uint8Array([4]).buffer },
    }));
    Object.defineProperty(navigator, "credentials", { value: { get }, configurable: true });
    arrive();
    serve({
      "POST /api/device/authorize/preview": [{ status: 200, body: { ...preview, passkeys: true } }],
      "POST /api/device/authorize/passkey": [{ status: 200, body: { token: "tok", publicKey: { challenge: "AQID", allowCredentials: [] } } }],
      "POST /api/device/authorize": [{ status: 200, body: { redirect: "http://127.0.0.1:18190/callback?code=c0de&state=s" } }],
    });
    render(<DeviceSignIn />);
    fireEvent.click(await screen.findByRole("button", { name: t.deviceConfirmPasskey }));
    await waitFor(() => expect(assign).toHaveBeenCalledWith("http://127.0.0.1:18190/callback?code=c0de&state=s"));
    expect(get).toHaveBeenCalledTimes(1);
    const sent = calls.at(-1)!.body as Record<string, unknown> & { passkey: { token: string; credential: { id: string } } };
    expect(sent.passkey.token).toBe("tok");
    expect(sent.passkey.credential.id).toBe("AQ");
    expect(sent.currentPassword).toBeUndefined();
    expect(sent.state).toBe(request.state);
    expect(sent.offlineCopy).toBe(true);
  });

  it("says when there is no passkey to confirm with", async () => {
    vi.stubGlobal("PublicKeyCredential", function PublicKeyCredential() {});
    Object.defineProperty(navigator, "credentials", { value: { get: vi.fn() }, configurable: true });
    arrive();
    serve({
      "POST /api/device/authorize/preview": [{ status: 200, body: { ...preview, passkeys: true } }],
      "POST /api/device/authorize/passkey": [{ status: 409, body: { error: "you have no passkey; confirm with your password" } }],
    });
    render(<DeviceSignIn />);
    fireEvent.click(await screen.findByRole("button", { name: t.deviceConfirmPasskey }));
    await waitFor(() => expect(alertText()).toContain(t.deviceNoPasskey));
    expect(assign).not.toHaveBeenCalled();
  });

  it("shows in the login screens' frame behind the gate, without the app and its requests", async () => {
    arrive();
    const pat = { name: "pat", admin: false, mustChangePassword: false, twoFactorEnabled: false, twoFactorRequired: false, language: "en", locale: "en" };
    serve({
      "GET /api/session": [{ status: 200, body: { user: pat } }],
      "POST /api/device/authorize/preview": [{ status: 200, body: preview }],
    });
    render(<Root />);
    expect(await screen.findByText("1234 5678")).toBeTruthy();
    // Only the gate's session check and the preview: no status, accounts or messages.
    expect(calls.map((c) => c.call)).toEqual(["GET /api/session", "POST /api/device/authorize/preview"]);
    expect(screen.queryByRole("navigation")).toBeNull();
  });

  it("is in German with the German texts", async () => {
    applySettings({ language: "de", locale: "de" });
    arrive();
    serve({ "POST /api/device/authorize/preview": [{ status: 200, body: preview }] });
    render(<DeviceSignIn />);
    expect(await screen.findByRole("heading", { name: "Gerät anmelden" })).toBeTruthy();
    expect(intro()).toBe("„Pat's Mac“ (archivum für Mac) möchte auf dein Archiv zugreifen.");
    expect(screen.getByText("deine Mails lesen und durchsuchen und eine Offline-Kopie deiner eigenen Konten speichern")).toBeTruthy();
    expect(screen.getByRole("button", { name: "Gerät anmelden" })).toBeTruthy();
  });
});
