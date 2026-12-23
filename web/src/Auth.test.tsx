import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { UNAUTHORIZED_EVENT, type User } from "./api";
import { AuthGate } from "./Auth";
import { endDeviceSignIn, pendingDeviceSignIn, readDeviceRequest } from "./deviceAuthorize";
import { applySettings, messagesFor, t } from "./i18n";
import { expectLoaded, expectLoading } from "./test/loading";
import { setupTextFor } from "./setupText";

const user: User = {
  name: "kim", admin: false, mustChangePassword: false, twoFactorEnabled: true, twoFactorRequired: false, language: "auto", locale: "auto",
};

type Answer = { status: number; body?: unknown };
interface Call {
  method: string;
  path: string;
  body: unknown;
  contentType: string | null;
}

let calls: Call[];
let answers: Record<string, Answer[]>;

/** Answers requests from a queue per "METHOD path" and records them. */
function serve(queue: Record<string, Answer[]>) {
  answers = queue;
  vi.spyOn(globalThis, "fetch").mockImplementation(async (input, init) => {
    const path = String(input);
    const method = init?.method ?? "GET";
    const headers = new Headers(init?.headers);
    calls.push({ method, path, body: init?.body ? JSON.parse(String(init.body)) : undefined, contentType: headers.get("Content-Type") });
    const next = answers[`${method} ${path}`]?.shift();
    if (!next) throw new Error(`unexpected request ${method} ${path}`);
    return new Response(next.body === undefined ? null : JSON.stringify(next.body), {
      status: next.status,
      headers: { "Content-Type": "application/json" },
    });
  });
}

const noSession: Answer = { status: 401, body: { error: "not logged in" } };
/** No session, at the server's public URL: the login page offers passkeys (#380). */
const withPasskeys: Answer = { status: 401, body: { error: "not logged in", setupRequired: false, passkeyOrigin: window.location.origin } };

function renderGate() {
  return render(<AuthGate>{(s) => <p>app for {s.user.name}</p>}</AuthGate>);
}

const password = () => screen.getByLabelText(t.fieldPassword, { selector: "input" }) as HTMLInputElement;

/**
 * The error on screen. Carbon's TextInput has an empty role="alert" region
 * of its own (for its character counter), so only alerts with text count;
 * there must be exactly one.
 */
function alertText(): string {
  const shown = screen.queryAllByRole("alert").filter((a) => a.textContent);
  expect(shown).toHaveLength(1);
  return shown[0]!.textContent ?? "";
}

async function logIn(name: string, pw: string) {
  fireEvent.change(await screen.findByLabelText(t.userName), { target: { value: name } });
  fireEvent.change(password(), { target: { value: pw } });
  fireEvent.click(screen.getByRole("button", { name: t.logIn }));
}

beforeEach(() => {
  calls = [];
  applySettings({ language: "en", locale: "en" });
  // A browser with passkeys but without autofill (no
  // isConditionalMediationAvailable), so no passkey request starts (#380).
  vi.stubGlobal("PublicKeyCredential", function PublicKeyCredential() {});
  Object.defineProperty(navigator, "credentials", { value: {}, configurable: true });
});

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
  delete (navigator as { credentials?: unknown }).credentials;
  applySettings({ language: "en", locale: "en" });
});

describe("login", () => {
  it("sends the password, then the code, as before", async () => {
    serve({
      "GET /api/session": [noSession],
      "POST /api/session": [{ status: 200, body: { twoFactorRequired: true, challenge: "ch-1" } }],
      "POST /api/session/2fa": [{ status: 200, body: { user } }],
    });
    renderGate();
    await logIn("kim", "kim-password");

    expect(await screen.findByRole("heading", { name: t.twoFactorLogin })).toBeTruthy();
    const code = screen.getByLabelText(t.twoFactorCode) as HTMLInputElement;
    // The password is not carried over into the visible code field.
    expect(code.value).toBe("");
    expect(code.type).toBe("text");
    expect(code.autocomplete).toBe("one-time-code");
    fireEvent.change(code, { target: { value: "123456" } });
    fireEvent.click(screen.getByRole("button", { name: t.logIn }));

    expect(await screen.findByText("app for kim")).toBeTruthy();
    expect(calls).toEqual([
      { method: "GET", path: "/api/session", body: undefined, contentType: null },
      { method: "POST", path: "/api/session", body: { username: "kim", password: "kim-password" }, contentType: "application/json" },
      { method: "POST", path: "/api/session/2fa", body: { challenge: "ch-1", code: "123456" }, contentType: "application/json" },
    ]);
  });

  it("logs in without a second step when the server sends the user", async () => {
    serve({ "GET /api/session": [noSession], "POST /api/session": [{ status: 200, body: { user } }] });
    renderGate();
    expect((await screen.findByLabelText(t.userName)).getAttribute("autocomplete")).toBe("username");
    expect(password().getAttribute("autocomplete")).toBe("current-password");
    expect(password().type).toBe("password");
    await logIn("kim", "kim-password");
    expect(await screen.findByText("app for kim")).toBeTruthy();
  });

  it("shows wrong logins, locked users and the lockout as an alert and clears the password", async () => {
    serve({
      "GET /api/session": [noSession],
      "POST /api/session": [
        { status: 401, body: { error: "wrong user name or password" } },
        { status: 403, body: { error: "user is locked" } },
        { status: 429, body: { error: "too many attempts", retryAfter: 30 } },
      ],
    });
    renderGate();
    await logIn("kim", "nope");
    await waitFor(() => expect(alertText()).toContain(t.wrongLogin));
    expect(password().value).toBe("");

    await logIn("lee", "lee-password");
    await waitFor(() => expect(alertText()).toContain(t.userLocked));
    expect(screen.queryByRole("heading", { name: t.twoFactorLogin })).toBeNull();

    await logIn("kim", "again");
    await waitFor(() => expect(alertText()).toContain(t.tooManyAttempts(30)));
  });

  it("returns to the password step when the code step expired, and rejects a used code", async () => {
    serve({
      "GET /api/session": [noSession],
      "POST /api/session": [
        { status: 200, body: { twoFactorRequired: true, challenge: "ch-1" } },
        { status: 200, body: { twoFactorRequired: true, challenge: "ch-2" } },
      ],
      "POST /api/session/2fa": [
        { status: 401, body: { error: "invalid code" } },
        { status: 401, body: { error: "login expired" } },
      ],
    });
    renderGate();
    await logIn("kim", "kim-password");
    const code = (await screen.findByLabelText(t.twoFactorCode)) as HTMLInputElement;
    fireEvent.change(code, { target: { value: "111111" } });
    fireEvent.click(screen.getByRole("button", { name: t.logIn }));
    await waitFor(() => expect(alertText()).toContain(t.invalidTwoFactor));
    expect(code.value).toBe("");

    fireEvent.change(code, { target: { value: "222222" } });
    fireEvent.click(screen.getByRole("button", { name: t.logIn }));
    await waitFor(() => expect(alertText()).toContain(t.twoFactorExpired));
    expect(screen.getByLabelText(t.userName)).toBeTruthy();
    expect(password().value).toBe("");
  });

  // VoiceOver in Safari does not announce the empty code field when it is
  // focused alone (pklnx/archivum#254). Counter-proofs: autoFocus instead of
  // LoginPage's effect; the effect without its removeAttribute.
  it("the code step focuses its form, then the code field, and leaves the form unfocusable", async () => {
    serve({
      "GET /api/session": [noSession],
      "POST /api/session": [{ status: 200, body: { twoFactorRequired: true, challenge: "ch-1" } }],
    });
    renderGate();
    await screen.findByLabelText(t.userName);
    const moves: (EventTarget | null)[] = [];
    const record = (e: FocusEvent) => moves.push(e.target);
    document.addEventListener("focusin", record);
    try {
      await logIn("kim", "kim-password");
      const code = (await screen.findByLabelText(t.twoFactorCode)) as HTMLInputElement;
      expect(moves).toEqual([code.form, code]);
      expect(document.activeElement).toBe(code);
      expect(code.form!.hasAttribute("tabindex")).toBe(false);
    } finally {
      document.removeEventListener("focusin", record);
    }
  });

  it("returns to the password step after too many wrong codes", async () => {
    serve({
      "GET /api/session": [noSession],
      "POST /api/session": [{ status: 200, body: { twoFactorRequired: true, challenge: "ch-1" } }],
      "POST /api/session/2fa": [
        { status: 401, body: { error: "invalid two-factor code" } },
        { status: 401, body: { error: "too many wrong codes; the login has expired, log in again" } },
      ],
    });
    renderGate();
    await logIn("kim", "kim-password");
    const code = (await screen.findByLabelText(t.twoFactorCode)) as HTMLInputElement;
    fireEvent.change(code, { target: { value: "111111" } });
    fireEvent.click(screen.getByRole("button", { name: t.logIn }));
    await waitFor(() => expect(alertText()).toContain(t.invalidTwoFactor));

    fireEvent.change(code, { target: { value: "222222" } });
    fireEvent.click(screen.getByRole("button", { name: t.logIn }));
    await waitFor(() => expect(alertText()).toContain(t.twoFactorTooManyCodes));
    expect(alertText()).not.toContain(t.twoFactorExpired);
    expect(screen.getByLabelText(t.userName)).toBeTruthy();
    expect(screen.queryByLabelText(t.twoFactorCode)).toBeNull();
    expect(password().value).toBe("");
  });

  it("explains how to create the first admin", async () => {
    serve({ "GET /api/session": [{ status: 401, body: { error: "setup required", setupRequired: true } }] });
    renderGate();
    expect(await screen.findByRole("heading", { name: setupTextFor("en").title })).toBeTruthy();
    expect(screen.getByText("./archivum user add NAME --admin")).toBeTruthy();
    expect(screen.getByRole("button", { name: setupTextFor("en").checkAgain })).toBeTruthy();
  });
});

/** The "Loading…" statuses on the page now. */
const loadingStatuses = () => screen.queryAllByRole("status").filter((s) => s.textContent?.includes(t.loading));

/** Records the most "Loading…" statuses the page had at once, at every DOM change. */
function countStatuses() {
  let most = loadingStatuses().length;
  const observer = new MutationObserver(() => {
    most = Math.max(most, loadingStatuses().length);
  });
  observer.observe(document.body, { childList: true, subtree: true, characterData: true, attributes: true });
  return {
    most: () => most,
    stop: () => observer.disconnect(),
  };
}

describe("start-up gate (#287)", () => {
  it("shows only a hidden status while the session is checked, no skeleton and no visible text", async () => {
    let answer!: (r: Response) => void;
    vi.spyOn(globalThis, "fetch").mockImplementation(() => new Promise<Response>((r) => (answer = r)));
    const { container } = renderGate();
    const status = screen.getByRole("status");
    expect(status.textContent).toBe(t.loading);
    expect(status.className).toContain("cds--visually-hidden");
    expect(container.querySelector(".cds--skeleton__text")).toBeNull();
    // No login-shaped placeholder: no heading, no field.
    expect(screen.queryAllByRole("heading")).toHaveLength(0);
    expect(screen.queryAllByRole("textbox")).toHaveLength(0);
    await act(async () => answer(new Response(JSON.stringify(noSession.body), { status: 401, headers: { "Content-Type": "application/json" } })));
    expect(await screen.findByLabelText(t.userName)).toBeTruthy();
    expect(screen.queryByRole("status")).toBeNull();
  });
});

// A device sign-in that waits (#184, part 3): the login and the forced
// screens say why the user is here.
describe("a waiting device sign-in", () => {
  const arrive = () =>
    readDeviceRequest(
      { pathname: "/device/authorize", search: "?client_id=archivum-mac&redirect_uri=http%3A%2F%2F127.0.0.1%3A18190%2Fcallback&state=s" },
      { replaceState: () => {} },
    );
  afterEach(endDeviceSignIn);

  it("is named on the login page and its second step, and not without one", async () => {
    serve({ "GET /api/session": [noSession] });
    renderGate();
    await screen.findByLabelText(t.userName);
    expect(screen.queryByText(t.deviceLoginFirst)).toBeNull();
    cleanup();

    arrive();
    serve({
      "GET /api/session": [noSession],
      "POST /api/session": [{ status: 200, body: { twoFactorRequired: true, challenge: "ch-1" } }],
    });
    renderGate();
    expect(await screen.findByText(t.deviceLoginFirst)).toBeTruthy();
    await logIn("kim", "kim-password");
    expect(await screen.findByRole("heading", { name: t.twoFactorLogin })).toBeTruthy();
    expect(screen.getByText(t.deviceLoginFirst)).toBeTruthy();
  });

  it("ends with a logout, so the next login does not mention it (review of #197)", async () => {
    arrive();
    serve({ "GET /api/session": [{ status: 200, body: { user } }, noSession], "DELETE /api/session": [{ status: 204 }] });
    render(
      <AuthGate>
        {(s, logout) => (
          <div>
            <p>app for {s.user.name}</p>
            <button onClick={logout}>{t.logOut}</button>
          </div>
        )}
      </AuthGate>,
    );
    await screen.findByText("app for kim");
    fireEvent.click(screen.getByRole("button", { name: t.logOut }));
    expect(await screen.findByLabelText(t.userName)).toBeTruthy();
    expect(screen.queryByText(t.deviceLoginFirst)).toBeNull();
    expect(pendingDeviceSignIn()).toBeNull();
  });

  it("is named on the forced screens", async () => {
    arrive();
    serve({ "GET /api/session": [{ status: 200, body: { user: { ...user, mustChangePassword: true } } }] });
    renderGate();
    expect(await screen.findByRole("heading", { name: t.chooseOwnPassword })).toBeTruthy();
    expect(screen.getByText(t.deviceAfterSetup)).toBeTruthy();
    cleanup();

    serve({
      "GET /api/session": [{ status: 200, body: { user: { ...user, twoFactorEnabled: false, twoFactorRequired: true } } }],
      "GET /api/profile/2fa": [{ status: 200, body: { enabled: false, required: true, admin: false, setupPending: false } }],
    });
    renderGate();
    expect(await screen.findByText(t.twoFactorRequired)).toBeTruthy();
    expect(screen.getByText(t.deviceAfterSetup)).toBeTruthy();
  });
});

// The forced screens after login bring their forms with the Profile chunk
// (#288): a skeleton first, then the form.
describe("forced screens after login", () => {
  it("shows the 2FA section's own status after the forced password screen, never two at once (#287)", async () => {
    let release!: () => void;
    const released = new Promise<void>((r) => (release = r));
    const json = (body: unknown, status = 200) => new Response(body === null ? null : JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } });
    vi.spyOn(globalThis, "fetch").mockImplementation(async (input, init) => {
      const key = `${init?.method ?? "GET"} ${String(input)}`;
      if (key === "GET /api/session") return json({ user: { ...user, mustChangePassword: true, twoFactorEnabled: false, twoFactorRequired: true } });
      if (key === "PUT /api/profile/password") return json(null, 204);
      if (key === "GET /api/profile/2fa") {
        await released;
        return json({ enabled: false, required: true, admin: false, setupPending: false });
      }
      throw new Error(`unexpected request ${key}`);
    });
    const statuses = countStatuses();
    renderGate();
    // The forced password screen: the Profile chunk loads, then the form.
    const current = await screen.findByLabelText(t.currentPassword, { selector: "input" });
    expectLoaded();
    fireEvent.change(current, { target: { value: "old-password" } });
    fireEvent.change(screen.getByLabelText(t.newPassword, { selector: "input" }), { target: { value: "a-new-password-1" } });
    fireEvent.change(screen.getByLabelText(t.repeatPassword, { selector: "input" }), { target: { value: "a-new-password-1" } });
    fireEvent.click(screen.getByRole("button", { name: t.changePassword }));
    // Then the 2FA screen: the chunk is there, the section loads its state and says so.
    expect(await screen.findByRole("heading", { name: t.twoFactorSetup, level: 2 })).toBeTruthy();
    await waitFor(() => expect(document.querySelector(".app-view-fallback")).toBeNull());
    const status = expectLoading(document.querySelector(".auth-page__form")!)!;
    expect(status.closest(".app-view-fallback")).toBeNull();
    await act(async () => release());
    expect(await screen.findByRole("button", { name: t.twoFactorSetup })).toBeTruthy();
    expectLoaded();
    statuses.stop();
    expect(statuses.most()).toBe(1);
  });

  it("asks for an own password: the form loads, the change is sent, then the app shows", async () => {
    serve({
      "GET /api/session": [{ status: 200, body: { user: { ...user, mustChangePassword: true } } }],
      "PUT /api/profile/password": [{ status: 204 }],
    });
    renderGate();
    expect(await screen.findByRole("heading", { name: t.chooseOwnPassword })).toBeTruthy();
    const current = (await screen.findByLabelText(t.currentPassword, { selector: "input" })) as HTMLInputElement;
    // The skeleton and its status are gone once the form is there.
    expectLoaded();
    fireEvent.change(current, { target: { value: "old-password" } });
    fireEvent.change(screen.getByLabelText(t.newPassword, { selector: "input" }), { target: { value: "a-new-password-1" } });
    fireEvent.change(screen.getByLabelText(t.repeatPassword, { selector: "input" }), { target: { value: "a-new-password-1" } });
    fireEvent.click(screen.getByRole("button", { name: t.changePassword }));
    expect(await screen.findByText("app for kim")).toBeTruthy();
    expect(calls.map((c) => `${c.method} ${c.path}`)).toEqual(["GET /api/session", "PUT /api/profile/password"]);
    expect(calls[1]!.body).toEqual({ current: "old-password", new: "a-new-password-1" });
  });

  it("asks for two-factor setup when it is required: the setup loads its state", async () => {
    serve({
      "GET /api/session": [{ status: 200, body: { user: { ...user, twoFactorEnabled: false, twoFactorRequired: true } } }],
      "GET /api/profile/2fa": [{ status: 200, body: { enabled: false, required: true, admin: false, setupPending: false } }],
    });
    renderGate();
    expect(await screen.findByRole("heading", { name: t.twoFactorSetup, level: 2 })).toBeTruthy();
    expect(await screen.findByText(t.twoFactorSetupText)).toBeTruthy();
    expect(screen.getByRole("button", { name: t.twoFactorSetup })).toBeTruthy();
    expect(screen.queryByText("app for kim")).toBeNull();
    expect(calls.map((c) => `${c.method} ${c.path}`)).toEqual(["GET /api/session", "GET /api/profile/2fa"]);
  });
});

describe("logout (#327)", () => {
  const session: Answer = { status: 200, body: { user } };
  const failed: Answer = { status: 500, body: { error: "store unavailable" } };

  /** The app stand-in: a Log out button and the reason the last Log out failed. */
  function renderApp() {
    return render(
      <AuthGate>
        {(s, logout, logoutError) => (
          <div>
            <p>app for {s.user.name}</p>
            <button onClick={logout}>{t.logOut}</button>
            {logoutError && <p role="alert">{logoutError}</p>}
          </div>
        )}
      </AuthGate>,
    );
  }
  const logOut = () => fireEvent.click(screen.getByRole("button", { name: t.logOut }));
  const deletes = () => calls.filter((c) => c.method === "DELETE" && c.path === "/api/session").length;

  it("shows the login page after a successful Log out, with one DELETE", async () => {
    serve({ "GET /api/session": [session, noSession], "DELETE /api/session": [{ status: 204 }] });
    renderApp();
    await screen.findByText("app for kim");
    logOut();
    expect(await screen.findByLabelText(t.userName)).toBeTruthy();
    expect(screen.queryByText("app for kim")).toBeNull();
    expect(deletes()).toBe(1);
  });

  it("stays signed in with the reason when the DELETE fails, and Log out again retries", async () => {
    serve({ "GET /api/session": [session, noSession], "DELETE /api/session": [failed, { status: 204 }] });
    renderApp();
    await screen.findByText("app for kim");
    logOut();
    expect((await screen.findByRole("alert")).textContent).toBe(t.logoutFailed("store unavailable"));
    expect(screen.getByText("app for kim")).toBeTruthy();
    expect(screen.queryByLabelText(t.userName)).toBeNull();
    expect(deletes()).toBe(1);
    expect(calls).toHaveLength(2);

    logOut();
    expect(await screen.findByLabelText(t.userName)).toBeTruthy();
    expect(deletes()).toBe(2);
  });

  it("clears the alert when Log out is tried again, and shows it again on a second failure", async () => {
    serve({ "GET /api/session": [session], "DELETE /api/session": [failed] });
    renderApp();
    await screen.findByText("app for kim");
    logOut();
    await screen.findByRole("alert");
    // The second attempt waits for its answer.
    let answer!: (r: Response) => void;
    vi.mocked(globalThis.fetch).mockImplementationOnce(() => new Promise<Response>((resolve) => (answer = resolve)));
    logOut();
    await waitFor(() => expect(screen.queryByRole("alert")).toBeNull());
    answer(new Response(JSON.stringify({ error: "still unavailable" }), { status: 500, headers: { "Content-Type": "application/json" } }));
    expect((await screen.findByRole("alert")).textContent).toBe(t.logoutFailed("still unavailable"));
    expect(screen.getByText("app for kim")).toBeTruthy();
  });

  // Vitest fails the run on an unhandled rejection (vite.config.ts does not
  // turn that off), so this also proves the rejection is handled.
  it("stays signed in when the request itself fails (no answer)", async () => {
    serve({ "GET /api/session": [session] });
    renderApp();
    await screen.findByText("app for kim");
    logOut();
    expect((await screen.findByRole("alert")).textContent).toBe(t.logoutFailed("unexpected request DELETE /api/session"));
    expect(screen.getByText("app for kim")).toBeTruthy();
  });

  it("drops the alert on the next state change: a 401 elsewhere, then a new login", async () => {
    serve({
      "GET /api/session": [session, noSession],
      "DELETE /api/session": [failed],
      "POST /api/session": [{ status: 200, body: { user } }],
    });
    renderApp();
    await screen.findByText("app for kim");
    logOut();
    await screen.findByRole("alert");
    // Another request answered 401: the gate checks the session again.
    window.dispatchEvent(new Event(UNAUTHORIZED_EVENT));
    await logIn("kim", "kim-password");
    expect(await screen.findByText("app for kim")).toBeTruthy();
    expect(screen.queryByText(t.logoutFailed("store unavailable"))).toBeNull();
    expect(screen.queryAllByRole("alert").filter((a) => a.textContent)).toHaveLength(0);
  });

  it("keeps the own-password screen with an alert when the DELETE fails, then signs out", async () => {
    serve({
      "GET /api/session": [{ status: 200, body: { user: { ...user, mustChangePassword: true } } }, noSession],
      "DELETE /api/session": [failed, { status: 204 }],
    });
    renderGate();
    expect(await screen.findByRole("heading", { name: t.chooseOwnPassword })).toBeTruthy();
    logOut();
    await waitFor(() => expect(alertText()).toContain(t.logoutFailed("store unavailable")));
    expect(screen.getByRole("heading", { name: t.chooseOwnPassword })).toBeTruthy();
    logOut();
    expect(await screen.findByLabelText(t.userName)).toBeTruthy();
    expect(deletes()).toBe(2);
  });

  it("keeps the two-factor setup screen with an alert when the DELETE fails, then signs out", async () => {
    serve({
      "GET /api/session": [{ status: 200, body: { user: { ...user, twoFactorEnabled: false, twoFactorRequired: true } } }, withPasskeys],
      "GET /api/profile/2fa": [{ status: 200, body: { enabled: false, required: true, admin: false, setupPending: false } }],
      "DELETE /api/session": [failed, { status: 204 }],
    });
    renderGate();
    expect(await screen.findByRole("heading", { name: t.twoFactorSetup, level: 2 })).toBeTruthy();
    await screen.findByText(t.twoFactorSetupText);
    logOut();
    await waitFor(() => expect(alertText()).toContain(t.logoutFailed("store unavailable")));
    expect(screen.getByRole("heading", { name: t.twoFactorSetup, level: 2 })).toBeTruthy();
    logOut();
    expect(await screen.findByLabelText(t.userName)).toBeTruthy();
    // The re-read session brings the passkey option back (#380).
    expect(await screen.findByRole("button", { name: t.passkeySignIn })).toBeTruthy();
    expect(deletes()).toBe(2);
  });
});

describe("passkeys on the login page after the session ends (#380)", () => {
  const session: Answer = { status: 200, body: { user } };
  const elsewhere: Answer = { status: 401, body: { error: "not logged in", setupRequired: false, passkeyOrigin: "https://mail.example.org" } };

  function renderApp() {
    return render(
      <AuthGate>
        {(s, logout) => (
          <div>
            <p>app for {s.user.name}</p>
            <button onClick={logout}>{t.logOut}</button>
          </div>
        )}
      </AuthGate>,
    );
  }
  const logOut = () => fireEvent.click(screen.getByRole("button", { name: t.logOut }));
  const sessionReads = () => calls.filter((c) => c.method === "GET" && c.path === "/api/session").length;

  it("offers passkeys after Log out from the app", async () => {
    serve({ "GET /api/session": [session, withPasskeys], "DELETE /api/session": [{ status: 204 }] });
    renderApp();
    await screen.findByText("app for kim");
    logOut();
    expect(await screen.findByRole("button", { name: t.passkeySignIn })).toBeTruthy();
    expect(screen.getByText(t.or)).toBeTruthy();
    expect(screen.getByLabelText(t.userName).getAttribute("autocomplete")).toBe("username webauthn");
  });

  it("offers passkeys after Log out on the own-password screen", async () => {
    serve({
      "GET /api/session": [{ status: 200, body: { user: { ...user, mustChangePassword: true } } }, withPasskeys],
      "DELETE /api/session": [{ status: 204 }],
    });
    renderGate();
    expect(await screen.findByRole("heading", { name: t.chooseOwnPassword })).toBeTruthy();
    logOut();
    expect(await screen.findByRole("button", { name: t.passkeySignIn })).toBeTruthy();
  });

  it("offers passkeys again after a password login on the login page and Log out", async () => {
    serve({
      "GET /api/session": [withPasskeys, withPasskeys],
      "POST /api/session": [{ status: 200, body: { user } }],
      "DELETE /api/session": [{ status: 204 }],
    });
    renderApp();
    expect(await screen.findByRole("button", { name: t.passkeySignIn })).toBeTruthy();
    await logIn("kim", "kim-password");
    await screen.findByText("app for kim");
    logOut();
    expect(await screen.findByRole("button", { name: t.passkeySignIn })).toBeTruthy();
  });

  it("offers passkeys after a 401 elsewhere", async () => {
    serve({ "GET /api/session": [session, withPasskeys] });
    renderApp();
    await screen.findByText("app for kim");
    window.dispatchEvent(new Event(UNAUTHORIZED_EVENT));
    expect(await screen.findByRole("button", { name: t.passkeySignIn })).toBeTruthy();
  });

  for (const [name, answer] of [
    ["another origin", elsewhere],
    ["no origin", noSession],
  ] as const) {
    it(`offers no passkeys after Log out when the server sends ${name}`, async () => {
      serve({ "GET /api/session": [session, answer], "DELETE /api/session": [{ status: 204 }] });
      renderApp();
      await screen.findByText("app for kim");
      logOut();
      expect(await screen.findByLabelText(t.userName)).toBeTruthy();
      expect(sessionReads()).toBe(2);
      expect(screen.queryByRole("button", { name: t.passkeySignIn })).toBeNull();
      expect(screen.getByLabelText(t.userName).getAttribute("autocomplete")).toBe("username");
    });
  }

  it("shows the error screen when the session cannot be read after Log out; Retry leads to the login page", async () => {
    serve({
      "GET /api/session": [session, { status: 500, body: { error: "store unavailable" } }, withPasskeys],
      "DELETE /api/session": [{ status: 204 }],
    });
    renderApp();
    await screen.findByText("app for kim");
    logOut();
    expect(await screen.findByText(t.failed("store unavailable"))).toBeTruthy();
    expect(screen.queryByText("app for kim")).toBeNull();
    fireEvent.click(screen.getByRole("button", { name: t.retry }));
    expect(await screen.findByRole("button", { name: t.passkeySignIn })).toBeTruthy();
  });
});

describe("login in German", () => {
  // Carbon's English defaults that the login screens must not show.
  const english = ["Show password", "Hide password", "close notification", "error icon", "Copy to clipboard", "Copied", "Show more", "Focus sentinel"];
  const expectNoEnglish = () => {
    const html = document.body.innerHTML;
    for (const s of english) expect(html, s).not.toContain(s);
  };

  it("shows Carbon's texts in German", async () => {
    applySettings({ language: "de", locale: "de" });
    const de = messagesFor("de");
    serve({ "GET /api/session": [noSession], "POST /api/session": [{ status: 401, body: { error: "wrong" } }] });
    renderGate();
    await logIn("kim", "nope");
    await waitFor(() => expect(alertText()).toContain(de.wrongLogin));
    expect(screen.getByRole("button", { name: de.logIn })).toBeTruthy();
    expect(document.body.innerHTML).toContain(de.carbon.showPassword);
    expect(document.body.innerHTML).toContain(de.carbon.status.error);
    expectNoEnglish();

    cleanup();
    serve({ "GET /api/session": [{ status: 401, body: { error: "setup required", setupRequired: true } }] });
    renderGate();
    await screen.findByRole("heading", { name: setupTextFor("de").title });
    expect(document.body.innerHTML).toContain(de.carbon.copy);
    expectNoEnglish();
  });
});

// The texts of a language load on demand (#16). These tests start from an
// empty module registry with only English loaded (the setup preloads both,
// which would hide a missing load).
describe("the language of the session (#16)", () => {
  const german: Answer = { status: 200, body: { user: { ...user, language: "de", locale: "de" } } };

  async function freshGate() {
    vi.resetModules();
    const i18n = await import("./i18n");
    const { AuthGate: Gate } = await import("./Auth");
    await i18n.loadLanguage("en");
    i18n.applySettings({ language: "en", locale: "en" }, ["en-US"]);
    render(<Gate>{(s) => <p>app for {s.user.name}</p>}</Gate>);
    return i18n;
  }

  /** Holds the German texts until release() is called. */
  function holdGerman() {
    let release!: () => void;
    const gate = new Promise<void>((r) => (release = r));
    vi.doMock("./i18n.de", async () => {
      await gate;
      return await vi.importActual("./i18n.de");
    });
    return release;
  }

  afterEach(() => {
    vi.doUnmock("./i18n.de");
    vi.resetModules();
  });

  it("waits for the user's language before it shows the app, then shows it in that language", async () => {
    const release = holdGerman();
    serve({ "GET /api/session": [german] });
    const i18n = await freshGate();
    // The session is answered, the texts are not here yet: still only the hidden status.
    await waitFor(() => expect(calls).toHaveLength(1));
    await act(async () => {});
    expect(screen.getByRole("status")).toBeTruthy();
    expect(screen.queryByText("app for kim")).toBeNull();
    expect(i18n.lang).toBe("en");

    await act(async () => release());
    expect(await screen.findByText("app for kim")).toBeTruthy();
    expect(i18n.lang).toBe("de");
    expect(i18n.t.loading).toBe(i18n.messagesFor("de").loading);
    expect(i18n.t.loading).not.toBe(i18n.messagesFor("en").loading);
    expect(document.documentElement.lang).toBe("de");
  });

  it("shows the error with Retry when the texts do not load, and Retry loads them", async () => {
    vi.doMock("./i18n.de", () => {
      throw new Error("chunk gone");
    });
    serve({ "GET /api/session": [german, german] });
    const i18n = await freshGate();
    const retry = await screen.findByRole("button", { name: i18n.t.retry });
    expect(screen.queryByText("app for kim")).toBeNull();
    expect(i18n.lang).toBe("en");

    vi.doUnmock("./i18n.de");
    fireEvent.click(retry);
    expect(await screen.findByText("app for kim")).toBeTruthy();
    expect(i18n.lang).toBe("de");
  });

  it("lets the newest check win when an older answer finishes later", async () => {
    const release = holdGerman();
    serve({ "GET /api/session": [german, noSession] });
    const i18n = await freshGate();
    await waitFor(() => expect(calls).toHaveLength(1));
    // A second check (a 401 elsewhere) is answered while the German texts are still loading.
    window.dispatchEvent(new Event(UNAUTHORIZED_EVENT));
    expect(await screen.findByLabelText(i18n.t.userName)).toBeTruthy();

    // The German texts arrive; the older answer's own continuation runs
    // before this one (it waited on the same load first).
    await act(async () => {
      release();
      await i18n.loadLanguage("de");
    });
    expect(screen.queryByText("app for kim")).toBeNull();
    expect(screen.getByLabelText(i18n.t.userName)).toBeTruthy();
    expect(i18n.lang).toBe("en");
  });
});
