// Devices (#184, part 3): the confirm of a device sign-in and the own
// devices in the profile. Only lazy chunks import this module (the
// confirm view, Profile and the Users page), so it is not part of the
// initial bundle.
import { getJSON, send, type Ceremony } from "./api";
import type { DeviceRequest } from "./deviceAuthorize";

/** A scope a device may have; annotate opens nothing yet. */
export type DeviceScope = "read" | "sync" | "annotate";

/** What the confirm page shows: the server's check of the request. */
export interface DevicePreview {
  /** archivum-mac or archivum-windows. */
  client: string;
  /** The client's name from the server, in English. */
  clientLabel: string;
  deviceName: string;
  scopes: DeviceScope[];
  /** Eight digits as "1234 5678", which the app shows too. */
  matchingCode: string;
  /** The logged-in user the device signs in to. */
  user: string;
  /** The password step-up needs a 2FA code too. */
  twoFactor: boolean;
  /** Passkeys are on and the user has one. */
  passkeys: boolean;
}

/** The step-up of a confirm: the password (and the 2FA code), or a passkey. */
export type DeviceStepUp = { currentPassword: string; code: string } | { passkey: { token: string; credential: unknown } };

/** A device as listed: never its tokens. */
export interface Device {
  id: number;
  name: string;
  client: string;
  scopes: DeviceScope[];
  createdAt: string;
  lastUsedAt: string | null;
  /** The last check of the device's offline copy (#245); null: never. */
  lastFeedAt: string | null;
  /** When the device ends without a refresh before. */
  expiresAt: string;
  revokedAt: string | null;
  state: "active" | "expired" | "revoked";
  /** Signed out with a locked offline copy whose deletion can still be requested (pklnx/archivum#283). */
  copyLocked: boolean;
  /** Signed out so that the app deletes its offline copy when it connects. */
  copyDeletionRequested: boolean;
}

export interface DeviceList {
  /** The most active devices a user can have; only in the own list. */
  max?: number;
  devices: Device[];
}

export const deviceApi = {
  preview: async (r: DeviceRequest) => (await send<DevicePreview>("POST", "/api/device/authorize/preview", r))!,
  /** Starts a passkey step-up for the confirm. */
  beginPasskey: async () => (await send<Ceremony>("POST", "/api/device/authorize/passkey"))!,
  /**
   * Confirms the sign-in; resolves to the loopback redirect with the code.
   * offlineCopy says that the page named the offline copy (#245) in what
   * the device may do: never a word of the app's request.
   */
  confirm: async (r: DeviceRequest, stepUp: DeviceStepUp, offlineCopy: boolean) =>
    (await send<{ redirect: string }>("POST", "/api/device/authorize", { ...r, ...stepUp, offlineCopy }))!.redirect,
  list: () => getJSON<DeviceList>("/api/profile/devices"),
  /** Signs the device out, or requests the deletion of its locked offline copy (copyLocked). */
  revoke: (id: number) => send("DELETE", `/api/profile/devices/${id}`),
};
