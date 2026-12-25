import { useCallback, useEffect, useId, useLayoutEffect, useRef, useState, type FormEvent, type RefObject } from "react";
import {
  Button,
  CodeSnippet,
  InlineNotification,
  Link,
  Select,
  SelectItem,
  Table,
  TableBody,
  TableCell,
  TableContainer,
  TableHead,
  TableHeader,
  TableRow,
  Tag,
} from "@carbon/react";
import { PasswordInput, TextInput } from "./fields";
import { ApiError, profileApi, retryAfter, type AccountsResponse } from "./api";
import { AppModal, DangerModal } from "./DangerModal";
import { relativeTime, shortDate } from "./format";
import { t } from "./i18n";
import { exchangeSetup, guideURL, hostedHost, journalRuleLine, saslLine } from "./journalSetup";
import { ViewFallback } from "./lazyView";
import { FormError } from "./notices";
import {
  isJournal,
  shownCredential,
  smtpApi,
  usable,
  type AdminSMTPCredential,
  type NewSMTPCredential,
  type SMTPCredential,
  type SMTPCredentialKind,
  type SMTPCredentialList,
} from "./smtpApi";
import { smtpText } from "./smtpText";

// SMTP secrets in the web UI (#395 part 3): the section on an smtp
// account's page (list, a new secret with the password, shown once, revoke)
// and the admins' list of every account's secrets on the Users page. The
// Exchange Online journal addresses (pklnx/archivum#21, part 3) come from
// the same list and routes and get a section of their own on the page; the
// admins' list has both kinds. Only the lazy Accounts and Users chunks
// import this module.

/** The grace choices for the current secret, in days (0 to 30, #395 decision 4). */
export const graceChoices = [0, 1, 7, 14, 30];
const defaultGrace = 7;

const failed = (err: unknown) => t.failed(err instanceof Error ? err.message : String(err));

/** The message for a refused new secret: the same answers as for a new API key. */
export function newSecretError(err: unknown): string {
  const wait = retryAfter(err);
  if (wait !== null) return t.tooManyAttempts(wait);
  if (err instanceof ApiError && err.status === 401) return err.message.includes("password") ? t.wrongCurrentPassword : t.invalidTwoFactor;
  return failed(err);
}

const stateTag: Record<SMTPCredential["state"], "green" | "warm-gray" | "gray" | "red"> = {
  active: "green",
  expiring: "warm-gray",
  expired: "gray",
  revoked: "red",
};

/** Until when a secret works: no end while it is the current one. */
function validUntil(c: SMTPCredential): string {
  if (c.state === "revoked") return shortDate(c.revokedAt);
  return c.expiresAt ? shortDate(c.expiresAt) : smtpText().noEnd;
}

const lastUsed = (c: SMTPCredential) => (c.lastUsedAt ? relativeTime(c.lastUsedAt) : t.apiKeyNeverUsed);

/** The secrets of an smtp account, loaded while enabled (admins only reach them). */
export function useSmtpCredentials(account: string, enabled: boolean) {
  const [list, setList] = useState<SMTPCredentialList | null>(null);
  const [error, setError] = useState("");
  const [version, setVersion] = useState(0);
  useEffect(() => {
    if (!enabled) return;
    const ctl = new AbortController();
    smtpApi.list(account, ctl.signal).then(
      (l) => {
        setList(l);
        setError("");
      },
      (err: unknown) => {
        if (!ctl.signal.aborted) setError(failed(err));
      },
    );
    return () => ctl.abort();
  }, [account, enabled, version]);
  const reload = useCallback(() => setVersion((v) => v + 1), []);
  return { list: enabled ? list : null, error: enabled ? error : "", reload };
}

export type SmtpCredentialsState = ReturnType<typeof useSmtpCredentials>;

/** Asks before a secret or journal address is revoked, in a danger Modal. */
function RevokeModal({ credential, cancel, confirm, returnFocus }: {
  credential: SMTPCredential;
  cancel: () => void;
  confirm: () => void;
  returnFocus: () => HTMLElement | null;
}) {
  const st = smtpText();
  return (
    <DangerModal
      size="xs"
      modalHeading={isJournal(credential) ? st.journalRevokeTitle(credential.hint) : st.revokeTitle(credential.hint)}
      primaryButtonText={st.revoke}
      secondaryButtonText={t.cancel}
      returnFocus={returnFocus}
      onRequestClose={cancel}
      onRequestSubmit={confirm}
    >
      <p>{isJournal(credential) ? st.journalRevokeText : st.revokeText}</p>
    </DangerModal>
  );
}

/**
 * Revoking from a list: which secret is asked about, and the message after.
 * After a revoke the secret's button is gone, so the focus goes to the
 * section's heading.
 */
function useRevoke<C extends SMTPCredential>(revoke: (c: C) => Promise<unknown>, heading: RefObject<HTMLHeadingElement | null>) {
  const st = smtpText();
  const [asking, setAsking] = useState<C | null>(null);
  const [done, setDone] = useState("");
  const [error, setError] = useState("");
  const modal = asking && (
    <RevokeModal
      credential={asking}
      returnFocus={() => heading.current}
      cancel={() => setAsking(null)}
      confirm={() => {
        const c = asking;
        setAsking(null);
        setDone("");
        setError("");
        revoke(c).then(
          () => {
            setDone(isJournal(c) ? st.journalRevoked(c.hint) : st.revoked(c.hint));
            heading.current?.focus();
          },
          (err: unknown) => setError(failed(err)),
        );
      }}
    />
  );
  return { ask: setAsking, modal, done, error };
}

/** The Revoke button of a secret or journal address that still works. */
function RevokeButton({ credential, ask }: { credential: SMTPCredential; ask: () => void }) {
  const st = smtpText();
  if (!usable(credential)) return null;
  const label = isJournal(credential) ? st.journalRevokeLabel(credential.hint) : st.revokeLabel(credential.hint);
  return (
    <Button kind="danger--ghost" size="sm" aria-label={label} onClick={ask}>
      {st.revoke}
    </Button>
  );
}

function StateTag({ credential }: { credential: SMTPCredential }) {
  return (
    <Tag size="sm" type={stateTag[credential.state]}>
      {smtpText().state(credential.state)}
    </Tag>
  );
}

/** The table of an account's secrets, or of its journal addresses, with Revoke. */
function CredentialTable({ label, column, credentials, ask }: {
  label: string;
  column: string;
  credentials: SMTPCredential[];
  ask: (c: SMTPCredential) => void;
}) {
  const st = smtpText();
  return (
    <TableContainer className="profile-table app-table app-row-actions">
      <Table aria-label={label} size="md">
        <TableHead>
          <TableRow>
            <TableHeader>{column}</TableHeader>
            <TableHeader>{t.colState}</TableHeader>
            <TableHeader className="app-wide-only">{st.colCreated}</TableHeader>
            <TableHeader className="app-wide-only">{st.colValidUntil}</TableHeader>
            <TableHeader className="app-wide-only">{t.colLastUsed}</TableHeader>
            <TableHeader>
              <span className="cds--visually-hidden">{t.colActions}</span>
            </TableHeader>
          </TableRow>
        </TableHead>
        <TableBody>
          {credentials.map((c) => (
            <TableRow key={c.id} className={usable(c) ? undefined : "profile-table__row--off"}>
              <TableCell>
                <span className="profile-table__name">{shownCredential(c)}</span>
              </TableCell>
              <TableCell>
                <StateTag credential={c} />
              </TableCell>
              <TableCell className="app-wide-only">{shortDate(c.createdAt)}</TableCell>
              <TableCell className="app-wide-only">{validUntil(c)}</TableCell>
              <TableCell className="app-wide-only">{lastUsed(c)}</TableCell>
              <TableCell className="profile-table__action">
                <RevokeButton credential={c} ask={() => ask(c)} />
              </TableCell>
            </TableRow>
          ))}
        </TableBody>
      </Table>
    </TableContainer>
  );
}

/** Whether the account has a current credential of the kind: the grace choice applies to it. */
const hasCurrent = (list: SMTPCredentialList, kind: SMTPCredentialKind) =>
  list.credentials.some((c) => (kind === "journal") === isJournal(c) && c.state === "active");

/**
 * The SMTP secrets section of an smtp account's page, for its owner, who is
 * an admin: the user name, the secrets with their state, New secret and
 * Revoke. off: the server runs without logins (ARCHIVUM_SMTP_AUTH=off).
 * The list's journal addresses have their own section.
 */
export function SmtpCredentialsSection({ account, off, state }: { account: string; off: boolean; state: SmtpCredentialsState }) {
  const st = smtpText();
  const id = useId();
  const heading = useRef<HTMLHeadingElement>(null);
  const [creating, setCreating] = useState(false);
  const { list, error, reload } = state;
  const { ask, modal, done, error: revokeError } = useRevoke<SMTPCredential>(async (c) => {
    try {
      await smtpApi.revoke(account, c.id);
    } finally {
      reload();
    }
  }, heading);
  const secrets = list?.credentials.filter((c) => !isJournal(c)) ?? [];

  return (
    <section className="page__section" aria-labelledby={id}>
      <div className="app-section-head">
        <h2 id={id} ref={heading} tabIndex={-1} className="type-heading-03 app-page-title">
          {st.title}
        </h2>
        {list && (
          <Button kind="tertiary" size="sm" onClick={() => setCreating(true)}>
            {st.newSecret}
          </Button>
        )}
      </div>
      <p className="app-text-secondary">{st.intro}</p>
      {off && <p className="app-text-secondary">{st.authOff}</p>}
      {!list && (error ? <FormError text={error} /> : <ViewFallback inline />)}
      {list && (
        <>
          <dl className="app-fields">
            <div className="app-fields__row">
              <dt className="app-text-secondary">{st.username}</dt>
              <dd className="app-break-words">{list.username}</dd>
            </div>
          </dl>
          {secrets.length === 0 ? <p>{st.none}</p> : <CredentialTable label={st.title} column={st.colSecret} credentials={secrets} ask={ask} />}
        </>
      )}
      {done && (
        <p role="status" className="app-text-secondary">
          {done}
        </p>
      )}
      <FormError text={revokeError} />
      {modal}
      {creating && list && (
        <NewSecretModal account={account} current={hasCurrent(list, "login")} created={reload} close={() => setCreating(false)} />
      )}
    </section>
  );
}

/**
 * The Exchange Online journal addresses of an smtp account's page
 * (pklnx/archivum#21, part 3), for its owner, who is an admin: what keeps
 * them from receiving, the addresses with their state, New journal address
 * and Revoke, and the Exchange Online setup lines with the SMTP server's
 * host name. A new address is shown only in its dialog, like a secret.
 */
export function JournalAddressesSection({ account, smtp, state }: { account: string; smtp: AccountsResponse["smtp"]; state: SmtpCredentialsState }) {
  const st = smtpText();
  const id = useId();
  const heading = useRef<HTMLHeadingElement>(null);
  const [creating, setCreating] = useState(false);
  const { list, error, reload } = state;
  const { ask, modal, done, error: revokeError } = useRevoke<SMTPCredential>(async (c) => {
    try {
      await smtpApi.revoke(account, c.id);
    } finally {
      reload();
    }
  }, heading);
  const journal = list?.credentials.filter(isJournal) ?? [];
  const host = smtp?.hostname || hostedHost;
  // Why Exchange Online cannot deliver to the addresses, if it cannot.
  const blocked = !smtp ? st.journalSmtpOff : smtp.auth === "off" ? st.journalAuthOff : !smtp.microsoft ? st.journalMicrosoftOff : "";

  return (
    <section className="page__section" aria-labelledby={id}>
      <div className="app-section-head">
        <h2 id={id} ref={heading} tabIndex={-1} className="type-heading-03 app-page-title">
          {st.journalTitle}
        </h2>
        {list && (
          <Button kind="tertiary" size="sm" onClick={() => setCreating(true)}>
            {st.newJournal}
          </Button>
        )}
      </div>
      <p className="app-text-secondary">{st.journalIntro}</p>
      {blocked && <p className="app-text-secondary">{blocked}</p>}
      {smtp && !smtp.hostname && <p className="app-text-secondary">{st.journalHostnameUnset}</p>}
      {!list && (error ? <FormError text={error} /> : <ViewFallback inline />)}
      {list &&
        (journal.length === 0 ? (
          <p>{st.journalNone}</p>
        ) : (
          <CredentialTable label={st.journalTitle} column={st.colAddress} credentials={journal} ask={ask} />
        ))}
      {done && (
        <p role="status" className="app-text-secondary">
          {done}
        </p>
      )}
      <FormError text={revokeError} />
      <div className="postfix">
        <p>{st.journalSetup}</p>
        <CodeSnippet
          type="multi"
          className="postfix__code"
          aria-label={t.carbon.copy}
          copyButtonDescription={t.carbon.copy}
          feedback={t.carbon.copied}
          showMoreText={t.carbon.showMore}
          showLessText={t.carbon.showLess}
          maxCollapsedNumberOfRows={32}
        >
          {exchangeSetup(host)}
        </CodeSnippet>
        <p className="app-text-secondary app-text-small">
          {st.journalSetupNote(host)}{" "}
          <Link href={`${guideURL}#exchange-online`} target="_blank" rel="noreferrer" inline size="sm">
            {t.journalingGuide}
          </Link>
        </p>
      </div>
      {modal}
      {creating && list && (
        <NewSecretModal kind="journal" account={account} current={hasCurrent(list, "journal")} created={reload} close={() => setCreating(false)} />
      )}
    </section>
  );
}

/**
 * New secret, in a Modal: how long the current secret stays valid, the
 * password and, with 2FA on, a code. The answer replaces the form: the
 * user name, the secret with a copy button and the password map line. The
 * secret lives only in this Modal's state: closing it drops the secret,
 * and nothing keeps it (no storage, no URL, no log). With kind "journal"
 * it creates a journal address the same way, and the answer shows the
 * address and the journal rule with it.
 */
export function NewSecretModal({ kind = "login", account, current, created, close }: {
  kind?: SMTPCredentialKind;
  account: string;
  /** The account has a current secret (journal address): the grace choice applies to it. */
  current: boolean;
  /** A secret was created: the list reloads behind the Modal. */
  created: () => void;
  close: () => void;
}) {
  const st = smtpText();
  const journal = kind === "journal";
  const id = useId();
  const [grace, setGrace] = useState(defaultGrace);
  const [password, setPassword] = useState("");
  const [code, setCode] = useState("");
  const [twoFactor, setTwoFactor] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const [result, setResult] = useState<NewSMTPCredential | null>(null);
  const done = useRef<HTMLDivElement>(null);

  useEffect(() => {
    let live = true;
    profileApi.twoFactor.get().then(
      (s) => live && setTwoFactor(s.enabled),
      () => undefined,
    );
    return () => {
      live = false;
    };
  }, []);
  // The answer replaces the form, whose fields had the focus.
  useLayoutEffect(() => {
    if (result) done.current?.focus();
  }, [result]);

  const leave = () => {
    if (busy) return;
    setResult(null);
    close();
  };

  const submit = async (e?: FormEvent) => {
    e?.preventDefault();
    if (busy) return;
    if (result) {
      leave();
      return;
    }
    setBusy(true);
    setError("");
    try {
      const input = { currentPassword: password, code, graceDays: current ? grace : defaultGrace };
      setResult(await smtpApi.create(account, journal ? { ...input, kind: "journal" } : input));
      created();
    } catch (err) {
      setError(newSecretError(err));
    } finally {
      setPassword("");
      setCode("");
      setBusy(false);
    }
  };

  return (
    <AppModal
      size="sm"
      modalHeading={journal ? st.newJournalTitle(account) : st.newSecretTitle(account)}
      primaryButtonText={result ? t.done : journal ? st.createJournal : st.create}
      secondaryButtonText={result ? undefined : t.cancel}
      loadingStatus={busy ? "active" : "inactive"}
      loadingDescription={journal ? st.createJournal : st.create}
      loadingIconDescription={t.loading}
      preventCloseOnClickOutside
      shouldSubmitOnEnter
      onRequestClose={leave}
      onRequestSubmit={() => void submit()}
    >
      {result ? (
        <div ref={done} tabIndex={-1} role="status" className="modal-stack">
          {journal ? (
            <>
              <p className="generated__title">{st.journalCreated}</p>
              {result.address ? (
                <>
                  <SecretField label={st.journalAddress} value={result.address} />
                  <SecretField label={st.journalRuleLine} value={journalRuleLine(result.address)} />
                </>
              ) : (
                <SecretField label={st.journalLocalPart} value={result.secret} />
              )}
            </>
          ) : (
            <>
              <p className="generated__title">{st.created}</p>
              <SecretField label={st.username} value={result.username} />
              <SecretField label={st.secret} value={result.secret} />
              <SecretField label={st.mapLine} value={saslLine(result.username, result.secret)} />
            </>
          )}
          {result.previous.map((p) => (
            <p key={p.id} className="app-text-secondary">
              {journal
                ? p.expiresAt
                  ? st.previousJournalExpires(shortDate(p.expiresAt))
                  : st.previousJournalRevoked
                : p.expiresAt
                  ? st.previousExpires(shortDate(p.expiresAt))
                  : st.previousRevoked}
            </p>
          ))}
        </div>
      ) : (
        <form className="modal-stack" onSubmit={(e) => void submit(e)} noValidate>
          {current && (
            <Select
              id={`${id}-grace`}
              labelText={journal ? st.journalGrace : st.grace}
              helperText={journal ? st.journalGraceHelp : st.graceHelp}
              value={grace}
              onChange={(e) => setGrace(Number(e.target.value))}
            >
              {graceChoices.map((d) => (
                <SelectItem key={d} value={d} text={st.graceDays(d)} />
              ))}
            </Select>
          )}
          <p className="app-text-secondary">{twoFactor ? t.apiKeyConfirm2FA : t.apiKeyConfirm}</p>
          <PasswordInput
            id={`${id}-password`}
            data-modal-primary-focus=""
            labelText={t.currentPassword}
            showPasswordLabel={t.carbon.showPassword}
            hidePasswordLabel={t.carbon.hidePassword}
            required
            autoComplete="current-password"
            value={password}
            onChange={(e) => setPassword(e.target.value)}
          />
          {twoFactor && (
            <TextInput
              id={`${id}-code`}
              labelText={t.twoFactorCode}
              required
              autoComplete="one-time-code"
              autoCapitalize="none"
              spellCheck={false}
              value={code}
              onChange={(e) => setCode(e.target.value)}
            />
          )}
          <FormError text={error} />
        </form>
      )}
    </AppModal>
  );
}

/** A labelled value with Carbon's copy button. */
function SecretField({ label, value }: { label: string; value: string }) {
  const id = useId();
  return (
    <div>
      <p id={id} className="cds--label">
        {label}
      </p>
      <CodeSnippet
        type="single"
        className="generated__code"
        aria-labelledby={id}
        copyText={value}
        copyButtonDescription={t.carbon.copy}
        feedback={t.carbon.copied}
      >
        {value}
      </CodeSnippet>
    </div>
  );
}

/**
 * The admins' list of every smtp account's secrets and journal addresses on
 * the Users page (#395 Q2, pklnx/archivum#21), with their kind and Revoke: a
 * locked owner's secrets and journal addresses keep working until an admin
 * revokes them. New ones come from the account's owner.
 */
export function SmtpCredentialsAdmin({ credentials, heading, revoke }: {
  credentials: AdminSMTPCredential[];
  heading: RefObject<HTMLHeadingElement | null>;
  revoke: (c: AdminSMTPCredential) => Promise<unknown>;
}) {
  const st = smtpText();
  const id = useId();
  const { ask, modal, done, error } = useRevoke(revoke, heading);
  return (
    <section className="page__section" aria-labelledby={id}>
      <h2 id={id} ref={heading} tabIndex={-1} className="type-heading-03 app-page-title">
        {st.adminTitle}
      </h2>
      <p className="app-text-secondary">{st.adminIntro}</p>
      <TableContainer className="app-table app-row-actions">
        <Table aria-label={st.adminTitle} size="md">
          <TableHead>
            <TableRow>
              <TableHeader>{st.colAccount}</TableHeader>
              <TableHeader className="app-wide-only">{st.colOwner}</TableHeader>
              <TableHeader className="app-wide-only">{st.username}</TableHeader>
              <TableHeader className="app-wide-only">{st.colKind}</TableHeader>
              <TableHeader>{st.colCredential}</TableHeader>
              <TableHeader>{t.colState}</TableHeader>
              <TableHeader className="app-wide-only">{st.colValidUntil}</TableHeader>
              <TableHeader className="app-wide-only">{t.colLastUsed}</TableHeader>
              <TableHeader>
                <span className="cds--visually-hidden">{t.colActions}</span>
              </TableHeader>
            </TableRow>
          </TableHead>
          <TableBody>
            {credentials.map((c) => (
              <TableRow key={c.id} className={usable(c) ? undefined : "profile-table__row--off"}>
                <TableHeader scope="row">
                  {c.account}
                  {c.accountRemoved && <span className="app-text-secondary"> ({st.accountRemoved})</span>}
                  <span className="app-narrow-only app-text-secondary app-text-small">
                    {" "}
                    {c.owner || st.noOwner} · {c.username}
                  </span>
                </TableHeader>
                <TableCell className="app-wide-only">{c.owner || st.noOwner}</TableCell>
                <TableCell className="app-wide-only">{c.username}</TableCell>
                <TableCell className="app-wide-only">{st.kind(c.kind)}</TableCell>
                <TableCell>{shownCredential(c)}</TableCell>
                <TableCell>
                  <StateTag credential={c} />
                </TableCell>
                <TableCell className="app-wide-only">{validUntil(c)}</TableCell>
                <TableCell className="app-wide-only">{lastUsed(c)}</TableCell>
                <TableCell className="profile-table__action">
                  <RevokeButton credential={c} ask={() => ask(c)} />
                </TableCell>
              </TableRow>
            ))}
          </TableBody>
        </Table>
      </TableContainer>
      {done && (
        <p role="status" className="app-text-secondary">
          {done}
        </p>
      )}
      <FormError text={error} />
      {modal}
    </section>
  );
}

/**
 * After a lock: the locked user's smtp accounts still have usable secrets
 * (#395 decision 9) or journal addresses (pklnx/archivum#21), named apart,
 * with a link to the admins' list to revoke them.
 */
export function LockHint({ user, secrets, journal, href, open }: { user: string; secrets: number; journal: number; href: string; open: () => void }) {
  const st = smtpText();
  return (
    // A notification takes no interactive content: the link follows it.
    <div className="notice-with-link">
      <InlineNotification
        kind="warning"
        lowContrast
        hideCloseButton
        role="status"
        className="notification--full"
        statusIconDescription={t.carbon.status.warning}
        subtitle={st.lockHint(user, secrets, journal)}
      />
      <Link
        href={href}
        onClick={(e) => {
          e.preventDefault();
          open();
        }}
      >
        {st.lockHintLink}
      </Link>
    </div>
  );
}
