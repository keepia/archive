// The requests of the Users page that change users and customer groups.
// Only UsersPage and StoragePage (group quotas, #397 part 4) import this
// module, so it stays out of the initial bundle (#470 part 2); api.ts keeps
// usersApi.list, which the Log and Retention pages use too.
import { getJSON, send, type ContentEncryption, type GeneratedPassword, type StorageState } from "./api";
import type { Device } from "./deviceApi";

/** A customer group (#470), with its users and their accounts (removed ones too). */
export interface CustomerGroup {
  id: number;
  name: string;
  users: number;
  accounts: number;
  createdAt: string;
  /** The storage quota in message bytes, null without one; the usage and the quota state (#397). */
  quotaBytes: number | null;
  bytes: number;
  state: StorageState;
  /**
   * The deduplication setting (#35): whether the group's accounts share one
   * copy of a message; null while the group waits for its choice (waiting).
   * deduplicateFixed: an account entered the group, so it cannot change.
   */
  deduplicate: boolean | null;
  waiting: boolean;
  deduplicateFixed: boolean;
  /**
   * Content encryption (pklnx/archivum#22): encryptionDefault makes the
   * group's new accounts start encrypted; encryptionLocked keeps the
   * owners and the operator from switching an account of the group off;
   * noOfflineCopies keeps devices from holding a copy of the group's
   * encrypted accounts (pklnx/archivum#247).
   * The server always sends them; absent reads as off.
   */
  encryptionDefault?: boolean;
  encryptionLocked?: boolean;
  noOfflineCopies?: boolean;
}

/** A grant that ended with its auditor's removal (#393): it stays in its owner's list as history. */
export interface RevokedGrant {
  id: number;
  label: string;
  owner: string;
  auditor: string;
}

/** An open separation of an account's storage (#35), from GET /api/status. */
export interface Separation {
  account: string;
  /** The account's owner; null without one. */
  owner: string | null;
  group: string | null;
  startedAt: string;
  examined: number;
  moves: number;
  copies: number;
  skipped: number;
}

/**
 * An account a user owns, for an admin on the user's page
 * (pklnx/archivum#118): its content encryption, and whether it has a
 * message store of its own (switching on then runs no separation).
 */
export interface UserAccount {
  name: string;
  removed: boolean;
  encryption: ContentEncryption;
  ownStore: boolean;
}

const userPath = (name: string) => `/api/users/${encodeURIComponent(name)}`;
const groupPath = (id: number) => `/api/groups/${id}`;

export const userAdminApi = {
  /**
   * group: the customer group's id; needed while several groups exist
   * (#470). auditor: an auditor login (#393), never an admin; sent only when set.
   */
  create: async (name: string, admin: boolean, group?: number, auditor = false) =>
    (await send<GeneratedPassword>("POST", "/api/users", { name, admin, ...(auditor && { auditor }), group }))!,
  resetPassword: async (name: string, removePasskeys: boolean, revokeApiKeys: boolean) =>
    (await send<GeneratedPassword>("POST", `${userPath(name)}/password`, { removePasskeys, revokeApiKeys }))!,
  setAdmin: (name: string, admin: boolean) => send("PATCH", userPath(name), { admin }),
  /**
   * Locks or unlocks the user; resolves to how many SMTP secrets and journal
   * addresses (pklnx/archivum#21) of the smtp accounts they own stay usable
   * (#395): a lock does not stop them. 0 and 0 for an unlock.
   */
  setLocked: async (name: string, locked: boolean) => {
    const out = await send<{ smtpCredentialsActive: number; smtpJournalAddressesActive?: number }>("PATCH", userPath(name), { locked });
    const journal = out?.smtpJournalAddressesActive ?? 0;
    return { secrets: (out?.smtpCredentialsActive ?? 0) - journal, journal };
  },
  /**
   * Moves the user into the group; resolves to how many shares, auditor
   * grants (#393) and entries of access by address (pklnx/archivum#128)
   * ended.
   */
  setGroup: async (name: string, group: number) =>
    (await send<{ sharesEnded: number; grantsRevoked?: number; addressAccessEnded?: number }>("PATCH", userPath(name), { group }))!,
  /** Removes the user; for an auditor resolves to the grants that ended (#393), else to none. */
  remove: async (name: string) => (await send<{ grantsRevoked?: RevokedGrant[] }>("DELETE", userPath(name)))?.grantsRevoked ?? [],
  /**
   * Gives each account the user owns on its group's message store its own
   * store (#35); a background job separates the messages. Resolves to the
   * accounts it switched.
   */
  separateStorage: async (name: string) =>
    (await send<{ separated: string[] }>("POST", `${userPath(name)}/separate-storage`))?.separated ?? [],
  /** The open separations of the accounts the user owns (GET /api/status, admins). */
  separations: async (name: string, signal?: AbortSignal) =>
    ((await getJSON<{ separations?: Separation[] }>("/api/status", signal)).separations ?? []).filter((s) => s.owner === name),
  /** The accounts the user owns, by name, removed ones too (pklnx/archivum#118). */
  accounts: async (name: string, signal?: AbortSignal) =>
    (await getJSON<{ accounts: UserAccount[] }>(`${userPath(name)}/accounts`, signal)).accounts,
  reset2FA: (name: string) => send("POST", `${userPath(name)}/2fa/reset`),
  removePasskeys: (name: string) => send("DELETE", `${userPath(name)}/passkeys`),
  /** The user's devices (#184): active, expired and recently revoked ones. */
  devices: async (name: string, signal?: AbortSignal) => (await getJSON<{ devices: Device[] }>(`${userPath(name)}/devices`, signal)).devices,
  revokeDevice: (name: string, id: number) => send("DELETE", `${userPath(name)}/devices/${id}`),
  /** Signs out every device of the user; resolves to how many were active. */
  revokeDevices: async (name: string) => (await send<{ revoked: number }>("DELETE", `${userPath(name)}/devices`))?.revoked ?? 0,
};

export const groupsApi = {
  list: async (signal?: AbortSignal) => (await getJSON<{ groups: CustomerGroup[] }>("/api/groups", signal)).groups,
  create: async (name: string, deduplicate = false) => (await send<CustomerGroup>("POST", "/api/groups", { name, deduplicate }))!,
  rename: (id: number, name: string) => send("PATCH", groupPath(id), { name }),
  /** Sets the group's storage quota in bytes; null removes it (#397). */
  setQuota: (id: number, quotaBytes: number | null) => send("PATCH", groupPath(id), { quotaBytes }),
  /** Sets one content encryption setting of the group (pklnx/archivum#22); one field per request. */
  setEncryption: (id: number, setting: "encryptionDefault" | "encryptionLocked" | "noOfflineCopies", value: boolean) => send("PATCH", groupPath(id), { [setting]: value }),
  remove: (id: number) => send("DELETE", groupPath(id)),
};
