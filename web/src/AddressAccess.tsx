import { useEffect, useId, useLayoutEffect, useRef, useState, type FormEvent } from "react";
import { flushSync } from "react-dom";
import { Button, Table, TableBody, TableCell, TableContainer, TableHead, TableHeader, TableRow, Tag, TextInput } from "@carbon/react";
import { ApiError, type Account, type AddressAccess, type ReaderAddress } from "./api";
import { addressApi, type AccessPeriod } from "./addressApi";
import { addressText, breakable, periodText } from "./addressText";
import { Notice } from "./accountParts";
import { DateRange, type PickerHandle } from "./DateRange";
import { dayOfDate, formatCount } from "./format";
import { t } from "./i18n";

// Access by address (pklnx/archivum#128): the section on the page of an
// own smtp (journal) account, and the reader's addresses in "Shared with
// you". Only the Accounts chunk imports this module.

/**
 * The order of the days as the user typed them. DateRange sorts a range
 * whose last day is before its first (the range mode of Carbon's picker);
 * here that would widen the access, so the form refuses it (errPeriod).
 * The fields' text is kept at each input, before DateRange sorts it when
 * the fields are left or committed.
 */
function useTypedOrder(ids: { start: string; end: string }, picker: { current: PickerHandle | null }) {
  const typed = useRef<{ from: string; until: string } | null>(null);
  // Each refusal shows the picker anew (its key): DateRange keeps the sorted
  // text in its fields while its props stay the same. The focus then goes
  // to Received until, the field to correct.
  const [refusals, setRefusals] = useState(0);
  useLayoutEffect(() => {
    if (!refusals) return;
    document.getElementById(ids.end)?.focus();
    picker.current?.calendar?.close();
  }, [refusals, ids.end, picker]);
  const field = (id: string) => document.getElementById(id) as HTMLInputElement | null;
  const onInput = (e: FormEvent) => {
    const from = field(ids.start);
    const until = field(ids.end);
    if (!from || !until || (e.target !== from && e.target !== until)) return;
    typed.current = { from: from.value, until: until.value };
  };
  /** Whether DateRange applies the typed days swapped: the until typed before the from. */
  const swapped = (start: string, end: string): { from: string } | null => {
    const was = typed.current;
    typed.current = null;
    const fp = picker.current?.calendar as (NonNullable<PickerHandle["calendar"]> & { config: { dateFormat?: string } }) | null | undefined;
    if (!was || !fp || !start || !end) return null;
    const day = (text: string) => {
      if (!text.trim()) return "";
      const errorHandler = fp.config.errorHandler;
      fp.config.errorHandler = () => {};
      try {
        const d = fp.parseDate(text.trim(), fp.config.dateFormat ?? "m/d/Y");
        return d && !Number.isNaN(d.getTime()) ? dayOfDate(d) : "";
      } finally {
        fp.config.errorHandler = errorHandler;
      }
    };
    const from = day(was.from);
    const until = day(was.until);
    if (!(from && until && until < from && start === until && end === from)) return null;
    setRefusals((n) => n + 1);
    return { from };
  };
  return { onInput, swapped, key: refusals };
}

/** Today in UTC, "YYYY-MM-DD": periods are whole days in UTC. */
export function todayUTC(now = new Date()): string {
  return now.toISOString().slice(0, 10);
}

/** Whether two periods share a day; an open end reaches every later day. */
function overlaps(p: AccessPeriod, q: AccessPeriod): boolean {
  return (q.until === null || p.from <= q.until) && (p.until === null || q.from <= p.until);
}

const normal = (s: string) => s.trim().toLowerCase();

/** Where a refusal shows: under a field of the form, or under the form. */
type ErrorAt = { field: "user" | "address" | "form"; text: string };

/**
 * What the server's answer to an entry means for the owner (the 409 codes
 * one to one, a 400 by what was wrong). user: the name typed, for the 404
 * of an unknown user or one of another group, which reads alike.
 */
export function accessError(err: unknown, user?: string): ErrorAt {
  const a = addressText();
  if (err instanceof ApiError) {
    if (err.status === 404 && user !== undefined) return { field: "user", text: t.shareNoUser(user) };
    if (err.status === 409) {
      switch (err.body.code) {
        case "not_smtp":
          return { field: "form", text: a.errNotSmtp };
        case "removed":
          return { field: "form", text: a.errRemoved };
        case "owner":
          return { field: "user", text: a.errSelf };
        case "auditor":
          return { field: "user", text: a.errAuditor };
        case "receiving":
          return { field: "address", text: a.errReceiving };
        case "overlap":
          return { field: "address", text: a.errOverlap };
        case "limit":
          return { field: "form", text: a.errLimit };
        case "changed":
          return { field: "form", text: a.errChanged };
        case "widen":
          return { field: "form", text: a.errWiden };
      }
    }
    if (err.status === 400 && err.message.startsWith("invalid address")) return { field: "address", text: a.errAddress };
    if (err.status === 400 && err.message.startsWith("the last day")) return { field: "form", text: a.errPeriod };
  }
  return { field: "form", text: t.failed(err instanceof Error ? err.message : String(err)) };
}

/** The other users that hold the address in a period overlapping p. */
function othersOverlapping(entries: AddressAccess[], user: string, address: string, p: AccessPeriod): AddressAccess[] {
  const addr = normal(address);
  const name = normal(user);
  return entries.filter((e) => e.address === addr && normal(e.user) !== name && overlaps(e, p));
}

/**
 * The section "Access by address" on the page of an own smtp account
 * (pklnx/archivum#128, built like SharesSection): who reads the journal
 * mail of which address in which period, with Edit (the period, in place)
 * and Remove, and the form that adds an entry. A removed account lists its
 * entries to shorten or remove them, without the form. Each change is said
 * in the section's status line, which comes with the first action and
 * stays, so it is in place before its text and the change is announced.
 * After Remove the focus goes to the next row's Remove (the previous one's
 * for the last row), or with no row left to the user field, or to the
 * heading on a removed account; after Edit back to the row's Edit.
 */
export function AddressAccessSection({ account: acc, reload }: { account: Account; reload: () => void }) {
  const a = addressText();
  const id = useId();
  const [user, setUser] = useState("");
  const [address, setAddress] = useState("");
  const [period, setPeriod] = useState<{ start: string; end: string }>(() => ({ start: todayUTC(), end: "" }));
  const [tried, setTried] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<ErrorAt | null>(null);
  const [done, setDone] = useState("");
  // The status line comes with the first action and stays, so it is in
  // place before its text: a status that appears with its text may not be
  // announced.
  const [speaking, setSpeaking] = useState(false);
  const [editing, setEditing] = useState<number | null>(null);
  // Entries removed or changed here, until the reloaded account shows it:
  // the focus moves at once, never to a row about to go.
  const [gone, setGone] = useState<ReadonlySet<number>>(() => new Set());
  const [changed, setChanged] = useState<ReadonlyMap<number, AddressAccess>>(() => new Map());
  const heading = useRef<HTMLHeadingElement>(null);
  const userField = useRef<HTMLInputElement>(null);
  const addressField = useRef<HTMLInputElement>(null);
  const picker = useRef<PickerHandle | null>(null);
  // A last day typed before the first: refused, not sorted (useTypedOrder).
  const [reversed, setReversed] = useState(false);
  const order = useTypedOrder({ start: `${id}-from`, end: `${id}-until` }, picker);
  const removeButtons = useRef(new Map<number, HTMLButtonElement>());
  const editButtons = useRef(new Map<number, HTMLButtonElement>());

  const loaded = acc.addressAccess;
  useEffect(() => setChanged(new Map()), [loaded]);
  const entries = (loaded ?? []).filter((e) => !gone.has(e.id)).map((e) => changed.get(e.id) ?? e);
  const editingEntry = entries.find((e) => e.id === editing);
  const fromMissing = tried && !period.start;
  const p: AccessPeriod = { from: period.start, until: period.end || null };
  const warn = !acc.removed && address.trim() !== "" && user.trim() !== "" && period.start !== "" && othersOverlapping(entries, user, address, p).length > 0;

  const add = async (e?: FormEvent) => {
    e?.preventDefault();
    if (busy) return;
    const name = user.trim();
    if (reversed) {
      document.getElementById(`${id}-until`)?.focus();
      picker.current?.calendar?.close();
      return;
    }
    if (!period.start) {
      // The hint first, so the focused field is described by it (#213).
      flushSync(() => setTried(true));
      document.getElementById(`${id}-from`)?.focus();
      // The focus opens the calendar, which would cover the hint.
      picker.current?.calendar?.close();
      return;
    }
    setTried(true);
    setBusy(true);
    setSpeaking(true);
    setError(null);
    setDone("");
    try {
      const entry = await addressApi.add(acc.name, name, address.trim(), p);
      setDone(a.added(entry.user, entry.address));
      setUser("");
      setAddress("");
      setPeriod({ start: todayUTC(), end: "" });
      setReversed(false);
      setTried(false);
      userField.current?.focus();
    } catch (err) {
      const at = accessError(err, name);
      setError(at);
      (at.field === "address" ? addressField : userField).current?.focus();
    } finally {
      setBusy(false);
      reload();
    }
  };

  // Row buttons are never disabled while a request runs: a disabled
  // button loses the focus (to the body); a second press waits instead.
  const remove = async (entry: AddressAccess) => {
    if (busy) return;
    setBusy(true);
    setSpeaking(true);
    setError(null);
    setDone("");
    // Where the focus goes once the row is gone: the next row's Remove, the
    // previous one's after the last row.
    const at = entries.findIndex((x) => x.id === entry.id);
    const next = entries[at + 1] ?? entries[at - 1];
    try {
      await addressApi.remove(entry.id);
      flushSync(() => {
        setGone((g) => new Set(g).add(entry.id));
        if (editing === entry.id) setEditing(null);
        setDone(a.removed(entry.user, entry.address));
      });
      const target = next ? removeButtons.current.get(next.id) : (acc.removed ? null : userField.current);
      (target ?? heading.current)?.focus();
    } catch (err) {
      setError(accessError(err));
    } finally {
      setBusy(false);
      reload();
    }
  };

  const closeEdit = (entryId: number) => {
    flushSync(() => setEditing(null));
    editButtons.current.get(entryId)?.focus();
  };

  return (
    <section className="page__section" aria-labelledby={id}>
      <h2 id={id} ref={heading} tabIndex={-1} className="type-heading-03 app-page-title">
        {a.title}
      </h2>
      <p className="app-text-secondary">{a.note}</p>
      {acc.removed && <p className="app-text-secondary">{a.removedNote}</p>}
      <p className="app-text-secondary">{a.coverage}</p>
      {acc.addressKeysLeft !== undefined && <Notice kind="info" text={a.waiting(formatCount(acc.addressKeysLeft))} />}
      {entries.length === 0 ? (
        <p>{a.none}</p>
      ) : (
        <TableContainer className="address-access__table app-table">
          <Table aria-label={a.title} size="lg">
            <TableHead>
              <TableRow>
                <TableHeader>{a.colUser}</TableHeader>
                <TableHeader className="app-wide-only">{a.colAddress}</TableHeader>
                <TableHeader className="app-wide-only">{a.colPeriod}</TableHeader>
                <TableHeader>
                  <span className="cds--visually-hidden">{t.colActions}</span>
                </TableHeader>
              </TableRow>
            </TableHead>
            <TableBody>
              {entries.map((e) => {
                const address = (
                  <>
                    <span>{breakable(e.address)}</span>
                    {e.shared && (
                      <>
                        <Tag size="sm" type="gray">
                          {a.sharedTag}
                        </Tag>
                        <span className="app-text-secondary app-text-small">{a.sharedHint(sharedCount(entries, e.address))}</span>
                      </>
                    )}
                  </>
                );
                return (
                  <TableRow key={e.id}>
                    <TableHeader scope="row">
                      <span className="address-access__lines">
                        <span>{e.user}</span>
                        {/* Below 42rem the address and the period are lines under the user. */}
                        <span className="address-access__lines app-narrow-only">
                          {address}
                          <span className="app-text-secondary">{periodText(e.from, e.until)}</span>
                        </span>
                      </span>
                    </TableHeader>
                    <TableCell className="app-wide-only">
                      <span className="address-access__lines">{address}</span>
                    </TableCell>
                    <TableCell className="app-wide-only">{periodText(e.from, e.until)}</TableCell>
                    <TableCell>
                      <span className="address-access__actions">
                        <Button
                          ref={(el: HTMLButtonElement | null) => {
                            if (el) editButtons.current.set(e.id, el);
                            else editButtons.current.delete(e.id);
                          }}
                          kind="ghost"
                          size="sm"
                          aria-label={a.editLabel(e.user, e.address)}
                          aria-expanded={editing === e.id}
                          onClick={() => {
                            setError(null);
                            setDone("");
                            setSpeaking(true);
                            setEditing(e.id);
                          }}
                        >
                          {t.edit}
                        </Button>
                        <Button
                          ref={(el: HTMLButtonElement | null) => {
                            if (el) removeButtons.current.set(e.id, el);
                            else removeButtons.current.delete(e.id);
                          }}
                          kind="ghost"
                          size="sm"
                          aria-label={a.removeLabel(e.user, e.address)}
                          onClick={() => void remove(e)}
                        >
                          {t.remove}
                        </Button>
                      </span>
                    </TableCell>
                  </TableRow>
                );
              })}
            </TableBody>
          </Table>
        </TableContainer>
      )}
      {/* Near the rows it is about, so it is on screen after Edit or Remove (a phone too). */}
      {speaking && (
        <p role="status" className="app-text-secondary address-access__status">
          {done}
        </p>
      )}
      {editingEntry && (
        <PeriodForm
          key={editingEntry.id}
          entry={editingEntry}
          entries={entries}
          cancel={() => closeEdit(editingEntry.id)}
          saved={(entry) => {
            flushSync(() => {
              setChanged((m) => new Map(m).set(entry.id, entry));
              setError(null);
              setDone(a.changed);
            });
            closeEdit(entry.id);
            reload();
          }}
        />
      )}
      {!acc.removed && (
        <form className="address-access__form" onSubmit={(e) => void add(e)} noValidate>
          <div className="address-access__fields">
            <TextInput
              ref={userField}
              id={`${id}-user`}
              labelText={t.userName}
              value={user}
              autoCapitalize="none"
              autoComplete="off"
              spellCheck={false}
              invalid={error?.field === "user"}
              invalidText={error?.field === "user" ? error.text : ""}
              onChange={(e) => {
                setUser(e.target.value);
                if (error?.field === "user") setError(null);
              }}
            />
            <TextInput
              ref={addressField}
              id={`${id}-address`}
              type="email"
              labelText={a.address}
              value={address}
              autoCapitalize="none"
              autoComplete="off"
              spellCheck={false}
              invalid={error?.field === "address"}
              invalidText={error?.field === "address" ? error.text : ""}
              onChange={(e) => {
                setAddress(e.target.value);
                if (error?.field === "address") setError(null);
              }}
            />
          </div>
          <div className="grant-section" onInputCapture={order.onInput}>
            <DateRange
              key={order.key}
              ids={{ start: `${id}-from`, end: `${id}-until` }}
              labels={{ start: a.from, end: a.until }}
              start={period.start}
              end={period.end}
              onChange={(start, end) => {
                // The typed last day is dropped, so the fields never show
                // a period that was not typed; Add stays refused until the
                // days change again.
                const swap = order.swapped(start, end);
                setReversed(!!swap);
                setPeriod(swap ? { start: swap.from, end: "" } : { start, end });
              }}
              pickerRef={picker}
              openStart
              startInvalid={fromMissing ? a.errFrom : ""}
            />
            <p className="app-text-secondary app-text-small">{a.fromHelp}</p>
            <p className="app-text-secondary app-text-small">{a.untilHelp}</p>
          </div>
          {warn && <Notice kind="warning" text={a.overlapWarning} />}
          {reversed && (
            <p role="alert" className="app-text-error">
              {a.errPeriod}
            </p>
          )}
          {error?.field === "form" && (
            <p role="alert" className="app-text-error">
              {error.text}
            </p>
          )}
          <div>
            <Button type="submit" kind="tertiary" size="md" disabled={busy || user.trim() === "" || address.trim() === ""}>
              {a.add}
            </Button>
          </div>
        </form>
      )}
      {acc.removed && error && (
        <p role="alert" className="app-text-error">
          {error.text}
        </p>
      )}
    </section>
  );
}

/** How many users hold the address in periods that overlap another's (the shared entries). */
function sharedCount(entries: AddressAccess[], address: string): number {
  return new Set(entries.filter((e) => e.address === address && e.shared).map((e) => normal(e.user))).size;
}

/**
 * The period of one entry, changed under the table (a form inside a row
 * would be as wide as the scrolling table, not the screen): Save and
 * Cancel. On a removed account the server takes only a shorter period
 * (errWiden otherwise).
 */
function PeriodForm({ entry, entries, cancel, saved }: {
  entry: AddressAccess;
  entries: AddressAccess[];
  cancel: () => void;
  saved: (entry: AddressAccess) => void;
}) {
  const a = addressText();
  const id = useId();
  const [period, setPeriod] = useState({ start: entry.from, end: entry.until ?? "" });
  const [tried, setTried] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const [reversed, setReversed] = useState(false);
  const picker = useRef<PickerHandle | null>(null);
  const order = useTypedOrder({ start: `${id}-from`, end: `${id}-until` }, picker);
  useLayoutEffect(() => {
    document.getElementById(`${id}-from`)?.focus();
    picker.current?.calendar?.close();
  }, [id]);
  const p: AccessPeriod = { from: period.start, until: period.end || null };
  const warn = period.start !== "" && othersOverlapping(entries, entry.user, entry.address, p).length > 0;

  // Save and Cancel are never disabled while the request runs: a disabled
  // button loses the focus (to the body), also when the server refuses and
  // the alert appears; a second press waits instead.
  const save = async (e?: FormEvent) => {
    e?.preventDefault();
    if (busy) return;
    if (reversed) {
      document.getElementById(`${id}-until`)?.focus();
      picker.current?.calendar?.close();
      return;
    }
    if (!period.start) {
      flushSync(() => setTried(true));
      document.getElementById(`${id}-from`)?.focus();
      picker.current?.calendar?.close();
      return;
    }
    setBusy(true);
    setError("");
    try {
      saved(await addressApi.change(entry.id, p));
    } catch (err) {
      setError(accessError(err).text);
      setBusy(false);
    }
  };

  return (
    <form id={`${id}-form`} className="address-access__edit" aria-label={a.editLabel(entry.user, entry.address)} onSubmit={(e) => void save(e)} noValidate>
      {/* Which entry: the row stays in the table above. */}
      <h3 className="address-access__edit-title">
        {entry.user} · {breakable(entry.address)}
      </h3>
      <div onInputCapture={order.onInput}>
        <DateRange
          key={order.key}
          ids={{ start: `${id}-from`, end: `${id}-until` }}
          labels={{ start: a.from, end: a.until }}
          start={period.start}
          end={period.end}
          onChange={(start, end) => {
            const swap = order.swapped(start, end);
            setReversed(!!swap);
            setPeriod(swap ? { start: swap.from, end: "" } : { start, end });
          }}
          pickerRef={picker}
          openStart
          startInvalid={tried && !period.start ? a.errFrom : ""}
        />
      </div>
      <p className="app-text-secondary app-text-small">{a.untilHelp}</p>
      {warn && <Notice kind="warning" text={a.overlapWarning} />}
      {(reversed || error) && (
        <p role="alert" className="app-text-error">
          {reversed ? a.errPeriod : error}
        </p>
      )}
      <div className="address-access__actions">
        <Button type="submit" kind="tertiary" size="sm">
          {t.save}
        </Button>
        <Button kind="ghost" size="sm" onClick={() => !busy && cancel()}>
          {t.cancel}
        </Button>
      </div>
    </form>
  );
}

/**
 * The reader's addresses on a journal account read by address, in
 * "Shared with you": each with its period, and a note when others hold it
 * too.
 */
export function ReaderAddresses({ addresses }: { addresses: ReaderAddress[] }) {
  const a = addressText();
  return (
    <ul className="address-access__reader" aria-label={a.yourAddresses}>
      {addresses.map((x) => (
        <li key={`${x.address} ${x.from}`}>
          <span>{breakable(x.address)}</span> <span className="app-text-secondary">{periodText(x.from, x.until)}</span>
          {x.shared && <span className="app-text-secondary app-text-small address-access__note">{a.othersToo}</span>}
        </li>
      ))}
    </ul>
  );
}
