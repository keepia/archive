import { readFileSync } from "node:fs";
import { dirname, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { auditQuery, type AuditEntry } from "./auditApi";
import { auditAction, foldEntries, shortUserAgent } from "./auditLog";
import { defaultFilter, entryDetail, targetLabel } from "./LogPage";
import { messagesFor, t } from "./i18n";

let id = 0;
function entry(action: string, at: string, more: Partial<AuditEntry> = {}): AuditEntry {
  return { id: ++id, at: `2026-10-11T10:${at}Z`, actor: "session", user: "alice", action, target: null, details: {}, ...more };
}
const msg = (sha: string) => ({ type: "message" as const, id: sha });
const newestFirst = (list: AuditEntry[]) => [...list].reverse();

describe("foldEntries", () => {
  it("folds the prefixes of a search typed into the last search", () => {
    const list = [
      entry("message.search", "00:00", { details: { q: "inv" } }),
      entry("message.search", "00:02", { details: { q: "invoi" } }),
      entry("message.search", "00:03", { details: { q: "invoice" } }),
      entry("message.open", "00:05", { target: msg("a") }),
    ];
    const rows = foldEntries(newestFirst(list));
    expect(rows.map((r) => r.entry.action)).toEqual(["message.open", "message.search"]);
    expect(rows[1]!.entry.details.q).toBe("invoice");
    expect(rows[1]!.folded.map((e) => e.details.q)).toEqual(["inv", "invoi"]);
  });

  it("keeps searches apart that are not one typed search", () => {
    const list = [
      entry("message.search", "00:00", { details: { q: "invoice" } }),
      entry("message.search", "00:30", { details: { q: "invoice 2026" } }), // too late
      entry("message.search", "00:31", { details: { q: "tax" } }), // no prefix
      entry("message.search", "00:32", { details: { q: "tax" }, user: "bob" }), // another user
    ];
    expect(foldEntries(newestFirst(list))).toHaveLength(4);
  });

  it("keeps the searches of two devices of a user apart, and folds one device's (#184)", () => {
    const device = (name: string) => ({ actor: "device" as const, device: name });
    const list = [
      entry("message.search", "00:00", { details: { q: "inv" }, ...device("Mac") }),
      entry("message.search", "00:01", { details: { q: "invoice" }, ...device("MacBook") }),
      entry("message.search", "00:02", { details: { q: "invoice 2026" }, ...device("Mac") }),
    ];
    const rows = foldEntries(newestFirst(list));
    // Without the device in the key all three would be one row.
    expect(rows.map((r) => [r.entry.device, r.folded.map((e) => e.details.q)])).toEqual([
      ["MacBook", []],
      ["Mac", ["inv"]],
    ]);
  });

  it("does not fold across another action of the same user", () => {
    const list = [
      entry("message.search", "00:00", { details: { q: "in" } }),
      entry("message.open", "00:01", { target: msg("a") }),
      entry("message.search", "00:02", { details: { q: "invoice" } }),
    ];
    expect(foldEntries(newestFirst(list))).toHaveLength(3);
  });

  it("folds inline images into the HTML row of their message", () => {
    const list = [
      entry("message.open", "00:00", { target: msg("a") }),
      entry("message.html", "00:01", { target: msg("a") }),
      entry("message.part", "00:01", { target: msg("a"), details: { index: 1, inline: true } }),
      entry("message.part", "00:02", { target: msg("a"), details: { index: 2, inline: true } }),
      entry("message.part", "00:09", { target: msg("a"), details: { index: 3, inline: false } }),
      entry("message.part", "00:10", { target: msg("b"), details: { index: 1, inline: true } }),
    ];
    const rows = foldEntries(newestFirst(list));
    expect(rows.map((r) => r.entry.action)).toEqual(["message.part", "message.part", "message.html", "message.open"]);
    expect(rows[2]!.folded).toHaveLength(2);
  });
});

// The days go as instants of local midnight (#402), so the zone is fixed.
describe("auditQuery", () => {
  beforeEach(() => vi.stubEnv("TZ", "Europe/Berlin"));
  afterEach(() => vi.unstubAllEnvs());
  it("turns the filter into query parameters", () => {
    const none = { actions: [], users: [], actors: [] };
    expect(auditQuery({ ...none, since: "2026-10-01", until: "", actions: ["read"] })).toBe("since=2026-09-30T22%3A00%3A00.000Z&action=read");
    expect(auditQuery({ ...none, since: "", until: "2026-10-31", actors: ["cli"] }, "abc")).toBe("since=1970-01-01T00%3A00%3A00.000Z&until=2026-10-31T23%3A00%3A00.000Z&actor=cli&cursor=abc");
    expect(auditQuery({ ...none, since: "", until: "", actors: ["api_key"] })).toBe("actor=api_key");
    expect(auditQuery({ ...none, since: "", until: "", users: ["alice"] })).toBe("user=alice");
  });
  it("starts 30 days back", () => {
    expect(defaultFilter(new Date("2026-10-31T12:00:00Z")).since).toBe("2026-10-01");
  });
});

describe("entry texts", () => {
  it("names targets and details", () => {
    expect(targetLabel(entry("message.open", "00:00", { target: { type: "message", id: "a".repeat(64), subject: "Invoice" } }))).toBe("Invoice");
    expect(targetLabel(entry("message.open", "00:00", { target: msg("b".repeat(64)) }))).toBe("bbbbbbbbbbbb…");
    expect(targetLabel(entry("account.add", "00:00", { target: { type: "account", id: "3", name: "work" } }))).toBe("work");
    expect(entryDetail(entry("message.search", "00:00", { details: { q: "tax", from: "bob" } }))).toBe("“tax” from:bob");
    expect(
      entryDetail(
        entry("profile.change", "00:00", {
          details: { fields: ["language", "locale"], language: { from: "auto", to: "de" }, locale: { from: "auto", to: "de-AT" } },
        }),
      ),
    ).toBe("language: auto → de, locale: auto → de-AT");
    expect(entryDetail(entry("auth.login_failed", "00:00", { details: { method: "password", reason: "wrong_password" } }))).toBe("password, wrong_password");
  });
  it("words a fetch for a device's offline copy and shows its number of messages (#245)", () => {
    expect(auditAction("device.sync_batch")).toBe("Mail fetched for offline copy");
    expect(auditAction("device.sync_batch", "de")).toBe("Mails für Offline-Kopie geladen");
    const batch = (messages: unknown) => entryDetail(entry("device.sync_batch", "00:00", { details: { kind: "content", messages, bytes: 9, account_ids: [1] } }));
    expect(batch(1)).toBe("1 message");
    expect(batch(1200)).toBe("1,200 messages");
    expect(batch(undefined)).toBe("");
  });
  // Counter-proof: leave annotation.change out of entryDetail.
  it("words a change of own tags and notes and shows its number of messages (#269)", () => {
    expect(auditAction("annotation.change")).toBe("Changed own tags or notes");
    expect(auditAction("annotation.change", "de")).toBe("Eigene Tags oder Notizen geändert");
    expect(entryDetail(entry("annotation.change", "00:00", { details: { messages: 3 } }))).toBe("3 messages");
  });
  it("words other users' reads of a shared account without the terms of unnamed lists (#389, R6)", () => {
    const via = [{ id: 3, owner: 2, key: "alice/work", n: 2 }];
    const shared = (action: string, details: Record<string, unknown>) => entryDetail(entry(action, "00:00", { user: "pat", viaShare: true, details }));
    // Unnamed lists and every further page: the count, never the terms, even if they came.
    expect(shared("message.search", { search: true, q: "secret", via_accounts: via })).toBe("pat's search showed 2 messages of work");
    expect(shared("message.list", { search: false, folder: "Board", via_accounts: via })).toBe("pat's list showed 2 messages of work");
    expect(shared("message.page", { search: true, q: "secret", account: "alice/work", via_accounts: via })).toBe("pat's search showed 2 messages of work");
    expect(shared("message.page", { search: false, via_accounts: [{ ...via[0], n: 1 }] })).toBe("pat's list showed 1 message of work");
    // A named first page keeps its terms (decision 13).
    expect(shared("message.search", { q: "secret", account: "alice/work", via_accounts: [{ ...via[0], n: 0 }] })).toBe(
      "“secret” account:alice/work; pat's search showed 0 messages of work",
    );
    expect(shared("message.conversation", { via_accounts: [{ ...via[0], n: 1 }] })).toBe("pat's conversation view showed 1 message of work");
    expect(shared("message.open", { via_accounts: [{ id: 3, owner: 2, key: "alice/work" }] })).toBe("in work");
    const de = messagesFor("de");
    expect(de.logShared("pat", "search", 2, "work")).toBe("Suche von pat zeigte 2 Nachrichten aus work");
    expect(de.logShared("pat", "list", 1, "work")).toBe("Liste von pat zeigte 1 Nachricht aus work");
  });
  it("words the share entries and the lists of the reader's own Log (#389)", () => {
    expect(entryDetail(entry("account.share", "00:00", { details: { user: "pat", user_id: 4 } }))).toBe(t.logShareWith("pat"));
    expect(entryDetail(entry("message.list", "00:00", { details: { account: "anna/work", folder: "INBOX", via_owners: [2] } }))).toBe("account:anna/work folder:INBOX");
    for (const a of ["message.list", "message.page", "message.conversation", "account.share", "account.unshare"]) {
      expect(auditAction(a)).not.toBe(a);
      expect(auditAction(a, "de")).not.toBe(a);
    }
    expect(auditAction("account.share")).toBe("Shared account");
    expect(auditAction("account.unshare", "de")).toBe("Freigabe beendet");
  });
  it("words every action and falls back to the name", () => {
    expect(auditAction("message.open")).not.toBe("message.open");
    expect(auditAction("smtp_credential.create")).toBe("Created SMTP secret or journal address");
    expect(auditAction("smtp_credential.revoke", "de")).toBe("SMTP-Geheimnis oder Journal-Adresse widerrufen");
    expect(auditAction("data.fill_change")).toBe("Changed import from IMAP");
    expect(auditAction("data.fill_cancel")).toBe("Stopped or cancelled import from IMAP");
    expect(auditAction("future.thing")).toBe("future.thing");
  });
  it("words the device actions in every language, German with abgemeldet (#186)", () => {
    expect(auditAction("device.authorize", "de")).toBe("Geräteanmeldung bestätigt");
    expect(auditAction("device.sign_in", "de")).toBe("Gerät angemeldet");
    expect(auditAction("device.revoke", "de")).toBe("Gerät abgemeldet");
    expect(auditAction("device.refresh_reused", "de")).toBe("Gerätetoken doppelt verwendet, Gerät abgemeldet");
    expect(auditAction("device.code_reused", "de")).toBe("Anmeldecode doppelt verwendet, Gerät abgemeldet");
    expect(auditAction("device.refresh_repeated", "de")).toBe("Ersetztes Gerätetoken noch einmal angenommen");
    expect(auditAction("device.copy_delete", "de")).toBe("Löschen einer Offline-Kopie angefordert");
    expect(auditAction("device.refresh_repeated")).toBe("Replaced device token accepted again");
    expect(auditAction("device.copy_delete")).toBe("Deletion of an offline copy requested");
    expect(auditAction("device.revoke")).toBe("Device revoked");
    expect(auditAction("device.refresh_reused")).toBe("Device token used twice, device revoked");
    expect(auditAction("device.code_reused")).toBe("Sign-in code used twice, device revoked");
  });
  it("words both GoBD export actions in every language (#393, part 4: owners see them)", () => {
    for (const a of ["data.export", "data.export_done"]) {
      expect(auditAction(a)).not.toBe(a);
      expect(auditAction(a, "de")).not.toBe(a);
    }
    expect(auditAction("data.export_done")).toBe("Finished export");
    expect(auditAction("data.export_done", "de")).toBe("Export beendet");
  });
  it("words the customer group actions in every language (#470)", () => {
    for (const a of ["user.group_change", "group.add", "group.rename", "group.remove", "group.quota", "group.deduplicate"]) {
      expect(auditAction(a)).not.toBe(a);
      expect(auditAction(a, "de")).not.toBe(a);
    }
    expect(auditAction("group.add")).toBe("Added group");
    expect(auditAction("user.group_change", "de")).toBe("Gruppe des Benutzers geändert");
    expect(auditAction("group.quota")).toBe("Changed group's storage quota");
    expect(auditAction("group.quota", "de")).toBe("Speicherkontingent der Gruppe geändert");
  });
  it("words the account purge actions in every language", () => {
    for (const a of ["account.purge", "account.purge_batch", "account.purge_finish", "account.purge_cancel"]) {
      expect(auditAction(a)).not.toBe(a);
      expect(auditAction(a, "de")).not.toBe(a);
    }
    expect(auditAction("account.purge")).toBe("Account deletion confirmed");
    expect(auditAction("account.purge", "de")).toBe("Löschen des Kontos bestätigt");
  });
  it("shortens user agents", () => {
    expect(shortUserAgent("Mozilla/5.0 (Windows NT 10.0; Win64; x64; rv:141.0) Gecko/20100101 Firefox/141.0")).toBe("Firefox 141 · Windows");
    expect(shortUserAgent("Mozilla/5.0 (Linux; Android 14) AppleWebKit/537.36 Chrome/140.0 Mobile Safari/537.36")).toBe("Chrome 140 · Android");
    expect(shortUserAgent("Mozilla/5.0 (iPhone; CPU iPhone OS 18_0 like Mac OS X) AppleWebKit/605.1.15 Version/18.0 Mobile/15E148 Safari/604.1")).toBe(
      "Safari 18 · iPhone",
    );
    expect(shortUserAgent("curl/8.9.1")).toBe("curl/8.9.1");
  });
});

/** The actions of the "What is recorded" table in the audit log guide: the
 * backticked family.verb names in the first cell of each row. */
function documentedActions(): string[] {
  const guide = readFileSync(resolve(dirname(fileURLToPath(import.meta.url)), "../../docs/guide/audit-log.md"), "utf8");
  const lines = guide.split(/\r?\n/);
  const start = lines.indexOf("| Action | When |");
  if (start < 0) return [];
  const out: string[] = [];
  for (const line of lines.slice(start + 2)) {
    if (!line.startsWith("|")) break;
    const first = line.split("|")[1] ?? "";
    out.push(...[...first.matchAll(/`([a-z0-9_]+\.[a-z0-9_]+)`/g)].map((m) => m[1]!));
  }
  return out;
}

describe("documented actions", () => {
  it("words every documented action in both languages", () => {
    const actions = documentedActions();
    expect(actions).toEqual(expect.arrayContaining(["auth.login", "storage.split", "instance.secret_key_accepted"]));
    expect(actions.length).toBeGreaterThan(80);
    const missing: string[] = [];
    for (const a of actions) {
      for (const l of ["en", "de"] as const) {
        const text = auditAction(a, l);
        if (text === "" || text === a) missing.push(`${a} (${l})`);
      }
    }
    expect(missing).toEqual([]);
  });
});
