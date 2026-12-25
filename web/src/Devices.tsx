// Devices (#184, part 3): the apps signed in through the browser (device
// sign-in), in the profile's Devices tab and on a user's page for admins.
// Revoking needs no password (it only takes power away) but asks first. A
// device that is signed out with a locked offline copy has a button that
// requests the copy's deletion instead (pklnx/archivum#283).
import { useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState, type ReactNode } from "react";
import { flushSync } from "react-dom";
import { Button, Table, TableBody, TableCell, TableContainer, TableHead, TableHeader, TableRow, Tag } from "@carbon/react";
import { DangerModal } from "./DangerModal";
import { deviceApi, type Device, type DeviceList } from "./deviceApi";
import { day, relativeTime, shortDate } from "./format";
import { t } from "./i18n";
import { ViewFallback } from "./lazyView";
import { FormError } from "./notices";

/** The app's name in the UI's language; another client as label (the server's name), else as it is. */
export function deviceClient(client: string, label = client): string {
  if (client === "archivum-mac") return t.deviceClientMac;
  if (client === "archivum-windows") return t.deviceClientWindows;
  return label;
}

/** One line under a device's name: the app, the state when it does not work, sign-in, last use, and the offline copy's last check if there was one. */
export function deviceDetails(d: Device): string {
  const parts = [deviceClient(d.client)];
  if (d.state !== "active") parts.push(t.deviceState(d.state));
  parts.push(t.deviceCreated(shortDate(d.createdAt)));
  parts.push(d.lastUsedAt ? t.deviceUsed(relativeTime(d.lastUsedAt)) : t.deviceNeverUsed);
  if (d.lastFeedAt) parts.push(t.deviceChecked(relativeTime(d.lastFeedAt)));
  return parts.join(" · ");
}

/** Whether a device's row has a button: Revoke, or Delete offline copy. */
const hasAction = (d: Device) => d.state === "active" || d.copyLocked;

/** A device's button's ref by its id. */
type ButtonRef = (id: number) => (el: HTMLButtonElement | null) => void;

/**
 * The button of a device: Revoke while it is active, Delete offline copy
 * while its copy is locked, else none. Its name has the device ("Revoke
 * Mac"): one label, so the name is not a second text node of the row (a
 * hidden span would be).
 */
function DeviceAction({ device: d, buttonRef, ask }: { device: Device; buttonRef?: ButtonRef; ask: (d: Device) => void }) {
  if (!hasAction(d)) return null;
  const text = d.copyLocked ? t.deviceDeleteCopy : t.deviceRevoke;
  return (
    <Button ref={buttonRef?.(d.id)} className={d.copyLocked ? "device-copy-button" : undefined} kind="danger--ghost" size="sm" aria-label={`${text} ${d.name}`} onClick={() => ask(d)}>
      {text}
    </Button>
  );
}

/** Asks before a device is revoked or its locked offline copy deleted, in a danger Modal. */
function RevokeDeviceModal({ device, cancel, confirm }: { device: Device; cancel: () => void; confirm: () => void }) {
  const copy = device.copyLocked;
  return (
    <DangerModal
      size="xs"
      modalHeading={copy ? t.deviceDeleteCopyTitle(device.name) : t.deviceRevokeTitle(device.name)}
      primaryButtonText={copy ? t.deviceDeleteCopyConfirm : t.deviceRevoke}
      secondaryButtonText={t.cancel}
      onRequestClose={cancel}
      onRequestSubmit={confirm}
    >
      <p>{copy ? t.deviceDeleteCopyText(day(device.expiresAt)) : t.deviceRevokeText}</p>
    </DangerModal>
  );
}

/** The revoke confirmation for a list or table of devices: which device is asked about. */
function useRevoke(revoke: (d: Device) => void) {
  const [asking, setAsking] = useState<Device | null>(null);
  const modal = asking && (
    <RevokeDeviceModal
      device={asking}
      cancel={() => setAsking(null)}
      confirm={() => {
        const d = asking;
        setAsking(null);
        revoke(d);
      }}
    />
  );
  return { ask: setAsking, modal };
}

/**
 * A list of devices with their buttons (DeviceAction; a user's page for
 * admins); each asks in a danger Modal first.
 */
export function DeviceItems({ devices, revoke, buttonRef }: { devices: Device[]; revoke: (d: Device) => void; buttonRef?: ButtonRef }) {
  const { ask, modal } = useRevoke(revoke);
  return (
    <>
      <ul className="api-key-list">
        {devices.map((d) => (
          <li key={d.id} className={`api-key-list__item${d.state === "active" ? "" : " api-key-list__item--off"}`}>
            <div className="api-key-list__text">
              <span className="api-key-list__name">{d.name}</span>
              <span className="app-text-secondary app-text-small app-break-words">{deviceDetails(d)}</span>
              {d.copyDeletionRequested && <span className="app-text-secondary app-text-small">{t.deviceCopyDeletionRequested}</span>}
            </div>
            <DeviceAction device={d} buttonRef={buttonRef} ask={ask} />
          </li>
        ))}
      </ul>
      {modal}
    </>
  );
}

const stateTag: Record<string, "green" | "gray" | "red"> = { active: "green", expired: "gray", revoked: "red" };

/**
 * The user's own devices in the profile, as a table: the app, the state,
 * when it was signed in, last used and last checked its offline copy, and its
 * button (DeviceAction; asks first).
 */
export function DeviceTable({ devices, revoke, buttonRef }: { devices: Device[]; revoke: (d: Device) => void; buttonRef?: ButtonRef }) {
  const { ask, modal } = useRevoke(revoke);
  return (
    <>
      <TableContainer className="profile-table app-row-actions">
        <Table aria-label={t.devices} size="md">
          <TableHead>
            <TableRow>
              <TableHeader>{t.colName}</TableHeader>
              <TableHeader>{t.deviceColClient}</TableHeader>
              <TableHeader>{t.colState}</TableHeader>
              <TableHeader>{t.deviceColCreated}</TableHeader>
              <TableHeader>{t.colLastUsed}</TableHeader>
              <TableHeader>{t.deviceColChecked}</TableHeader>
              <TableHeader>
                <span className="cds--visually-hidden">{t.colActions}</span>
              </TableHeader>
            </TableRow>
          </TableHead>
          {/* Not live: the section's status line says what a revoke did, with
              the device's name; a live body would read the changed state
              without it, a second announcement. */}
          <TableBody aria-live="off">
            {devices.map((d) => (
              <TableRow key={d.id} className={d.state === "active" ? undefined : "profile-table__row--off"}>
                <TableCell>
                  <span className="profile-table__name">{d.name}</span>
                </TableCell>
                <TableCell>{deviceClient(d.client)}</TableCell>
                <TableCell>
                  <Tag size="sm" type={stateTag[d.state] ?? "gray"}>
                    {t.deviceState(d.state)}
                  </Tag>
                  {d.copyDeletionRequested && <span className="device-note app-text-secondary app-text-small">{t.deviceCopyDeletionRequested}</span>}
                </TableCell>
                <TableCell>{shortDate(d.createdAt)}</TableCell>
                <TableCell>{d.lastUsedAt ? relativeTime(d.lastUsedAt) : t.deviceNeverUsed}</TableCell>
                <TableCell>{d.lastFeedAt ? relativeTime(d.lastFeedAt) : t.never}</TableCell>
                <TableCell className="profile-table__action">
                  <DeviceAction device={d} buttonRef={buttonRef} ask={ask} />
                </TableCell>
              </TableRow>
            ))}
          </TableBody>
        </Table>
      </TableContainer>
      {modal}
    </>
  );
}

/** A device as shown after its button did its work, until the list is reloaded. */
function acted(d: Device): Device {
  if (d.copyLocked) return { ...d, copyLocked: false, copyDeletionRequested: true };
  return d.state === "active" ? { ...d, state: "revoked" } : d;
}

/** No list yet: one array for every render, so the reset below does not run each time. */
const noDevices: Device[] = [];
/** The marker of a running Revoke all in the pending set. */
const all = "all";

/** Whether the focus was lost: on the body (a removed button's) or nowhere. */
const focusLost = () => document.activeElement === null || document.activeElement === document.body;

/**
 * Revoking devices in a list (pklnx/archivum#223), shared by the profile
 * and a user's page. Each revoke is said in the section's status line,
 * which comes with the first confirm and stays, so it is in place before
 * its text: cleared at the confirm, set on success with the device's (or
 * the user's) name. The deletion of a locked offline copy
 * (pklnx/archivum#283) runs the same way: the same request, its own words.
 * On success the device is shown revoked (the copy's deletion requested) at
 * once and the focus, if its button took it along, goes to the next device's
 * button, else the previous one's, else to the section's name. The list is
 * reloaded after every revoke, also a failed one; a focus lost with what
 * the reload took away (a button, or the whole list when the reload fails)
 * goes to the section's name. A focus the user moved elsewhere (another
 * device's dialog) stays. A revoke of a device already being revoked, and
 * Revoke all while any revoke runs, are ignored; buttons are never disabled.
 *
 * devices: the loaded list (null while loading); reload: loads it again;
 * name: the section's name to focus (a heading, the profile's tab); fail:
 * shows a failure, or clears it with null.
 */
export function useDeviceRevokes({
  devices,
  reload,
  name,
  fail,
}: {
  devices: Device[] | null;
  reload: () => Promise<unknown>;
  name: () => HTMLElement | null;
  fail: (err: unknown) => void;
}): {
  shown: Device[];
  buttonRef: ButtonRef;
  revoke: (d: Device, request: () => Promise<unknown>) => Promise<void>;
  revokeAll: (user: string, request: () => Promise<unknown>) => Promise<void>;
  status: ReactNode;
} {
  const list = devices ?? noDevices;
  // Devices revoked (or their copy's deletion requested) here until the
  // reloaded list shows it.
  const [off, setOff] = useState<ReadonlySet<number>>(() => new Set());
  // Emptied with the list, not after it: an answer that comes right after a
  // reload adds its device to the emptied set, not to one about to be emptied.
  useLayoutEffect(() => setOff(new Set()), [list]);
  const shown = useMemo(
    () => (off.size === 0 ? list : list.map((d) => (off.has(d.id) ? acted(d) : d))),
    [list, off],
  );
  // The list as last shown, read when an answer comes (not the list of
  // the render that confirmed): concurrent revokes see each other.
  const shownRef = useRef(shown);
  useLayoutEffect(() => {
    shownRef.current = shown;
  }, [shown]);
  const [speaking, setSpeaking] = useState(false);
  const [done, setDone] = useState("");
  // The revokes that run: from the confirm until the list is reloaded.
  const pending = useRef(new Set<number | typeof all>());
  // Counts the finished revokes. It is set after what the reload set (the
  // list or an error), so React shows that before or together with it, and
  // the effect sees where the focus is then. Right after the awaited reload
  // would be too early: its result is not yet shown. While another revoke
  // runs, the focus is left to it: its answer may still find a neighbour,
  // and it ends with this check too.
  const [finished, setFinished] = useState(0);
  useLayoutEffect(() => {
    if (finished > 0 && pending.current.size === 0 && focusLost()) name()?.focus();
    // Only after a revoke (name is a new function each render).
  }, [finished]);
  const buttons = useRef(new Map<number, HTMLButtonElement>());
  const buttonRef = useCallback<ButtonRef>(
    (id) => (el) => {
      if (el) buttons.current.set(id, el);
      else buttons.current.delete(id);
    },
    [],
  );

  const run = async (key: number | typeof all, request: () => Promise<unknown>, succeeded: () => void) => {
    pending.current.add(key);
    setSpeaking(true);
    setDone("");
    fail(null);
    try {
      try {
        await request();
      } catch (err) {
        fail(err);
        await reload();
        return;
      }
      succeeded();
      await reload();
    } finally {
      pending.current.delete(key);
      setFinished((n) => n + 1);
    }
  };

  const revoke = (d: Device, request: () => Promise<unknown>) => {
    if (pending.current.has(d.id) || pending.current.has(all)) return Promise.resolve();
    return run(d.id, request, () => {
      flushSync(() => {
        setOff((o) => new Set(o).add(d.id));
        setDone(d.copyLocked ? t.deviceCopyWillBeDeleted(d.name) : t.deviceRevoked(d.name));
      });
      if (!focusLost()) return;
      const now = shownRef.current;
      const at = now.findIndex((x) => x.id === d.id);
      const next = now.slice(at + 1).find(hasAction) ?? now.slice(0, Math.max(at, 0)).reverse().find(hasAction);
      ((next && buttons.current.get(next.id)) ?? name())?.focus();
    });
  };

  const revokeAll = (user: string, request: () => Promise<unknown>) => {
    if (pending.current.size > 0) return Promise.resolve();
    return run(all, request, () => {
      flushSync(() => {
        setOff(new Set(shownRef.current.filter(hasAction).map((d) => d.id)));
        setDone(t.deviceRevokedAll(user));
      });
      if (focusLost()) name()?.focus();
    });
  };

  const status = speaking && (
    <p role="status" className="app-text-secondary device-status">
      {done}
    </p>
  );
  return { shown, buttonRef, revoke, revokeAll, status };
}

/**
 * The profile's Devices tab: what device sign-in is, what signs devices
 * out, and the own devices with Revoke.
 */
export function DeviceSection() {
  const [list, setList] = useState<DeviceList | null>(null);
  const [error, setError] = useState("");
  const root = useRef<HTMLDivElement>(null);

  const load = useCallback(
    () =>
      deviceApi.list().then(
        (l) => {
          setList(l);
        },
        (err: unknown) => setError(t.failed(err instanceof Error ? err.message : String(err))),
      ),
    [],
  );
  useEffect(() => {
    void load();
  }, [load]);
  const { shown, buttonRef, revoke, status } = useDeviceRevokes({
    devices: list?.devices ?? null,
    reload: load,
    // The panel has no heading: its tab ("Devices") names it.
    name: () => {
      const tab = root.current?.closest("[role=tabpanel]")?.getAttribute("aria-labelledby");
      return tab ? document.getElementById(tab) : null;
    },
    fail: (err) => setError(err === null ? "" : t.failed(err instanceof Error ? err.message : String(err))),
  });

  if (!list) return error ? <FormError text={error} /> : <ViewFallback inline />;

  return (
    <div className="profile-form profile-form--devices" ref={root}>
      <p className="app-text-secondary">{t.devicesText}</p>
      <p className="app-text-secondary">{t.devicesSignedOutOn}</p>
      {shown.length === 0 ? (
        <p className="app-text-secondary">{t.deviceNone}</p>
      ) : (
        <DeviceTable devices={shown} buttonRef={buttonRef} revoke={(d) => void revoke(d, () => deviceApi.revoke(d.id))} />
      )}
      {status}
      <FormError text={error} />
    </div>
  );
}
