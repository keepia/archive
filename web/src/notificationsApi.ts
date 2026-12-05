// Profile → Notifications (#397, part 5): an admin's address for alert
// mail. Only Profile imports this module, so it is part of the lazy
// Profile chunk and not of the initial bundle.
import { getJSON, send } from "./api";

/**
 * The own addresses for alert mail: the active one and a new one waiting for
 * its code (keepia/archive#15). available is false without a mail relay on
 * the server.
 */
export interface Notifications {
  available: boolean;
  /** The active address. */
  email: string | null;
  /** Only a confirmed active address gets alert mail. */
  confirmed: boolean;
  confirmedAt: string | null;
  /** A relay refused the address; it gets no mail until confirmed again. */
  bounced: boolean;
  /** A new address waiting for its code; it gets no alert mail until confirmed. */
  pendingEmail: string | null;
  /** Set while the code of the pending address waits to be entered. */
  codeExpiresAt: string | null;
}

const path = "/api/profile/notifications";

export const notificationsApi = {
  get: () => getJSON<Notifications>(path),
  /** Sets a new pending address and mails a code to it; language is the UI's (de or en). */
  set: (email: string, language: string) => send<Notifications>("PUT", path, { email, language }),
  confirm: (code: string) => send<Notifications>("POST", `${path}/confirm`, { code }),
  /** Removes both addresses, the active and the pending one. */
  remove: () => send("DELETE", path),
  /** Cancels the pending address; the active one stays. */
  cancel: () => send("DELETE", `${path}/pending`),
};
