// The Users page on Carbon (#168 part 5): the table, the actions menu, and
// the danger confirmations, each of which sends its request only after it
// was confirmed, and the same request as before. Each user has a detail page
// (#285 part 1) with the same actions and the user's API keys.
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { ApiKey, ManagedUser } from "./api";
import type { UserAddressAccess } from "./addressApi";
import { addressTextFor } from "./addressText";
import type { Device } from "./deviceApi";
import { encryptionTextFor } from "./encryptionText";
import { localDay, shortDate } from "./format";
import { applySettings, messagesFor, t } from "./i18n";
import { recordDescriptionAtFocus } from "./test/focusDescription";
import { settingsTextFor } from "./settingsText";
import { expectLoaded, expectLoading } from "./test/loading";
import type { CustomerGroup, Separation, UserAccount } from "./userAdminApi";
import { UsersPage } from "./UsersPage";
import { usersTextFor } from "./usersText";

function user(name: string, more: Partial<ManagedUser> = {}): ManagedUser {
  return {
    name, admin: false, locked: false, mustChangePassword: false, twoFactorEnabled: false, passkeys: 0, apiKeys: 0, accounts: 1,
    failingAccounts: 0, createdAt: "2026-10-01T00:00:00Z", lastLoginAt: null, self: false, group: { id: 1, name: "Default" }, ...more,
  };
}

const defaultGroup: CustomerGroup = { id: 1, name: "Default", users: 4, accounts: 4, createdAt: "2026-09-01T00:00:00Z", quotaBytes: null, bytes: 0, state: "ok", deduplicate: false, waiting: false, deduplicateFixed: false };
/** The groups GET /api/groups answers: one, so the group UI is hidden, unless a test sets more (#470). */
let groups: CustomerGroup[];

const users = [
  user("alice", { admin: true, self: true, twoFactorEnabled: true, lastLoginAt: "2026-10-20T10:00:00Z" }),
  user("bob", { twoFactorEnabled: true, passkeys: 2, apiKeys: 1, failingAccounts: 1 }),
  user("carol", { locked: true }),
  user("dave", { mustChangePassword: true }),
];

const bobKey: ApiKey = {
  id: 7, name: "backup", hint: "wxyz", scopes: ["read"], createdAt: "2026-10-01T00:00:00Z", expiresAt: null, lastUsedAt: null,
  revokedAt: null, state: "active", user: "bob",
} as ApiKey;
const aliceKey: ApiKey = { ...bobKey, id: 9, name: "laptop", user: "alice" };
/** The keys whose DELETE was answered: listed as revoked from then on. */
let revoked: Set<number>;

const bobMac: Device = {
  id: 4, name: "Bob's Mac", client: "archivum-mac", scopes: ["read", "sync"], createdAt: "2026-10-01T00:00:00Z", lastUsedAt: "2026-10-20T10:00:00Z", lastFeedAt: null,
  expiresAt: "2026-12-01T00:00:00Z", revokedAt: null, state: "active", copyLocked: false, copyDeletionRequested: false,
};
const bobOld: Device = { ...bobMac, id: 3, name: "Old Mac", state: "revoked", revokedAt: "2026-10-05T00:00:00Z" };
/** Each user's devices (#184), as GET /api/users/{name}/devices answers; a DELETE revokes them. */
let devicesOf: Record<string, Device[]>;
/** Each user's access by address (pklnx/archivum#128), as GET /api/users/{name}/address-access answers. */
let addressAccessOf: Record<string, UserAddressAccess[]>;
/** While set, a DELETE of an entry waits for it. */
let deleteHeld: Promise<void> | null;
/** While set, a DELETE of one or all devices waits for it (pklnx/archivum#223). */
let deviceHeld: Promise<void> | null;
/** While set, a DELETE of one device fails. */
let deviceFails: boolean;
/** While set, the list of devices fails to load. */
let deviceListFails: boolean;

let requests: { method: string; url: string; body: unknown }[];
/** The requests that change something: everything but the list reloads. */
const changes = () => requests.filter((r) => r.method !== "GET");

beforeEach(() => {
  window.history.replaceState(null, "", "/?view=users");
  requests = [];
  revoked = new Set();
  devicesOf = { bob: [bobMac, bobOld] };
  addressAccessOf = {};
  deleteHeld = null;
  deviceHeld = null;
  deviceFails = false;
  deviceListFails = false;
  groups = [defaultGroup];
  vi.spyOn(globalThis, "fetch").mockImplementation(async (url, init) => {
    const method = init?.method ?? "GET";
    requests.push({ method, url: String(url), body: init?.body ? JSON.parse(String(init.body)) : undefined });
    const json = (v: unknown, status = 200) => new Response(JSON.stringify(v), { status, headers: { "Content-Type": "application/json" } });
    if (method === "GET" && url === "/api/users") return json({ users });
    if (method === "GET" && url === "/api/groups") return json({ groups });
    // A user's page lists the user's accounts (pklnx/archivum#118).
    if (method === "GET" && /^\/api\/users\/[^/]+\/accounts$/.test(String(url))) return json({ accounts: [] });
    // And the access by address the user holds (pklnx/archivum#128).
    if (method === "GET" && /^\/api\/users\/[^/]+\/address-access$/.test(String(url))) return json(addressAccessOf[decodeURIComponent(String(url).split("/")[3]!)] ?? []);
    const entry = /^\/api\/address-access\/(\d+)$/.exec(String(url));
    if (method === "DELETE" && entry) {
      for (const name of Object.keys(addressAccessOf)) addressAccessOf[name] = addressAccessOf[name]!.filter((e) => e.id !== Number(entry[1]));
      if (deleteHeld) await deleteHeld;
    }
    // And the user's devices (#184).
    const devices = /^\/api\/users\/([^/]+)\/devices(?:\/(\d+))?$/.exec(String(url));
    if (devices) {
      const name = decodeURIComponent(devices[1]!);
      const list = devicesOf[name] ?? [];
      const off = (d: Device): Device =>
        d.copyLocked ? { ...d, copyLocked: false, copyDeletionRequested: true } : { ...d, state: "revoked", revokedAt: "2026-10-30T00:00:00Z" };
      if (method === "GET" && !devices[2]) return deviceListFails ? json({ error: "down" }, 503) : json({ devices: list });
      if (method === "DELETE" && devices[2]) {
        if (deviceHeld) await deviceHeld;
        if (deviceFails) return json({ error: "boom" }, 500);
        devicesOf[name] = (devicesOf[name] ?? []).map((d) => (d.id === Number(devices[2]) ? off(d) : d));
        return new Response(null, { status: 204 });
      }
      if (method === "DELETE") {
        if (deviceHeld) await deviceHeld;
        devicesOf[name] = list.map((d) => (d.state === "active" || d.copyLocked ? off(d) : d));
        return json({ revoked: list.filter((d) => d.state === "active").length });
      }
    }
    if (method === "POST" && url === "/api/groups") return json({ id: 9, name: "New", users: 0, accounts: 0, createdAt: "2026-10-30T00:00:00Z" }, 201);
    if (method === "PATCH" && init?.body && "group" in JSON.parse(String(init.body))) return json({ sharesEnded: 1 });
    if (method === "PATCH" && init?.body && "locked" in JSON.parse(String(init.body))) return json({ smtpCredentialsActive: 0 });
    if (method === "GET" && url === "/api/api-keys") {
      return json({ keys: [bobKey, aliceKey].map((k) => (revoked.has(k.id) ? { ...k, state: "revoked" } : k)) });
    }
    const key = /^\/api\/api-keys\/(\d+)$/.exec(String(url));
    if (method === "DELETE" && key) revoked.add(Number(key[1]));
    if (method === "POST" && url === "/api/users") return json({ name: "erin", password: "Erin-Generated-1" }, 201);
    if (method === "POST" && String(url).endsWith("/password")) return json({ name: "bob", password: "Bob-Generated-2" });
    return new Response(null, { status: 204 });
  });
});

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
  window.history.replaceState(null, "", "/");
});

/** matchMedia that matches the queries in `on`. */
function stubMedia(on: string[]) {
  vi.stubGlobal("matchMedia", (query: string) => ({
    matches: on.includes(query),
    media: query,
    onchange: null,
    addEventListener: () => {},
    removeEventListener: () => {},
    addListener: () => {},
    removeListener: () => {},
    dispatchEvent: () => false,
  }));
}

/** Leaves GET /api/users pending; resolve answers it with the users. */
function pendingList() {
  let resolve!: () => void;
  const answered = new Promise<void>((r) => {
    resolve = r;
  });
  const fetch = vi.mocked(globalThis.fetch).getMockImplementation()!;
  vi.mocked(globalThis.fetch).mockImplementation(async (url, init) => {
    if ((init?.method ?? "GET") === "GET" && url === "/api/users") await answered;
    return fetch(url, init);
  });
  return resolve;
}

async function show() {
  render(<UsersPage />);
  await screen.findByText("bob");
}

/** Opens a user's page from the URL, as a reload or a bookmark does. */
async function showUser(name: string) {
  window.history.replaceState(null, "", `/?view=users&id=${name}`);
  render(<UsersPage />);
  await screen.findByRole("heading", { level: 1, name });
}

/** Opens a user's page after an earlier render, in a fresh one. */
async function showUserAgain(name: string) {
  cleanup();
  await showUser(name);
}

const h1 = (name: string) => screen.getByRole("heading", { level: 1, name });

const row = (name: string) => screen.getByText(name, { exact: true, selector: ".users-table__name" }).closest("tr")!;

/** Opens the actions menu of a user and picks an item. */
function pick(name: string, item: string) {
  fireEvent.click(screen.getByRole("button", { name: t.userActions(name) }));
  fireEvent.click(screen.getByRole("menuitem", { name: item }));
}

const dialog = () => screen.getByRole("dialog");

describe("UsersPage", () => {
  it("shows a table skeleton with the table's columns while the list loads, then the table (#287)", async () => {
    stubMedia(["(min-width: 42rem)"]);
    const resolve = pendingList();
    render(<UsersPage />);
    expect(h1(t.usersTitle)).toBeTruthy();
    const table = expectLoading()!.querySelector(".cds--data-table.cds--skeleton")!;
    expect([...table.querySelectorAll("th")].map((th) => th.textContent)).toEqual([
      t.colUser, t.colRole, t.colState, t.colSignIn, t.colAccounts, t.colLastLogin, "",
    ]);
    expect(table.querySelectorAll("tbody tr:first-child td")).toHaveLength(7);
    expect(table.className).toContain("cds--data-table--lg");
    // No toolbar: Carbon's has an English aria-label.
    expect(document.querySelector(".cds--table-toolbar")).toBeNull();
    await act(async () => resolve());
    await screen.findByText("bob");
    expectLoaded();
  });

  it("has only the columns a phone shows in the skeleton below 42rem", () => {
    stubMedia([]);
    pendingList();
    render(<UsersPage />);
    const table = expectLoading()!.querySelector(".cds--data-table.cds--skeleton")!;
    expect([...table.querySelectorAll("th")].map((th) => th.textContent)).toEqual([t.colUser, t.colState, ""]);
  });

  it("shows each user's role, state and sign-in; the own row has the hint and no actions", async () => {
    await show();
    const bob = within(row("bob"));
    expect(bob.getByText(t.roleUser)).toBeTruthy();
    expect(bob.getByText(t.stateActive)).toBeTruthy();
    expect(bob.getByText(t.twoFactorShortOn)).toBeTruthy();
    expect(bob.getByText(t.passkeyCount(2))).toBeTruthy();
    expect(bob.getByText(t.apiKeyCount(1))).toBeTruthy();
    // In the Accounts column, and in the second line under the name that
    // replaces the secondary columns below 42rem (layout.css shows one).
    expect(bob.getAllByText(t.failingCount(1))).toHaveLength(2);
    expect(bob.getByText(`${t.roleUser} · ${t.never}`).closest(".app-narrow-only")).toBeTruthy();
    const wide = screen.getAllByRole("columnheader").filter((h) => h.classList.contains("app-wide-only")).map((h) => h.textContent);
    expect(wide).toEqual([t.colRole, t.colSignIn, t.colAccounts, t.colLastLogin]);
    expect(within(row("carol")).getByText(t.stateLocked)).toBeTruthy();
    expect(within(row("dave")).getByText(t.stateMustChange)).toBeTruthy();
    const alice = within(row("alice"));
    expect(alice.getByText(t.roleAdmin)).toBeTruthy();
    expect(alice.getByText(t.selfHint)).toBeTruthy();
    expect(screen.queryByRole("button", { name: t.userActions("alice") })).toBeNull();
    expect(screen.getByRole("button", { name: t.userActions("bob") })).toBeTruthy();
  });

  it("has one row per user, with the name as its row header and a link to the user's page", async () => {
    await show();
    const headers = screen.getAllByRole("rowheader");
    expect(headers.map((h) => within(h).getByRole("link").textContent)).toEqual(["alice", "bob", "carol", "dave"]);
    expect(headers.every((h) => h.tagName === "TH" && h.getAttribute("scope") === "row")).toBe(true);
    const link = within(row("bob")).getByRole("link", { name: "bob" });
    expect(link.getAttribute("href")).toBe("?view=users&id=bob");
    // The row has no visible action: only the link and the menu are controls.
    expect(within(row("bob")).getAllByRole("button")).toEqual([screen.getByRole("button", { name: t.userActions("bob") })]);
    // Ctrl-click is left to the browser (a new tab).
    expect(fireEvent.click(link, { ctrlKey: true })).toBe(true);
    expect(window.location.search).toBe("?view=users");
  });

  it("opens a user's page from the row as a history entry; the breadcrumb and Back return", async () => {
    await show();
    const length = window.history.length;
    expect(fireEvent.click(within(row("bob")).getByRole("link", { name: "bob" }))).toBe(false);
    expect(window.location.search).toBe("?view=users&id=bob");
    expect(window.history.length).toBe(length + 1);
    expect(h1("bob")).toBeTruthy();
    // An in-app page change moves the focus to the new page's h1.
    expect(document.activeElement).toBe(h1("bob"));
    const crumbs = screen.getByRole("navigation", { name: t.carbon.breadcrumb });
    expect(within(crumbs).getByRole("link", { name: t.usersTitle }).getAttribute("href")).toBe("?view=users");
    fireEvent.click(within(crumbs).getByRole("link", { name: t.usersTitle }));
    expect(window.location.search).toBe("?view=users");
    expect(document.activeElement).toBe(h1(t.usersTitle));
    act(() => window.history.back());
    await waitFor(() => expect(window.location.search).toBe("?view=users&id=bob"));
    expect(document.activeElement).toBe(h1("bob"));
  });

  it("opens a user's page from the URL without moving the focus; an unknown user returns to the list", async () => {
    await showUser("bob");
    expect(document.activeElement).toBe(document.body);
    cleanup();
    window.history.replaceState(null, "", "/?view=log");
    window.history.pushState(null, "", "/?view=users&id=nobody");
    render(<UsersPage />);
    await waitFor(() => expect(window.location.search).toBe("?view=users"));
    expect(h1(t.usersTitle)).toBeTruthy();
    expect(document.activeElement).toBe(document.body);
    // The list replaced the URL of the unknown user.
    act(() => window.history.back());
    await waitFor(() => expect(window.location.search).toBe("?view=log"));
  });

  it("shows a user's page: tags, Reset password, the menu, the tiles and the API keys", async () => {
    await showUser("bob");
    const header = h1("bob").closest("header")!;
    expect(within(header).getByText(t.roleUser)).toBeTruthy();
    expect(within(header).getByText(t.stateActive)).toBeTruthy();
    expect(within(header).getByRole("button", { name: t.resetPassword }).className).toContain("cds--btn--tertiary");
    fireEvent.click(within(header).getByRole("button", { name: t.userActions("bob") }));
    expect(screen.getAllByRole("menuitem").map((i) => i.textContent)).toEqual([t.lock, t.makeAdmin, t.twoFactorReset, t.removePasskeys, t.removeUser]);
    expect(screen.getByRole("menuitem", { name: t.removeUser }).className).toContain("danger");
    fireEvent.keyDown(screen.getByRole("menu"), { key: "Escape" });
    const tiles = Object.fromEntries([...document.querySelectorAll(".app-summary__tile")].map((el) => [el.querySelector("dt")!.textContent, el.querySelector("dd")!.textContent]));
    expect(tiles).toEqual({
      [t.colAccounts]: `1${t.failingCount(1)}`,
      [t.colLastLogin]: t.never,
      [t.twoFactor]: t.twoFactorStateOn,
      [t.passkeys]: "2",
      [settingsTextFor("en").created]: shortDate("2026-10-01T00:00:00Z"),
    });
    const keys = screen.getByRole("region", { name: t.apiKeys });
    expect(within(keys).getByText("backup")).toBeTruthy();
    // Only bob's keys.
    expect(within(keys).queryByText("laptop")).toBeNull();
    // No other page lists keys: the table has no expandable rows any more.
    cleanup();
    window.history.replaceState(null, "", "/?view=users");
    await show();
    expect(screen.queryByText("backup")).toBeNull();
    expect(document.querySelector(".cds--table-expand")).toBeNull();
  });

  it("says when a user has no API keys", async () => {
    await showUser("carol");
    expect(within(screen.getByRole("region", { name: t.apiKeys })).getByText(t.apiKeyNone)).toBeTruthy();
  });

  it("removes a user from the page only after confirming, then shows the list in its place", async () => {
    // The entry before the user's page, to see where Back leads afterwards.
    window.history.replaceState(null, "", "/?view=log");
    window.history.pushState(null, "", "/?view=users&id=bob");
    render(<UsersPage />);
    await screen.findByRole("heading", { level: 1, name: "bob" });
    fireEvent.click(screen.getByRole("button", { name: t.userActions("bob") }));
    fireEvent.click(screen.getByRole("menuitem", { name: t.removeUser }));
    expect(within(dialog()).getByText(t.removeUserTitle("bob"))).toBeTruthy();
    fireEvent.click(within(dialog()).getByRole("button", { name: t.cancel }));
    expect(changes()).toEqual([]);
    expect(document.activeElement).toBe(screen.getByRole("button", { name: t.userActions("bob") }));

    fireEvent.click(screen.getByRole("button", { name: t.userActions("bob") }));
    fireEvent.click(screen.getByRole("menuitem", { name: t.removeUser }));
    fireEvent.click(within(dialog()).getByRole("button", { name: t.removeUser }));
    await waitFor(() => expect(window.location.search).toBe("?view=users"));
    expect(changes()).toEqual([{ method: "DELETE", url: "/api/users/bob", body: undefined }]);
    expect(document.activeElement).toBe(h1(t.usersTitle));
    // The list replaced the page: Back does not lead to the removed user.
    act(() => window.history.back());
    await waitFor(() => expect(window.location.search).toBe("?view=log"));
  });

  it("stays on the page when the removal is refused, with the reason", async () => {
    const fallback = vi.mocked(globalThis.fetch).getMockImplementation()!;
    vi.mocked(globalThis.fetch).mockImplementation(async (url, init) =>
      init?.method === "DELETE" && url === "/api/users/bob"
        ? new Response(JSON.stringify({ error: "x", code: "on_hold", holdIds: [3] }), { status: 409, headers: { "Content-Type": "application/json" } })
        : fallback(url, init),
    );
    await showUser("bob");
    fireEvent.click(screen.getByRole("button", { name: t.userActions("bob") }));
    fireEvent.click(screen.getByRole("menuitem", { name: t.removeUser }));
    fireEvent.click(within(dialog()).getByRole("button", { name: t.removeUser }));
    expect(await screen.findByText(t.userOnHold([3]))).toBeTruthy();
    expect(window.location.search).toBe("?view=users&id=bob");
    expect(h1("bob")).toBeTruthy();
  });

  it("runs the other actions from the page with the same confirmations", async () => {
    await showUser("bob");
    fireEvent.click(screen.getByRole("button", { name: t.resetPassword }));
    expect(within(dialog()).getByText(t.resetPasswordTitle("bob"))).toBeTruthy();
    expect(changes()).toEqual([]);
    fireEvent.click(within(dialog()).getByRole("button", { name: t.confirmReset }));
    await waitFor(() => expect(changes()).toEqual([{ method: "POST", url: "/api/users/bob/password", body: { removePasskeys: true, revokeApiKeys: true } }]));
    // The generated password shows on the user's page too.
    const panel = await screen.findByRole("status");
    expect(within(panel).getByText("Bob-Generated-2")).toBeTruthy();
    expect(h1("bob")).toBeTruthy();

    const menu = screen.getByRole("button", { name: t.userActions("bob") });
    fireEvent.click(menu);
    fireEvent.click(screen.getByRole("menuitem", { name: t.lock }));
    expect(within(dialog()).getByText(t.lockTitle("bob"))).toBeTruthy();
    expect(changes()).toHaveLength(1);
    fireEvent.click(within(dialog()).getByRole("button", { name: t.lock }));
    await waitFor(() => expect(changes()[1]).toEqual({ method: "PATCH", url: "/api/users/bob", body: { locked: true } }));
    expect(document.activeElement).toBe(menu);

    fireEvent.click(menu);
    fireEvent.click(screen.getByRole("menuitem", { name: t.makeAdmin }));
    expect(screen.queryByRole("dialog")).toBeNull();
    await waitFor(() => expect(changes()[2]).toEqual({ method: "PATCH", url: "/api/users/bob", body: { admin: true } }));
  });

  it("revokes a key on the page only after confirming, and puts the focus on the API keys heading", async () => {
    await showUser("bob");
    const keys = screen.getByRole("region", { name: t.apiKeys });
    fireEvent.click(within(keys).getByRole("button", { name: t.apiKeyRevoke }));
    expect(changes()).toEqual([]);
    fireEvent.click(within(dialog()).getByRole("button", { name: t.apiKeyRevoke }));
    await waitFor(() => expect(changes()).toEqual([{ method: "DELETE", url: "/api/api-keys/7", body: undefined }]));
    // The Revoke button went with the key's state; the focus did not fall to the body.
    await waitFor(() => expect(within(keys).queryByRole("button", { name: t.apiKeyRevoke })).toBeNull());
    await waitFor(() => expect(document.activeElement).toBe(within(keys).getByRole("heading", { level: 2, name: t.apiKeys })));
  });

  it("lists a user's devices and revokes one only after confirming, then puts the focus on the Devices heading (#184)", async () => {
    await showUser("bob");
    const section = screen.getByRole("region", { name: t.devices });
    expect(await within(section).findByText("Bob's Mac")).toBeTruthy();
    expect(within(section).getByText("Old Mac")).toBeTruthy();
    // Only the active device has Revoke.
    expect(within(section).queryByRole("button", { name: `${t.deviceRevoke} Old Mac` })).toBeNull();
    fireEvent.click(within(section).getByRole("button", { name: `${t.deviceRevoke} Bob's Mac` }));
    expect(within(dialog()).getByText(t.deviceRevokeText)).toBeTruthy();
    expect(changes()).toEqual([]);
    fireEvent.click(within(dialog()).getByRole("button", { name: t.deviceRevoke }));
    await waitFor(() => expect(changes()).toEqual([{ method: "DELETE", url: "/api/users/bob/devices/4", body: undefined }]));
    await waitFor(() => expect(within(section).queryByRole("button", { name: `${t.deviceRevoke} Bob's Mac` })).toBeNull());
    // No active device left: no Revoke all either.
    expect(within(section).queryByRole("button", { name: t.deviceRevokeAll })).toBeNull();
    await waitFor(() => expect(document.activeElement).toBe(within(section).getByRole("heading", { level: 2, name: t.devices })));
    expect(within(section).getByRole("status").textContent).toBe(t.deviceRevoked("Bob's Mac"));
  });

  it("puts the focus on the other device's Revoke and says which device was revoked (pklnx/archivum#223)", async () => {
    devicesOf.bob = [bobMac, { ...bobMac, id: 5, name: "Bob's MacBook" }, bobOld];
    await showUser("bob");
    const section = screen.getByRole("region", { name: t.devices });
    const mine = await within(section).findByRole("button", { name: `${t.deviceRevoke} Bob's Mac` });
    mine.focus();
    fireEvent.click(mine);
    fireEvent.click(within(dialog()).getByRole("button", { name: t.deviceRevoke }));
    await waitFor(() => expect(within(section).getByRole("status").textContent).toBe(t.deviceRevoked("Bob's Mac")));
    const other = within(section).getByRole("button", { name: `${t.deviceRevoke} Bob's MacBook` });
    expect(document.activeElement).toBe(other);
    await waitFor(() => expect(requests.filter((r) => r.url === "/api/users/bob/devices")).toHaveLength(2));
    expect(document.activeElement).toBe(other);
    // The status line is the only live region.
    expect(within(section).getByRole("list").getAttribute("aria-live")).toBeNull();
    expect(within(section).getAllByRole("status")).toHaveLength(1);
  });

  it("shows a failed device revoke and says nothing in the status line (pklnx/archivum#223)", async () => {
    deviceFails = true;
    await showUser("bob");
    const section = screen.getByRole("region", { name: t.devices });
    fireEvent.click(await within(section).findByRole("button", { name: `${t.deviceRevoke} Bob's Mac` }));
    fireEvent.click(within(dialog()).getByRole("button", { name: t.deviceRevoke }));
    expect((await within(section).findByRole("alert")).textContent).toContain("boom");
    await waitFor(() => expect(requests.filter((r) => r.url === "/api/users/bob/devices")).toHaveLength(2));
    expect(within(section).getByRole("status").textContent).toBe("");
    expect(within(section).getByRole("button", { name: `${t.deviceRevoke} Bob's Mac` })).toBeTruthy();
  });

  it("puts the focus on the heading when a device revoke and the reload after it both fail (pklnx/archivum#223)", async () => {
    await showUser("bob");
    const section = screen.getByRole("region", { name: t.devices });
    const mine = await within(section).findByRole("button", { name: `${t.deviceRevoke} Bob's Mac` });
    deviceFails = true;
    deviceListFails = true;
    mine.focus();
    fireEvent.click(mine);
    fireEvent.click(within(dialog()).getByRole("button", { name: t.deviceRevoke }));
    // The load error replaces the list, and the button that had the focus.
    await waitFor(() => expect(within(section).getAllByRole("alert")).toHaveLength(2));
    expect(within(section).queryAllByRole("button")).toEqual([]);
    await waitFor(() => expect(document.activeElement).toBe(within(section).getByRole("heading", { level: 2, name: t.devices })));
    expect(within(section).getByRole("status").textContent).toBe("");
  });

  it("puts the focus on the heading when the reload after a device revoke fails (pklnx/archivum#223)", async () => {
    devicesOf.bob = [bobMac, { ...bobMac, id: 5, name: "Bob's MacBook" }];
    await showUser("bob");
    const section = screen.getByRole("region", { name: t.devices });
    const mine = await within(section).findByRole("button", { name: `${t.deviceRevoke} Bob's Mac` });
    deviceListFails = true;
    mine.focus();
    fireEvent.click(mine);
    fireEvent.click(within(dialog()).getByRole("button", { name: t.deviceRevoke }));
    expect((await within(section).findByRole("alert")).textContent).toContain("down");
    expect(within(section).queryAllByRole("button")).toEqual([]);
    await waitFor(() => expect(document.activeElement).toBe(within(section).getByRole("heading", { level: 2, name: t.devices })));
    expect(within(section).getByRole("status").textContent).toBe(t.deviceRevoked("Bob's Mac"));
  });

  it("ignores a device's revoke confirmed while Revoke all runs (pklnx/archivum#223)", async () => {
    let release!: () => void;
    deviceHeld = new Promise<void>((r) => (release = r));
    await showUser("bob");
    const section = screen.getByRole("region", { name: t.devices });
    fireEvent.click(await within(section).findByRole("button", { name: t.deviceRevokeAll }));
    fireEvent.click(within(dialog()).getByRole("button", { name: t.deviceRevokeAll }));
    await waitFor(() => expect(changes()).toHaveLength(1));
    fireEvent.click(within(section).getByRole("button", { name: `${t.deviceRevoke} Bob's Mac` }));
    fireEvent.click(within(dialog()).getByRole("button", { name: t.deviceRevoke }));
    release();
    await waitFor(() => expect(within(section).getByRole("status").textContent).toBe(t.deviceRevokedAll("bob")));
    // Only the revoke of all was sent.
    expect(changes()).toEqual([{ method: "DELETE", url: "/api/users/bob/devices", body: undefined }]);
  });

  it("ignores Revoke all confirmed while a device's revoke runs (pklnx/archivum#223)", async () => {
    devicesOf.bob = [bobMac, { ...bobMac, id: 5, name: "Bob's MacBook" }, bobOld];
    let release!: () => void;
    deviceHeld = new Promise<void>((r) => (release = r));
    await showUser("bob");
    const section = screen.getByRole("region", { name: t.devices });
    fireEvent.click(await within(section).findByRole("button", { name: `${t.deviceRevoke} Bob's Mac` }));
    fireEvent.click(within(dialog()).getByRole("button", { name: t.deviceRevoke }));
    await waitFor(() => expect(changes()).toEqual([{ method: "DELETE", url: "/api/users/bob/devices/4", body: undefined }]));
    fireEvent.click(within(section).getByRole("button", { name: t.deviceRevokeAll }));
    fireEvent.click(within(dialog()).getByRole("button", { name: t.deviceRevokeAll }));
    release();
    await waitFor(() => expect(within(section).getByRole("status").textContent).toBe(t.deviceRevoked("Bob's Mac")));
    await waitFor(() => expect(requests.filter((r) => r.url === "/api/users/bob/devices")).toHaveLength(2));
    // Only the single revoke was sent, never the revoke of all.
    expect(changes()).toEqual([{ method: "DELETE", url: "/api/users/bob/devices/4", body: undefined }]);
    expect(within(section).getByRole("button", { name: `${t.deviceRevoke} Bob's MacBook` })).toBeTruthy();
  });

  it("revokes all of a user's devices only after confirming (#184)", async () => {
    devicesOf.bob = [bobMac, { ...bobMac, id: 5, name: "Bob's MacBook" }, bobOld];
    await showUser("bob");
    const section = screen.getByRole("region", { name: t.devices });
    fireEvent.click(await within(section).findByRole("button", { name: t.deviceRevokeAll }));
    const modal = dialog();
    expect(within(modal).getByText(t.deviceRevokeAllTitle("bob"))).toBeTruthy();
    expect(within(modal).getByText(t.deviceRevokeAllText)).toBeTruthy();
    expect(modal.closest(".cds--modal")!.className).toContain("cds--modal--danger");
    fireEvent.click(within(modal).getByRole("button", { name: t.cancel }));
    expect(changes()).toEqual([]);

    fireEvent.click(within(section).getByRole("button", { name: t.deviceRevokeAll }));
    fireEvent.click(within(dialog()).getByRole("button", { name: t.deviceRevokeAll }));
    await waitFor(() => expect(changes()).toEqual([{ method: "DELETE", url: "/api/users/bob/devices", body: undefined }]));
    await waitFor(() => expect(within(section).queryAllByRole("button")).toEqual([]));
    expect(within(section).getAllByText(new RegExp(t.deviceState("revoked")))).toHaveLength(3);
    // Said with the user's name; the focus on the heading (pklnx/archivum#223).
    expect(within(section).getByRole("status").textContent).toBe(t.deviceRevokedAll("bob"));
    await waitFor(() => expect(document.activeElement).toBe(within(section).getByRole("heading", { level: 2, name: t.devices })));
  });

  it("leaves the own devices to the profile: no Devices section and no request on the own page (#184)", async () => {
    await showUser("alice");
    await screen.findByRole("region", { name: t.apiKeys });
    expect(screen.queryByRole("region", { name: t.devices })).toBeNull();
    expect(requests.map((r) => r.url)).not.toContain("/api/users/alice/devices");
  });

  it("says when a user has no devices (#184)", async () => {
    await showUser("carol");
    const section = screen.getByRole("region", { name: t.devices });
    expect(await within(section).findByText(t.deviceNone)).toBeTruthy();
    expect(within(section).queryByRole("button")).toBeNull();
  });

  it("shows the own user's page without user actions, but with Revoke for the own keys", async () => {
    await showUser("alice");
    expect(screen.queryByRole("button", { name: t.resetPassword })).toBeNull();
    expect(screen.queryByRole("button", { name: t.userActions("alice") })).toBeNull();
    expect(screen.getByText(t.selfHint, { exact: false })).toBeTruthy();
    const profile = screen.getByRole("link", { name: settingsTextFor("en").openProfile });
    expect(profile.getAttribute("href")).toBe("?view=profile");
    fireEvent.click(profile);
    expect(window.location.search).toBe("?view=profile");
    cleanup();
    await showUser("alice");
    const keys = screen.getByRole("region", { name: t.apiKeys });
    fireEvent.click(within(keys).getByRole("button", { name: t.apiKeyRevoke }));
    fireEvent.click(within(dialog()).getByRole("button", { name: t.apiKeyRevoke }));
    await waitFor(() => expect(changes()).toEqual([{ method: "DELETE", url: "/api/api-keys/9", body: undefined }]));
  });

  it("offers Reset 2FA and Remove passkeys only where there is something to reset", async () => {
    await show();
    fireEvent.click(screen.getByRole("button", { name: t.userActions("carol") }));
    const items = screen.getAllByRole("menuitem").map((i) => i.textContent);
    expect(items).toEqual([t.resetPassword, t.unlock, t.makeAdmin, t.removeUser]);
    fireEvent.keyDown(screen.getByRole("menu"), { key: "Escape" });
    fireEvent.click(screen.getByRole("button", { name: t.userActions("bob") }));
    expect(screen.getAllByRole("menuitem").map((i) => i.textContent)).toEqual([
      t.resetPassword, t.lock, t.makeAdmin, t.twoFactorReset, t.removePasskeys, t.removeUser,
    ]);
  });

  it("removes a user only after the danger confirmation", async () => {
    await show();
    pick("bob", t.removeUser);
    expect(dialog().closest(".cds--modal")!.className).toContain("cds--modal--danger");
    expect(within(dialog()).getByText(t.removeUserTitle("bob"))).toBeTruthy();
    expect(within(dialog()).getByText(t.removeUserText)).toBeTruthy();
    expect(changes()).toEqual([]);
    // Cancel sends nothing.
    fireEvent.click(within(dialog()).getByRole("button", { name: t.cancel }));
    expect(screen.queryByRole("dialog")).toBeNull();
    expect(changes()).toEqual([]);

    pick("bob", t.removeUser);
    fireEvent.click(within(dialog()).getByRole("button", { name: t.removeUser }));
    expect(screen.queryByRole("dialog")).toBeNull();
    await waitFor(() => expect(changes()).toEqual([{ method: "DELETE", url: "/api/users/bob", body: undefined }]));
  });

  it("puts the focus on the list's h1 when a removed user's row goes", async () => {
    // The server forgets bob once he is removed, so his row goes on the reload.
    const fallback = vi.mocked(globalThis.fetch).getMockImplementation()!;
    let gone = false;
    vi.mocked(globalThis.fetch).mockImplementation(async (url, init) => {
      if (init?.method === "DELETE" && url === "/api/users/bob") gone = true;
      if ((init?.method ?? "GET") === "GET" && url === "/api/users" && gone) {
        return new Response(JSON.stringify({ users: users.filter((u) => u.name !== "bob") }), { headers: { "Content-Type": "application/json" } });
      }
      return fallback(url, init);
    });
    await show();
    pick("bob", t.removeUser);
    fireEvent.click(within(dialog()).getByRole("button", { name: t.removeUser }));
    await waitFor(() => expect(screen.queryByRole("link", { name: "bob" })).toBeNull());
    expect(changes()).toEqual([{ method: "DELETE", url: "/api/users/bob", body: undefined }]);
    expect(window.location.search).toBe("?view=users");
    await waitFor(() => expect(document.activeElement).toBe(h1(t.usersTitle)));
  });

  describe("a user named by legal holds", () => {
    /** Answers the removal of bob with 409 and the given body. */
    function refuseRemoval(body: Record<string, unknown>) {
      const fallback = vi.mocked(globalThis.fetch).getMockImplementation()!;
      vi.mocked(globalThis.fetch).mockImplementation(async (url, init) => {
        if (init?.method === "DELETE" && url === "/api/users/bob") {
          return new Response(JSON.stringify(body), { status: 409, headers: { "Content-Type": "application/json" } });
        }
        return fallback(url, init);
      });
    }
    async function remove() {
      await show();
      pick("bob", t.removeUser);
      fireEvent.click(within(dialog()).getByRole("button", { name: t.removeUser }));
    }

    it("names the holds from holdIds, not the server's text", async () => {
      refuseRemoval({ error: "named by a legal hold", code: "on_hold", holdIds: [3, 5] });
      await remove();
      expect(await screen.findByText("Legal holds #3, #5 name this user; lock the user instead")).toBeTruthy();
      expect(screen.queryByText(/named by a legal hold/)).toBeNull();
    });

    it("names one hold in the singular", () => {
      expect(messagesFor("en").userOnHold([3])).toBe("Legal hold #3 names this user; lock the user instead");
      expect(messagesFor("de").userOnHold([3])).toBe("Legal Hold #3 nennt diesen Benutzer; sperren Sie den Benutzer stattdessen");
    });

    it("says it without numbers when the answer has no holdIds", async () => {
      refuseRemoval({ error: "named by a legal hold", code: "on_hold" });
      await remove();
      expect(await screen.findByText("A legal hold names this user; lock the user instead")).toBeTruthy();
    });

    it("says it in German", async () => {
      applySettings({ language: "de", locale: "de" });
      try {
        refuseRemoval({ error: "named by a legal hold", code: "on_hold", holdIds: [3, 5] });
        const de = messagesFor("de");
        render(<UsersPage />);
        await screen.findByText("bob");
        fireEvent.click(screen.getByRole("button", { name: de.userActions("bob") }));
        fireEvent.click(screen.getByRole("menuitem", { name: de.removeUser }));
        fireEvent.click(within(dialog()).getByRole("button", { name: de.removeUser }));
        expect(await screen.findByText("Legal Holds #3, #5 nennen diesen Benutzer; sperren Sie den Benutzer stattdessen")).toBeTruthy();
      } finally {
        applySettings({ language: "en", locale: "en" });
      }
    });

    it("shows the server's text for other conflicts", async () => {
      refuseRemoval({ error: "\"bob\" still owns 1 account(s)" });
      await remove();
      expect(await screen.findByText(t.failed('"bob" still owns 1 account(s)'))).toBeTruthy();
    });
  });

  it("resets a password with the chosen options and shows the new one once", async () => {
    await show();
    pick("bob", t.resetPassword);
    expect(within(dialog()).getByText(t.resetPasswordTitle("bob"))).toBeTruthy();
    const passkeys = within(dialog()).getByLabelText(t.resetAlsoPasskeys(2)) as HTMLInputElement;
    const apiKeys = within(dialog()).getByLabelText(t.resetAlsoApiKeys(1)) as HTMLInputElement;
    // Both are on by default: after a compromise a new password alone is not enough.
    expect(passkeys.checked).toBe(true);
    expect(apiKeys.checked).toBe(true);
    fireEvent.click(passkeys);
    expect(passkeys.checked).toBe(false);
    expect(changes()).toEqual([]);
    fireEvent.click(within(dialog()).getByRole("button", { name: t.confirmReset }));
    await waitFor(() =>
      expect(changes()).toEqual([{ method: "POST", url: "/api/users/bob/password", body: { removePasskeys: false, revokeApiKeys: true } }]),
    );
    const panel = await screen.findByRole("status");
    expect(panel.textContent).toContain(t.generatedFor("bob"));
    expect(within(panel).getByText("Bob-Generated-2")).toBeTruthy();
    fireEvent.click(within(panel).getByRole("button", { name: t.done }));
    expect(screen.queryByText("Bob-Generated-2")).toBeNull();
  });

  it("never asks to remove passkeys a user does not have", async () => {
    await show();
    pick("dave", t.resetPassword);
    expect(within(dialog()).queryByRole("checkbox")).toBeNull();
    fireEvent.click(within(dialog()).getByRole("button", { name: t.confirmReset }));
    await waitFor(() =>
      expect(changes()).toEqual([{ method: "POST", url: "/api/users/dave/password", body: { removePasskeys: false, revokeApiKeys: true } }]),
    );
  });

  it("resets 2FA and removes passkeys only after confirming", async () => {
    await show();
    pick("bob", t.twoFactorReset);
    expect(within(dialog()).getByText(t.twoFactorResetTitle("bob"))).toBeTruthy();
    expect(changes()).toEqual([]);
    fireEvent.click(within(dialog()).getByRole("button", { name: t.twoFactorReset }));
    await waitFor(() => expect(changes()).toEqual([{ method: "POST", url: "/api/users/bob/2fa/reset", body: undefined }]));

    pick("bob", t.removePasskeys);
    expect(within(dialog()).getByText(t.removePasskeysTitle("bob", 2))).toBeTruthy();
    expect(changes()).toHaveLength(1);
    fireEvent.click(within(dialog()).getByRole("button", { name: t.removePasskeys }));
    await waitFor(() => expect(changes()[1]).toEqual({ method: "DELETE", url: "/api/users/bob/passkeys", body: undefined }));
  });

  it("asks before locking, not before unlocking or changing the role", async () => {
    await show();
    pick("bob", t.lock);
    expect(within(dialog()).getByText(t.lockTitle("bob"))).toBeTruthy();
    expect(changes()).toEqual([]);
    fireEvent.click(within(dialog()).getByRole("button", { name: t.lock }));
    await waitFor(() => expect(changes()).toEqual([{ method: "PATCH", url: "/api/users/bob", body: { locked: true } }]));

    pick("carol", t.unlock);
    expect(screen.queryByRole("dialog")).toBeNull();
    await waitFor(() => expect(changes()[1]).toEqual({ method: "PATCH", url: "/api/users/carol", body: { locked: false } }));

    pick("dave", t.makeAdmin);
    expect(screen.queryByRole("dialog")).toBeNull();
    await waitFor(() => expect(changes()[2]).toEqual({ method: "PATCH", url: "/api/users/dave", body: { admin: true } }));
  });

  it("adds a user in a Modal and shows the generated password once", async () => {
    await show();
    fireEvent.click(screen.getByRole("button", { name: t.addUser }));
    const modal = within(dialog());
    // An empty name sends nothing.
    fireEvent.click(modal.getByRole("button", { name: t.addUser }));
    expect(changes()).toEqual([]);
    expect(modal.getByText(t.userNameRequired)).toBeTruthy();
    fireEvent.change(modal.getByLabelText(t.userName), { target: { value: "erin" } });
    const admin = modal.getByLabelText(t.userIsAdmin) as HTMLInputElement;
    expect(admin.checked).toBe(false);
    fireEvent.click(admin);
    fireEvent.click(modal.getByRole("button", { name: t.addUser }));
    await waitFor(() => expect(changes()).toEqual([{ method: "POST", url: "/api/users", body: { name: "erin", admin: true } }]));
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    const panel = screen.getByRole("status");
    expect(panel.textContent).toContain(t.generatedFor("erin"));
    expect(within(panel).getByText("Erin-Generated-1")).toBeTruthy();
    expect(within(panel).getByRole("button", { name: t.carbon.copy })).toBeTruthy();
  });

  // pklnx/archivum#234: the error is committed before the focus moves, so
  // the focused field is described by it. Counter-proof: setTried without
  // flushSync in the dialog's submit: the recorded text lacks the error.
  it("Add user without a name: the name field is described by its error when the focus lands on it", async () => {
    await show();
    fireEvent.click(screen.getByRole("button", { name: t.addUser }));
    const modal = within(dialog());
    const primary = modal.getByRole("button", { name: t.addUser });
    primary.focus();
    const atFocus = recordDescriptionAtFocus();
    fireEvent.click(primary);
    const name = modal.getByLabelText(t.userName);
    expect(document.activeElement).toBe(name);
    expect(atFocus.get(name)).toContain(t.userNameRequired);
  });

  it("returns the focus to the user's menu button after a confirmation", async () => {
    await show();
    const menu = screen.getByRole("button", { name: t.userActions("bob") });
    pick("bob", t.lock);
    fireEvent.click(within(dialog()).getByRole("button", { name: t.cancel }));
    expect(document.activeElement).toBe(menu);
  });
});

describe("customer groups (#470)", () => {
  const us = usersTextFor("en");
  const b: CustomerGroup = { id: 2, name: "Meier", users: 2, accounts: 3, createdAt: "2026-10-02T00:00:00Z", quotaBytes: null, bytes: 0, state: "ok", deduplicate: false, waiting: false, deduplicateFixed: false };
  const empty: CustomerGroup = { id: 3, name: "Empty", users: 0, accounts: 0, createdAt: "2026-10-03T00:00:00Z", quotaBytes: null, bytes: 0, state: "ok", deduplicate: false, waiting: false, deduplicateFixed: false };
  let saved: ManagedUser[];
  beforeEach(() => {
    saved = [...users];
    users.splice(0, users.length, ...saved.map((u) => (u.name === "carol" || u.name === "dave" ? { ...u, group: { id: 2, name: "Meier" } } : u)));
  });
  afterEach(() => {
    users.splice(0, users.length, ...saved);
  });
  const groupsTable = () => within(screen.getByRole("table", { name: us.groupsTitle }));

  // pklnx/archivum#118: the one group's encryption settings get a section
  // of their own, without the group. Counter-proof: render GroupsSection
  // for one group (multi as groups.length >= 1 at the section): the Groups
  // heading assertion fails.
  it("shows no group column, filter, section, menu item or form field while there is one group, but the Encryption section", async () => {
    await show();
    await waitFor(() => expect(requests.some((r) => r.url === "/api/groups")).toBe(true));
    await act(async () => {});
    expect(screen.queryByRole("columnheader", { name: us.colGroup })).toBeNull();
    expect(screen.queryByLabelText(us.colGroup)).toBeNull();
    expect(screen.queryByRole("heading", { name: us.groupsTitle })).toBeNull();
    expect(screen.queryByRole("button", { name: us.addGroup })).toBeNull();
    expect(screen.queryByRole("button", { name: us.groupActions("Default") })).toBeNull();
    expect(screen.queryByRole("menuitem", { name: us.renameGroup })).toBeNull();
    expect(screen.queryByRole("menuitem", { name: us.removeGroup })).toBeNull();
    expect(screen.getByRole("region", { name: encryptionTextFor("en").title })).toBeTruthy();
    fireEvent.click(screen.getByRole("button", { name: t.userActions("bob") }));
    expect(screen.queryByRole("menuitem", { name: us.changeGroup })).toBeNull();
    fireEvent.keyDown(screen.getByRole("menu"), { key: "Escape" });
    fireEvent.click(screen.getByRole("button", { name: t.addUser }));
    const modal = within(dialog());
    expect(modal.queryByLabelText(us.colGroup)).toBeNull();
    fireEvent.change(modal.getByLabelText(t.userName), { target: { value: "erin" } });
    fireEvent.click(modal.getByRole("button", { name: t.addUser }));
    await waitFor(() => expect(changes()).toEqual([{ method: "POST", url: "/api/users", body: { name: "erin", admin: false } }]));
    await showUserAgain("bob");
    expect(screen.queryByText(us.colGroup)).toBeNull();
  });

  it("shows each user's group in a column and filters the table by group with two or more", async () => {
    groups = [defaultGroup, b];
    await show();
    await screen.findByRole("columnheader", { name: us.colGroup });
    expect(within(row("carol")).getByText("Meier")).toBeTruthy();
    expect(within(row("bob")).getByText("Default")).toBeTruthy();
    // The phone line under the name has the group too.
    expect(row("carol").querySelector(".users-table__more")?.textContent).toMatch(/^user · Meier · /);
    const filter = screen.getByLabelText(us.colGroup) as HTMLSelectElement;
    expect([...filter.options].map((o) => o.text)).toEqual([us.allGroups, "Default", "Meier"]);
    fireEvent.change(filter, { target: { value: "2" } });
    expect(screen.queryByText("bob", { selector: ".users-table__name" })).toBeNull();
    expect(row("carol")).toBeTruthy();
    expect(row("dave")).toBeTruthy();
    fireEvent.change(filter, { target: { value: "" } });
    expect(row("bob")).toBeTruthy();
  });

  it("requires a group in the Add user form with two or more, and sends the chosen one", async () => {
    groups = [defaultGroup, b];
    await show();
    await screen.findByRole("columnheader", { name: us.colGroup });
    fireEvent.click(screen.getByRole("button", { name: t.addUser }));
    const modal = within(dialog());
    fireEvent.change(modal.getByLabelText(t.userName), { target: { value: "erin" } });
    const group = modal.getByLabelText(us.colGroup) as HTMLSelectElement;
    expect(group.value).toBe("");
    fireEvent.click(modal.getByRole("button", { name: t.addUser }));
    expect(modal.getByText(us.groupRequired)).toBeTruthy();
    expect(document.activeElement).toBe(group);
    expect(changes()).toEqual([]);
    fireEvent.change(group, { target: { value: "2" } });
    fireEvent.click(modal.getByRole("button", { name: t.addUser }));
    await waitFor(() => expect(changes()).toEqual([{ method: "POST", url: "/api/users", body: { name: "erin", admin: false, group: 2 } }]));
  });

  it("preselects the filtered group in the Add user form", async () => {
    groups = [defaultGroup, b];
    await show();
    fireEvent.change(await screen.findByLabelText(us.colGroup), { target: { value: "2" } });
    fireEvent.click(screen.getByRole("button", { name: t.addUser }));
    expect((within(dialog()).getByLabelText(us.colGroup) as HTMLSelectElement).value).toBe("2");
  });

  it("changes a user's group after a confirmation that says which shares end, and says how many did", async () => {
    groups = [defaultGroup, b, empty];
    await show();
    await screen.findByRole("columnheader", { name: us.colGroup });
    pick("bob", us.changeGroup);
    const modal = within(dialog());
    expect(modal.getByText(us.changeGroupTitle("bob"))).toBeTruthy();
    expect(modal.getByText(us.changeGroupText("bob", "Default"))).toBeTruthy();
    const to = modal.getByLabelText(us.newGroup) as HTMLSelectElement;
    // The user's own group is not a choice.
    expect([...to.options].map((o) => o.text)).toEqual([us.chooseGroup, "Meier", "Empty"]);
    fireEvent.click(modal.getByRole("button", { name: us.changeGroup }));
    expect(modal.getByText(us.groupRequired)).toBeTruthy();
    expect(changes()).toEqual([]);
    fireEvent.change(to, { target: { value: "2" } });
    fireEvent.click(modal.getByRole("button", { name: us.changeGroup }));
    await waitFor(() => expect(changes()).toEqual([{ method: "PATCH", url: "/api/users/bob", body: { group: 2 } }]));
    expect(await screen.findByText(us.groupChanged("bob", "Meier", 1))).toBeTruthy();
    expect(us.groupChanged("bob", "Meier", 1)).toBe("bob is now in Meier. 1 share ended.");
    expect(us.groupChanged("bob", "Meier", 0)).toBe("bob is now in Meier. No shares ended.");
    expect(us.groupChanged("bob", "Meier", 3)).toBe("bob is now in Meier. 3 shares ended.");
  });

  // pklnx/archivum#234: Carbon's Select links its error itself; the error is
  // committed before the focus moves. Counter-proof: setTried without
  // flushSync in the dialog's submit: the recorded text lacks the error.
  it("Change group without a group: the group field is described by its error when the focus lands on it", async () => {
    groups = [defaultGroup, b, empty];
    await show();
    await screen.findByRole("columnheader", { name: us.colGroup });
    pick("bob", us.changeGroup);
    const modal = within(dialog());
    const primary = modal.getByRole("button", { name: us.changeGroup });
    primary.focus();
    const atFocus = recordDescriptionAtFocus();
    fireEvent.click(primary);
    const to = modal.getByLabelText(us.newGroup);
    expect(document.activeElement).toBe(to);
    expect(atFocus.get(to)).toContain(us.groupRequired);
  });

  it("preselects the only other group in the Change group dialog", async () => {
    groups = [defaultGroup, b];
    await show();
    await screen.findByRole("columnheader", { name: us.colGroup });
    pick("carol", us.changeGroup);
    expect(within(dialog()).getByText(us.changeGroupText("carol", "Meier"))).toBeTruthy();
    expect((within(dialog()).getByLabelText(us.newGroup) as HTMLSelectElement).value).toBe("1");
    fireEvent.click(within(dialog()).getByRole("button", { name: us.changeGroup }));
    await waitFor(() => expect(changes()).toEqual([{ method: "PATCH", url: "/api/users/carol", body: { group: 1 } }]));
  });

  /**
   * The store side of a group move (#35): PATCH answers 409 with code
   * (null: the move succeeds); GET /api/status lists open (separations of
   * every user's accounts); POST separate-storage answers the accounts.
   */
  function storageServer(code: { value: string | null }, open: { value: Separation[] }) {
    const fetch = vi.mocked(globalThis.fetch).getMockImplementation()!;
    vi.mocked(globalThis.fetch).mockImplementation(async (url, init) => {
      const method = init?.method ?? "GET";
      const json = (v: unknown, status = 200) => new Response(JSON.stringify(v), { status, headers: { "Content-Type": "application/json" } });
      if (method === "GET" && url === "/api/status") {
        requests.push({ method, url: String(url), body: undefined });
        return json({ uniqueMessages: 0, accounts: [], separations: open.value });
      }
      if (method === "PATCH" && code.value) {
        requests.push({ method, url: String(url), body: JSON.parse(String(init!.body)) });
        return json({ error: "refused", code: code.value }, 409);
      }
      if (method === "POST" && url === "/api/users/bob/separate-storage") {
        requests.push({ method, url: String(url), body: undefined });
        return json({ separated: ["bob-mail"] });
      }
      return fetch(url, init);
    });
  }
  // Counter-proofs of the three tests below: without the Separate storage
  // block, without the owner filter of separations(), without the 3-second
  // reading, without ending it when no separation is open, without
  // primaryButtonDisabled while one runs, with the split's 409 treated as
  // separate_storage, or with another failure kept in the dialog, a test fails.
  const separation = (account: string, owner: string | null, examined: number, moves: number, copies: number): Separation => ({
    account, owner, group: "Default", startedAt: "2026-12-04T10:00:00Z", examined, moves, copies, skipped: 0,
  });

  it("offers Separate storage when the user's accounts share their group's store, shows its progress, then changes the group (#35)", async () => {
    vi.useFakeTimers({ toFake: ["setInterval", "clearInterval"] });
    // Records the intervals set from here on, on the fake clock.
    const intervals = vi.spyOn(globalThis, "setInterval");
    try {
      groups = [defaultGroup, b];
      const code = { value: "separate_storage" as string | null };
      // Another user's separation is not bob's.
      const open = { value: [separation("dave-mail", "dave", 50, 50, 0)] };
      storageServer(code, open);
      await show();
      await screen.findByRole("columnheader", { name: us.colGroup });
      pick("bob", us.changeGroup);
      const modal = within(dialog());
      await waitFor(() => expect(requests.some((r) => r.url === "/api/status")).toBe(true));
      expect(modal.queryByRole("status")).toBeNull();
      expect(modal.queryByRole("button", { name: us.separateStorage })).toBeNull();
      fireEvent.click(modal.getByRole("button", { name: us.changeGroup }));
      expect(await modal.findByText(us.separateTitle)).toBeTruthy();
      expect(modal.getByText(us.separateText("bob"))).toBeTruthy();
      // The dialog's one primary button stays Change group.
      const separate = modal.getByRole("button", { name: us.separateStorage });
      expect(separate.className).toMatch(/cds--btn--tertiary/);
      expect(document.querySelectorAll(".cds--modal .cds--btn--primary:not(.cds--modal-close)")).toHaveLength(1);

      open.value = [...open.value, separation("bob-mail", "bob", 10, 3, 1)];
      intervals.mockClear();
      fireEvent.click(separate);
      expect((await modal.findByText(us.separating, { selector: "p" })).getAttribute("role")).toBe("status");
      expect(modal.getByText(us.separationProgress("10", "4"))).toBeTruthy();
      expect(modal.queryByText(us.separateTitle)).toBeNull();
      expect(modal.getByRole("button", { name: us.changeGroup })).toHaveProperty("disabled", true);
      expect(changes()).toEqual([
        { method: "PATCH", url: "/api/users/bob", body: { group: 2 } },
        { method: "POST", url: "/api/users/bob/separate-storage", body: undefined },
      ]);

      // The progress is read again every 3 seconds. Its interval is set in
      // an effect after the progress shows, on a slow runner in a later task
      // (pklnx/archivum#88): wait for it before the clock moves.
      await vi.waitFor(() => expect(intervals.mock.calls.some(([, ms]) => ms === 3000)).toBe(true));
      open.value = [open.value[0]!, separation("bob-mail", "bob", 1200, 900, 300)];
      await act(async () => {
        vi.advanceTimersByTime(3000);
      });
      expect(await modal.findByText(us.separationProgress("1,200", "1,200"))).toBeTruthy();

      // Finished: no open separation of bob's accounts any more.
      open.value = [open.value[0]!];
      code.value = null;
      await act(async () => {
        vi.advanceTimersByTime(3000);
      });
      expect(await modal.findByText(us.separatedTitle)).toBeTruthy();
      expect(modal.getByText(us.separatedText)).toBeTruthy();
      expect(modal.queryByText(us.separating)).toBeNull();
      const polls = requests.filter((r) => r.url === "/api/status").length;
      await act(async () => {
        vi.advanceTimersByTime(9000);
      });
      expect(requests.filter((r) => r.url === "/api/status")).toHaveLength(polls);

      fireEvent.click(modal.getByRole("button", { name: us.changeGroup }));
      expect(await screen.findByText(us.groupChanged("bob", "Meier", 1))).toBeTruthy();
      expect(screen.queryByRole("dialog")).toBeNull();
    } finally {
      intervals.mockRestore();
      vi.useRealTimers();
    }
  });

  it("shows a separation that runs already at once, and says when the storage split has not finished (#35)", async () => {
    groups = [defaultGroup, b];
    const code = { value: "storage_split_pending" as string | null };
    const open = { value: [separation("bob-mail", "bob", 7, 2, 0), separation("bob-work", "bob", 3, 1, 1)] };
    storageServer(code, open);
    await show();
    await screen.findByRole("columnheader", { name: us.colGroup });
    pick("bob", us.changeGroup);
    const modal = within(dialog());
    // Both of bob's accounts count.
    expect(await modal.findByText(us.separationProgress("10", "4"))).toBeTruthy();
    expect(modal.getByRole("button", { name: us.changeGroup })).toHaveProperty("disabled", true);
    fireEvent.click(modal.getByRole("button", { name: t.cancel }));

    open.value = [];
    pick("bob", us.changeGroup);
    await waitFor(() => expect(requests.filter((r) => r.url === "/api/status")).toHaveLength(2));
    fireEvent.click(within(dialog()).getByRole("button", { name: us.changeGroup }));
    expect(await within(dialog()).findByText(us.splitPendingTitle)).toBeTruthy();
    expect(within(dialog()).getByText(us.splitPendingText("bob"))).toBeTruthy();
    // No separation helps here.
    expect(within(dialog()).queryByRole("button", { name: us.separateStorage })).toBeNull();
    expect(changes().filter((r) => r.method === "POST")).toEqual([]);
  });

  it("closes the Change group dialog on another failure and shows it on the page (#35)", async () => {
    groups = [defaultGroup, b];
    const fetch = vi.mocked(globalThis.fetch).getMockImplementation()!;
    vi.mocked(globalThis.fetch).mockImplementation(async (url, init) => {
      if (init?.method === "PATCH") return new Response(JSON.stringify({ error: "boom" }), { status: 500, headers: { "Content-Type": "application/json" } });
      return fetch(url, init);
    });
    await show();
    await screen.findByRole("columnheader", { name: us.colGroup });
    pick("bob", us.changeGroup);
    fireEvent.click(within(dialog()).getByRole("button", { name: us.changeGroup }));
    expect(await screen.findByText(t.failed("boom"))).toBeTruthy();
    expect(screen.queryByRole("dialog")).toBeNull();
  });

  // pklnx/archivum#234; counter-proof: setTried without flushSync in the
  // group dialog's submit: the recorded text lacks the error.
  it("Add group without a name: the name field is described by its error when the focus lands on it", async () => {
    groups = [defaultGroup, b, empty];
    await show();
    fireEvent.click(await screen.findByRole("button", { name: us.addGroup }));
    const modal = within(dialog());
    const primary = modal.getByRole("button", { name: us.addGroup });
    primary.focus();
    const atFocus = recordDescriptionAtFocus();
    fireEvent.click(primary);
    const name = modal.getByLabelText(us.groupName);
    expect(document.activeElement).toBe(name);
    expect(atFocus.get(name)).toContain(us.groupNameRequired);
  });

  it("lists the groups with their counts; Add, Rename, and Remove only for a group without users", async () => {
    groups = [defaultGroup, b, empty];
    await show();
    const table = await screen.findByRole("table", { name: us.groupsTitle });
    expect(screen.getByRole("region", { name: us.groupsTitle })).toBeTruthy();
    const meier = within(table).getByText("Meier").closest("tr")!;
    expect([...meier.querySelectorAll("td")].slice(0, 2).map((c) => c.textContent)).toEqual(["2", "3"]);
    // At most one primary button: Add group is not.
    expect(screen.getByRole("button", { name: us.addGroup }).className).not.toMatch(/cds--btn--primary/);

    fireEvent.click(screen.getByRole("button", { name: us.addGroup }));
    let modal = within(dialog());
    fireEvent.click(modal.getByRole("button", { name: us.addGroup }));
    expect(modal.getByText(us.groupNameRequired)).toBeTruthy();
    fireEvent.change(modal.getByLabelText(us.groupName), { target: { value: "  Lindqvist " } });
    fireEvent.click(modal.getByRole("button", { name: us.addGroup }));
    await waitFor(() => expect(changes()).toEqual([{ method: "POST", url: "/api/groups", body: { name: "Lindqvist", deduplicate: false } }]));
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());

    fireEvent.click(groupsTable().getByRole("button", { name: us.groupActions("Meier") }));
    fireEvent.click(screen.getByRole("menuitem", { name: us.renameGroup }));
    modal = within(dialog());
    expect(modal.getByText(us.renameGroupTitle("Meier"))).toBeTruthy();
    expect((modal.getByLabelText(us.groupName) as HTMLInputElement).value).toBe("Meier");
    fireEvent.change(modal.getByLabelText(us.groupName), { target: { value: "Meier & Co" } });
    fireEvent.click(modal.getByRole("button", { name: us.renameGroup }));
    await waitFor(() => expect(changes()[1]).toEqual({ method: "PATCH", url: "/api/groups/2", body: { name: "Meier & Co" } }));
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());

    // A group with users cannot be removed.
    fireEvent.click(groupsTable().getByRole("button", { name: us.groupActions("Meier") }));
    expect(screen.getByRole("menuitem", { name: us.removeGroup }).getAttribute("aria-disabled")).toBe("true");
    fireEvent.keyDown(screen.getByRole("menu"), { key: "Escape" });

    fireEvent.click(groupsTable().getByRole("button", { name: us.groupActions("Empty") }));
    const remove = screen.getByRole("menuitem", { name: us.removeGroup });
    expect(remove.getAttribute("aria-disabled")).not.toBe("true");
    fireEvent.click(remove);
    expect(within(dialog()).getByText(us.removeGroupTitle("Empty"))).toBeTruthy();
    expect(changes()).toHaveLength(2);
    fireEvent.click(within(dialog()).getByRole("button", { name: us.removeGroup }));
    await waitFor(() => expect(changes()[2]).toEqual({ method: "DELETE", url: "/api/groups/3", body: undefined }));
  });

  it("shows the server's refusal of a taken group name in the dialog", async () => {
    groups = [defaultGroup, b];
    await show();
    await screen.findByRole("table", { name: us.groupsTitle });
    const fetch = vi.mocked(globalThis.fetch).getMockImplementation()!;
    vi.mocked(globalThis.fetch).mockImplementation(async (url, init) => {
      if (init?.method === "POST" && url === "/api/groups") {
        return new Response(JSON.stringify({ error: 'a group named "meier" already exists' }), { status: 409 });
      }
      return fetch(url, init);
    });
    fireEvent.click(screen.getByRole("button", { name: us.addGroup }));
    const modal = within(dialog());
    fireEvent.change(modal.getByLabelText(us.groupName), { target: { value: "meier" } });
    fireEvent.click(modal.getByRole("button", { name: us.addGroup }));
    expect((await modal.findByText(t.failed('a group named "meier" already exists'))).getAttribute("role")).toBe("alert");
    // The dialog stays open, with the name, for another try.
    expect((modal.getByLabelText(us.groupName) as HTMLInputElement).value).toBe("meier");
  });

  // Counter-proofs: start the checkbox checked (useState(true)), and the
  // first group is sent with deduplicate: true; show it for a rename too
  // (drop "!group &&"), and the rename dialog has it.
  it("offers deduplication only when adding a group, off by default, and sends it (#35)", async () => {
    groups = [defaultGroup, b];
    await show();
    await screen.findByRole("table", { name: us.groupsTitle });
    const add = async (name: string, deduplicate: boolean) => {
      fireEvent.click(screen.getByRole("button", { name: us.addGroup }));
      const modal = within(dialog());
      const box = modal.getByRole("checkbox", { name: us.deduplicateLabel }) as HTMLInputElement;
      expect(box.checked).toBe(false);
      expect(modal.getByText(us.deduplicateFixed)).toBeTruthy();
      fireEvent.change(modal.getByLabelText(us.groupName), { target: { value: name } });
      if (deduplicate) fireEvent.click(box);
      expect(box.checked).toBe(deduplicate);
      fireEvent.click(modal.getByRole("button", { name: us.addGroup }));
      await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    };
    await add("Lindqvist", false);
    await add("Svensson", true);
    expect(changes()).toEqual([
      { method: "POST", url: "/api/groups", body: { name: "Lindqvist", deduplicate: false } },
      { method: "POST", url: "/api/groups", body: { name: "Svensson", deduplicate: true } },
    ]);

    // A rename keeps the setting: no checkbox, no deduplicate in the request.
    fireEvent.click(groupsTable().getByRole("button", { name: us.groupActions("Meier") }));
    fireEvent.click(screen.getByRole("menuitem", { name: us.renameGroup }));
    const modal = within(dialog());
    expect(modal.queryByRole("checkbox", { name: us.deduplicateLabel })).toBeNull();
    fireEvent.change(modal.getByLabelText(us.groupName), { target: { value: "Meier & Co" } });
    fireEvent.click(modal.getByRole("button", { name: us.renameGroup }));
    await waitFor(() => expect(changes()[2]).toEqual({ method: "PATCH", url: "/api/groups/2", body: { name: "Meier & Co" } }));
  });

  // Counter-proofs: show the cell by the flag alone (g.deduplicate ? On :
  // Off), and the waiting Default shows Off; show the waiting help without
  // the check for a waiting group, and the second table has it.
  it("shows each group's deduplication, and the waiting help only with a waiting group (#35)", async () => {
    groups = [
      { ...defaultGroup, deduplicate: null, waiting: true },
      { ...b, deduplicate: true, deduplicateFixed: true },
      empty,
    ];
    await show();
    const table = await screen.findByRole("table", { name: us.groupsTitle });
    expect(within(table).getByRole("columnheader", { name: us.colDeduplicate })).toBeTruthy();
    const cell = (name: string) => within(within(table).getByRole("rowheader", { name }).closest("tr")!);
    expect(cell("Default").getByText(us.deduplicateWaiting)).toBeTruthy();
    expect(cell("Meier").getByText(us.deduplicateOn)).toBeTruthy();
    expect(cell("Empty").getByText(us.deduplicateOff)).toBeTruthy();
    const help = within(screen.getByRole("region", { name: us.groupsTitle })).getByText(us.deduplicateHelp, { exact: false });
    expect(help.textContent).toContain(us.waitingHelp);
    cleanup();

    groups = [defaultGroup, b, empty];
    await show();
    const again = await screen.findByRole("table", { name: us.groupsTitle });
    expect(within(again).queryByText(us.deduplicateWaiting)).toBeNull();
    const plain = within(screen.getByRole("region", { name: us.groupsTitle })).getByText(us.deduplicateHelp, { exact: false });
    expect(plain.textContent).not.toContain(us.waitingHelp);
  });

  it("shows the group on a user's page with two or more", async () => {
    groups = [defaultGroup, b];
    await showUser("carol");
    const tile = (await screen.findByText(us.colGroup)).closest(".app-summary__tile")!;
    expect(tile.textContent).toContain("Meier");
  });
});

describe("German", () => {
  const english = [/\bClose\b/, /Copy to clipboard/, /Copied/, /\bOptions\b/, /\bLoading\b/, /Focus sentinel/, /\bdanger\b/, /\bexpand\b/i,
    /\bcollapse\b/i, /Expand current row/, /Increment/, /Decrement/];

  function readable(): string {
    const attrs = ["aria-label", "title", "placeholder", "alt", "aria-valuetext", "aria-description"];
    const values = [...document.body.querySelectorAll("*")].flatMap((el) => attrs.map((a) => el.getAttribute(a) ?? ""));
    return [document.body.textContent ?? "", ...values].join("\n");
  }

  function noEnglish() {
    const text = readable();
    for (const e of english) expect(text, String(e)).not.toMatch(e);
  }

  it("shows the table, the menu and the Modals in German", async () => {
    applySettings({ language: "de", locale: "de" });
    try {
      const de = messagesFor("de");
      render(<UsersPage />);
      await screen.findByText("bob");
      expect(screen.getByRole("heading", { level: 1, name: de.usersTitle })).toBeTruthy();
      expect(screen.getByRole("columnheader", { name: de.colSignIn })).toBeTruthy();
      fireEvent.click(screen.getByRole("button", { name: de.userActions("bob") }));
      expect(screen.getByRole("menuitem", { name: de.twoFactorReset })).toBeTruthy();
      noEnglish();
      fireEvent.click(screen.getByRole("menuitem", { name: de.resetPassword }));
      expect(screen.getByRole("button", { name: de.carbon.closeModal })).toBeTruthy();
      noEnglish();
      fireEvent.click(within(dialog()).getByRole("button", { name: de.confirmReset }));
      await screen.findByText("Bob-Generated-2");
      expect(screen.getByRole("button", { name: de.carbon.copy })).toBeTruthy();
      noEnglish();
      fireEvent.click(screen.getByRole("button", { name: de.addUser }));
      noEnglish();
      await act(async () => {});
    } finally {
      applySettings({ language: "en", locale: "en" });
    }
  });

  it("shows each group's storage quota (#397, part 4)", async () => {
    groups = [defaultGroup, { id: 2, name: "Meier", users: 0, accounts: 0, createdAt: "2026-10-02T00:00:00Z", quotaBytes: 40 * 1024 ** 3, bytes: 0, state: "ok", deduplicate: false, waiting: false, deduplicateFixed: false }];
    render(<UsersPage />);
    const table = await screen.findByRole("table", { name: usersTextFor("en").groupsTitle });
    expect(within(table).getByRole("columnheader", { name: "Storage quota" })).toBeTruthy();
    const meier = within(table).getByRole("rowheader", { name: "Meier" }).closest("tr")!;
    expect(within(meier).getByText("40 GiB")).toBeTruthy();
    const def = within(table).getByRole("rowheader", { name: "Default" }).closest("tr")!;
    expect(within(def).getByText("None")).toBeTruthy();
  });

  // Counter-proof: without statusIconDescription the warning's icon reads "warning icon".
  it("shows Separate storage and its progress in German (#35)", async () => {
    groups = [defaultGroup, { id: 2, name: "Meier", users: 0, accounts: 0, createdAt: "2026-10-02T00:00:00Z", quotaBytes: null, bytes: 0, state: "ok", deduplicate: false, waiting: false, deduplicateFixed: false }];
    let open: Separation[] = [];
    const fetch = vi.mocked(globalThis.fetch).getMockImplementation()!;
    vi.mocked(globalThis.fetch).mockImplementation(async (url, init) => {
      const json = (v: unknown, status = 200) => new Response(JSON.stringify(v), { status, headers: { "Content-Type": "application/json" } });
      if (url === "/api/status") return json({ separations: open });
      if (init?.method === "PATCH") return json({ error: "refused", code: "separate_storage" }, 409);
      if (init?.method === "POST" && String(url).endsWith("/separate-storage")) return json({ separated: ["bob-mail"] });
      return fetch(url, init);
    });
    applySettings({ language: "de", locale: "de" });
    try {
      const de = messagesFor("de");
      const ude = usersTextFor("de");
      render(<UsersPage />);
      await screen.findByRole("table", { name: ude.groupsTitle });
      fireEvent.click(screen.getByRole("button", { name: de.userActions("bob") }));
      fireEvent.click(screen.getByRole("menuitem", { name: ude.changeGroup }));
      fireEvent.change(within(dialog()).getByLabelText(ude.newGroup), { target: { value: "2" } });
      fireEvent.click(within(dialog()).getByRole("button", { name: ude.changeGroup }));
      expect(await within(dialog()).findByText("Zuerst den Speicher trennen")).toBeTruthy();
      noEnglish();
      expect(readable()).not.toMatch(/warning icon/i);
      open = [{ account: "bob-mail", owner: "bob", group: "Default", startedAt: "2026-12-04T10:00:00Z", examined: 1200, moves: 3, copies: 1, skipped: 0 }];
      fireEvent.click(within(dialog()).getByRole("button", { name: "Speicher trennen" }));
      expect(await within(dialog()).findByText("1.200 Nachrichten geprüft, 4 verschoben oder kopiert.")).toBeTruthy();
      expect(within(dialog()).getByText("Speicher wird getrennt…", { selector: "p" })).toBeTruthy();
      noEnglish();
      expect(ude.splitPendingTitle).toBe("Die Speicheraufteilung ist nicht fertig");
    } finally {
      applySettings({ language: "en", locale: "en" });
    }
  });

  it("shows the groups in German (#470)", async () => {
    groups = [defaultGroup, { id: 2, name: "Meier", users: 0, accounts: 0, createdAt: "2026-10-02T00:00:00Z", quotaBytes: null, bytes: 0, state: "ok", deduplicate: false, waiting: false, deduplicateFixed: false }];
    applySettings({ language: "de", locale: "de" });
    try {
      const de = messagesFor("de");
      const ude = usersTextFor("de");
      render(<UsersPage />);
      await screen.findByRole("table", { name: ude.groupsTitle });
      expect(screen.getByRole("columnheader", { name: ude.colGroup })).toBeTruthy();
      expect(screen.getByRole("columnheader", { name: ude.colQuota })).toBeTruthy();
      expect(screen.getAllByText(ude.noQuota)).toHaveLength(2);
      expect(screen.getByRole("button", { name: ude.addGroup })).toBeTruthy();
      noEnglish();
      fireEvent.click(screen.getByRole("button", { name: de.userActions("bob") }));
      fireEvent.click(screen.getByRole("menuitem", { name: ude.changeGroup }));
      expect(within(dialog()).getByText("Freigaben, Prüferzugänge und Zugriffe über Adressen zwischen bob und Benutzern von Default enden. Die Konten von bob ziehen mit um.")).toBeTruthy();
      noEnglish();
      expect(document.body.textContent).not.toMatch(/Change group|Groups|Add group|Shares (between|and)/);
      expect(ude.groupChanged("bob", "Meier", 2)).toBe("bob ist jetzt in Meier. 2 Freigaben endeten.");
    } finally {
      applySettings({ language: "en", locale: "en" });
    }
  });

  it("shows a user's page in German", async () => {
    applySettings({ language: "de", locale: "de" });
    try {
      const de = messagesFor("de");
      const sde = settingsTextFor("de");
      await showUser("bob");
      expect(screen.getByRole("navigation", { name: de.carbon.breadcrumb })).toBeTruthy();
      expect(screen.getByText(sde.created)).toBeTruthy();
      expect(screen.getByRole("region", { name: de.apiKeys })).toBeTruthy();
      fireEvent.click(screen.getByRole("button", { name: de.userActions("bob") }));
      expect(screen.getByRole("menuitem", { name: de.removeUser })).toBeTruthy();
      noEnglish();
      fireEvent.keyDown(screen.getByRole("menu"), { key: "Escape" });
      cleanup();
      await showUser("alice");
      expect(screen.getByRole("link", { name: sde.openProfile })).toBeTruthy();
      noEnglish();
      expect(document.body.textContent).not.toMatch(/Created|Open your profile/);
    } finally {
      applySettings({ language: "en", locale: "en" });
    }
  });
});

describe("auditor logins (#393 part 3)", () => {
  const us = usersTextFor("en");
  const b: CustomerGroup = { id: 2, name: "Meier", users: 1, accounts: 0, createdAt: "2026-10-02T00:00:00Z", quotaBytes: null, bytes: 0, state: "ok", deduplicate: false, waiting: false, deduplicateFixed: false };
  const auditor = user("stb-meyer", { auditor: true, accounts: 0, twoFactorEnabled: true });
  beforeEach(() => {
    users.push(auditor);
    const fetch = vi.mocked(globalThis.fetch).getMockImplementation()!;
    vi.mocked(globalThis.fetch).mockImplementation(async (url, init) => {
      if (init?.method === "DELETE" && url === "/api/users/stb-meyer") {
        requests.push({ method: "DELETE", url: String(url), body: undefined });
        const ended = [{ id: 4, label: "Betriebsprüfung 2023", owner: "pat", auditor: "stb-meyer" }];
        return new Response(JSON.stringify({ grantsRevoked: ended }), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      if (init?.method === "PATCH" && url === "/api/users/stb-meyer") {
        requests.push({ method: "PATCH", url: String(url), body: JSON.parse(String(init.body)) });
        return new Response(JSON.stringify({ sharesEnded: 0, grantsRevoked: 2 }), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      return fetch(url, init);
    });
  });
  afterEach(() => {
    users.splice(users.indexOf(auditor), 1);
  });

  it("creates an auditor with the role choice, in the chosen group with two or more", async () => {
    groups = [defaultGroup, b];
    await show();
    await screen.findByRole("columnheader", { name: us.colGroup });
    fireEvent.click(screen.getByRole("button", { name: t.addUser }));
    const modal = within(dialog());
    expect((modal.getByLabelText(us.roleMember) as HTMLInputElement).checked).toBe(true);
    expect(modal.queryByText(us.auditorHelp)).toBeNull();
    fireEvent.change(modal.getByLabelText(t.userName), { target: { value: "stb-schmidt" } });
    fireEvent.click(modal.getByLabelText(us.roleAuditor));
    // What an auditor is, said where the role is chosen.
    expect(modal.getByText(us.auditorHelp)).toBeTruthy();
    fireEvent.click(modal.getByRole("button", { name: t.addUser }));
    expect(modal.getByText(us.groupRequired)).toBeTruthy();
    expect(changes()).toEqual([]);
    fireEvent.change(modal.getByLabelText(us.colGroup), { target: { value: "2" } });
    fireEvent.click(modal.getByRole("button", { name: t.addUser }));
    await waitFor(() =>
      expect(changes()).toEqual([{ method: "POST", url: "/api/users", body: { name: "stb-schmidt", admin: false, auditor: true, group: 2 } }]),
    );
  });

  it("creates an auditor in the only group with one group", async () => {
    await show();
    fireEvent.click(screen.getByRole("button", { name: t.addUser }));
    const modal = within(dialog());
    fireEvent.change(modal.getByLabelText(t.userName), { target: { value: "stb-schmidt" } });
    fireEvent.click(modal.getByLabelText(us.roleAuditor));
    fireEvent.click(modal.getByRole("button", { name: t.addUser }));
    await waitFor(() => expect(changes()).toEqual([{ method: "POST", url: "/api/users", body: { name: "stb-schmidt", admin: false, auditor: true } }]));
  });

  it("shows the auditor role and offers no Make admin for it", async () => {
    await show();
    expect(within(row("stb-meyer")).getByText(us.roleAuditorTag)).toBeTruthy();
    fireEvent.click(screen.getByRole("button", { name: t.userActions("stb-meyer") }));
    expect(screen.getAllByRole("menuitem").map((i) => i.textContent)).toEqual([t.resetPassword, t.lock, t.twoFactorReset, t.removeUser]);
  });

  it("says that auditor grants end with a group move, and how many did", async () => {
    groups = [defaultGroup, b];
    await show();
    await screen.findByRole("columnheader", { name: us.colGroup });
    pick("bob", us.changeGroup);
    expect(within(dialog()).getByText("Shares, auditor grants and access by address between bob and users of Default end. The accounts bob owns move along.")).toBeTruthy();
    fireEvent.click(within(dialog()).getByRole("button", { name: t.cancel }));
    pick("stb-meyer", us.changeGroup);
    // An auditor owns no accounts.
    expect(within(dialog()).getByText("Shares, auditor grants and access by address between stb-meyer and users of Default end.")).toBeTruthy();
    fireEvent.click(within(dialog()).getByRole("button", { name: us.changeGroup }));
    expect(await screen.findByText("stb-meyer is now in Meier. No shares ended. 2 auditor grants ended.")).toBeTruthy();
  });

  it("names what a removal of an auditor ends, before and after", async () => {
    await show();
    pick("stb-meyer", t.removeUser);
    expect(within(dialog()).getByText(`${us.removeAuditorText("stb-meyer")} ${t.removeUserText}`)).toBeTruthy();
    fireEvent.click(within(dialog()).getByRole("button", { name: t.removeUser }));
    expect(await screen.findByText("stb-meyer is removed. Auditor grants ended: “Betriebsprüfung 2023” (pat).")).toBeTruthy();
    // Another user's removal says nothing of grants.
    pick("bob", t.removeUser);
    expect(within(dialog()).getByText(t.removeUserText)).toBeTruthy();
  });
});

describe("an admin switches on encryption for another user's accounts (pklnx/archivum#118)", () => {
  const e = encryptionTextFor("en");
  const answer = (v: unknown, status = 200) => new Response(JSON.stringify(v), { status, headers: { "Content-Type": "application/json" } });
  const bobs: UserAccount[] = [
    { name: "dis", removed: false, encryption: "disabling", ownStore: true },
    { name: "old", removed: true, encryption: "off", ownStore: true },
    { name: "team", removed: false, encryption: "off", ownStore: false },
    { name: "work", removed: false, encryption: "on", ownStore: true },
  ];

  /**
   * Answers GET /api/users/{name}/accounts from lists (an empty list for
   * others), after wait when given (hold: after the nth, 1-based, load of a user), and PUT …/encryption with put; more
   * users join GET /api/users.
   */
  function serve(lists: Record<string, UserAccount[] | (() => Response)>, opts: { wait?: Promise<void>; hold?: (user: string, nth: number) => Promise<void> | undefined; put?: () => Response; more?: ManagedUser[] } = {}) {
    const seen: Record<string, number> = {};
    const fetch = vi.mocked(globalThis.fetch).getMockImplementation()!;
    vi.mocked(globalThis.fetch).mockImplementation(async (url, init) => {
      const method = init?.method ?? "GET";
      const m = /^\/api\/users\/([^/]+)\/accounts$/.exec(String(url));
      if (method === "GET" && m) {
        requests.push({ method, url: String(url), body: undefined });
        if (opts.wait) await opts.wait;
        const who = decodeURIComponent(m[1]!);
        seen[who] = (seen[who] ?? 0) + 1;
        await opts.hold?.(who, seen[who]);
        const l = lists[who];
        return typeof l === "function" ? l() : answer({ accounts: l ?? [] });
      }
      if (method === "GET" && url === "/api/users" && opts.more) {
        requests.push({ method, url: String(url), body: undefined });
        return answer({ users: [...users, ...opts.more] });
      }
      if (method === "PUT" && String(url).includes("/encryption")) {
        requests.push({ method, url: String(url), body: JSON.parse(String(init!.body)) });
        return opts.put ? opts.put() : answer({ encryption: "enabling", changed: true, separation: true });
      }
      return fetch(url, init);
    });
  }
  const region = () => within(screen.getByRole("region", { name: t.colAccounts }));
  const accountRow = (name: string) => within(region().getByText(name, { exact: true, selector: ".users-table__name" }).closest("tr")!);
  const listLoads = (name: string) => requests.filter((r) => r.method === "GET" && r.url === `/api/users/${encodeURIComponent(name)}/accounts`).length;

  // Counter-proofs: (b) show the button for accounts that are on: the work
  // row fails; (c) show it for removed accounts: the old row fails; (f)
  // render a second announcing skeleton (or the list's skeleton twice): the
  // one-status check fails.
  it("lists the user's accounts after a skeleton, the only status on the page, with Switch on… where it applies", async () => {
    stubMedia(["(min-width: 42rem)"]);
    let resolve!: () => void;
    serve({ bob: bobs }, { wait: new Promise<void>((r) => (resolve = r)) });
    await showUser("bob");
    await waitFor(() => expect(listLoads("bob")).toBe(1));
    expectLoading(screen.getByRole("region", { name: t.colAccounts }));
    // No notice is on a freshly opened page: the skeleton's status is the only one.
    expect(document.querySelectorAll('[role="status"]')).toHaveLength(1);
    resolve();
    expect(await region().findByRole("table", { name: t.colAccounts })).toBeTruthy();
    expectLoaded();
    expect(region().getByText(usersTextFor("en").accountsHelp)).toBeTruthy();

    expect(accountRow("team").getByText(e.tagOff)).toBeTruthy();
    expect(accountRow("team").getByRole("button", { name: `${e.switchOn} team` })).toBeTruthy();
    expect(accountRow("work").getByText(e.tagOn)).toBeTruthy();
    expect(accountRow("work").queryByRole("button")).toBeNull();
    expect(accountRow("old").getByText(t.removed)).toBeTruthy();
    expect(accountRow("old").queryByRole("button")).toBeNull();
    expect(accountRow("dis").getByText(e.tagDisabling)).toBeTruthy();
    expect(accountRow("dis").getByRole("button", { name: `${e.switchOn} dis` })).toBeTruthy();
  });

  it("says when the user owns no account", async () => {
    serve({});
    await showUser("carol");
    expect(await region().findByText(t.noAccounts)).toBeTruthy();
  });

  // Counter-proofs: (a) call setEncryption without owner: the URL differs;
  // (d) hide the separation paragraph: it is not found; (e) leave out the
  // focus move after done: the focus check fails.
  it("switches on with ?owner=, reloads the list and moves the focus to the heading", async () => {
    serve({ bob: bobs });
    await showUser("bob");
    fireEvent.click(await region().findByRole("button", { name: `${e.switchOn} team` }));
    const modal = within(screen.getByRole("dialog", { name: e.onTitleOf("team", "bob") }));
    expect(modal.getByText(e.onSeparate)).toBeTruthy();
    requests = [];
    fireEvent.click(modal.getByRole("button", { name: e.onButton }));
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    expect(changes()).toEqual([{ method: "PUT", url: "/api/accounts/team/encryption?owner=bob", body: { on: true } }]);
    await waitFor(() => expect(listLoads("bob")).toBe(1));
    await waitFor(() => expect(document.activeElement).toBe(region().getByRole("heading", { name: t.colAccounts })));
  });

  it("shows no separation paragraph for an account with its own store", async () => {
    serve({ bob: bobs });
    await showUser("bob");
    fireEvent.click(await region().findByRole("button", { name: `${e.switchOn} dis` }));
    const modal = within(screen.getByRole("dialog", { name: e.onTitleOf("dis", "bob") }));
    expect(modal.getByText(e.onText)).toBeTruthy();
    expect(modal.queryByText(e.onSeparate)).toBeNull();
  });

  it("shows a refusal in the section's alert and closes the dialog", async () => {
    serve({ bob: bobs }, { put: () => answer({ error: "encryption at rest is off", code: "encryption_at_rest_off" }, 409) });
    await showUser("bob");
    fireEvent.click(await region().findByRole("button", { name: `${e.switchOn} team` }));
    fireEvent.click(within(screen.getByRole("dialog")).getByRole("button", { name: e.onButton }));
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    expect((await region().findByRole("alert")).textContent).toBe(e.atRestOff);
  });

  it("encodes a user name that needs it, in the list and in ?owner=", async () => {
    serve({ "a b": [{ name: "team", removed: false, encryption: "off", ownStore: true }] }, { more: [user("a b")] });
    window.history.replaceState(null, "", `/?view=users&id=${encodeURIComponent("a b")}`);
    render(<UsersPage />);
    await screen.findByRole("heading", { level: 1, name: "a b" });
    fireEvent.click(await region().findByRole("button", { name: `${e.switchOn} team` }));
    fireEvent.click(within(screen.getByRole("dialog")).getByRole("button", { name: e.onButton }));
    await waitFor(() => expect(changes()).toEqual([{ method: "PUT", url: "/api/accounts/team/encryption?owner=a%20b", body: { on: true } }]));
    expect(listLoads("a b")).toBeGreaterThan(0);
    expect(requests.some((r) => r.url === "/api/users/a%20b/accounts")).toBe(true);
  });

  it("shows a failed load in an alert", async () => {
    serve({ bob: () => answer({ error: "boom" }, 500) });
    await showUser("bob");
    expect((await region().findByRole("alert")).textContent).toBe(t.failed("boom"));
  });

  const nextTask = () => act(() => new Promise<void>((resolve) => setTimeout(resolve, 0)));
  const goTo = (name: string) =>
    act(() => {
      window.history.pushState(null, "", `/?view=users&id=${name}`);
      window.dispatchEvent(new PopStateEvent("popstate"));
    });
  const carolRows: UserAccount[] = [{ name: "carolbox", removed: false, encryption: "off", ownStore: true }];

  // Counter-proof: remove key={user.name} from <UserAccountsSection> in
  // UsersPage.tsx: bob's late reload fills carol's section (his rows are shown).
  it("a late reload for an earlier user does not replace the rows of the user shown now (pklnx/archivum#153)", async () => {
    let release!: () => void;
    const gate = new Promise<void>((r) => (release = r));
    serve({ bob: bobs, carol: carolRows }, { hold: (u, n) => (u === "bob" && n === 2 ? gate : undefined) });
    await showUser("bob");
    fireEvent.click(await region().findByRole("button", { name: `${e.switchOn} team` }));
    fireEvent.click(within(screen.getByRole("dialog")).getByRole("button", { name: e.onButton }));
    await waitFor(() => expect(listLoads("bob")).toBe(2));
    await goTo("carol");
    await screen.findByRole("heading", { level: 1, name: "carol" });
    await region().findByText("carolbox", { exact: true, selector: ".users-table__name" });
    release();
    await nextTask();
    await nextTask();
    expect(screen.getByRole("heading", { level: 1, name: "carol" })).toBeTruthy();
    expect(accountRow("carolbox")).toBeTruthy();
    for (const n of ["team", "dis", "work", "old"]) {
      expect(region().queryByText(n, { exact: true, selector: ".users-table__name" })).toBeNull();
    }
    expect(screen.queryByRole("alert")).toBeNull();
    expect(document.activeElement).not.toBe(region().getByRole("heading", { name: t.colAccounts }));
  });

  // Counter-proof: remove the key as above: the dialog survives the user
  // change, now titled for carol, and its button would switch on for carol.
  it("an open Switch on dialog does not follow the admin to another user's page (pklnx/archivum#153)", async () => {
    serve({ bob: bobs, carol: carolRows });
    await showUser("bob");
    fireEvent.click(await region().findByRole("button", { name: `${e.switchOn} team` }));
    expect(screen.getByRole("dialog", { name: e.onTitleOf("team", "bob") })).toBeTruthy();
    requests = [];
    await goTo("carol");
    await screen.findByRole("heading", { level: 1, name: "carol" });
    await region().findByText("carolbox", { exact: true, selector: ".users-table__name" });
    expect(screen.queryByRole("dialog", { name: e.onTitleOf("team", "carol") })).toBeNull();
    expect(screen.queryByRole("dialog")).toBeNull();
    expect(changes()).toEqual([]);
  });
});

// The section "Access by address" of a user's page (pklnx/archivum#128,
// part 3): read only with Remove, the status line that stays, and the
// focus after a removal.
describe("access by address on a user's page (pklnx/archivum#128)", () => {
  const ad = addressTextFor("en");
  const region = () => within(screen.getByRole("region", { name: ad.title }));
  const entryOf = (id: number, account: string, address: string, from: string, until: string | null): UserAddressAccess => ({ id, account, address, from, until, source: "manual" });

  it("says that the user has none", async () => {
    await showUser("bob");
    expect(await region().findByText(ad.adminNone)).toBeTruthy();
    expect(region().queryByText(ad.adminNote)).toBeNull();
  });

  // Counter-proofs: focus the clicked button instead of the next one, or
  // keep the removed row until the reload (no flushSync removal): the
  // focus checks fail; render the status only together with its text: the
  // check of the empty status while the DELETE is pending fails.
  it("lists the entries the user reads with owner/account, address and period, and Remove ends one with the focus on the next Remove, then the heading", async () => {
    addressAccessOf = {
      bob: [entryOf(7, "demo/journal", "jordan@example.com", "2026-01-01", null), entryOf(8, "demo/journal", "info@example.com", "2026-02-01", "2026-02-28")],
    };
    await showUser("bob");
    const table = within(await region().findByRole("table", { name: ad.title }));
    expect(region().getByText(ad.adminNote)).toBeTruthy();
    const rows = table.getAllByRole("row").slice(1);
    expect(rows[0]!.querySelector("th .address-access__lines > span:first-child")?.textContent).toBe("demo/journal");
    // The period column, from 42rem up; below, the same line under the account.
    const period = (r: HTMLElement) => within(r.querySelectorAll<HTMLElement>("td.app-wide-only")[1]!);
    expect(period(rows[0]!).getByText(ad.periodOpen(localDay("2026-01-01")))).toBeTruthy();
    expect(period(rows[1]!).getByText(ad.periodRange(localDay("2026-02-01"), localDay("2026-02-28")))).toBeTruthy();
    expect(within(rows[1]!.querySelector<HTMLElement>("th .app-narrow-only")!).getByText(ad.periodRange(localDay("2026-02-01"), localDay("2026-02-28")))).toBeTruthy();
    // No way to give access here, only the owner gives it.
    expect(region().queryByRole("button", { name: ad.add })).toBeNull();
    expect(region().queryByRole("textbox")).toBeNull();
    // No status on a freshly opened page; from the first Remove on, the
    // status line is in place before its text, so the removal is announced.
    expect(region().queryByRole("status")).toBeNull();
    let release!: () => void;
    deleteHeld = new Promise<void>((r) => (release = r));
    fireEvent.click(region().getByRole("button", { name: ad.removeLabel("bob", "jordan@example.com") }));
    expect(region().getByRole("status").textContent).toBe("");
    deleteHeld = null;
    release();
    await waitFor(() => expect(region().getByRole("status").textContent).toBe(ad.removed("bob", "jordan@example.com")));
    expect(document.activeElement).toBe(region().getByRole("button", { name: ad.removeLabel("bob", "info@example.com") }));
    fireEvent.click(region().getByRole("button", { name: ad.removeLabel("bob", "info@example.com") }));
    await waitFor(() => expect(region().getByRole("status").textContent).toBe(ad.removed("bob", "info@example.com")));
    expect(document.activeElement).toBe(region().getByRole("heading", { name: ad.title }));
    expect(await region().findByText(ad.adminNone)).toBeTruthy();
    expect(changes().filter((r) => r.url.startsWith("/api/address-access/"))).toEqual([
      { method: "DELETE", url: "/api/address-access/7", body: undefined },
      { method: "DELETE", url: "/api/address-access/8", body: undefined },
    ]);
  });

  it("speaks German", async () => {
    applySettings({ language: "de", locale: "de" });
    try {
      addressAccessOf = { bob: [entryOf(7, "demo/journal", "jordan@example.com", "2026-01-01", null)] };
      await showUser("bob");
      const r = within(screen.getByRole("region", { name: "Zugriff über Adressen" }));
      expect(await r.findByRole("button", { name: "Entfernen: jordan@example.com von bob" })).toBeTruthy();
      expect(r.getByText(addressTextFor("de").adminNote)).toBeTruthy();
    } finally {
      applySettings({ language: "en", locale: "en" });
    }
  });

  // Counter-proof: leave out the fifth argument in UsersPage's call of
  // groupChanged: the result line lacks the access sentence.
  it("says in the group change's result how many entries of access by address ended", async () => {
    groups = [defaultGroup, { ...defaultGroup, id: 2, name: "Meier" }];
    const fetch = vi.mocked(globalThis.fetch).getMockImplementation()!;
    vi.mocked(globalThis.fetch).mockImplementation(async (url, init) => {
      if (init?.method === "PATCH" && init.body && "group" in JSON.parse(String(init.body))) {
        requests.push({ method: "PATCH", url: String(url), body: JSON.parse(String(init.body)) });
        return new Response(JSON.stringify({ sharesEnded: 0, grantsRevoked: 0, addressAccessEnded: 2 }), { status: 200, headers: { "Content-Type": "application/json" } });
      }
      return fetch(url, init);
    });
    const us = usersTextFor("en");
    await show();
    pick("bob", us.changeGroup);
    expect(within(dialog()).getByText(us.changeGroupText("bob", "Default"))).toBeTruthy();
    fireEvent.change(within(dialog()).getByLabelText(us.newGroup), { target: { value: "2" } });
    fireEvent.click(within(dialog()).getByRole("button", { name: us.changeGroup }));
    expect(await screen.findByText("bob is now in Meier. No shares ended. Access by address ended: 2 entries.")).toBeTruthy();
  });
});
