// Types and calls for the JSON API served by `archivum serve`.

export interface Folder {
  name: string;
  messages: number;
  lastSyncedAt: string | null;
  /** When the folder was last compared with the server. */
  lastReconciledAt: string | null;
  /**
   * The server's hierarchy delimiter ("/" or "."), "" for a server without
   * hierarchy, null while unknown (before the folder's first sync).
   */
  delimiter: string | null;
}

export type TLSMode = "tls" | "starttls" | "none";

export interface LastRun {
  startedAt: string;
  finishedAt: string | null;
  status: "running" | "ok" | "partial" | "failed";
  fetched: number;
  new: number;
  error?: string;
  /** Reconcile: folders compared with the server, messages newly gone or back, flag changes. */
  reconciledFolders: number;
  gone: number;
  back: number;
  flagsChanged: number;
}

export interface Account {
  name: string;
  /**
   * "import": mail imported from files with `import`; "smtp": mail a mail
   * server delivers over SMTP. Neither has a server or is ever synced.
   */
  kind: "imap" | "import" | "smtp";
  enabled: boolean;
  /** Removed accounts keep their mail but are never synced or changed. */
  removed: boolean;
  /** The removed account is being deleted completely (a confirmed purge). */
  purging: boolean;
  /** The progress of that purge; null when none runs. */
  purge: AccountPurge | null;
  host: string;
  port: number;
  tls: TLSMode;
  username: string;
  includedFolders: string[];
  excludedFolders: string[];
  /**
   * The account's own sync interval: "default" (the server's), "manual"
   * (not on the schedule) or a Go duration like "30m0s". Always "default"
   * for import and smtp accounts.
   */
  syncInterval: string;
  folders: Folder[];
  sync: SyncInfo;
  /** Messages whose copies in this account are all gone from the server. */
  goneMessages: number;
  /** The latest comparison of any folder with the server. */
  lastReconciledAt: string | null;
  /** smtp accounts: the addresses they receive for, and the last accepted message. */
  addresses: string[];
  lastReceivedAt: string | null;
  /** smtp accounts: the latest fill from IMAP, null without one. */
  fill: Fill | null;
  /** smtp accounts: the recurring fills (also stopped ones) and the latest fill, newest first. */
  fills: Fill[];
  /** smtp accounts: the first message received over SMTP that is still stored. */
  firstReceived: { at: string; subject: string } | null;
  /** The users who may read the account's mail (#389), by name. */
  sharedWith: AccountShare[];
  /**
   * How the account signs in (pklnx/archivum#3): "password", or "oauth2"
   * with Microsoft or Google (provider). reconnectNeeded: the provider
   * refuses the grant, the owner has to sign in again. switchTo: a Gmail
   * account with a password that can switch to Google sign-in. The server
   * always sends them; absent reads as a password account.
   */
  auth?: AccountAuth;
  provider?: OAuthProviderId | null;
  reconnectNeeded?: boolean;
  switchTo?: OAuthProviderId | null;
  /**
   * The account's content encryption (pklnx/archivum#22): its mail's
   * subjects, addresses and text are stored sealed in the database. While a
   * switch runs (enabling, disabling) or after a key change (reseal),
   * encryptionProgress has the background work's progress and, while it
   * waits, why; null otherwise. encryptionLocked: the owner's customer
   * group does not allow switching it off. ownStore: the account has a
   * message store of its own; otherwise only an admin switches it on. The
   * server always sends them; absent reads as off.
   */
  encryption?: ContentEncryption;
  encryptionProgress?: EncryptionProgress | null;
  encryptionLocked?: boolean;
  ownStore?: boolean;
  /**
   * smtp accounts: the entries of access by address (pklnx/archivum#128),
   * absent for other kinds. addressKeysLeft: while the background job gives
   * older envelopes their address keys, an estimate of those still without
   * (their messages are not opened by an address yet); absent otherwise.
   */
  addressAccess?: AddressAccess[];
  addressKeysLeft?: number;
}

/**
 * An entry of access by address (pklnx/archivum#128): the user reads the
 * journal mail of the address received from the first day up to the last
 * one, included. Days are "YYYY-MM-DD" in UTC; until null is an open end.
 * shared: another user holds the address in an overlapping period.
 */
export interface AddressAccess {
  id: number;
  user: string;
  address: string;
  from: string;
  until: string | null;
  shared: boolean;
  source: string;
}

/** One of the reader's own entries on an account read by address. */
export interface ReaderAddress {
  address: string;
  from: string;
  until: string | null;
  shared: boolean;
}

/** An account's content encryption: off, on, or being switched. */
export type ContentEncryption = "off" | "enabling" | "on" | "disabling";

/**
 * The background work of a switch or a reseal: messages to convert and
 * converted, and while it waits, why and for how many messages:
 * separation (the account's own storage is being separated), split (the
 * storage split of an upgrade), file (missing or damaged message files),
 * deferred (messages busy with other background work).
 */
export interface EncryptionProgress {
  direction: "on" | "off" | "reseal";
  rowsTotal: number;
  rowsDone: number;
  waiting: "separation" | "split" | "file" | "deferred" | null;
  waitingRows: number;
}

/** How an account signs in. */
export type AccountAuth = "password" | "oauth2";

/** A provider accounts sign in with (pklnx/archivum#3). */
export type OAuthProviderId = "microsoft" | "google";

/** A provider configured on the server, with its name for the texts ("Microsoft"). */
export interface OAuthProvider {
  id: OAuthProviderId;
  name: string;
}

/** A user an own account is shared with, and since when. */
export interface AccountShare {
  user: string;
  since: string;
}

/**
 * An account another user shared with the viewer (#389): only what reading
 * its mail needs. Its folders carry their sync times too (decision 15).
 */
export interface SharedAccount {
  /** The account in account=: owner/name. */
  key: string;
  name: string;
  owner: string;
  kind: Account["kind"];
  enabled: boolean;
  removed: boolean;
  folders: Folder[];
  /** As in Account: the reader sees "Sign-in needed", only the owner reconnects. */
  auth?: AccountAuth;
  provider?: OAuthProviderId | null;
  reconnectNeeded?: boolean;
  /** As in Account: search in an encrypted account finds words and word beginnings only. An auditor gets it too. */
  encryption?: ContentEncryption;
  /**
   * A journal account the viewer reads by address (pklnx/archivum#128),
   * not shared: addresses are the viewer's own entries on it.
   */
  byAddress?: boolean;
  addresses?: ReaderAddress[];
}

/**
 * A copy of an IMAP mailbox into an smtp account, into its folder JOURNAL:
 * once, or on a schedule (recurring).
 */
export interface Fill {
  id: number;
  /** "partial": some folders failed (see their error). A recurring fill: its current or last run; "cancelled" once stopped. */
  status: "running" | "ok" | "partial" | "failed" | "cancelled";
  host: string;
  port: number;
  tls: TLSMode;
  username: string;
  includedFolders: string[];
  excludedFolders: string[];
  /** Only for fills started before fills wrote into JOURNAL: they write into "prefix/<IMAP folder>". Empty otherwise. */
  folderPrefix: string;
  /** The cut-off: messages from an hour after it on are left to journaling. Null for a fill recurring from the start. */
  before: string | null;
  /** Recurring and not stopped. */
  keepRunning: boolean;
  /** When the fill became recurring; null for a one-time fill. Its counts are then those of the last run. */
  recurringSince: string | null;
  runStartedAt: string | null;
  /** The fill's own interval ("default" or a Go duration), the effective one and the next run; null for one-time fills. */
  interval: string | null;
  every: string | null;
  nextAt: string | null;
  /** The health of a fill that keeps running; null otherwise. */
  health: FillHealth | null;
  /** Trash and spam folders that appeared later; the runs skip them. */
  unconfirmedFolders: string[];
  error: string;
  createdAt: string;
  finishedAt: string | null;
  /** The folders started so far. */
  folders: FillFolder[];
}

export interface FillFolder {
  /** The IMAP folder, and the archive folder it fills: JOURNAL ("prefix/source" for older fills). */
  source: string;
  folder: string;
  done: boolean;
  error: string;
  scanned: number;
  imported: number;
  new: number;
  afterCutoff: number;
  journaled: number;
  present: number;
  deleted: number;
  /** Recurring fills: younger than two hours at the last run. */
  waiting: number;
}

export interface FillHealth {
  state: Health;
  failureStreak: number;
  failingSince: string | null;
  lastSuccessAt: string | null;
}

export interface FillInput {
  host: string;
  port?: number;
  tls: TLSMode;
  username: string;
  password: string;
  includedFolders?: string[];
  excludedFolders?: string[];
  /** The cut-off as RFC 3339; default: now. Not with keepRunning. */
  before?: string;
  confirmFolders?: boolean;
  /** Keep importing new mail, every interval ("default" or a Go duration). */
  keepRunning?: boolean;
  interval?: string;
}

/** A change of a fill: switch it on (with the password), stop it, or set its interval. */
export interface FillChange {
  keepRunning?: boolean;
  password?: string;
  interval?: string;
  confirmFolders?: boolean;
}

/**
 * "failing": the last alertAfter syncs failed; "stale": no successful sync
 * within two of the account's intervals (at least one plus an hour), never
 * while it is running or queued.
 */
export type Health = "ok" | "failing" | "stale";

export interface SyncInfo {
  state: "idle" | "queued" | "running";
  lastRun: LastRun | null;
  /** Failed syncs in a row, and when the first of them started. */
  failureStreak: number;
  failingSince: string | null;
  health: Health;
  /** How often the schedule syncs the account (Go duration), null when it does not. */
  syncEvery: string | null;
  /** When the schedule syncs it next; in the past while it waits. Null without syncEvery or when disabled. */
  nextAt: string | null;
}

export interface AccountsResponse {
  accounts: Account[];
  /** The accounts other users shared with the viewer, by owner and name. */
  shared: SharedAccount[];
  /** False when the server has no secret key: browse only. */
  manage: boolean;
  /** The server's default interval, Go duration like "6h0m0s"; empty if the schedule is off. */
  syncInterval: string;
  /** The floor for every account's interval, like "5m0s"; empty when the server cannot sync. */
  syncIntervalMin: string;
  /** Go duration like "24h0m0s", empty if folders are only compared on request. */
  reconcileInterval: string;
  /** Failed syncs in a row that make an account failing. */
  alertAfter: number;
  /** Admins only: failing accounts of other users, as a count. */
  otherFailing?: number;
  /** Admins only, set when true: a mail relay refused the admin's own address for alert mail. */
  notifyEmailBounced?: boolean;
  /**
   * Null when the SMTP server is off: smtp accounts then receive nothing.
   * auth: "required" when mail servers log in with an SMTP secret (#395),
   * "off" when the allowlist is the only gate. microsoft: Exchange Online
   * delivers journal reports to journal addresses without a login
   * (pklnx/archivum#21); hostname, for admins only, is the domain of the
   * journal addresses, set only while ARCHIVUM_SMTP_HOSTNAME is set
   * (pklnx/archivum#85).
   */
  smtp: { auth: "required" | "off"; microsoft?: boolean; hostname?: string } | null;
  /** The providers accounts can sign in with here, Microsoft first; empty or absent without any. */
  oauthProviders?: OAuthProvider[];
}

export interface AccountInput {
  name?: string;
  host?: string;
  port?: number;
  tls?: TLSMode;
  username?: string;
  password?: string;
  enabled?: boolean;
  excludedFolders?: string[];
  /** "default", "manual" or a Go duration of whole minutes. */
  syncInterval?: string;
  /** POST only: save even if trash or spam folders would be archived. */
  confirmFolders?: boolean;
  /** POST only: "imap" (default) or "smtp" (admins). */
  kind?: "imap" | "smtp";
  /** smtp accounts, admins only: the addresses; in an update the complete new list. */
  addresses?: string[];
  /** POST only: "oauth2" saves the finished sign-in flow (its state) as a new account. */
  auth?: AccountAuth;
  flow?: string;
}

/**
 * The answer of a finished sign-in: "pending" for a new account (saved
 * with auth "oauth2" and the flow, with the username, the name and the
 * trash and spam folders suggested), "reconnected" or "switched" for the
 * account named.
 */
export interface OAuthFinish {
  result: "pending" | "reconnected" | "switched";
  provider: OAuthProviderId;
  account?: string;
  username?: string;
  suggestedName?: string;
  suggestedExclusions?: string[];
  expiresAt?: string;
}

/** Signing in with Microsoft or Google (pklnx/archivum#3). */
export const oauthApi = {
  /** Starts a sign-in, for a new account or for one of the caller's (reconnect, switch); answers the provider's URL. */
  begin: async (provider: OAuthProviderId, account?: string) =>
    (await send<{ authorizeUrl: string }>("POST", "/api/oauth/flows", account === undefined ? { provider } : { provider, account }))!.authorizeUrl,
  /** Sends what the provider sent back. */
  finish: async (state: string, code: string) => (await send<OAuthFinish>("POST", "/api/oauth/flows/finish", { state, code }))!,
};

/** Whether the server refused a change because the user's password, 2FA or passkeys changed after it checked them. */
export function credentialsChanged(err: unknown): boolean {
  return err instanceof ApiError && err.status === 409 && err.body.code === "credentials_changed";
}

/**
 * The trash and spam folders the server asks about when an account is
 * created without confirmFolders, or null for any other error.
 */
export function folderQuestion(err: unknown): string[] | null {
  if (!(err instanceof ApiError) || err.status !== 409) return null;
  const list = err.body.suggestedExclusions;
  return Array.isArray(list) && list.every((f) => typeof f === "string") ? (list as string[]) : null;
}

export interface ServerFolder {
  name: string;
  specialUse?: string;
  selected: boolean;
}

export interface MessageSummary {
  id: string;
  size: number;
  subject: string;
  from: string;
  sentAt: string | null;
  sortAt: string;
  /** Matches are marked with U+E000 (start) and U+E001 (end). */
  snippet?: string;
  hasAttachment: boolean;
  /** Grouped listings: the thread key and the number of matching messages in it. */
  thread?: string;
  count?: number;
  /** Listings only: no longer on any server of the listing's account ("only in archive"), as with `gone=1`. */
  gone?: boolean;
  /** Searches only: the attachment that matched when the message itself did not; `snippet` then comes from its text. */
  matchedAttachment?: MatchedAttachment;
}

/** An attachment by its part index (as in `Part.index`) and file name ("" if it has none). */
export interface MatchedAttachment {
  part: number;
  filename: string;
}

export interface MessagePage {
  messages: MessageSummary[];
  nextCursor: string | null;
}

export interface Part {
  index: number;
  contentType: string;
  filename?: string;
  contentId?: string;
  size: number;
  attachment: boolean;
  inline: boolean;
}

export interface Location {
  account: string;
  /** The owner of an account shared with the viewer (#389); null for own accounts. */
  owner: string | null;
  folder: string;
  uid: number;
  flags: string[];
  internalDate: string | null;
  /** From before the folder's UIDVALIDITY changed: the server renumbered the folder. */
  superseded: boolean;
  /** When a reconcile found it missing on the server; null while it is there. */
  goneAt: string | null;
  /** When the server last listed it. */
  lastSeenAt: string;
  /** smtp accounts: the envelope the message arrived with. */
  envelope: Envelope | null;
  /** smtp accounts: copied from IMAP by a fill or imported from files, so there is no envelope. */
  filled: boolean;
  /** The fill a filled location came from, with its mailbox; null when unknown. */
  fill: LocationFill | null;
  /** The import of files a filled location came from, with its label; null when unknown. */
  import: LocationImport | null;
  /** When the retention period ends; null without a rule (kept for ever). */
  retainUntil: string | null;
  /** On legal hold; only sent to admins. */
  onHold?: boolean;
}

/** The fill a location came from: the IMAP mailbox it was imported from. */
export interface LocationFill {
  id: number;
  username: string;
  host: string;
}

/** The import of files a location came from (`import --journal`). */
export interface LocationImport {
  id: number;
  label: string;
}

/** The SMTP envelope of a received message; the recipients include BCC. */
export interface Envelope {
  mailFrom: string;
  rcptTo: string[];
  receivedAt: string;
  clientIp: string;
  helo: string;
}

export interface MessageDetail extends MessageSummary {
  messageId: string;
  /** The Message-ID this message answers. */
  inReplyTo?: string;
  to: string;
  cc: string;
  dateHeader: string;
  text: string;
  hasHtml: boolean;
  truncated: boolean;
  parts: Part[];
  locations: Location[];
  /** The latest retention end over the locations; null if one is kept for ever. */
  retainUntil: string | null;
  /** One of the locations is on legal hold; only sent to admins. */
  onHold?: boolean;
  /** The HTML body has inline SVG or MathML: the server loads no remote images for it, even with images=1. */
  remoteImagesRefused: boolean;
}

export interface Filter {
  q?: string;
  account?: string;
  folder?: string;
  /** Substrings of the sender, a To or Cc recipient, an attachment name. */
  from?: string;
  to?: string;
  attachment?: string;
  hasAttachment?: boolean;
  /** RFC 3339; after is inclusive, before exclusive. */
  after?: string;
  before?: string;
  /** One row per conversation. */
  group?: boolean;
  /** Only the messages of this conversation (a thread key). */
  thread?: string;
  /** Only messages no longer on any server (only in the archive). */
  gone?: boolean;
}

export type Relation = "self" | "parent" | "reply" | "thread";

export interface ConversationEntry {
  id: string;
  subject: string;
  from: string;
  sentAt: string | null;
  sortAt: string;
  relation: Relation;
}

export interface Conversation {
  /** Oldest first. */
  messages: ConversationEntry[];
  total: number;
  /** Older messages were left out. */
  truncated: boolean;
}

export class ApiError extends Error {
  constructor(
    readonly status: number,
    message: string,
    /** The parsed JSON error body, for errors that carry more than a message. */
    readonly body: Record<string, unknown> = {},
  ) {
    super(message);
  }
}

/**
 * Dispatched on window when an API request answers 401: the session ended
 * or was never there. The UI then shows the login page.
 */
export const UNAUTHORIZED_EVENT = "mail-archive:unauthorized";

const sessionPath = "/api/session";
const setupPath = "/api/setup";

async function errorFor(path: string, res: Response): Promise<ApiError> {
  const err = await errorFrom(res);
  // The session ended, or the user still has to replace a generated
  // password: the login gate checks the session again.
  // An auditor's session without a grant (#393) likewise: the gate asks for one.
  // A 401 of the login steps (a wrong password, a wrong setup token) is no
  // ended session.
  const b = err.body;
  if ((res.status === 401 && !path.startsWith(sessionPath) && path !== setupPath) || b.passwordChangeRequired === true || b.twoFactorSetupRequired === true || b.grantSelectionRequired === true) {
    window.dispatchEvent(new Event(UNAUTHORIZED_EVENT));
  }
  return err;
}

/** GETs path as JSON; a failure throws an ApiError. */
export async function getJSON<T>(path: string, signal?: AbortSignal): Promise<T> {
  const res = await fetch(path, { signal, headers: { Accept: "application/json" } });
  if (!res.ok) throw await errorFor(path, res);
  return (await res.json()) as T;
}

async function errorFrom(res: Response): Promise<ApiError> {
  let body: Record<string, unknown> = {};
  try {
    body = (await res.json()) as Record<string, unknown>;
  } catch {
    // not JSON
  }
  return new ApiError(res.status, typeof body.error === "string" ? body.error : res.statusText, body);
}

// Write requests carry JSON; the server rejects anything else (CSRF guard).
export async function send<T>(method: string, path: string, body?: unknown): Promise<T | null> {
  const res = await fetch(path, {
    method,
    headers: { "Content-Type": "application/json", Accept: "application/json" },
    body: body === undefined ? undefined : JSON.stringify(body),
  });
  if (!res.ok) throw await errorFor(path, res);
  // A 204, or a 2xx such as the retention confirm's 202, may carry no body:
  // that is null. A non-empty body that is not JSON still throws.
  const text = await res.text();
  return text === "" ? null : (JSON.parse(text) as T);
}

const accountPath = (name: string) => `/api/accounts/${encodeURIComponent(name)}`;

export function listAccounts(signal?: AbortSignal): Promise<AccountsResponse> {
  return getJSON("/api/accounts", signal);
}

export const accountsApi = {
  create: (a: AccountInput) => send("POST", "/api/accounts", a),
  update: (name: string, a: AccountInput) => send("PATCH", accountPath(name), a),
  remove: async (name: string) => (await send<{ result: "deleted" | "removed" }>("DELETE", accountPath(name)))!.result,
  serverFolders: async (name: string) =>
    (await getJSON<{ folders: ServerFolder[] }>(`${accountPath(name)}/server-folders`)).folders,
  sync: (name: string) => send("POST", `${accountPath(name)}/sync`),
  /** Sync, and compare every folder with the server. */
  reconcile: (name: string) => send("POST", `${accountPath(name)}/sync`, { reconcile: true }),
  syncAll: () => send("POST", "/api/sync"),
  /** The folders of a fill's IMAP server and those it marks as trash or spam. */
  fillFolders: async (name: string, server: Pick<FillInput, "host" | "port" | "tls" | "username" | "password">) =>
    (await send<{ folders: ServerFolder[]; suggestedExclusions: string[] }>("POST", `${accountPath(name)}/fills/folders`, server))!,
  startFill: (name: string, f: FillInput) => send("POST", `${accountPath(name)}/fills`, f),
  resumeFill: (name: string, id: number, password: string) => send("POST", `${accountPath(name)}/fills/${id}/resume`, { password }),
  cancelFill: (name: string, id: number) => send("POST", `${accountPath(name)}/fills/${id}/cancel`),
  changeFill: (name: string, id: number, change: FillChange) => send("PATCH", `${accountPath(name)}/fills/${id}`, change),
  /** What deleting a removed account completely would do (admins, own accounts). */
  purgePreview: (name: string, signal?: AbortSignal) => getJSON<PurgePreview>(`${accountPath(name)}/purge`, signal),
  /** Confirms deleting it completely with the number of messages to delete; the server deletes in the background. */
  purge: async (name: string, count: number) => (await send<{ purge: number }>("POST", `${accountPath(name)}/purge`, { count }))!.purge,
  /** Lets a user read the account's mail (#389); sharing again changes nothing. */
  share: (name: string, user: string) => send("PUT", `${accountPath(name)}/shares/${encodeURIComponent(user)}`),
  /** Ends a share: the user's next request no longer sees the account. */
  unshare: (name: string, user: string) => send("DELETE", `${accountPath(name)}/shares/${encodeURIComponent(user)}`),
  /**
   * Switches the account's content encryption (pklnx/archivum#22). Off
   * needs the owner's password and, with 2FA, a code (the step-up); the
   * server refuses anyone but the owner, and a locked group. owner: the
   * account's owner when an admin switches on another user's account
   * (pklnx/archivum#118), sent as ?owner=; without it the caller's own.
   */
  setEncryption: (name: string, on: boolean, step?: { password: string; code: string }, owner?: string) =>
    send<{ encryption: ContentEncryption; changed: boolean; separation?: boolean }>(
      "PUT",
      `${accountPath(name)}/encryption${owner === undefined ? "" : `?owner=${encodeURIComponent(owner)}`}`,
      on ? { on } : { on, currentPassword: step?.password ?? "", code: step?.code ?? "" },
    ),
};

/** The progress of an account's confirmed purge: messages deleted of those confirmed, locations removed, messages kept. */
export interface AccountPurge {
  id: number;
  expected: number;
  locations: number;
  deleted: number;
  kept: number;
}

/** What deleting a removed account completely would do, and what keeps it from it. */
export interface PurgePreview {
  account: string;
  kind: Account["kind"];
  /** Locations removed: every copy in the account's folders. */
  locations: number;
  messages: number;
  /** Messages only in this account: they are deleted. The number to type. */
  deleted: number;
  deletedBytes: number;
  /** Messages also in other accounts: they stay there. */
  kept: number;
  /** The caller's own other accounts that keep copies; accounts the caller does not own are never named. */
  keptIn: { owner: string; account: string; messages: number }[];
  /** Kept messages in none of the caller's other accounts, only in accounts the caller does not own. */
  keptByOthers: number;
  /** How long the files of deleted messages are kept, a Go duration ("168h0m0s"); empty if unknown. */
  grace: string;
  blockers: PurgeBlockers;
  /** The account's confirmed purge while it is being executed. */
  purge: { id: number; state: "confirmed"; expected: number; locations: number; deleted: number; kept: number } | null;
}

export interface PurgeBlockers {
  notRemoved: boolean;
  syncing: boolean;
  /** Another account's purge is open. */
  purgeOpen: boolean;
  /** Empty folder: the rule covers all folders. */
  rules: { id: number; folder: string; years: number }[];
  holds: { id: number; name: string; released: boolean; namesAccount: boolean }[];
  /** The blockers in the server's words (English). */
  messages: string[];
}

export function listMessages(filter: Filter, cursor: string | null, signal?: AbortSignal, limit = 50): Promise<MessagePage> {
  const p = new URLSearchParams();
  if (filter.q) p.set("q", filter.q);
  if (filter.account) p.set("account", filter.account);
  if (filter.folder) p.set("folder", filter.folder);
  if (filter.from) p.set("from", filter.from);
  if (filter.to) p.set("to", filter.to);
  if (filter.attachment) p.set("attachment", filter.attachment);
  if (filter.hasAttachment) p.set("has", "attachment");
  if (filter.after) p.set("after", filter.after);
  if (filter.before) p.set("before", filter.before);
  if (filter.group) p.set("group", "1");
  if (filter.thread) p.set("thread", filter.thread);
  if (filter.gone) p.set("gone", "1");
  if (cursor) p.set("cursor", cursor);
  p.set("limit", String(limit));
  return getJSON(`/api/messages?${p}`, signal);
}

export function getMessage(id: string, signal?: AbortSignal): Promise<MessageDetail> {
  return getJSON(`/api/messages/${encodeURIComponent(id)}`, signal);
}

export function getConversation(id: string, signal?: AbortSignal): Promise<Conversation> {
  return getJSON(`/api/messages/${encodeURIComponent(id)}/conversation`, signal);
}

export const messageURL = {
  html: (id: string, images: boolean) => `/api/messages/${id}/html${images ? "?images=1" : ""}`,
  raw: (id: string) => `/api/messages/${id}/raw`,
  part: (id: string, n: number) => `/api/messages/${id}/parts/${n}`,
};

export interface User {
  name: string;
  admin: boolean;
  /** Logged in with a generated password: must choose their own first. */
  mustChangePassword: boolean;
  twoFactorEnabled: boolean;
  twoFactorRequired: boolean;
  /** Web UI settings: "auto" (follow the browser) or a tag. */
  language: string;
  locale: string;
  /** Reads only through the grants of owners (#393). */
  auditor?: boolean;
}

/** An active grant of an auditor's session (#393). */
export interface SessionGrant {
  id: number;
  label: string;
  owner: string;
  periodFrom: string | null;
  periodUntil: string | null;
  startsAt: string;
  endsAt: string;
}

/**
 * A session: the user and, for an auditor, the grant it reads through, the
 * active grants and whether one must be picked first.
 */
export interface Session {
  user: User;
  grant?: SessionGrant;
  grants?: SessionGrant[];
  grantSelectionRequired?: boolean;
}

/**
 * How the first admin is created (#396): "cli" with `user add`, "token"
 * with the operator's setup link, "expired" when its token is too old,
 * "complete" once a first user exists or existed.
 */
export type SetupState = "cli" | "token" | "expired" | "complete";

const setupStates: readonly string[] = ["cli", "token", "expired", "complete"];

/**
 * The login state: a user, or none and whether the first admin is missing.
 * passkeyOrigin is where passkey logins work, if the server offers them.
 */
export type SessionState = Session | { user: null; setupRequired: boolean; setup?: SetupState; passkeyOrigin?: string };

export const sessionApi = {
  get: async (signal?: AbortSignal): Promise<SessionState> => {
    const res = await fetch(sessionPath, { signal, headers: { Accept: "application/json" } });
    if (res.status === 401) {
      const err = await errorFrom(res);
      const origin = err.body.passkeyOrigin;
      const setup = err.body.setup;
      return {
        user: null,
        setupRequired: err.body.setupRequired === true,
        ...(typeof setup === "string" && setupStates.includes(setup) ? { setup: setup as SetupState } : {}),
        passkeyOrigin: typeof origin === "string" ? origin : undefined,
      };
    }
    if (!res.ok) throw await errorFrom(res);
    return (await res.json()) as Session;
  },
  login: async (username: string, password: string) =>
    (await send<Partial<Session> & { twoFactorRequired?: boolean; challenge?: string }>("POST", sessionPath, { username, password }))!,
  login2FA: async (challenge: string, code: string) => (await send<Session>("POST", "/api/session/2fa", { challenge, code }))!,
  logout: () => send("DELETE", sessionPath),
  /** Creates the first admin with the setup link's token and logs in (#396). */
  setup: async (token: string, username: string, password: string) =>
    (await send<Session>("POST", setupPath, { token, username, password }))!,
};

/** A ceremony started on the server: options for the browser and a token. */
export interface Ceremony {
  token: string;
  publicKey: Record<string, unknown>;
}

export interface Passkey {
  id: number;
  name: string;
  createdAt: string;
  lastUsedAt: string | null;
}

export interface PasskeyList {
  /** False when the server has no public URL. */
  available: boolean;
  /** Where passkeys work, like https://archive.example.ts.net. */
  origin?: string;
  max: number;
  passkeys: Passkey[];
}

/** The server's answer for a passkey it does not know. */
export function unknownPasskey(err: unknown): { rpId: string; credentialId: string } | null {
  if (!(err instanceof ApiError) || err.body.unknownCredential !== true) return null;
  const { rpId, credentialId } = err.body;
  return typeof rpId === "string" && typeof credentialId === "string" ? { rpId, credentialId } : null;
}

export const passkeyApi = {
  beginLogin: async () => (await send<Ceremony>("POST", "/api/session/passkey/begin"))!,
  finishLogin: async (token: string, credential: unknown) => (await send<Session>("POST", "/api/session/passkey/finish", { token, credential }))!,
  list: () => getJSON<PasskeyList>("/api/profile/passkeys"),
  beginRegistration: async (name: string, currentPassword: string, code: string) =>
    (await send<Ceremony>("POST", "/api/profile/passkeys/begin", { name, currentPassword, code }))!,
  finishRegistration: (token: string, credential: unknown) => send("POST", "/api/profile/passkeys/finish", { token, credential }),
  remove: async (id: number) => (await send<{ credentialId: string; rpId?: string }>("DELETE", `/api/profile/passkeys/${id}`))!,
};

/** metrics: admins only, alone in its key (only GET /api/metrics). */
export type ApiKeyScope = "read" | "sync" | "annotate" | "metrics";

/** An API key as listed: never the key itself. */
export interface ApiKey {
  id: number;
  /** Only in the admin list. */
  user?: string;
  name: string;
  /** The last 4 characters of the key. */
  hint: string;
  scopes: ApiKeyScope[];
  createdAt: string;
  expiresAt: string | null;
  lastUsedAt: string | null;
  revokedAt: string | null;
  state: "active" | "expired" | "revoked";
}

export interface ApiKeyList {
  max: number;
  keys: ApiKey[];
}

/** A key just created: the key itself is in this answer only. */
export type NewApiKey = ApiKey & { key: string };

export interface ApiKeyInput {
  name: string;
  scopes: ApiKeyScope[];
  /** Days until the key expires; null for never. */
  expiresInDays: number | null;
  currentPassword: string;
  code: string;
}

export const apiKeyApi = {
  list: () => getJSON<ApiKeyList>("/api/profile/api-keys"),
  create: async (input: ApiKeyInput) => (await send<NewApiKey>("POST", "/api/profile/api-keys", input))!,
  revoke: (id: number) => send("DELETE", `/api/profile/api-keys/${id}`),
  /** Every user's keys, for admins. */
  listAll: async () => (await getJSON<{ keys: ApiKey[] }>("/api/api-keys")).keys,
  revokeAny: (id: number) => send("DELETE", `/api/api-keys/${id}`),
};

/** Seconds to wait after too many failed logins, from a 429 answer. */
export function retryAfter(err: unknown): number | null {
  if (!(err instanceof ApiError) || err.status !== 429) return null;
  const s = err.body.retryAfter;
  return typeof s === "number" && s > 0 ? s : 60;
}

export interface TwoFactorSetup {
  enabled: boolean;
  required: boolean;
  admin: boolean;
  setupPending: boolean;
  secret?: string;
  otpauthUri?: string;
  qrDataUrl?: string;
}

export const profileApi = {
  changePassword: (current: string, next: string) => send("PUT", "/api/profile/password", { current, new: next }),
  update: (p: { language?: string; locale?: string }) => send("PATCH", "/api/profile", p),
  twoFactor: {
    get: () => getJSON<TwoFactorSetup>("/api/profile/2fa"),
    setup: () => send<TwoFactorSetup>("POST", "/api/profile/2fa/setup"),
    confirm: (code: string) => send<{ enabled: boolean; recoveryCodes: string[] }>("POST", "/api/profile/2fa/confirm", { code }),
    disable: (currentPassword: string, code: string) => send("DELETE", "/api/profile/2fa", { currentPassword, code }),
    regenerateRecoveryCodes: (code: string) => send<{ recoveryCodes: string[] }>("POST", "/api/profile/2fa/recovery-codes", { code }),
  },
};

/** A user as admins see them on the users page. */
export interface ManagedUser {
  name: string;
  admin: boolean;
  locked: boolean;
  mustChangePassword: boolean;
  twoFactorEnabled: boolean;
  passkeys: number;
  /** API keys that are neither revoked nor expired. */
  apiKeys: number;
  accounts: number;
  /** The user's accounts whose syncs keep failing. */
  failingAccounts: number;
  createdAt: string;
  lastLoginAt: string | null;
  /** The logged-in admin, whose own row cannot be changed there. */
  self: boolean;
  /** The user's customer group (#470). */
  group: GroupRef;
  /** An auditor login (#393): reads only what owners grant it. */
  auditor?: boolean;
}

/** A customer group (#470), by id and name. */
export interface GroupRef {
  id: number;
  name: string;
}

/** A generated password, shown once. */
export interface GeneratedPassword {
  name: string;
  password: string;
}

// The list only: the Users page's changes are in userAdminApi.ts, in its
// lazy chunk (#470 part 2).
export const usersApi = {
  list: async (signal?: AbortSignal) => (await getJSON<{ users: ManagedUser[] }>("/api/users", signal)).users,
};

/**
 * A quota state (#397): warn from the warning share of the quota, full from
 * 100 % (syncs, fills and imports pause), overflow from 100 % plus the SMTP
 * overflow share (journal mail is deferred); disk_low, the instance's only,
 * acts as overflow.
 */
export type StorageState = "ok" | "warn" | "full" | "overflow" | "disk_low";

/** GET /api/usage for an admin (#397, part 4). */
export interface UsageAdmin {
  instance: {
    messages: number;
    bytes: number;
    quotaBytes: number | null;
    warnPercent: number;
    overflowPercent: number;
    minFreeDiskBytes: number;
    state: StorageState;
    stateSince: string;
    disk: { freeBytes: number; totalBytes: number } | null;
    databaseBytes: number;
    relations: Record<string, number>;
    lastBackupAt: string | null;
    encryption: string;
  };
  groups: { id: number; name: string; messages: number; bytes: number; quotaBytes: number | null; state: StorageState; stateSince: string | null }[];
  ungrouped: { messages: number; bytes: number };
  accounts: {
    id: number;
    name: string;
    kind: Account["kind"];
    removed: boolean;
    owner: string;
    groupId: number | null;
    own: boolean;
    messages: number;
    bytes: number;
    exclusiveBytes: number;
    counted: boolean;
  }[];
  computedAt: string | null;
}

/**
 * GET /api/usage for everyone else: the own accounts' sizes (null before the
 * first count) and whether new mail is archived, the same whichever limit
 * was reached (#539).
 */
export interface UsageMember {
  state: "ok" | "full" | "overflow";
  accounts: { name: string; messages: number | null; bytes: number | null }[];
}

export type Usage = UsageAdmin | UsageMember;

export const isAdminUsage = (u: Usage): u is UsageAdmin => "instance" in u;

/** The size of an own account, from either view; null when not counted yet. */
export function ownAccountSize(u: Usage | null, name: string): { messages: number; bytes: number } | null {
  if (!u) return null;
  if (isAdminUsage(u)) {
    const a = u.accounts.find((x) => x.own && x.name === name);
    return a?.counted ? { messages: a.messages, bytes: a.bytes } : null;
  }
  const a = u.accounts.find((x) => x.name === name);
  return a && a.messages !== null && a.bytes !== null ? { messages: a.messages, bytes: a.bytes } : null;
}

export const usageApi = {
  get: (signal?: AbortSignal) => getJSON<Usage>("/api/usage", signal),
  refresh: () => send("POST", "/api/usage/refresh"),
};

/** A retention rule: an account's (or folder's) mail is kept for years after the end of its year. */
export interface RetentionRule {
  id: number;
  accountId: number;
  account: string;
  accountKind: string;
  accountRemoved: boolean;
  owner: string;
  /** The customer group of the account's owner; null without an owner. */
  group: GroupRef | null;
  /** Empty for every folder of the account. */
  folder: string;
  years: number;
  timeZone: string;
  note: string;
  createdAt: string;
  createdBy: string;
}

/** An account to choose for a rule or a hold. */
export interface RetentionAccount {
  id: number;
  name: string;
  kind: string;
  removed: boolean;
  owner: string;
  /** The customer group of the owner; null without an owner. */
  group: GroupRef | null;
  folders: string[];
}

export interface RetentionRules {
  rules: RetentionRule[];
  accounts: RetentionAccount[];
  /** Every customer group, by name. */
  groups: GroupRef[];
  /** Rules shorter than this need force. */
  minYears: number;
  defaultTimeZone: string;
}

export interface RetentionRuleInput {
  accountId: number;
  folder: string;
  years: number;
  timeZone: string;
  note: string;
  force: boolean;
}

export interface HoldFilter {
  q?: string;
  from?: string;
  to?: string;
  attachment?: string;
  hasAttachment?: boolean;
}

export interface LegalHold {
  id: number;
  name: string;
  reason: string;
  user: string;
  accountId: number | null;
  account: string;
  accountOwner: string;
  /** The customer group the hold names; null if none. */
  group: GroupRef | null;
  /** The group whose mail it covers: group, or its user's or account's; null for every group. */
  coveredGroup: GroupRef | null;
  filter: HoldFilter | null;
  since: string | null;
  until: string | null;
  matchedAt: string | null;
  /** Messages the filter matched; null unless the hold is on the caller or one of their own accounts. */
  matched: number | null;
  createdAt: string;
  createdBy: string;
  releasedAt: string | null;
  releasedBy: string;
  releaseNote: string;
}

export interface LegalHoldInput {
  name: string;
  reason: string;
  user: string;
  accountId: number | null;
  /** A customer group's id: only the mail of its users' accounts. */
  group: number | null;
  filter: HoldFilter | null;
  since: string | null;
  until: string | null;
  all: boolean;
}

export const retentionApi = {
  rules: (signal?: AbortSignal) => getJSON<RetentionRules>("/api/retention/rules", signal),
  addRule: async (r: RetentionRuleInput) => (await send<{ id: number }>("POST", "/api/retention/rules", r))!,
  removeRule: (id: number) => send("DELETE", `/api/retention/rules/${id}`),
  holds: async (released: boolean, signal?: AbortSignal) =>
    (await getJSON<{ holds: LegalHold[] }>(`/api/legal-holds${released ? "?released=1" : ""}`, signal)).holds,
  addHold: async (h: LegalHoldInput) => (await send<{ id: number; matched?: number }>("POST", "/api/legal-holds", h))!,
  releaseHold: (id: number, note: string) => send("POST", `/api/legal-holds/${id}/release`, { note }),
  runs: async (signal?: AbortSignal) => (await getJSON<{ runs: DeletionRun[] }>("/api/retention/runs", signal)).runs,
  propose: async () => (await send<DeletionRun>("POST", "/api/retention/runs"))!,
  run: (id: number, signal?: AbortSignal) => getJSON<DeletionReview>(`/api/retention/runs/${id}`, signal),
  confirm: (id: number, count: number) => send("POST", `/api/retention/runs/${id}/confirm`, { count }),
  cancel: (id: number) => send("POST", `/api/retention/runs/${id}/cancel`),
};

export type DeletionRunState = "proposed" | "confirmed" | "done" | "cancelled";

export interface DeletionRun {
  id: number;
  state: DeletionRunState;
  createdAt: string;
  createdBy: string;
  candidates: number;
  bytes: number;
  confirmedAt: string | null;
  confirmedBy: string;
  finishedAt: string | null;
  deleted: number;
  kept: number;
}

/** A run for review: counts by place and year, and candidates by hash only. */
export interface DeletionReview {
  run: DeletionRun;
  /** group: the customer group of the account's owner; null without an owner. */
  groups: { owner: string; account: string; folder: string; group: GroupRef | null; year: number; messages: number }[];
  candidates: { sha256: string; size: number; retainUntil: string; state: "pending" | "deleted" | "kept" }[];
  /** How many candidates are listed; at most 1000. */
  listed: number;
}
