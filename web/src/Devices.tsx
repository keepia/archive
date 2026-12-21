// Devices (#184, part 3): the apps signed in through the browser (device
// sign-in), in the profile's Devices tab and on a user's page for admins.
// Revoking needs no password (it only takes power away) but asks first.
import { useCallback, useEffect, useState } from "react";
import { Button, Table, TableBody, TableCell, TableContainer, TableHead, TableHeader, TableRow, Tag } from "@carbon/react";
import { DangerModal } from "./DangerModal";
import { deviceApi, type Device, type DeviceList } from "./deviceApi";
import { relativeTime, shortDate } from "./format";
import { t } from "./i18n";
import { ViewFallback } from "./lazyView";
import { FormError } from "./notices";

/** The app's name in the UI's language; another client as label (the server's name), else as it is. */
export function deviceClient(client: string, label = client): string {
  if (client === "archivum-mac") return t.deviceClientMac;
  if (client === "archivum-windows") return t.deviceClientWindows;
  return label;
}

/** One line under a device's name: the app, the state when it does not work, sign-in and last use. */
export function deviceDetails(d: Device): string {
  const parts = [deviceClient(d.client)];
  if (d.state !== "active") parts.push(t.deviceState(d.state));
  parts.push(t.deviceCreated(shortDate(d.createdAt)));
  parts.push(d.lastUsedAt ? t.deviceUsed(relativeTime(d.lastUsedAt)) : t.deviceNeverUsed);
  return parts.join(" · ");
}

/**
 * A Revoke button's name with its device ("Revoke Mac"): one label, so the
 * name is not a second text node of the row (a hidden span would be).
 */
const revokeLabel = (d: Device) => `${t.deviceRevoke} ${d.name}`;

/** Asks before a device is revoked, in a danger Modal. */
function RevokeDeviceModal({ device, cancel, confirm }: { device: Device; cancel: () => void; confirm: () => void }) {
  return (
    <DangerModal
      size="xs"
      modalHeading={t.deviceRevokeTitle(device.name)}
      primaryButtonText={t.deviceRevoke}
      secondaryButtonText={t.cancel}
      onRequestClose={cancel}
      onRequestSubmit={confirm}
    >
      <p>{t.deviceRevokeText}</p>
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
 * A list of devices with a revoke button for the active ones (a user's
 * page for admins); revoking asks in a danger Modal first.
 */
export function DeviceItems({ devices, revoke }: { devices: Device[]; revoke: (d: Device) => void }) {
  const { ask, modal } = useRevoke(revoke);
  return (
    <>
      <ul className="api-key-list">
        {devices.map((d) => (
          <li key={d.id} className={`api-key-list__item${d.state === "active" ? "" : " api-key-list__item--off"}`}>
            <div className="api-key-list__text">
              <span className="api-key-list__name">{d.name}</span>
              <span className="app-text-secondary app-text-small app-break-words">{deviceDetails(d)}</span>
            </div>
            {d.state === "active" && (
              <Button kind="danger--ghost" size="sm" aria-label={revokeLabel(d)} onClick={() => ask(d)}>
                {t.deviceRevoke}
              </Button>
            )}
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
 * when it was signed in and last used, and a revoke button for the active
 * ones (asks first).
 */
export function DeviceTable({ devices, revoke }: { devices: Device[]; revoke: (d: Device) => void }) {
  const { ask, modal } = useRevoke(revoke);
  return (
    <>
      <TableContainer className="profile-table">
        <Table aria-label={t.devices} size="md">
          <TableHead>
            <TableRow>
              <TableHeader>{t.colName}</TableHeader>
              <TableHeader>{t.deviceColClient}</TableHeader>
              <TableHeader>{t.colState}</TableHeader>
              <TableHeader>{t.deviceColCreated}</TableHeader>
              <TableHeader>{t.colLastUsed}</TableHeader>
              <TableHeader>
                <span className="cds--visually-hidden">{t.colActions}</span>
              </TableHeader>
            </TableRow>
          </TableHead>
          <TableBody>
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
                </TableCell>
                <TableCell>{shortDate(d.createdAt)}</TableCell>
                <TableCell>{d.lastUsedAt ? relativeTime(d.lastUsedAt) : t.deviceNeverUsed}</TableCell>
                <TableCell className="profile-table__action">
                  {d.state === "active" && (
                    <Button kind="danger--ghost" size="sm" aria-label={revokeLabel(d)} onClick={() => ask(d)}>
                      {t.deviceRevoke}
                    </Button>
                  )}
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

/**
 * The profile's Devices tab: what device sign-in is, what signs devices
 * out, and the own devices with Revoke.
 */
export function DeviceSection() {
  const [list, setList] = useState<DeviceList | null>(null);
  const [error, setError] = useState("");

  const load = useCallback(() => {
    deviceApi.list().then(
      (l) => {
        setList(l);
      },
      (err: unknown) => setError(t.failed(err instanceof Error ? err.message : String(err))),
    );
  }, []);
  useEffect(load, [load]);

  if (!list) return error ? <FormError text={error} /> : <ViewFallback inline />;

  const revoke = async (d: Device) => {
    setError("");
    try {
      await deviceApi.revoke(d.id);
    } catch (err) {
      setError(t.failed(err instanceof Error ? err.message : String(err)));
    }
    load();
  };

  return (
    <div className="profile-form">
      <p className="app-text-secondary">{t.devicesText}</p>
      <p className="app-text-secondary">{t.devicesSignedOutOn}</p>
      {list.devices.length === 0 ? (
        <p className="app-text-secondary">{t.deviceNone}</p>
      ) : (
        <DeviceTable devices={list.devices} revoke={(d) => void revoke(d)} />
      )}
      <FormError text={error} />
    </div>
  );
}
