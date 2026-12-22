// The requests of access by address (pklnx/archivum#128). Only the
// Accounts and Users chunks import this module, so it stays out of the
// initial bundle, as addressText.ts does.
import { getJSON, send, type AddressAccess } from "./api";

/** An entry a user holds as reader, for an admin on the user's page; account is owner/name. */
export interface UserAddressAccess {
  id: number;
  account: string;
  address: string;
  from: string;
  until: string | null;
  source: string;
}

/** A period of whole days in UTC: until is the last day, included, or null for an open end. */
export interface AccessPeriod {
  from: string;
  until: string | null;
}

export const addressApi = {
  /** The account's owner gives a user of their group the address for the period. */
  add: async (account: string, user: string, address: string, period: AccessPeriod) =>
    (await send<AddressAccess>("POST", `/api/accounts/${encodeURIComponent(account)}/address-access`, { user, address, ...period }))!,
  /** The account's owner changes an entry's period. */
  change: async (id: number, period: AccessPeriod) => (await send<AddressAccess>("PATCH", `/api/address-access/${id}`, period))!,
  /** The account's owner or an admin removes an entry: the reader's next request no longer sees its mail. */
  remove: (id: number) => send("DELETE", `/api/address-access/${id}`),
  /** Admins: the entries the user holds as reader. */
  ofUser: (user: string, signal?: AbortSignal) => getJSON<UserAddressAccess[]>(`/api/users/${encodeURIComponent(user)}/address-access`, signal),
};
