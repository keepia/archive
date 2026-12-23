import { useEffect, useId, useRef, useState, type FormEvent } from "react";
import { Button, ProgressBar, Tag } from "@carbon/react";
import { PasswordInput, TextInput } from "./fields";
import { Locked } from "@carbon/icons-react";
import { accountsApi, ApiError, retryAfter, type Account, type EncryptionProgress } from "./api";
import { AppModal, DangerModal, HiddenSubmit } from "./DangerModal";
import { encryptionText } from "./encryptionText";
import { formatCount } from "./format";
import { t } from "./i18n";

// An account's content encryption on the Accounts pages (pklnx/archivum#111,
// part 3c of #51; plan of #22, sections 8 and 10): its state as a tag in the
// list and on the account's page, and on the page a section with the state,
// the background work's progress and why it waits, and the switch.
//
// The user's page of the Users page (pklnx/archivum#118) lists another
// user's accounts for an admin, with Switch on… only: SwitchOnModal with
// owner, sent as ?owner=.
//
// Who may switch (maintainer decision 2 on #22): the Accounts pages list the
// user's own accounts, so the user is the owner here. Switching on: the
// owner of an account with storage of its own, or an admin (the account then
// gets its own storage first); an owner whose account shares its group's
// storage gets a note instead of the button. Switching off: only the owner,
// in a danger dialog with the step-up (the password and, with 2FA, a code)
// and the account's name typed in; never while the customer group locks it
// (the button is disabled, with a note).

/** The account's encryption state; absent reads as off. */
export const encryptionOf = (a: Pick<Account, "encryption">) => a.encryption ?? "off";

/** Whether the typed confirmation of switching off names the account: the exact name. */
export function nameMatches(typed: string, name: string): boolean {
  return typed.trim() === name;
}

/** The tag of an encrypted account, or of one being switched; nothing while it is off. */
export function EncryptionTag({ account: a }: { account: Pick<Account, "encryption" | "removed"> }) {
  const e = encryptionText();
  const state = encryptionOf(a);
  if (state === "off") return null;
  const text = state === "on" ? e.tagOn : state === "enabling" ? e.tagEnabling : e.tagDisabling;
  return (
    <Tag size="sm" type={state === "disabling" ? "warm-gray" : "cool-gray"} renderIcon={Locked}>
      {text}
    </Tag>
  );
}

/** Why the background work waits, as a sentence; null while it does not. */
export function waitingText(p: EncryptionProgress): string | null {
  const e = encryptionText();
  const n = formatCount(p.waitingRows);
  switch (p.waiting) {
    case "separation":
      return e.waitingSeparation(n);
    case "split":
      return e.waitingSplit(n);
    case "file":
      return e.waitingFile(n);
    case "deferred":
      return e.waitingDeferred(n);
    default:
      return null;
  }
}

/** What a refused switch means for the owner. */
export function encryptionError(err: unknown): string {
  const e = encryptionText();
  const wait = retryAfter(err);
  if (wait !== null) return t.tooManyAttempts(wait);
  if (err instanceof ApiError) {
    const code = err.body.code;
    if (code === "encryption_locked") return e.lockedNote;
    if (code === "encryption_needs_admin") return e.groupStoreNote;
    if (code === "encryption_owner_only") return e.ownerOnly;
    if (code === "encryption_at_rest_off") return e.atRestOff;
    if (err.status === 401) return err.message.includes("password") ? t.wrongCurrentPassword : t.invalidTwoFactor;
  }
  return t.failed(err instanceof Error ? err.message : String(err));
}

/**
 * The Encryption section of an account's page: the state in a sentence,
 * the progress of a switch or reseal with why it waits, and Switch on… or
 * Switch off…. A removed account only shows its state.
 */
export function EncryptionSection({ account: a, admin, twoFactor, manage, reload }: {
  account: Account;
  admin: boolean;
  /** The user has 2FA on: switching off asks for a code too. */
  twoFactor: boolean;
  /** False without the server's secret key: the page is read only. */
  manage: boolean;
  reload: () => void;
}) {
  const e = encryptionText();
  const id = useId();
  const [asking, setAsking] = useState<"on" | "off" | null>(null);
  const [error, setError] = useState("");
  const offButton = useRef<HTMLButtonElement>(null);
  const onButton = useRef<HTMLButtonElement>(null);
  const heading = useRef<HTMLHeadingElement>(null);
  // After a switch the reload replaces the button the dialog returned the
  // focus to (Switch off… becomes Switch on…): the focus then goes to the
  // section's heading instead of falling to the page.
  const switched = useRef(false);
  const state = encryptionOf(a);
  useEffect(() => {
    if (!switched.current) return;
    switched.current = false;
    heading.current?.focus();
  }, [state]);
  const p = a.encryptionProgress ?? null;
  const canAct = manage && !a.removed;
  // Switching on: from off, or while it is being switched off. An owner
  // whose account uses its group's storage cannot (an admin can).
  const mayOn = canAct && (state === "off" || state === "disabling");
  const groupStore = !(a.ownStore ?? true) && !admin;
  const showOn = mayOn && !groupStore;
  const mayOff = canAct && (state === "on" || state === "enabling");
  const locked = a.encryptionLocked === true;
  const stateText =
    state === "off"
      ? e.stateOff
      : state === "enabling"
        ? e.stateEnabling
        : state === "disabling"
          ? e.stateDisabling
          : p?.direction === "reseal"
            ? e.stateReseal
            : e.stateOn;
  const progressLabel = p ? (p.direction === "off" ? e.progressOff : p.direction === "reseal" ? e.progressReseal : e.progressOn) : "";
  const waiting = p ? waitingText(p) : null;

  return (
    <section className="page__section" aria-labelledby={id}>
      <h2 id={id} ref={heading} tabIndex={-1} className="type-heading-03 app-page-title">
        {e.title}
      </h2>
      <div className="app-lines">
        <p>{stateText}</p>
        {p && (
          <div className="encryption-progress">
            {/* No helperText: Carbon would add an English "Loading" for screen readers. */}
            <ProgressBar
              size="small"
              label={progressLabel}
              value={p.rowsTotal > 0 ? Math.min(p.rowsDone, p.rowsTotal) : undefined}
              max={p.rowsTotal > 0 ? p.rowsTotal : undefined}
            />
            {/* Before the work has counted its messages, the bar alone shows that it runs. */}
            {p.rowsTotal > 0 && (
              <p className="app-text-secondary app-tabular">{e.progress(formatCount(p.rowsDone), formatCount(p.rowsTotal))}</p>
            )}
            {waiting && (
              <p role="status" className={p.waiting === "file" ? "app-text-warning" : "app-text-secondary"}>
                {waiting}
              </p>
            )}
          </div>
        )}
        {mayOn && groupStore && <p className="app-text-secondary">{e.groupStoreNote}</p>}
        {mayOff && locked && <p className="app-text-secondary">{e.lockedNote}</p>}
        {(showOn || mayOff) && (
          <div>
            {showOn && (
              <Button
                ref={onButton}
                kind="tertiary"
                size="md"
                onClick={() => {
                  setError("");
                  setAsking("on");
                }}
              >
                {e.switchOn}
              </Button>
            )}
            {mayOff && (
              <Button
                ref={offButton}
                kind="danger--tertiary"
                size="md"
                disabled={locked}
                onClick={() => {
                  setError("");
                  setAsking("off");
                }}
              >
                {e.switchOff}
              </Button>
            )}
          </div>
        )}
        {error && (
          <p role="alert" className="app-text-error">
            {error}
          </p>
        )}
      </div>
      {asking === "on" && (
        <SwitchOnModal
          account={a}
          separate={!(a.ownStore ?? true)}
          returnFocus={() => onButton.current ?? offButton.current}
          cancel={() => setAsking(null)}
          done={() => {
            switched.current = true;
            setAsking(null);
            reload();
          }}
          failed={(msg) => {
            setAsking(null);
            setError(msg);
            reload();
          }}
        />
      )}
      {asking === "off" && (
        <SwitchOffModal
          account={a}
          twoFactor={twoFactor}
          returnFocus={() => offButton.current ?? onButton.current}
          cancel={() => setAsking(null)}
          done={() => {
            switched.current = true;
            setAsking(null);
            reload();
          }}
        />
      )}
    </section>
  );
}

/**
 * Switch on…: what encryption changes (the database, search, old backups)
 * and, for an account on its group's storage, the separation first. Not a
 * danger: nothing becomes readable, and it can be switched off again. With
 * owner, an admin switches on that user's account (the Users page).
 */
export function SwitchOnModal({ account: a, owner, separate, returnFocus, cancel, done, failed }: {
  account: Pick<Account, "name">;
  owner?: string;
  separate: boolean;
  returnFocus: () => HTMLElement | null | undefined;
  cancel: () => void;
  done: () => void;
  failed: (message: string) => void;
}) {
  const e = encryptionText();
  const [busy, setBusy] = useState(false);
  const submit = async () => {
    if (busy) return;
    setBusy(true);
    try {
      await accountsApi.setEncryption(a.name, true, undefined, owner);
      done();
    } catch (err) {
      failed(encryptionError(err));
    }
  };
  return (
    <AppModal
      size="sm"
      modalHeading={owner === undefined ? e.onTitle(a.name) : e.onTitleOf(a.name, owner)}
      primaryButtonText={e.onButton}
      secondaryButtonText={t.cancel}
      loadingStatus={busy ? "active" : "inactive"}
      loadingDescription={e.onButton}
      loadingIconDescription={t.loading}
      returnFocus={returnFocus}
      onRequestClose={() => {
        if (!busy) cancel();
      }}
      onRequestSubmit={() => void submit()}
    >
      <div className="modal-stack">
        <p>{e.onText}</p>
        {separate && <p>{e.onSeparate}</p>}
        <p>{e.onSearch}</p>
        <p className="app-text-secondary">{e.onOld}</p>
      </div>
    </AppModal>
  );
}

/**
 * Switch off…: a danger dialog with the step-up and the account's name
 * typed in; Switch off stays disabled until the name matches and the
 * password (and with 2FA the code) is filled in, so an empty field costs no
 * login attempt. Enter in a field submits through a hidden submit button,
 * which is disabled until the visible one is enabled. A refusal
 * (a wrong password or code, a group that locks it meanwhile) shows in the
 * dialog, which then asks for the password again.
 */
function SwitchOffModal({ account: a, twoFactor, returnFocus, cancel, done }: {
  account: Account;
  twoFactor: boolean;
  returnFocus: () => HTMLElement | null | undefined;
  cancel: () => void;
  done: () => void;
}) {
  const e = encryptionText();
  const id = useId();
  const [password, setPassword] = useState("");
  const [code, setCode] = useState("");
  const [typed, setTyped] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const ready = nameMatches(typed, a.name) && password !== "" && (!twoFactor || code.trim() !== "");

  const submit = async (ev?: FormEvent) => {
    ev?.preventDefault();
    if (busy || !ready) return;
    setBusy(true);
    setError("");
    try {
      await accountsApi.setEncryption(a.name, false, { password, code });
      done();
    } catch (err) {
      setError(encryptionError(err));
      setPassword("");
      setCode("");
      setBusy(false);
    }
  };

  return (
    <DangerModal
      size="sm"
      modalHeading={e.offTitle(a.name)}
      primaryButtonText={e.offButton}
      secondaryButtonText={t.cancel}
      primaryButtonDisabled={!ready}
      loadingStatus={busy ? "active" : "inactive"}
      loadingDescription={e.offButton}
      loadingIconDescription={t.loading}
      preventCloseOnClickOutside
      returnFocus={returnFocus}
      onRequestClose={() => {
        if (!busy) cancel();
      }}
      onRequestSubmit={() => void submit()}
    >
      <form className="modal-stack" onSubmit={(ev) => void submit(ev)} noValidate>
        <p>{e.offText}</p>
        <fieldset className="modal-stack">
          <legend className="cds--label">{e.stepUp}</legend>
          <PasswordInput
            id={`${id}-password`}
            data-modal-primary-focus=""
            labelText={t.currentPassword}
            showPasswordLabel={t.carbon.showPassword}
            hidePasswordLabel={t.carbon.hidePassword}
            autoComplete="current-password"
            required
            value={password}
            onChange={(ev) => setPassword(ev.target.value)}
          />
          {twoFactor && (
            <TextInput
              id={`${id}-code`}
              labelText={t.twoFactorCode}
              autoComplete="one-time-code"
              autoCapitalize="none"
              spellCheck={false}
              required
              value={code}
              onChange={(ev) => setCode(ev.target.value)}
            />
          )}
        </fieldset>
        <TextInput
          id={`${id}-name`}
          labelText={e.typeName(a.name)}
          autoComplete="off"
          autoCapitalize="none"
          spellCheck={false}
          value={typed}
          onChange={(ev) => setTyped(ev.target.value)}
        />
        {error && (
          <p role="alert" className="app-text-error">
            {error}
          </p>
        )}
        <HiddenSubmit disabled={!ready} />
      </form>
    </DangerModal>
  );
}
